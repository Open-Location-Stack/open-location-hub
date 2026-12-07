package main

import (
	"context"
	"fmt"
	"golang.org/x/sync/errgroup"
	"os"
	"strings"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/formation-res/open-location-hub/internal/stream"
)

func runCollisionProcessor(ctx context.Context) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return fmt.Errorf("load collision-processor config: %w", err)
	}
	instance := strings.TrimSpace(os.Getenv("KAFKA_COLLISION_INSTANCE"))
	if instance == "" {
		instance, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("resolve collision pair worker instance ID: %w", err)
		}
	}
	if cfg.Telemetry.ServiceName == "open-location-hub" {
		cfg.Telemetry.ServiceName = "open-location-hub-collision-processor"
	}
	telemetry, err := observability.NewRuntime(ctx, cfg.Telemetry, cfg.HubID)
	if err != nil {
		return fmt.Errorf("initialize collision pair worker telemetry: %w", err)
	}
	defer func() { _ = telemetry.Shutdown(context.WithoutCancel(ctx)) }()
	ctx = observability.WithRuntime(ctx, telemetry)
	input := workerEnv("KAFKA_ESTIMATE_TOPIC", "location-hub.motion-estimates.v1")
	output := workerEnv("KAFKA_COLLISION_TRANSITION_TOPIC", "location-hub.collision-transitions.v1")
	state := workerEnv("KAFKA_COLLISION_STATE_TOPIC", "location-hub.collision-state.v1")
	group, workerCtx := errgroup.WithContext(ctx)
	watch, cleanup, err := openSpatialConfiguration(workerCtx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()
	var providers []string
	for provider := range strings.SplitSeq(os.Getenv("KAFKA_COLLISION_PROVIDER_IDS"), ",") {
		if provider = strings.TrimSpace(provider); provider != "" {
			providers = append(providers, provider)
		}
	}
	worker, err := stream.OpenCollisionProcessor(workerCtx, cfg.KafkaShadow, input, output, state, instance, watch, providers, cfg.CollisionStateTTL)
	if err != nil {
		return fmt.Errorf("initialize collision pair worker: %w", err)
	}
	defer worker.Close()
	group.Go(func() error { return watch.Run(workerCtx) })
	group.Go(func() error { return serveWorker(workerCtx, func(context.Context) error { return worker.Run() }) })
	return group.Wait()
}
