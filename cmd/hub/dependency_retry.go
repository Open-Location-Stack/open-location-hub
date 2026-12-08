package main

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

func nextDependencyBackoff(previous time.Duration) time.Duration {
	return min(10*time.Second, max(250*time.Millisecond, previous*2))
}

func waitDependencyBackoff(ctx context.Context, interval time.Duration) bool {
	half := interval / 2
	timer := time.NewTimer(half + rand.N(max(time.Nanosecond, half)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

// Transaction failures can report both produce and abort errors. Retry only
// when every cause is transient, so an outer timeout cannot hide data loss.
func retryableDependencyError(err error) bool {
	switch cause := err.(type) {
	case interface{ Unwrap() []error }:
		causes := cause.Unwrap()
		for _, part := range causes {
			if !retryableDependencyError(part) {
				return false
			}
		}
		return len(causes) > 0
	case *pgconn.PgError:
		switch cause.Code {
		case "08000", "08001", "08003", "08006", "40001", "40P01", "53300", "57P01", "57P02", "57P03":
			return true
		}
		return false
	case *kerr.Error:
		// A missing or replaced topic requires the same operator response as
		// before supervision. In particular, never join a new input generation
		// on the strength of a retryable broker response.
		return cause.Retriable && cause != kerr.UnknownTopicOrPartition && cause != kerr.UnknownTopicID
	case *kgo.ErrDataLoss, *kgo.ErrFirstReadEOF:
		return false
	case *net.DNSError:
		return true
	}
	if inner := errors.Unwrap(err); inner != nil {
		return retryableDependencyError(inner)
	}
	switch err {
	case context.DeadlineExceeded, kgo.ErrRecordTimeout, kgo.ErrRecordRetries, io.EOF, io.ErrUnexpectedEOF,
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EPIPE, syscall.ETIMEDOUT, syscall.EHOSTUNREACH,
		syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EADDRNOTAVAIL:
		return true
	}
	// Franz-go can report private broker transport errors through a group poll.
	if kgo.IsRetryableBrokerErr(err) {
		return true
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}
