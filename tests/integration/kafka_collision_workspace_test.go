package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/storage/postgres"
	"github.com/formation-res/open-location-hub/internal/stream"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
)

func TestKafkaCollisionWorkspaceIsolation(t *testing.T) {
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	broker, _ := startMarkerKafka(t, ctx)
	admin, err := kgo.NewClient(kgo.SeedBrokers(broker))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	const estimates, transitions, state, configTopic = "motion", "collision-transitions", "collision-state", "configuration"
	create := kmsg.NewPtrCreateTopicsRequest()
	for _, name := range []string{estimates, transitions, state, configTopic} {
		topic := kmsg.CreateTopicsRequestTopic{Topic: name, NumPartitions: 1, ReplicationFactor: 1}
		switch name {
		case estimates:
			topic.Configs = []kmsg.CreateTopicsRequestTopicConfig{{Name: "message.timestamp.type", Value: proto.String("LogAppendTime")}}
		case state:
			topic.Configs = []kmsg.CreateTopicsRequestTopicConfig{{Name: "cleanup.policy", Value: proto.String("compact")}}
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

	network, err := tcnetwork.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupNetwork(t, network)
	pg, err := startSuitePostgres(ctx, network.Name)
	if pg != nil {
		testcontainers.CleanupContainer(t, pg)
	}
	if err != nil {
		t.Fatal(err)
	}
	runMigrations(t, ctx, pg)
	host, err := pg.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := pg.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := postgres.NewPool(ctx, "postgres://postgres:postgres@"+net.JoinHostPort(host, port.Port())+"/openrtls?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const hubID = "5110a60a-06a4-4af6-9c15-160b3e008700"
	const first, second, foreign = "5110a60a-06a4-4af6-9c15-160b3e008701", "5110a60a-06a4-4af6-9c15-160b3e008702", "5110a60a-06a4-4af6-9c15-160b3e008703"
	const owner, foreignOwner = "workspace-a", "workspace-b"
	if _, err := db.Exec(ctx, "INSERT INTO hub_metadata (singleton_id,hub_id,label) VALUES (1,$1,'Collision test')", hubID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO providers (id,type,payload,workspace_id)
		SELECT id, 'gps', jsonb_build_object('id',id,'type','gps'), id
		FROM unnest(ARRAY[$1::text,$2::text]) AS p(id)`, owner, foreignOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO trackables (id,type,payload,workspace_id)
		SELECT id, 'virtual', jsonb_build_object('id',id,'type','virtual','radius',50,'location_providers',jsonb_build_array(owner)), owner
		FROM (VALUES ($1::uuid,$4::text),($2::uuid,$4::text),($3::uuid,$5::text)) AS t(id,owner)`,
		first, second, foreign, owner, foreignOwner); err != nil {
		t.Fatal(err)
	}
	var revision int64
	if err := db.QueryRow(ctx, "SELECT revision FROM hub_config_head WHERE singleton").Scan(&revision); err != nil {
		t.Fatal(err)
	}
	cfg := config.KafkaShadowConfig{Brokers: []string{broker}, Topic: estimates, InsecureLocal: true}
	watch, err := stream.OpenConfigurationWatch(ctx, cfg, db, configTopic, hubID, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	start := func(instance string) func() {
		t.Helper()
		run, stop := context.WithCancel(ctx)
		t.Cleanup(stop)
		worker, err := stream.OpenCollisionProcessor(run, cfg, estimates, transitions, state, instance, watch, []string{owner, foreignOwner}, 2*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- worker.Run() }()
		finish := sync.OnceFunc(func() {
			stop()
			if err := <-done; err != nil {
				t.Errorf("collision processor %s stopped with error: %v", instance, err)
			}
			worker.Close()
		})
		t.Cleanup(finish)
		return finish
	}
	send := func(id, workspace string, sequence uint64) int64 {
		t.Helper()
		key := binary.AppendUvarint(nil, uint64(len(hubID)))
		key = append(key, hubID...)
		key = binary.AppendUvarint(key, uint64(len(id)))
		key = append(key, id...)
		eventID := sha256.Sum256(fmt.Appendf(nil, "%s:%d", id, sequence))
		value, err := proto.Marshal(&streampb.MotionEstimate{
			SchemaVersion: 1, EventId: eventID[:], OriginHubId: hubID, TrackableId: id,
			ConfigurationRevision: &revision, Sequence: sequence, WorkspaceId: workspace,
			LocationJson: fmt.Appendf(nil, `{"provider_id":%q,"provider_type":"gps","source":"shared-source","crs":"EPSG:4326","position":{"type":"Point","coordinates":[13,52]}}`, workspace),
		})
		if err != nil {
			t.Fatal(err)
		}
		record, err := admin.ProduceSync(ctx, &kgo.Record{Topic: estimates, Key: key, Value: value}).First()
		if err != nil {
			t.Fatal(err)
		}
		return record.Offset + 1
	}

	stop := start("initial")
	send(foreign, foreignOwner, 1)
	send(first, owner, 1)
	awaitKafkaOffset(t, ctx, admin, state+".site", estimates, send(second, owner, 1))
	stop()

	stop = start("restarted")
	// Only one participant moves after restart. The other sample and the
	// active contact both must come from the committed checkpoints.
	awaitKafkaOffset(t, ctx, admin, state+".site", estimates, send(first, owner, 2))
	stop()

	retainedForeign := false
	for _, record := range readCollisionRecords(t, ctx, admin, broker, state) {
		if !bytes.HasPrefix(record.Key, []byte("\x00sample:")) || record.Value == nil {
			continue
		}
		var sample streampb.CollisionSample
		if err := proto.Unmarshal(record.Value, &sample); err != nil {
			t.Fatal(err)
		}
		retainedForeign = retainedForeign || (sample.TrackableId == foreign && sample.WorkspaceId == foreignOwner)
	}
	if !retainedForeign {
		t.Fatal("foreign estimate did not enter the collision index")
	}
	records := readCollisionRecords(t, ctx, admin, broker, transitions)
	want := []gen.CollisionEventCollisionType{gen.CollisionStart, gen.Colliding}
	if len(records) != len(want) {
		t.Fatalf("got %d committed collision transitions, want exactly one start and one continuation", len(records))
	}
	for i, record := range records {
		var transition streampb.CollisionTransition
		if err := proto.Unmarshal(record.Value, &transition); err != nil {
			t.Fatal(err)
		}
		if transition.GetLeft().GetWorkspaceId() != owner || transition.GetRight().GetWorkspaceId() != owner ||
			transition.GetLeft().GetTrackableId() != first || transition.GetRight().GetTrackableId() != second {
			t.Fatalf("unexpected committed collision pair: %+v", &transition)
		}
		var event gen.CollisionEvent
		if err := json.Unmarshal(transition.CollisionEventJson, &event); err != nil || event.CollisionType != want[i] {
			t.Fatalf("transition %d: got %s (%v), want %s", i, event.CollisionType, err, want[i])
		}
	}
}

// The marker is appended after the worker commits its input offset and stops.
// Reading through it gives a finite bound for detecting additional decisions.
func readCollisionRecords(t *testing.T, ctx context.Context, admin *kgo.Client, broker, topic string) []*kgo.Record {
	t.Helper()
	marker, err := admin.ProduceSync(ctx, &kgo.Record{Topic: topic, Key: []byte("audit-read-barrier"), Value: []byte{1}}).First()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := kgo.NewClient(kgo.SeedBrokers(broker), kgo.FetchIsolationLevel(kgo.ReadCommitted()),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{topic: {0: kgo.NewOffset().AtStart()}}))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var records []*kgo.Record
	for {
		fetches := reader.PollRecords(ctx, 32)
		if err := fetches.Err(); err != nil {
			t.Fatalf("read committed %s through marker: %v", topic, err)
		}
		for _, record := range fetches.Records() {
			if record.Offset == marker.Offset {
				return records
			}
			records = append(records, record)
		}
	}
}
