package discord_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/discord"
)

func testBot(t *testing.T, connect func() error) *discord.Bot {
	t.Helper()
	b, err := discord.NewForTest(slog.New(slog.DiscardHandler), connect, time.Millisecond, 4*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func failingConnect(calls *atomic.Int32) func() error {
	return func() error {
		calls.Add(1)
		return errors.New("lookup discord.com: server misbehaving")
	}
}

func waitForCalls(t *testing.T, calls *atomic.Int32, n int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("connect calls = %d, want at least %d", calls.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStart_RetriesUntilConnected(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	connected := make(chan struct{})
	b := testBot(t, func() error {
		if calls.Add(1) < 3 {
			return errors.New("lookup discord.com: server misbehaving")
		}
		close(connected)
		return nil
	})
	began := time.Now()
	b.Start(t.Context())
	if took := time.Since(began); took > 50*time.Millisecond {
		t.Fatalf("Start took %v, want it to return at once", took)
	}
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("never connected")
	}
	time.Sleep(10 * time.Millisecond)
	if n := calls.Load(); n != 3 {
		t.Errorf("connect calls = %d, want 3", n)
	}
}

func TestStart_StopEndsRetries(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]func(*discord.Bot, context.CancelFunc){
		"close":  func(b *discord.Bot, _ context.CancelFunc) { _ = b.Close() },
		"cancel": func(_ *discord.Bot, cancel context.CancelFunc) { cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			b := testBot(t, failingConnect(&calls))
			ctx, cancel := context.WithCancel(t.Context())
			b.Start(ctx)
			waitForCalls(t, &calls, 2)
			stop(b, cancel)
			time.Sleep(5 * time.Millisecond)
			n := calls.Load()
			time.Sleep(20 * time.Millisecond)
			if got := calls.Load(); got != n {
				t.Errorf("connect calls grew from %d to %d after %s", n, got, name)
			}
		})
	}
}

func TestStart_ConnectFinishingAfterCloseIsDropped(t *testing.T) {
	t.Parallel()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var logs syncBuffer
	b, err := discord.NewForTest(slog.New(slog.NewTextHandler(&logs, nil)), func() error {
		close(entered)
		<-release
		close(done)
		return nil
	}, time.Millisecond, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	b.Start(t.Context())
	<-entered
	_ = b.Close()
	close(release)
	<-done
	time.Sleep(10 * time.Millisecond)
	if strings.Contains(logs.String(), "discord bot started") {
		t.Errorf("logged a start after Close: %s", logs.String())
	}
}

func TestStart_BackoffDoublesUpToCap(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var at []time.Time
	b, err := discord.NewForTest(slog.New(slog.DiscardHandler), func() error {
		mu.Lock()
		at = append(at, time.Now())
		mu.Unlock()
		return errors.New("down")
	}, 5*time.Millisecond, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	b.Start(t.Context())
	defer func() { _ = b.Close() }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(at)
		mu.Unlock()
		if n >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d connect calls", n)
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := at[2].Sub(at[1]); gap < 10*time.Millisecond {
		t.Errorf("second wait = %v, want it doubled to at least 10ms", gap)
	}
	if gap := at[4].Sub(at[3]); gap < 20*time.Millisecond || gap > 500*time.Millisecond {
		t.Errorf("fourth wait = %v, want the 20ms cap", gap)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func waitConn(t *testing.T, b *discord.Bot, want discord.ConnState) discord.Conn {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c := b.Conn()
		if c.State == want {
			return c
		}
		if time.Now().After(deadline) {
			t.Fatalf("conn state = %q, want %q", c.State, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func slowRetryBot(t *testing.T, connect func() error) *discord.Bot {
	t.Helper()
	b, err := discord.NewForTest(slog.New(slog.DiscardHandler), connect, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConn_IdleBeforeStart(t *testing.T) {
	t.Parallel()
	b := testBot(t, func() error { return nil })
	if c := b.Conn(); c.State != discord.ConnIdle || !c.DownSince.IsZero() || c.Attempt != 0 {
		t.Errorf("conn = %+v, want idle", c)
	}
}

func TestConn_FailingConnectShowsBackoff(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	b := slowRetryBot(t, failingConnect(&calls))
	began := time.Now()
	b.Start(t.Context())
	defer func() { _ = b.Close() }()
	c := waitConn(t, b, discord.ConnBackoff)
	if c.Attempt != 1 || !strings.Contains(c.Err, "server misbehaving") {
		t.Errorf("conn = %+v, want attempt 1 with the connect error", c)
	}
	if c.RetryAt.Before(began.Add(59*time.Minute)) || c.DownSince.IsZero() {
		t.Errorf("conn = %+v, want RetryAt an hour out and DownSince set", c)
	}
}

func TestConn_ConnectedAfterRetry(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	b := testBot(t, func() error {
		if calls.Add(1) < 3 {
			return errors.New("lookup discord.com: server misbehaving")
		}
		return nil
	})
	b.Start(t.Context())
	defer func() { _ = b.Close() }()
	c := waitConn(t, b, discord.ConnConnected)
	if c.Attempt != 0 || c.Err != "" || !c.DownSince.IsZero() || !c.RetryAt.IsZero() {
		t.Errorf("conn = %+v, want a clean connected state", c)
	}
}

func TestConn_GatewayDropShowsReconnecting(t *testing.T) {
	t.Parallel()
	b := testBot(t, func() error { return nil })
	b.Start(t.Context())
	defer func() { _ = b.Close() }()
	waitConn(t, b, discord.ConnConnected)
	discord.GatewayForTest(b, false)
	if c := waitConn(t, b, discord.ConnReconnecting); c.DownSince.IsZero() {
		t.Errorf("conn = %+v, want DownSince set", c)
	}
	discord.GatewayForTest(b, true)
	if c := waitConn(t, b, discord.ConnConnected); !c.DownSince.IsZero() {
		t.Errorf("conn = %+v, want DownSince cleared", c)
	}
}

func TestConn_StopIsClosed(t *testing.T) {
	t.Parallel()
	t.Run("stop intake from backoff", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		b := slowRetryBot(t, failingConnect(&calls))
		b.Start(t.Context())
		defer func() { _ = b.Close() }()
		waitConn(t, b, discord.ConnBackoff)
		b.StopIntake()
		c := waitConn(t, b, discord.ConnClosed)
		if !c.RetryAt.IsZero() || c.Err == "" {
			t.Errorf("conn = %+v, want RetryAt cleared and the last error kept", c)
		}
	})
	t.Run("close from connected", func(t *testing.T) {
		t.Parallel()
		b := testBot(t, func() error { return nil })
		b.Start(t.Context())
		waitConn(t, b, discord.ConnConnected)
		_ = b.Close()
		waitConn(t, b, discord.ConnClosed)
	})
}

func TestConn_DownSinceKeptAcrossRetriesAndDuplicateDrop(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	now := base
	setNow := func(at time.Time) {
		clockMu.Lock()
		now = at
		clockMu.Unlock()
	}
	var calls atomic.Int32
	var retryDown []time.Time
	var retryMu sync.Mutex
	var b *discord.Bot
	b = testBot(t, func() error {
		n := calls.Add(1)
		if n > 1 {
			retryMu.Lock()
			retryDown = append(retryDown, b.Conn().DownSince)
			retryMu.Unlock()
		}
		if n <= 3 {
			setNow(base.Add(time.Duration(n) * time.Second))
			return errors.New("dial")
		}
		return nil
	})
	discord.SetClockForTest(b, func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	b.Start(t.Context())
	defer func() { _ = b.Close() }()
	c := waitConn(t, b, discord.ConnConnected)
	if !c.DownSince.IsZero() || c.Err != "" || c.Attempt != 0 {
		t.Fatalf("connected = %+v", c)
	}
	retryMu.Lock()
	for i, d := range retryDown {
		if !d.Equal(base) {
			t.Errorf("retry %d DownSince = %v, want %v", i+2, d, base)
		}
	}
	retryMu.Unlock()
	drop := base.Add(time.Hour)
	setNow(drop)
	discord.GatewayForTest(b, false)
	setNow(drop.Add(time.Minute))
	discord.GatewayForTest(b, false)
	if got := b.Conn(); got.State != discord.ConnReconnecting || !got.DownSince.Equal(drop) {
		t.Errorf("after duplicate drop = %+v, want reconnecting since %v", got, drop)
	}
}

func TestF14_ReportReplyFollowsStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		inc    db.Incident
		merged bool
		paused bool
		title  string
		want   string
	}{
		{"launched", db.Incident{ID: "abcdef12-x", Status: db.StatusInvestigating},
			false, false, "Dune", "✅ Logged as **#abcdef12** for **Dune**. Looking into it now."},
		{"open", db.Incident{ID: "abcdef12-x", Status: db.StatusOpen},
			false, false, "Dune", "✅ Logged as **#abcdef12** for **Dune**. Looking into it now."},
		{"merged", db.Incident{ID: "abcdef12-x", Status: db.StatusInvestigating},
			true, false, "Dune", "✅ Added to **#abcdef12** for **Dune**, already being worked on."},
		{"merged while paused", db.Incident{ID: "abcdef12-x", Status: db.StatusInvestigating},
			true, true, "Dune", "✅ Added to **#abcdef12** for **Dune**. Automatic fixes are paused; it's queued."},
		{"merged into parked", db.Incident{ID: "abcdef12-x", Status: db.StatusOpen, Parked: true},
			true, false, "Dune", "✅ Added to **#abcdef12** for **Dune**. Automatic fixes are paused; it's queued."},
		{"blocked", db.Incident{ID: "abcdef12-x", Status: db.StatusBlocked},
			false, false, "Dune", "✅ Logged as **#abcdef12** for **Dune**. The owner will pick it up."},
		{"parked", db.Incident{ID: "abcdef12-x", Status: db.StatusOpen, Parked: true},
			false, true, "Dune",
			"✅ Logged as **#abcdef12** for **Dune**. Automatic fixes are paused; the owner will pick it up."},
		{"no title", db.Incident{ID: "abcdef12-x", Status: db.StatusOpen},
			false, false, "", "✅ Logged as **#abcdef12**. Looking into it now."},
		{"no title merged", db.Incident{ID: "abcdef12-x", Status: db.StatusOpen},
			true, false, "", "✅ Added to **#abcdef12**, already being worked on."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := discord.ReportReplyForTest(&c.inc, c.merged, c.paused, c.title); got != c.want {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}
