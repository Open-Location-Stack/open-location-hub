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

func runGeofenceProcessor(ctx context.Context) error {
	return serveWorker(ctx, "geofence-processor", runGeofenceProcessorSession)
}

func runGeofenceProcessorSession(ctx context.Context, ready func(bool)) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return fmt.Errorf("load geofence-processor config: %w", err)
	}
	instance := strings.TrimSpace(os.Getenv("KAFKA_FENCE_INSTANCE"))
	if instance == "" {
		instance, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("resolve fence worker instance ID: %w", err)
		}
	}
	if cfg.Telemetry.ServiceName == "open-location-hub" {
		cfg.Telemetry.ServiceName = "open-location-hub-geofence-processor"
	}
	telemetry, err := observability.NewRuntime(ctx, cfg.Telemetry, cfg.HubID)
	if err != nil {
		return fmt.Errorf("initialize fence worker telemetry: %w", err)
	}
	defer shutdownWorkerTelemetry(ctx, telemetry)
	ctx = observability.WithRuntime(ctx, telemetry)
	input := workerEnv("KAFKA_ESTIMATE_TOPIC", "location-hub.motion-estimates.v1")
	output := workerEnv("KAFKA_FENCE_TRANSITION_TOPIC", "location-hub.fence-transitions.v1")
	state := workerEnv("KAFKA_FENCE_STATE_TOPIC", "location-hub.geofence-state.v1")
	group, workerCtx := errgroup.WithContext(ctx)
	watch, cleanup, err := openSpatialConfiguration(workerCtx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()
	worker, err := stream.OpenGeofenceProcessor(workerCtx, cfg.KafkaShadow, input, output, state, instance, watch)
	if err != nil {
		return fmt.Errorf("initialize fence worker: %w", err)
	}
	defer worker.Close()
	return runWatchedWorker(group, workerCtx, ready, worker.Run, watch.Run)
}

func openSpatialConfiguration(ctx context.Context, cfg config.Config) (*stream.ConfigurationWatch, func(), error) {
	url := strings.TrimSpace(os.Getenv("HUB_CONFIG_READ_URL"))
	if url == "" || cfg.HubID == "" {
		return nil, nil, fmt.Errorf("HUB_CONFIG_READ_URL and HUB_ID are required for spatial processing")
	}
	maxStale, err := time.ParseDuration(workerEnv("HUB_CONFIG_MAX_STALE", "30s"))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid HUB_CONFIG_MAX_STALE: %w", err)
	}
	db, err := postgres.NewPool(ctx, url)
	if err != nil {
		return nil, nil, fmt.Errorf("open spatial configuration database: %w", err)
	}
	watch, err := stream.OpenConfigurationWatch(ctx, cfg.KafkaShadow, db, workerEnv("KAFKA_CONFIG_TOPIC", "location-hub.configuration.v1"), cfg.HubID, maxStale, true)
	if err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("initialize spatial configuration watch: %w", err)
	}
	return watch, func() { watch.Close(); db.Close() }, nil
}
