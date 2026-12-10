package integration

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/formation-res/open-location-hub/internal/storage/postgres"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/formation-res/open-location-hub/internal/stream"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/testcontainers/testcontainers-go"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

func TestKafkaSharedProviderTracksSurviveRestartAndRefresh(t *testing.T) {
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	broker, _ := startMarkerKafka(t, ctx)
	admin, err := kgo.NewClient(kgo.SeedBrokers(broker))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	const observations, assets, motion, state = "observations", "assets", "motion", "estimator-state"
	const routerGroup, hubID, provider = "router", "shared-track-hub", "shared-track-provider"
	policy := ingest.ExplicitTrackableProviders{provider: {}}
	cfg := config.KafkaShadowConfig{Brokers: []string{broker}, Topic: observations, InsecureLocal: true}
	create := kmsg.NewPtrCreateTopicsRequest()
	for _, name := range []string{observations, assets, motion, state} {
		topic := kmsg.CreateTopicsRequestTopic{Topic: name, NumPartitions: 1, ReplicationFactor: 1}
		if name == state {
			compact := "compact"
			topic.Configs = []kmsg.CreateTopicsRequestTopicConfig{{Name: "cleanup.policy", Value: &compact}}
		}
		create.Topics = append(create.Topics, topic)
	}
	created, err := create.RequestWith(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, topic := range created.Topics {
		if err := kerr.ErrorForCode(topic.ErrorCode); err != nil {
			t.Fatalf("create %s: %v", topic.Topic, err)
		}
	}
	committedEnd := func(topic string) int64 {
		t.Helper()
		request := kmsg.NewPtrListOffsetsRequest()
		request.IsolationLevel = 1
		request.Topics = []kmsg.ListOffsetsRequestTopic{{Topic: topic, Partitions: []kmsg.ListOffsetsRequestTopicPartition{
			{Partition: 0, CurrentLeaderEpoch: -1, Timestamp: -1},
		}}}
		result, err := request.RequestWith(ctx, admin)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Topics) != 1 || len(result.Topics[0].Partitions) != 1 {
			t.Fatalf("unexpected committed frontier for %s: %+v", topic, result)
		}
		partition := result.Topics[0].Partitions[0]
		if err := kerr.ErrorForCode(partition.ErrorCode); err != nil {
			t.Fatal(err)
		}
		return partition.Offset
	}

	suite := requireIntegrationSuite(t)
	host, err := suite.postgres.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := suite.postgres.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	pg, err := postgres.NewPool(ctx, "postgres://postgres:postgres@"+net.JoinHostPort(host, port.Port())+"/openrtls?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)
	start := func(instance string) (*hub.Service, func()) {
		t.Helper()
		run, stop := context.WithCancel(ctx)
		var stopComponents []func()
		var running int
		done := make(chan error, 3)
		finish := sync.OnceFunc(func() {
			stop()
			for range running {
				if err := <-done; err != nil {
					t.Errorf("%s stopped with error: %v", instance, err)
				}
			}
			for _, close := range stopComponents {
				close()
			}
		})
		t.Cleanup(finish)
		ingress, err := stream.OpenIngress(run, cfg, hubID)
		if err != nil {
			t.Fatal(err)
		}
		stopComponents = append(stopComponents, ingress.Close)
		delivery, err := stream.OpenDelivery(run, cfg, hubID, stream.DeliveryTopics{
			Estimates: motion, StateTTL: 5 * time.Minute, ExplicitTrackableProviders: policy,
		})
		if err != nil {
			t.Fatal(err)
		}
		stopComponents = append(stopComponents, delivery.Close)
		service, err := hub.NewWithContext(run, zap.NewNop(), sqlcgen.New(pg), hub.NewEventBus(), hub.Config{
			HubID: hubID, LocationTTL: 5 * time.Minute, AppendObservations: ingress.Append, ExplicitTrackableProviders: policy,
		})
		if err != nil {
			t.Fatal(err)
		}
		router, err := stream.OpenIngressLocationProcessor(run, cfg, assets, routerGroup, instance, policy)
		if err != nil {
			t.Fatal(err)
		}
		stopComponents = append(stopComponents, router.Close)
		estimator, err := stream.OpenLocationKalmanFilterProcessor(run, cfg, assets, motion, state, instance, nil)
		if err != nil {
			t.Fatal(err)
		}
		stopComponents = append(stopComponents, estimator.Close)
		running = 3
		go func() { done <- router.Run(run) }()
		go func() { done <- estimator.Run() }()
		go func() { done <- delivery.Run(run, service) }()
		return service, finish
	}

	service, stop := start("initial")
	if _, err := service.CreateProvider(ctx, gen.LocationProviderWrite{Id: provider, Type: "gps"}); err != nil {
		t.Fatal(err)
	}
	createTrack := func() gen.Trackable {
		t.Helper()
		track, err := service.CreateTrackable(ctx, gen.TrackableWrite{
			Type: gen.TrackableWriteTypeOmlox, LocationProviders: &gen.StringIdList{provider},
		})
		if err != nil {
			t.Fatal(err)
		}
		return track
	}
	first, second := createTrack(), createTrack()
	makeLocation := func(track gen.Trackable, lon float64, observed time.Time) gen.Location {
		t.Helper()
		point := gen.Point{Type: "Point"}
		if err := point.Coordinates.FromGeoJsonPosition2D([]float64{lon, 52}); err != nil {
			t.Fatal(err)
		}
		return gen.Location{
			Crs: proto.String("EPSG:4326"), Position: point, ProviderId: provider, ProviderType: "gps",
			Source: "shared-receiver", Trackables: &gen.StringIdList{track.Id.String()}, TimestampGenerated: &observed,
		}
	}
	send := func(observationEnd int64, locations ...gen.Location) {
		t.Helper()
		if err := service.ProcessLocations(ctx, locations); err != nil {
			t.Fatal(err)
		}
		awaitKafkaOffset(t, ctx, admin, routerGroup, observations, observationEnd)
		awaitKafkaOffset(t, ctx, admin, state+".estimator", assets, committedEnd(assets))
	}

	reader, err := kgo.NewClient(kgo.SeedBrokers(broker), kgo.FetchIsolationLevel(kgo.ReadCommitted()),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{motion: {0: kgo.NewOffset().AtStart()}}))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	readEstimate := func(track gen.Trackable, sequence uint64) (gen.Location, int64) {
		t.Helper()
		poll, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		fetch := reader.PollRecords(poll, 1)
		if err := fetch.Err(); err != nil {
			t.Fatal(err)
		}
		if fetch.NumRecords() != 1 {
			t.Fatalf("wanted one committed estimate, got %d", fetch.NumRecords())
		}
		record := fetch.Records()[0]
		var estimate streampb.MotionEstimate
		if err := proto.Unmarshal(record.Value, &estimate); err != nil {
			t.Fatal(err)
		}
		if estimate.GetTrackableId() != track.Id.String() || estimate.GetSequence() != sequence {
			t.Fatalf("committed estimate at %d belongs to %s (sequence %d), want %s (sequence %d)",
				record.Offset, estimate.GetTrackableId(), estimate.GetSequence(), track.Id, sequence)
		}
		var location gen.Location
		if err := json.Unmarshal(estimate.GetLocationJson(), &location); err != nil {
			t.Fatal(err)
		}
		return location, record.Offset
	}

	now := time.Now().UTC()
	firstInput, secondInput := makeLocation(first, 13.001, now), makeLocation(second, 13.002, now.Add(time.Second))
	ambiguous := secondInput
	ambiguous.Trackables = nil
	var rejection *hub.HTTPError
	if err := service.ProcessLocations(ctx, []gen.Location{firstInput, ambiguous}); !errors.As(err, &rejection) || rejection.Status != http.StatusBadRequest {
		t.Fatalf("expected ambiguous observation to reject the whole batch: %v", err)
	}
	if committedEnd(observations) != 0 {
		t.Fatal("an observation from a rejected batch reached Kafka")
	}
	// An observation accepted by an older gateway may have inferred the asset
	// during normalization. Replaying it must advance the router without routing it.
	priorWriter, err := stream.OpenIngress(ctx, cfg, hubID)
	if err != nil {
		t.Fatal(err)
	}
	legacy := ambiguous
	legacy.Source = "legacy-receiver"
	inferred := legacy
	inferred.Trackables = firstInput.Trackables
	err = priorWriter.Append(ctx, []ingest.Observation{{
		Kind: ingest.Location, ProviderID: provider, Source: legacy.Source, Payload: legacy,
		NormalizedLocation: inferred, ResolvedTrackableIDs: []string{first.Id.String()},
	}})
	priorWriter.Close()
	if err != nil {
		t.Fatal(err)
	}
	const priorEnd = 2 // The retained observation and its transaction marker.
	awaitKafkaOffset(t, ctx, admin, routerGroup, observations, priorEnd)
	if committedEnd(observations) != priorEnd || committedEnd(assets) != 0 {
		t.Fatal("the router did not skip the retained implicitly associated observation")
	}
	send(priorEnd+3, firstInput, secondInput)
	firstEstimate, _ := readEstimate(first, 1)
	secondEstimate, last := readEstimate(second, 1)
	if !sameSharedTrackPosition(firstEstimate, firstInput, first.Id.String()) ||
		!sameSharedTrackPosition(secondEstimate, secondInput, second.Id.String()) {
		t.Fatal("initial estimates did not keep each track's distinct observation")
	}
	awaitSharedTrackPosition(t, ctx, service, first, firstInput, firstEstimate)
	awaitSharedTrackPosition(t, ctx, service, second, secondInput, secondEstimate)
	currentProviders, err := service.ListProviderLocations(ctx)
	if err != nil || len(currentProviders) != 1 || currentProviders[0].Source != firstInput.Source {
		t.Fatalf("gateway should project only the addressed observations: %v, %v", currentProviders, err)
	}
	observationEnd, assetEnd, estimateEnd := committedEnd(observations), committedEnd(assets), committedEnd(motion)
	if estimateEnd != last+2 {
		t.Fatalf("expected the last estimate and its commit marker to exhaust the topic, end %d after estimate %d", estimateEnd, last)
	}
	stop()

	// Recreate the gateway, reader and processors while retaining the topics,
	// consumer groups, estimator checkpoints and PostgreSQL metadata.
	service, stop = start("restarted")
	awaitKafkaOffset(t, ctx, admin, routerGroup, observations, observationEnd)
	awaitKafkaOffset(t, ctx, admin, state+".estimator", assets, assetEnd)
	awaitSharedTrackPosition(t, ctx, service, first, firstInput, firstEstimate)
	awaitSharedTrackPosition(t, ctx, service, second, secondInput, secondEstimate)
	for _, track := range []gen.Trackable{first, second} {
		if err := service.ReprocessTrackable(ctx, track.Id); err != nil {
			t.Fatal(err)
		}
	}
	awaitSharedTrackPosition(t, ctx, service, first, firstInput, firstEstimate)
	awaitSharedTrackPosition(t, ctx, service, second, secondInput, secondEstimate)
	if committedEnd(observations) != observationEnd || committedEnd(motion) != estimateEnd {
		t.Fatal("restart or forced refresh appended unexpected Kafka records")
	}

	moved := makeLocation(first, 13.00115, now.Add(3*time.Second))
	send(observationEnd+2, moved)
	movedEstimate, last := readEstimate(first, 2)
	if sameSharedTrackPosition(movedEstimate, firstEstimate, first.Id.String()) {
		t.Fatal("the first track did not move after restart")
	}
	awaitSharedTrackPosition(t, ctx, service, first, moved, movedEstimate)
	awaitSharedTrackPosition(t, ctx, service, second, secondInput, secondEstimate)
	if committedEnd(motion) != last+2 {
		t.Fatal("expected exactly one new committed estimate and its commit marker")
	}
	stop()
}

