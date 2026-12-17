package discord_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/discord"
)

func TestConnectLoop_RateLimitsFailuresAndLogsRecovery(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))

	base := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	now := base

	errDNS := errors.New("lookup discord.com: no such host")
	errTimeout := errors.New("dial tcp: i/o timeout")
	var attempt atomic.Int32
	connected := make(chan struct{})

	b, err := discord.NewForTest(logger, func() error {
		n := attempt.Add(1)
		clockMu.Lock()
		now = base.Add(time.Duration(n-1) * 10 * time.Minute)
		clockMu.Unlock()
		switch {
		case n <= 7:
			return errDNS
		case n == 8:
			return errTimeout
		case n == 9:
			return errDNS
		case n == 10:
			return errTimeout
		default:
			close(connected)
			return nil
		}
	}, time.Millisecond, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	discord.SetClockForTest(b, func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	var onConnCalls atomic.Int32
	b.SetOnConnected(func(context.Context) {
		onConnCalls.Add(1)
	})

	b.Start(t.Context())
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("connectLoop did not recover")
	}

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "discord bot started") {
		if time.Now().After(deadline) {
			t.Fatalf("missing recovery log:\n%s", logs.String())
		}
		time.Sleep(time.Millisecond)
	}

	out := logs.String()
	if got := strings.Count(out, `msg="discord connect failed"`); got != 3 {
		t.Errorf("connect failed ERROR lines = %d, want 3 (first DNS, 1h DNS repeat, first timeout):\n%s", got, out)
	}
	if !strings.Contains(out, "attempt=7") || !strings.Contains(out, "failing_for=1h0m0s") {
		t.Errorf("expected 1h repeat to include attempt=7 and failing_for=1h0m0s:\n%s", out)
	}
	if !strings.Contains(out, "attempts=11") || !strings.Contains(out, "downtime=1h40m0s") {
		t.Errorf("expected recovery INFO to include attempts=11 and downtime=1h40m0s:\n%s", out)
	}
	if got := strings.Count(out, "state=backoff"); got != 1 {
		t.Errorf("backoff INFO lines = %d, want 1:\n%s", got, out)
	}
	if got := strings.Count(out, "state=connecting"); got != 1 {
		t.Errorf("connecting INFO lines = %d, want 1:\n%s", got, out)
	}
	if got := onConnCalls.Load(); got != 1 {
		t.Errorf("onConnected calls = %d, want 1", got)
	}

	discord.GatewayForTest(b, false)
	discord.GatewayForTest(b, true)
	out = logs.String()
	if !strings.Contains(out, "state=reconnecting") {
		t.Errorf("expected reconnecting state at INFO:\n%s", out)
	}
	if got := onConnCalls.Load(); got != 2 {
		t.Errorf("onConnected calls after gateway reconnect = %d, want 2", got)
	}
}
