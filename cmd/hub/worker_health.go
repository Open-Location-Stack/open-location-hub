package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/formation-res/open-location-hub/internal/stream"
	"golang.org/x/sync/errgroup"
)

type workerAttempt func(context.Context, func(bool)) error

func serveWorker(ctx context.Context, name string, run workerAttempt) error {
	var ready atomic.Bool
	address := os.Getenv("HUB_WORKER_HEALTH_ADDR")
	if address == "" {
		return superviseWorker(ctx, name, ready.Store, run)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("bind worker health endpoint: %w", err)
	}
	server := &http.Server{Handler: workerHealthHandler(&ready), ReadHeaderTimeout: 2 * time.Second}
	group, sessionCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	group.Go(func() error {
		defer server.Close()
		return superviseWorker(sessionCtx, name, ready.Store, run)
	})
	return group.Wait()
}

func workerHealthHandler(ready *atomic.Bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func superviseWorker(ctx context.Context, name string, ready func(bool), run workerAttempt) error {
	var backoff time.Duration
	for ctx.Err() == nil {
		started := time.Now()
		err := run(ctx, ready)
		ready(false)
		if ctx.Err() != nil || err == nil {
			return nil
		}
		if !retryableDependencyError(err) && !errors.Is(err, stream.ErrConfigurationBehind) {
			return err
		}
		if time.Since(started) >= 30*time.Second {
			backoff = 0
		}
		backoff = nextDependencyBackoff(backoff)
		slog.Warn("worker session interrupted, retrying", "worker", name, "retry_within", backoff, "error", err)
		if !waitDependencyBackoff(ctx, backoff) {
			return nil
		}
	}
	return nil
}

func runWatchedWorker(group *errgroup.Group, ctx context.Context, ready func(bool), run func() error, watch func(context.Context) error) error {
	ready(true)
	if watch != nil {
		group.Go(func() error {
			defer ready(false)
			return watch(ctx)
		})
	}
	group.Go(func() error {
		defer ready(false)
		return run()
	})
	return group.Wait()
}

func shutdownWorkerTelemetry(ctx context.Context, telemetry *observability.Runtime) {
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = telemetry.Shutdown(shutdownCtx)
}
