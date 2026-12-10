package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/formation-res/open-location-hub/internal/storage/postgres"
	"github.com/formation-res/open-location-hub/internal/stream"
	"golang.org/x/sync/errgroup"
)

func runLocationKalmanFilterProcessor(ctx context.Context) error {
	return serveWorker(ctx, "location-kalman-filter-processor", runLocationKalmanFilterProcessorSession)
}

func runLocationKalmanFilterProcessorSession(ctx context.Context, ready func(bool)) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return fmt.Errorf("load location-kalman-filter-processor config: %w", err)
	}
	input := workerEnv("KAFKA_ASSET_INPUT_TOPIC", "location-hub.asset-inputs.v1")
	output := workerEnv("KAFKA_ESTIMATE_TOPIC", "location-hub.motion-estimates.v1")
	state := workerEnv("KAFKA_ESTIMATOR_STATE_TOPIC", "location-hub.estimator-state.v1")
	instance := strings.TrimSpace(os.Getenv("KAFKA_ESTIMATOR_INSTANCE"))
	if instance == "" {
		instance, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("resolve estimator instance ID: %w", err)
		}
	}
	if cfg.Telemetry.ServiceName == "open-location-hub" {
		cfg.Telemetry.ServiceName = "open-location-hub-location-kalman-filter-processor"
	}
	telemetry, err := observability.NewRuntime(ctx, cfg.Telemetry, cfg.HubID)
	if err != nil {
		return fmt.Errorf("initialize estimator telemetry: %w", err)
	}
	defer shutdownWorkerTelemetry(ctx, telemetry)
	ctx = observability.WithRuntime(ctx, telemetry)
	group, workerCtx := errgroup.WithContext(ctx)
	var estimatorConfiguration *stream.EstimatorConfiguration
	if snapshotURL := strings.TrimSpace(os.Getenv("HUB_CONFIG_READ_URL")); snapshotURL != "" {
		if cfg.HubID == "" {
			return fmt.Errorf("HUB_ID is required for the estimator configuration watch")
		}
		topic := workerEnv("KAFKA_CONFIG_TOPIC", "location-hub.configuration.v1")
		if topic == cfg.KafkaShadow.Topic || topic == input || topic == output || topic == state {
			return fmt.Errorf("estimator configuration watch requires a separate topic")
		}
		maxStale, err := time.ParseDuration(workerEnv("HUB_CONFIG_MAX_STALE", "30s"))
		if err != nil {
			return fmt.Errorf("invalid HUB_CONFIG_MAX_STALE: %w", err)
		}
		db, err := postgres.NewPool(ctx, snapshotURL)
		if err != nil {
			return fmt.Errorf("open estimator configuration database: %w", err)
		}
		defer db.Close()
		watch, err := stream.OpenConfigurationWatch(ctx, cfg.KafkaShadow, db, topic, cfg.HubID, maxStale, false)
		if err != nil {
			return fmt.Errorf("initialize estimator configuration watch: %w", err)
		}
		defer watch.Close()
		estimatorConfiguration = &stream.EstimatorConfiguration{
			Watch: watch, LocationTTL: cfg.StateLocationTTL, ProximityTTL: cfg.StateProximityTTL,
		}
	}
	worker, err := stream.OpenLocationKalmanFilterProcessor(workerCtx, cfg.KafkaShadow, input, output, state, instance, estimatorConfiguration)
	if err != nil {
		return fmt.Errorf("initialize estimator: %w", err)
	}
	defer worker.Close()
	var watch func(context.Context) error
	if estimatorConfiguration != nil {
		watch = estimatorConfiguration.Watch.Run
	}
	return runWatchedWorker(group, workerCtx, ready, worker.Run, watch)
}

func workerEnv(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}
