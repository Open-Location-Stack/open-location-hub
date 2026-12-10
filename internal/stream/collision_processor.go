package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dhconnelly/rtreego"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/observability"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
)

// CollisionProcessor finds nearby assets and owns contact state for one tracking area.
type CollisionProcessor struct {
	ctx             context.Context
	stop            context.CancelCauseFunc
	session         *kgo.GroupTransactSession
	store           *checkpointStore
	inputTopic      string
	outputTopic     string
	mu              sync.Mutex
	watch           *ConfigurationWatch
	providers       map[string]struct{}
	ttl             time.Duration
	site            *collisionSite
	deadlines       deadlineQueue[*collisionPair]
	sampleDeadlines deadlineQueue[*streampb.CollisionSample]
}

// OpenCollisionProcessor consumes the enriched-location topic for one tracking area.
func OpenCollisionProcessor(ctx context.Context, cfg config.KafkaShadowConfig, input, output, state, instance string, watch *ConfigurationWatch, providers []string, ttl time.Duration) (*CollisionProcessor, error) {
	if !cfg.Enabled() || input == "" || output == "" || state == "" || input == output || output == state || state == input || instance == "" || watch == nil || len(providers) == 0 || ttl <= 0 {
		return nil, fmt.Errorf("collision processing requires separate input, transition and checkpoint topics, a configuration watch, provider IDs, an instance ID and a positive sample TTL")
	}
	options, err := kafkaClientOptions(cfg)
	if err != nil {
		return nil, err
	}
	options = append(options, kgo.RecordPartitioner(kgo.ManualPartitioner()))
	store, err := openCheckpointStore(ctx, options, input, output, state)
	if err != nil {
		return nil, err
	}
	checkCtx, finish := context.WithTimeout(ctx, 5*time.Second)
	timestampMode, err := topicSetting(checkCtx, store.client, input, "message.timestamp.type")
	finish()
	if err != nil {
		store.client.Close()
		return nil, err
	}
	if timestampMode != "LogAppendTime" || store.outputID == [16]byte{} {
		store.client.Close()
		return nil, fmt.Errorf("collision processing requires broker append time on input and a transition topic ID")
	}
	ctx, stop := context.WithCancelCause(ctx)
	w := &CollisionProcessor{
		ctx: ctx, stop: stop, store: store, inputTopic: input, outputTopic: output,
		watch: watch, providers: make(map[string]struct{}, len(providers)), ttl: ttl,
		deadlines: deadlineQueue[*collisionPair]{byKey: make(map[string]*deadlineItem[*collisionPair])},
	}
	for _, provider := range providers {
		w.providers[provider] = struct{}{}
	}
	group := state + ".site"
	w.session, err = kgo.NewGroupTransactSession(append(options,
		kgo.ConsumeTopics(input),
		kgo.ConsumerGroup(group),
		kgo.ConsumeStartOffset(kgo.NewOffset().AtStart()),
		kgo.ConsumeResetOffset(kgo.NoResetOffset()),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()),
		kgo.KeepControlRecords(),
		kgo.TransactionalID(group+"."+instance),
		kgo.TransactionTimeout(20*time.Second),
		kgo.BlockRebalanceOnPoll(),
		kgo.Balancers(kgo.RangeBalancer()),
		kgo.OnPartitionsRevoked(w.dropPartitions),
		kgo.OnPartitionsLost(w.dropPartitions),
		kgo.AdjustFetchOffsetsFn(w.restorePartitions),
	)...)
	if err != nil {
		stop(err)
		store.client.Close()
		return nil, err
	}
	return w, nil
}

// Close releases group ownership and the checkpoint connection.
func (w *CollisionProcessor) Close() {
	w.stop(nil)
	w.session.CloseAllowingRebalance()
	w.store.client.Close()
}

// Run evaluates contacts and durable deadline hints until canceled.
func (w *CollisionProcessor) Run() error {
	ctx := w.ctx
	for ctx.Err() == nil {
		wake, err := w.appendDeadlines(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("append collision pair deadlines: %w", err)
		}
		pollCtx, cancel := context.WithDeadline(ctx, wake)
		fetches := w.session.PollRecords(pollCtx, 256)
		cancel()
		if ctx.Err() != nil {
			break
		}
		if err := fetches.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("fetch collision pair input: %w", err)
		}
		if fetches.NumRecords() > 0 {
			if err := w.process(ctx, fetches); err != nil && ctx.Err() == nil {
				return err
			}
		}
		w.session.AllowRebalance()
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, context.Canceled) {
		return nil
	}
	return cause
}

