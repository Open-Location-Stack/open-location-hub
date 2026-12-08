package integration

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/storage/postgres"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/formation-res/open-location-hub/internal/stream"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

func TestKafkaProcessorsCommitTrailingTransactionMarkers(t *testing.T) {
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	broker, _ := startMarkerKafka(t, ctx)
	admin, err := kgo.NewClient(kgo.SeedBrokers(broker))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const observations, assets, motion, state, routerGroup = "observations", "assets", "motion", "estimator-state", "router"
	cfg := config.KafkaShadowConfig{Brokers: []string{broker}, Topic: observations, InsecureLocal: true}
	compact := "compact"
	create := kmsg.NewPtrCreateTopicsRequest()
	for _, name := range []string{observations, assets, motion, state} {
		topic := kmsg.CreateTopicsRequestTopic{Topic: name, NumPartitions: 1, ReplicationFactor: 1}
		if name == state {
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
	writer, err := kgo.NewClient(kgo.SeedBrokers(broker), kgo.TransactionalID("marker-test-writer"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	appendTransaction := func(topic string, value []byte, outcome kgo.TransactionEndTry) {
		t.Helper()
		if err := writer.BeginTransaction(); err != nil {
			t.Fatal(err)
		}
		if err := writer.ProduceSync(ctx, &kgo.Record{Topic: topic, Value: value}).FirstErr(); err != nil {
			t.Fatal(err)
		}
		if err := writer.EndTransaction(ctx, outcome); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().UTC()
	location := func(at time.Time, x float64) []byte {
		t.Helper()
		payload := []byte(fmt.Sprintf(`{"provider_id":"gps","provider_type":"gps","source":"tracker","crs":"EPSG:4326","position":{"type":"Point","coordinates":[%f,0,0]}}`, x))
		id := sha256.Sum256(payload)
		encoded, err := proto.Marshal(&streampb.Observation{
			SchemaVersion: 1, EventId: id[:], OriginHubId: "hub", Kind: stream.Location, ProviderId: "gps", Source: "tracker",
			ReceivedAtUnixNano: at.UnixNano(), ObservedAtUnixNano: proto.Int64(at.UnixNano()),
			PayloadJson: payload, ResolvedTrackableIds: []string{"asset"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	startProcessors := func(instance string) func() {
		t.Helper()
		workerCtx, stop := context.WithCancel(ctx)
		t.Cleanup(stop)
		router, err := stream.OpenIngressLocationProcessor(workerCtx, cfg, assets, routerGroup, instance, nil)
		if err != nil {
			t.Fatal(err)
		}
		estimator, err := stream.OpenLocationKalmanFilterProcessor(workerCtx, cfg, assets, motion, state, instance, nil)
		if err != nil {
			router.Close()
			t.Fatal(err)
		}
		done := make(chan error, 2)
		go func() { done <- router.Run(workerCtx) }()
		go func() { done <- estimator.Run() }()
		finish := sync.OnceFunc(func() {
			stop()
			for range 2 {
				if err := <-done; err != nil {
					t.Errorf("processor stop: %v", err)
				}
			}
			router.Close()
			estimator.Close()
		})
		t.Cleanup(finish)
		return finish
	}

	stop := startProcessors("first")
	appendTransaction(observations, location(start, 1), kgo.TryCommit)
	awaitKafkaOffset(t, ctx, admin, routerGroup, observations, 2)
	awaitKafkaOffset(t, ctx, admin, state+".estimator", assets, 2)
	// The aborted data is invisible at read_committed. Only a control marker
	// can move each group's next offset to four in these second transactions.
	for _, name := range []string{observations, assets} {
		appendTransaction(name, []byte("not a domain record"), kgo.TryAbort)
	}
	awaitKafkaOffset(t, ctx, admin, routerGroup, observations, 4)
	awaitKafkaOffset(t, ctx, admin, state+".estimator", assets, 4)
	stop()
	truncateKafkaLog(t, ctx, admin, observations, 4)
	truncateKafkaLog(t, ctx, admin, assets, 4)

	stop = startProcessors("after-retention")
	appendTransaction(observations, location(start.Add(time.Second), 1.00001), kgo.TryCommit)
	awaitKafkaOffset(t, ctx, admin, routerGroup, observations, 6)
	awaitKafkaOffset(t, ctx, admin, state+".estimator", assets, 6)
	reader, err := kgo.NewClient(kgo.SeedBrokers(broker), kgo.FetchIsolationLevel(kgo.ReadCommitted()),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{motion: {0: kgo.NewOffset().AtStart()}}))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for sequence := uint64(1); sequence <= 2; sequence++ {
		fetched := reader.PollRecords(ctx, 1)
		if err := fetched.Err(); err != nil {
			t.Fatal(err)
		}
		if fetched.NumRecords() != 1 {
			t.Fatalf("expected one estimate, got %d", fetched.NumRecords())
		}
		record := fetched.Records()[0]
		var estimate streampb.MotionEstimate
		if err := proto.Unmarshal(record.Value, &estimate); err != nil || estimate.GetSequence() != sequence ||
			estimate.GetTrackableId() != "asset" || record.Offset != int64(2*(sequence-1)) {
			t.Fatalf("unexpected estimate %s at offset %d: %v", &estimate, record.Offset, err)
		}
	}
	stop()

	// A genuinely unconsumed observation can expire too. Its missing offset
	// must not be inferred to have held only a transaction marker.
	unseen := &kgo.Record{Topic: observations, Value: location(start.Add(2*time.Second), 1.00002)}
	if err := admin.ProduceSync(ctx, unseen).FirstErr(); err != nil {
		t.Fatal(err)
	}
	if unseen.Offset != 6 {
		t.Fatalf("expected the new observation immediately after the group's last committed marker, got offset %d", unseen.Offset)
	}
	truncateKafkaLog(t, ctx, admin, observations, unseen.Offset+1)
	router, err := stream.OpenIngressLocationProcessor(ctx, cfg, assets, routerGroup, "expired-data", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer router.Close()
	if err := router.Run(ctx); !errors.Is(err, kerr.OffsetOutOfRange) {
		t.Fatalf("expected fail-closed retention gap, got %v", err)
	}
}

func awaitKafkaOffset(t *testing.T, parent context.Context, client *kgo.Client, group, topic string, offset int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	request := kmsg.NewPtrOffsetFetchRequest()
	request.RequireStable = true
	request.Groups = []kmsg.OffsetFetchRequestGroup{{Group: group, Topics: []kmsg.OffsetFetchRequestGroupTopic{{Topic: topic, Partitions: []int32{0}}}}}
	var observed int64 = -1
	ticker := time.NewTicker(60 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		response, err := request.RequestWith(ctx, client)
		if err == nil && len(response.Groups) == 1 && len(response.Groups[0].Topics) == 1 && len(response.Groups[0].Topics[0].Partitions) == 1 {
			observed = response.Groups[0].Topics[0].Partitions[0].Offset
			if observed == offset {
				return
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
	}
	t.Fatalf("%s on %s committed %d, want %d", group, topic, observed, offset)
}

func truncateKafkaLog(t *testing.T, ctx context.Context, client *kgo.Client, topic string, offset int64) {
	t.Helper()
	request := kmsg.NewPtrDeleteRecordsRequest()
	request.Topics = []kmsg.DeleteRecordsRequestTopic{{Topic: topic, Partitions: []kmsg.DeleteRecordsRequestTopicPartition{{Partition: 0, Offset: offset}}}}
	response, err := request.RequestWith(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Topics) != 1 || len(response.Topics[0].Partitions) != 1 {
		t.Fatalf("unexpected truncate response for %s: %+v", topic, response)
	}
	partition := response.Topics[0].Partitions[0]
	if partition.ErrorCode != 0 || partition.LowWatermark != offset {
		t.Fatalf("truncate %s through %d, got %+v", topic, offset, partition)
	}
}

func TestKafkaGatewayResumesAtLastAppliedOffset(t *testing.T) {
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	broker, container := startMarkerKafka(t, ctx)
	docker, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	admin, err := kgo.NewClient(kgo.SeedBrokers(broker))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const topic = "delivery"
	create := kmsg.NewPtrCreateTopicsRequest()
	create.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}}
	created, err := create.RequestWith(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := kerr.ErrorForCode(created.Topics[0].ErrorCode); err != nil {
		t.Fatal(err)
	}
	appendObservation := func(source string) int64 {
		t.Helper()
		value, err := proto.Marshal(&streampb.Observation{
			SchemaVersion: 1, OriginHubId: "test-hub", Kind: stream.Location,
			PayloadJson: fmt.Appendf(nil, `{"provider_id":"gps","provider_type":"gps","source":%q,"crs":"EPSG:4326","position":{"type":"Point","coordinates":[1,0,0]}}`, source),
		})
		if err != nil {
			t.Fatal(err)
		}
		record, err := admin.ProduceSync(ctx, &kgo.Record{Topic: topic, Partition: 0, Value: value}).First()
		if err != nil {
			t.Fatal(err)
		}
		return record.Offset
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
	defer pg.Close()
	bus := hub.NewEventBus()
	events, unsubscribe := bus.Subscribe(8)
	defer unsubscribe()
	service, err := hub.NewWithContext(ctx, zap.NewNop(), sqlcgen.New(pg), bus, hub.Config{HubID: "test-hub"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.KafkaShadowConfig{Brokers: []string{broker}, Topic: topic, InsecureLocal: true}
	delivery, err := stream.OpenDelivery(ctx, cfg, "test-hub", stream.DeliveryTopics{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(delivery.Close)
	type reader struct {
		stop context.CancelFunc
		done chan struct{}
		err  error
	}
	startReader := func() *reader {
		readerCtx, stop := context.WithCancel(ctx)
		session := &reader{stop: stop, done: make(chan struct{})}
		go func() {
			session.err = delivery.Run(readerCtx, service)
			close(session.done)
		}()
		t.Cleanup(func() {
			session.stop()
			<-session.done
		})
		return session
	}
	expectObservation := func(want string, session *reader) {
		t.Helper()
		select {
		case event := <-events:
			if source := event.Payload.(hub.LocationEnvelope).Location.Source; source != want {
				t.Fatalf("delivered source %s, want %s", source, want)
			}
		case <-session.done:
			t.Fatalf("gateway delivery stopped: %v", session.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	session := startReader()
	appendObservation("before-outage")
	expectObservation("before-outage", session)

	if _, err := docker.ContainerPause(ctx, container.GetContainerID(), client.ContainerPauseOptions{}); err != nil {
		t.Fatal(err)
	}
	var outageErr error
	select {
	case <-session.done:
		outageErr = session.err
	case <-ctx.Done():
	}
	session.stop()
	unpause, cancelUnpause := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelUnpause()
	if _, err := docker.ContainerUnpause(unpause, container.GetContainerID(), client.ContainerUnpauseOptions{}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(outageErr, context.DeadlineExceeded) {
		t.Fatalf("delivery did not detect the broker outage: %v", outageErr)
	}
	appendObservation("during-recovery")
	if err := delivery.Reconnect(ctx); err != nil {
		t.Fatal(err)
	}
	session = startReader()
	expectObservation("during-recovery", session)
	session.stop()
	<-session.done
	if session.err != nil {
		t.Fatal(session.err)
	}

	lost := appendObservation("expired-before-reconnect")
	truncateKafkaLog(t, ctx, admin, topic, lost+1)
	if err := delivery.Reconnect(ctx); err == nil || !strings.Contains(err.Error(), "outside retained bounds") {
		t.Fatalf("delivery resumed across a retention gap: %v", err)
	}
}

func startMarkerKafka(t *testing.T, ctx context.Context) (string, testcontainers.Container) {
	t.Helper()
	image := os.Getenv("HUB_TEST_KAFKA_IMAGE")
	if image == "" {
		image = "apache/kafka:4.3.0"
	}
	var address string
	request := testcontainers.ContainerRequest{
		Image: image, ExposedPorts: []string{"9092/tcp"}, Env: map[string]string{"KAFKA_HEAP_OPTS": "-Xms128m -Xmx256m", "LOG_DIR": "/tmp/marker-kafka-logs"},
		Entrypoint: []string{"/bin/sh", "-ec"}, Cmd: []string{`
			until test -f /tmp/marker-test.ready; do sleep 0.1; done
			/opt/kafka/bin/kafka-storage.sh format --ignore-formatted --cluster-id dGVzdC1rYWZrYS1mcm9udA --config /tmp/marker-test.properties
			exec /opt/kafka/bin/kafka-server-start.sh /tmp/marker-test.properties`},
		LifecycleHooks: []testcontainers.ContainerLifecycleHooks{{PostStarts: []testcontainers.ContainerHook{
			func(ctx context.Context, container testcontainers.Container) error {
				host, err := container.Host(ctx)
				if err != nil {
					return err
				}
				port, err := container.MappedPort(ctx, "9092/tcp")
				if err != nil {
					return err
				}
				address = net.JoinHostPort(host, port.Port())
				properties := fmt.Sprintf(`process.roles=broker,controller
node.id=1
controller.quorum.voters=1@localhost:9093
controller.listener.names=CONTROLLER
listener.security.protocol.map=PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT,INTERNAL:PLAINTEXT
listeners=PLAINTEXT://:9092,CONTROLLER://:9093,INTERNAL://:9094
advertised.listeners=PLAINTEXT://%s,INTERNAL://localhost:9094
inter.broker.listener.name=INTERNAL
log.dirs=/tmp/marker-kafka
num.partitions=1
offsets.topic.num.partitions=1
offsets.topic.replication.factor=1
transaction.state.log.num.partitions=1
transaction.state.log.replication.factor=1
transaction.state.log.min.isr=1
group.initial.rebalance.delay.ms=0
auto.create.topics.enable=false
`, address)
				if err := container.CopyToContainer(ctx, []byte(properties), "/tmp/marker-test.properties", 0o644); err != nil {
					return err
				}
				code, _, err := container.Exec(ctx, []string{"touch", "/tmp/marker-test.ready"})
				if err != nil || code != 0 {
					return fmt.Errorf("stage broker config: exit %d: %v", code, err)
				}
				return nil
			},
		}}},
		WaitingFor: wait.ForListeningPort("9092/tcp").WithStartupTimeout(40 * time.Second),
	}
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: request, Started: true})
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatalf("start isolated Kafka: %v", err)
	}
	return address, container
}
