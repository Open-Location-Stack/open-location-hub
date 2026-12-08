package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

type retryableBrokerTransportError struct{}

func (retryableBrokerTransportError) Error() string   { return "temporary broker transport error" }
func (retryableBrokerTransportError) Temporary() bool { return true }

func TestWorkerReadinessFollowsFreshSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var ready atomic.Bool
	handler := workerHealthHandler(&ready)
	type attempt struct {
		ready func(bool)
		stop  chan error
	}
	sessions := make(chan attempt)
	done := make(chan error, 1)
	go func() {
		done <- superviseWorker(ctx, "test", ready.Store, func(ctx context.Context, signal func(bool)) error {
			created := attempt{ready: signal, stop: make(chan error, 1)}
			select {
			case sessions <- created:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case err := <-created.stop:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	nextSession := func() attempt {
		t.Helper()
		select {
		case session := <-sessions:
			return session
		case err := <-done:
			t.Fatalf("worker exited before starting a fresh session: %v", err)
		case <-ctx.Done():
			t.Fatal("worker did not start a fresh session")
		}
		return attempt{}
	}
	checkHealth := func(wantReady int) {
		t.Helper()
		for path, want := range map[string]int{"/healthz": http.StatusOK, "/readyz": wantReady} {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			if response.Code != want {
				t.Fatalf("%s got %d, want %d", path, response.Code, want)
			}
		}
	}

	first := nextSession()
	checkHealth(http.StatusServiceUnavailable)
	first.stop <- fmt.Errorf("open broker: %w", syscall.ECONNREFUSED)
	second := nextSession()
	second.ready(true)
	checkHealth(http.StatusOK)
	second.stop <- fmt.Errorf("fetch committed input: %w", &kgo.ErrGroupSession{Err: retryableBrokerTransportError{}})
	third := nextSession()
	checkHealth(http.StatusServiceUnavailable)
	third.stop <- fmt.Errorf("fetch committed input: %w", kerr.OffsetOutOfRange)
	select {
	case err := <-done:
		if !errors.Is(err, kerr.OffsetOutOfRange) {
			t.Fatalf("expected the original expired offset error, got %v", err)
		}
	case <-sessions:
		t.Fatal("expired offset started another session")
	case <-ctx.Done():
		t.Fatal("worker did not stop on an expired offset")
	}
}

func TestDependencyRetryClassification(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"network", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		{"postgres restart", &pgconn.PgError{Code: "57P03"}, true},
		{"kafka coordinator", kerr.CoordinatorNotAvailable, true},
		{"kafka group transport", &kgo.ErrGroupSession{Err: retryableBrokerTransportError{}}, true},
		{"checkpoint timeout", context.DeadlineExceeded, true},
		{"postgres password", &pgconn.PgError{Code: "28P01"}, false},
		{"invalid configuration", errors.New("invalid checkpoint topic policy"), false},
		{"kafka fenced", kerr.ProducerFenced, false},
		{"kafka replaced topic", kerr.UnknownTopicID, false},
		{"kafka truncated", &kgo.ErrDataLoss{}, false},
		{"kafka group authorization", &kgo.ErrGroupSession{Err: kerr.GroupAuthorizationFailed}, false},
		{"kafka group transport and expired offset", &kgo.ErrGroupSession{Err: errors.Join(retryableBrokerTransportError{}, kerr.OffsetOutOfRange)}, false},
		{"timeout with fatal abort", errors.Join(context.DeadlineExceeded, kerr.ProducerFenced), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := retryableDependencyError(fmt.Errorf("session: %w", test.err)); got != test.want {
				t.Fatalf("retryable=%t, want %t", got, test.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if waitDependencyBackoff(ctx, 10*time.Second) {
		t.Fatal("a canceled process started another retry")
	}
}