const collisionDeadlineHeader = "location-hub.collision-deadline"
const collisionSampleDeadlineHeader = "location-hub.collision-sample-deadline"

func isCollisionControl(record *kgo.Record) bool {
	return hasStreamHeader(record, collisionDeadlineHeader) || hasStreamHeader(record, collisionSampleDeadlineHeader)
}

const collisionSamplePrefix = "\x00sample:"

type collisionSite struct {
	trees   map[string]*rtreego.Rtree
	samples map[string]*siteCollisionEntry
	pairs   *collisionPairPartition
	byAsset map[string]map[string]struct{}
}

type siteCollisionEntry struct {
	sample *streampb.CollisionSample
	bounds rtreego.Rect
}

func (e *siteCollisionEntry) Bounds() rtreego.Rect { return e.bounds }

func newCollisionSite() *collisionSite {
	return &collisionSite{
		trees: make(map[string]*rtreego.Rtree), samples: make(map[string]*siteCollisionEntry),
		pairs: &collisionPairPartition{pairs: make(map[string]*collisionPair)}, byAsset: make(map[string]map[string]struct{}),
	}
}

func (s *collisionSite) setSample(asset string, sample *streampb.CollisionSample) {
	if previous := s.samples[asset]; previous != nil {
		owner := previous.sample.WorkspaceId
		tree := s.trees[owner]
		tree.Delete(previous)
		if sample == nil && tree.Size() == 0 {
			delete(s.trees, owner)
		}
	}
	if sample == nil {
		delete(s.samples, asset)
		return
	}
	reach := 1.02*(sample.RadiusMeters+sample.ExitToleranceMeters) + 1e-6
	entry := &siteCollisionEntry{sample: sample, bounds: rtreego.Point(sample.EcefMeters).ToRect(reach)}
	s.samples[asset] = entry
	tree := s.trees[sample.WorkspaceId]
	if tree == nil {
		tree = rtreego.NewTree(3, 8, 32)
		s.trees[sample.WorkspaceId] = tree
	}
	tree.Insert(entry)
}

func (s *collisionSite) setPair(key string, pair *collisionPair) {
	if previous := s.pairs.pairs[key]; previous != nil {
		for _, pose := range []*collisionPose{previous.left, previous.right} {
			asset := sampleAssetKey(pose.sample)
			delete(s.byAsset[asset], key)
			if len(s.byAsset[asset]) == 0 {
				delete(s.byAsset, asset)
			}
		}
	}
	if pair == nil {
		delete(s.pairs.pairs, key)
		return
	}
	s.pairs.pairs[key] = pair
	if pair.startedAt.IsZero() {
		return
	}
	for _, pose := range []*collisionPose{pair.left, pair.right} {
		asset := sampleAssetKey(pose.sample)
		if s.byAsset[asset] == nil {
			s.byAsset[asset] = make(map[string]struct{})
		}
		s.byAsset[asset][key] = struct{}{}
	}
}

func (s *collisionSite) applySampleCheckpoint(record *kgo.Record, hubID string) error {
	asset := strings.TrimPrefix(string(record.Key), collisionSamplePrefix)
	if record.Value == nil {
		s.setSample(asset, nil)
		return nil
	}
	sample := new(streampb.CollisionSample)
	if err := proto.Unmarshal(record.Value, sample); err != nil {
		return err
	}
	if err := validateCollisionSample(sample); err != nil {
		return err
	}
	if sampleAssetKey(sample) != asset || sample.OriginHubId != hubID ||
		!sample.Eligible || len(sample.EcefMeters) != 3 || slices.ContainsFunc(sample.EcefMeters, func(value float64) bool {
		return math.IsNaN(value) || math.IsInf(value, 0)
	}) {
		return fmt.Errorf("invalid collision sample checkpoint")
	}
	s.setSample(asset, sample)
	return nil
}