func awaitSharedTrackPosition(t *testing.T, parent context.Context, service *hub.Service, track gen.Trackable, raw, selected gen.Location) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(60 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, currentErr := service.GetTrackableLocation(ctx, track.Id)
		candidates, candidatesErr := service.ListTrackableLocations(ctx, track.Id)
		if currentErr == nil && candidatesErr == nil && len(candidates) == 1 &&
			sameSharedTrackPosition(current, selected, track.Id.String()) &&
			sameSharedTrackPosition(candidates[0], raw, track.Id.String()) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("track %s did not retain its selected and raw positions: selected=%+v (%v), raw=%+v (%v)",
				track.Id, current.Position, currentErr, candidates, candidatesErr)
		case <-ticker.C:
		}
	}
}

func sameSharedTrackPosition(actual, expected gen.Location, track string) bool {
	if actual.ProviderId != expected.ProviderId || actual.Source != expected.Source || actual.Trackables == nil ||
		len(*actual.Trackables) != 1 || (*actual.Trackables)[0] != track {
		return false
	}
	a, err := actual.Position.Coordinates.AsGeoJsonPosition2D()
	if err != nil {
		return false
	}
	b, err := expected.Position.Coordinates.AsGeoJsonPosition2D()
	const tolerance = 1e-8 // Allow rounding from the estimator's WGS84 conversion.
	return err == nil && len(a) >= 2 && len(b) >= 2 &&
		math.Abs(a[0]-b[0]) < tolerance && math.Abs(a[1]-b[1]) < tolerance
}
