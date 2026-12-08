package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/formation-res/open-location-hub/internal/stream"
	"go.uber.org/zap"
)

type gatewayRoutes struct {
	handler http.Handler
	ctx     context.Context
}

type gatewayHandler struct {
	routes          atomic.Pointer[gatewayRoutes]
	deliveryOffline atomic.Bool
}

func (g *gatewayHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
		_, _ = w.Write([]byte("ok"))
		return
	}
	routes := g.routes.Load()
	if routes == nil || routes.ctx.Err() != nil || g.deliveryOffline.Load() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "hub unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/readyz" {
		_, _ = w.Write([]byte("ok"))
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(routes.ctx, cancel)
	defer stop()
	defer cancel()
	routes.handler.ServeHTTP(w, r.WithContext(ctx))
}

func serveGateway(ctx context.Context, rt runtimeDeps, cfg config.Config, logger *zap.Logger) error {
	gateway := &gatewayHandler{}
	srv := rt.newHTTPServer(cfg.HTTPListenAddr, gateway)
	serverDone := make(chan error, 1)
	go func() {
		logger.Info("http server starting", observability.String("addr", cfg.HTTPListenAddr))
		serverDone <- srv.ListenAndServe()
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	runtimeDone := make(chan error, 1)
	go func() {
		runtimeDone <- superviseGatewayStartup(ctx, rt, cfg, logger, gateway)
	}()

	var runtimeErr error
	var serverErr error
	serverStopped := false
	runtimeStopped := false
	select {
	case serverErr = <-serverDone:
		serverStopped = true
	case runtimeErr = <-runtimeDone:
		runtimeStopped = true
	case <-ctx.Done():
	}
	cancel()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancelShutdown()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if !serverStopped && shutdownErr == nil {
		serverErr = <-serverDone
	}
	if !runtimeStopped {
		select {
		case runtimeErr = <-runtimeDone:
		case <-shutdownCtx.Done():
			shutdownErr = errors.Join(shutdownErr, shutdownCtx.Err())
		}
	}
	if serverErr != nil && !errors.Is(serverErr, http.ErrServerClosed) {
		return fmt.Errorf("http server failed: %w", serverErr)
	}
	if shutdownErr != nil {
		return fmt.Errorf("shutdown failed: %w", shutdownErr)
	}
	return runtimeErr
}

func superviseGatewayStartup(ctx context.Context, rt runtimeDeps, cfg config.Config, logger *zap.Logger, gateway *gatewayHandler) error {
	var backoff time.Duration
	for ctx.Err() == nil {
		err := runGatewayAttempt(ctx, rt, cfg, logger, gateway)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil || !retryableDependencyError(err) {
			return err
		}
		backoff = nextDependencyBackoff(backoff)
		logger.Warn("gateway startup dependency unavailable", observability.Error(err), zap.Duration("retry_max_delay", backoff))
		if !waitDependencyBackoff(ctx, backoff) {
			return nil
		}
	}
	return nil
}

func runGatewayDelivery(ctx context.Context, logger *zap.Logger, gateway *gatewayHandler, delivery *stream.Delivery, service *hub.Service) {
	var backoff time.Duration
	for ctx.Err() == nil {
		started := time.Now()
		err := delivery.Run(ctx, service)
		if ctx.Err() != nil {
			return
		}
		gateway.deliveryOffline.Store(true)
		if !retryableDependencyError(err) {
			logger.Error("gateway delivery paused at its last applied offsets", observability.Error(err))
			<-ctx.Done()
			return
		}
		if time.Since(started) >= 30*time.Second {
			backoff = 0
		}
		for ctx.Err() == nil {
			backoff = nextDependencyBackoff(backoff)
			logger.Warn("gateway delivery unavailable", observability.Error(err), zap.Duration("retry_max_delay", backoff))
			if !waitDependencyBackoff(ctx, backoff) {
				return
			}
			err = delivery.Reconnect(ctx)
			if err == nil {
				gateway.deliveryOffline.Store(false)
				break
			}
			if ctx.Err() == nil && !retryableDependencyError(err) {
				logger.Error("gateway delivery recovery paused at its last applied offsets", observability.Error(err))
				<-ctx.Done()
				return
			}
		}
	}
}