func (w *CollisionProcessor) restorePartitions(ctx context.Context, offsets map[string]map[int32]kgo.Offset) (map[string]map[int32]kgo.Offset, error) {
	assigned := offsets[w.inputTopic]
	if len(assigned) == 0 {
		return offsets, nil
	}
	if len(assigned) != int(w.store.partitions) {
		err := fmt.Errorf("collision tracking area requires one owner for all %d enriched-location partitions, received %d", w.store.partitions, len(assigned))
		w.stop(err)
		return nil, err
	}
	site := newCollisionSite()
	frontiers := make(map[int32]*streampb.CollisionPairFrontier)
	err := w.store.scan(ctx, assigned, func(record *kgo.Record) error {
		switch {
		case bytes.Equal(record.Key, frontierKey):
			frontier := new(streampb.CollisionPairFrontier)
			if err := proto.Unmarshal(record.Value, frontier); err != nil {
				return err
			}
			frontiers[record.Partition] = frontier
			return nil
		case strings.HasPrefix(string(record.Key), collisionSamplePrefix):
			return site.applySampleCheckpoint(record, w.watch.hubID)
		default:
			return applyCollisionPairCheckpoint(site.pairs, record)
		}
	})
	if err == nil {
		for partition, offset := range assigned {
			frontier := frontiers[partition]
			committed := offset.EpochOffset().Offset
			if committed < 0 && frontier == nil {
				continue
			}
			if frontier == nil || frontier.NextOffset != committed || !bytes.Equal(frontier.InputTopicId, w.store.inputID[:]) || !bytes.Equal(frontier.TransitionTopicId, w.store.outputID[:]) || frontier.TopologyVersion != collisionTopologyVersion {
				err = fmt.Errorf("collision checkpoint for partition %d does not match its committed offset", partition)
				break
			}
		}
	}
	if err != nil {
		if ctx.Err() == nil && w.ctx.Err() == nil {
			w.stop(err)
		}
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.restoreSite(site)
	return offsets, nil
}

func (w *CollisionProcessor) restoreSite(site *collisionSite) {
	w.site = site
	cfg := w.watch.cache.Load()
	w.deadlines = deadlineQueue[*collisionPair]{byKey: make(map[string]*deadlineItem[*collisionPair])}
	w.sampleDeadlines = deadlineQueue[*streampb.CollisionSample]{byKey: make(map[string]*deadlineItem[*streampb.CollisionSample])}
	for asset, entry := range site.samples {
		if !cfg.allowsCollisionSample(entry.sample) {
			site.setSample(asset, nil)
			continue
		}
		w.sampleDeadlines.update(0, asset, timestampOrZero(entry.sample.ExpiresAtUnixNano), entry.sample)
	}
	for key, pair := range site.pairs.pairs {
		if pair.left.sample.OriginHubId != w.watch.hubID || !cfg.allowsCollisionPair(pair) {
			site.setPair(key, nil)
			continue
		}
		site.setPair(key, pair)
		w.updateDeadline(0, key, pair)
	}
}

func (w *CollisionProcessor) dropPartitions(_ context.Context, _ *kgo.Client, revoked map[string][]int32) {
	if len(revoked[w.inputTopic]) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.site = nil
	w.sampleDeadlines = deadlineQueue[*streampb.CollisionSample]{}
	w.deadlines = deadlineQueue[*collisionPair]{byKey: make(map[string]*deadlineItem[*collisionPair])}
}

func (w *CollisionProcessor) updateDeadline(partition int32, key string, pair *collisionPair) {
	var at time.Time
	if pair != nil {
		at = pair.nextDeadline()
	}
	w.deadlines.update(partition, key, at, pair)
}

func (w *CollisionProcessor) appendDeadlines(ctx context.Context, now time.Time) (time.Time, error) {
	wake := now.Add(100 * time.Millisecond)
	var records []*kgo.Record
	w.mu.Lock()
	for len(records) < 256 {
		at := w.deadlines.next()
		if at.IsZero() || at.After(now) {
			if !at.IsZero() && at.Before(wake) {
				wake = at
			}
			break
		}
		timer := w.deadlines.pop()
		pair := timer.value
		generation := pair.generation()
		id := collisionPairDeadlineID(generation, at)
		value, err := proto.Marshal(&streampb.CollisionPairInput{
			SchemaVersion: 1, TopologyVersion: collisionTopologyVersion, EventId: id[:],
			Left: pair.left.sample, Right: pair.right.sample, DeadlineGeneration: generation, DeadlineAtUnixNano: at.UnixNano(),
		})
		if err != nil {
			w.mu.Unlock()
			return wake, err
		}
		records = append(records, &kgo.Record{Topic: w.inputTopic, Partition: timer.partition, Key: []byte(timer.key), Value: value, Headers: []kgo.RecordHeader{{Key: collisionDeadlineHeader}}})
	}
	for len(records) < 256 {
		at := w.sampleDeadlines.next()
		if at.IsZero() || at.After(now) {
			if !at.IsZero() && at.Before(wake) {
				wake = at
			}
			break
		}
		timer := w.sampleDeadlines.pop()
		value, err := proto.Marshal(timer.value)
		if err != nil {
			w.mu.Unlock()
			return wake, err
		}
		records = append(records, &kgo.Record{Topic: w.inputTopic, Partition: 0, Key: []byte(timer.key), Value: value, Headers: []kgo.RecordHeader{{Key: collisionSampleDeadlineHeader}}})
	}
	w.mu.Unlock()
	if len(records) == 0 {
		return wake, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	err := w.store.client.ProduceSync(ctx, records...).FirstErr()
	observability.RuntimeFromContext(ctx).RecordProcessingDuration(ctx, "collision_pair_deadline_append", "timer", time.Since(start))
	return wake, err
}

func (w *CollisionProcessor) process(ctx context.Context, fetches kgo.Fetches) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.site == nil {
		return fmt.Errorf("restore collision tracking area before processing")
	}
	batch := map[int32]*collisionPairPartition{0: {pairs: make(map[string]*collisionPair)}}
	var outputs []*kgo.Record
	telemetry := observability.RuntimeFromContext(ctx)
	for record := range fetches.RecordsAll() {
		updated := batch[record.Partition]
		if updated == nil {
			updated = &collisionPairPartition{}
			batch[record.Partition] = updated
		}
		updated.frontier = &streampb.CollisionPairFrontier{InputTopicId: w.store.inputID[:], NextOffset: record.Offset + 1, TransitionTopicId: w.store.outputID[:], TopologyVersion: collisionTopologyVersion}
		if record.Attrs.IsControl() {
			continue
		}
		started := time.Now()
		telemetry.RecordQueueWait(ctx, "collision_processor", max(0, started.Sub(record.Timestamp)))
		records, err := w.processLocation(ctx, record, batch[0].pairs)
		if err != nil {
			return fmt.Errorf("collision partition %d offset %d: %w", record.Partition, record.Offset, err)
		}
		outputs = append(outputs, records...)
		telemetry.RecordStreamServiceTime(ctx, "collision_processor", "evaluate", "collision_pair", "stream", time.Since(started))
	}
	checkpoints, err := w.store.collisionPairRecords(batch)
	if err != nil {
		return err
	}
	started := time.Now()
	committed, err := commitStreamBatch(ctx, w.session, append(outputs, checkpoints...))
	telemetry.RecordProcessingDuration(ctx, "collision_processor_commit", "checkpoint", time.Since(started))
	if err != nil {
		return err
	}
	if !committed {
		return fmt.Errorf("collision ownership changed during transaction")
	}
	return nil
}

func (w *CollisionProcessor) processLocation(ctx context.Context, record *kgo.Record, changes map[string]*collisionPair) ([]*kgo.Record, error) {
	if hasStreamHeader(record, fenceDeadlineHeader) {
		return nil, nil
	}
	if hasStreamHeader(record, collisionSampleDeadlineHeader) {
		sample := new(streampb.CollisionSample)
		if err := proto.Unmarshal(record.Value, sample); err != nil {
			return nil, err
		}
		if sample.OriginHubId != w.watch.hubID {
			return nil, nil
		}
		asset := sampleAssetKey(sample)
		if string(record.Key) != asset {
			return nil, fmt.Errorf("misplaced collision sample deadline")
		}
		current := w.site.samples[asset]
		if current == nil || !bytes.Equal(current.sample.EstimateId, sample.EstimateId) || current.sample.ExpiresAtUnixNano > record.Timestamp.UnixNano() {
			return nil, nil
		}
		w.site.setSample(asset, nil)
		return []*kgo.Record{{Topic: w.store.topic, Partition: 0, Key: []byte(collisionSamplePrefix + asset)}}, nil
	}
	if hasStreamHeader(record, collisionDeadlineHeader) {
		input := new(streampb.CollisionPairInput)
		if err := proto.Unmarshal(record.Value, input); err != nil {
			return nil, err
		}
		if input.DeadlineAtUnixNano <= 0 {
			return nil, fmt.Errorf("invalid collision deadline")
		}
		if err := validatePairSamples(input.Left, input.Right); err != nil {
			return nil, err
		}
		if input.Left.OriginHubId != w.watch.hubID {
			return nil, nil
		}
		if !bytes.Equal(record.Key, collisionPairKey(input.Left, input.Right)) {
			return nil, fmt.Errorf("misplaced collision pair deadline")
		}
		return w.applyPair(record, input, string(record.Key), changes, w.watch.cache.Load())
	}
	estimate := new(streampb.MotionEstimate)
	if err := proto.Unmarshal(record.Value, estimate); err != nil {
		return nil, err
	}
	if estimate.OriginHubId != w.watch.hubID {
		return nil, nil
	}
	if string(record.Key) != trackableStreamKey(estimate.OriginHubId, estimate.TrackableId) || len(estimate.EventId) != 32 || estimate.Sequence == 0 {
		return nil, fmt.Errorf("invalid collision estimate identity")
	}
	asset := collisionAssetKey(estimate.GetWorkspaceId(), estimate.TrackableId)
	if previous := w.site.samples[asset]; previous != nil && previous.sample.Sequence >= estimate.Sequence {
		return nil, nil
	}
	cfg, err := w.watch.snapshotAtLeast(ctx, estimate.GetConfigurationRevision(), time.Now().Add(5*time.Second))
	if err != nil {
		return nil, err
	}
	sample, allowed, err := localCollisionSample(ctx, estimate, cfg, w.providers, record.Timestamp, w.ttl)
	if err != nil || !allowed {
		return nil, err
	}
	previous := w.site.samples[asset]
	if sample == nil && previous == nil {
		return nil, nil
	}
	var records []*kgo.Record
	var payload []byte
	if sample != nil {
		payload, err = proto.Marshal(sample)
		if err != nil {
			return nil, err
		}
	}
	w.site.setSample(asset, sample)
	var expires time.Time
	if sample != nil {
		expires = timestampOrZero(sample.ExpiresAtUnixNano)
	}
	w.sampleDeadlines.update(0, asset, expires, sample)
	records = append(records, &kgo.Record{Topic: w.store.topic, Partition: 0, Key: []byte(collisionSamplePrefix + asset), Value: payload})
	// Keep active pairs in consideration when an asset suddenly leaves its old index bounds.
	matches := make(map[string]*streampb.CollisionSample)
	for key := range w.site.byAsset[asset] {
		pair := w.site.pairs.pairs[key]
		other := pair.left.sample
		if other.TrackableId == estimate.TrackableId {
			other = pair.right.sample
		}
		matches[other.TrackableId] = other
	}
	if sample == nil {
		for _, other := range matches {
			left, right := previous.sample, other
			if left.TrackableId > right.TrackableId {
				left, right = right, left
			}
			key := string(collisionPairKey(left, right))
			pair := w.site.pairs.pairs[key]
			if !cfg.allowsCollisionPair(pair) {
				if _, err := w.savePair(key, nil, nil, changes); err != nil {
					return nil, err
				}
				continue
			}
			next, transitions, _, err := pair.expire(maxTime(pair.evaluatedAt, record.Timestamp))
			if err != nil {
				return nil, err
			}
			events, err := w.savePair(key, next, transitions, changes)
			if err != nil {
				return nil, err
			}
			records = append(records, events...)
		}
		return records, nil
	}
	bounds := w.site.samples[asset].bounds
	for _, entry := range w.site.trees[sample.WorkspaceId].SearchIntersect(bounds) {
		other := entry.(*siteCollisionEntry).sample
		if other.TrackableId != estimate.TrackableId && other.ExpiresAtUnixNano > sample.ProcessedAtUnixNano {
			matches[other.TrackableId] = other
		}
	}
	for _, otherID := range slices.Sorted(maps.Keys(matches)) {
		left, right := sample, matches[otherID]
		if right.ConfigurationRevision != cfg.revision && !cfg.allowsCollisionSample(right) {
			continue
		}
		if left.TrackableId > right.TrackableId {
			left, right = right, left
		}
		input := &streampb.CollisionPairInput{Left: left, Right: right, UpdatedTrackableId: estimate.TrackableId}
		key := string(collisionPairKey(left, right))
		events, err := w.applyPair(record, input, key, changes, cfg)
		if err != nil {
			return nil, err
		}
		records = append(records, events...)
	}
	return records, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (w *CollisionProcessor) applyPair(record *kgo.Record, input *streampb.CollisionPairInput, key string, changes map[string]*collisionPair, cfg *locatingConfiguration) ([]*kgo.Record, error) {
	previous := w.site.pairs.pairs[key]
	pair := previous
	if pair != nil && !cfg.allowsCollisionPair(pair) {
		pair = nil
	}
	next, transitions, _, err := evaluateCollisionPair(input, pair, record.Timestamp)
	if err != nil {
		return nil, err
	}
	if next == previous {
		return nil, nil
	}
	return w.savePair(key, next, transitions, changes)
}

func (w *CollisionProcessor) savePair(key string, next *collisionPair, transitions []*streampb.CollisionTransition, changes map[string]*collisionPair) ([]*kgo.Record, error) {
	w.site.setPair(key, next)
	changes[key] = next
	w.updateDeadline(0, key, next)
	var outputs []*kgo.Record
	for _, transition := range transitions {
		value, err := proto.Marshal(transition)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, &kgo.Record{Topic: w.outputTopic, Partition: 0, Key: []byte(key), Value: value})
	}
	return outputs, nil
}
