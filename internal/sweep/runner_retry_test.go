package sweep_test

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/sweep"
)

func TestRetry_ExponentialBackoffWithinDeadline(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 6, 33, 0, 0, time.UTC)
	var sleeps []time.Duration
	r := &sweep.Runner{
		Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return nil
		},
		Log: slog.New(slog.DiscardHandler),
	}

	calls := 0
	err := sweep.RetryForTest(context.Background(), r, false, func() error {
		calls++
		return &client.HTTPStatusError{Status: http.StatusBadGateway}
	})
	if err == nil {
		t.Fatal("expected 502 error after deadline")
	}

	want := []time.Duration{
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		2 * time.Minute,
		2 * time.Minute,
		2 * time.Minute,
		100 * time.Second,
	}
	if !slices.Equal(sleeps, want) {
		t.Fatalf("sleeps = %v, want %v", sleeps, want)
	}
	if calls != len(want)+1 {
		t.Fatalf("calls = %d, want %d", calls, len(want)+1)
	}
}
