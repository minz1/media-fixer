package outbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/outbox"
)

type recordingSender struct {
	mu    sync.Mutex
	fails int
	owner []card.Card
	users []string
}

func (r *recordingSender) NotifyOwner(_ context.Context, c card.Card) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fails > 0 {
		r.fails--
		return errors.New("discord down")
	}
	r.owner = append(r.owner, c)
	return nil
}

func (r *recordingSender) NotifyUser(_ context.Context, userID string, c card.Card) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fails > 0 {
		r.fails--
		return errors.New("discord down")
	}
	r.users = append(r.users, userID+":"+c.Title)
	return nil
}

func (r *recordingSender) SeerrComment(context.Context, string, string) error { return nil }
func (r *recordingSender) SeerrResolve(context.Context, string) error         { return nil }

func (r *recordingSender) ownerCards() []card.Card {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]card.Card, len(r.owner))
	copy(out, r.owner)
	return out
}

func enqueueCard(t *testing.T, d *db.DB, key, incID, target, title string, at time.Time) {
	t.Helper()
	body, err := json.Marshal(card.Card{Title: title})
	if err != nil {
		t.Fatal(err)
	}
	err = d.EnqueueOutbox(context.Background(), db.OutboxRow{
		Key:        key,
		IncidentID: incID,
		Target:     target,
		Kind:       "card",
		Body:       string(body),
		CreatedAt:  at,
		NextAt:     at,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOwnerDigest_30hOutageDeliversOnceAndNoDuplicatesAfterRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openDB(t)

	start := t0()
	enqueueCard(t, d, "inc-card", "c6e03567-1111-2222-3333-444444444444", "owner", "Batman failed", start)
	enqueueCard(t, d, "fallback-card", "", "owner", "Reporter fallback", start)
	enqueueCard(t, d, "reporter-card", "c6e03567-1111-2222-3333-444444444444", "discord:99", "Still working", start)

	var online atomic.Bool
	now := start
	s := &recordingSender{fails: 1000}
	disp := newAt(d, s, &now)
	disp.EnableOwnerDigest(online.Load, "https://fixer.example")

	for h := 1; h <= 25; h++ {
		now = start.Add(time.Duration(h) * time.Hour)
		disp.Flush(ctx, now)
	}
	if got := s.ownerCards(); len(got) != 0 {
		t.Fatalf("owner cards during outage = %d, want 0", len(got))
	}

	now = start.Add(26 * time.Hour)
	enqueueCard(t, d, "recent-owner", "", "owner", "Fresh alert at 26h", now)
	disp.Flush(ctx, now)

	now = start.Add(30 * time.Hour)
	s.mu.Lock()
	s.fails = 0
	s.mu.Unlock()
	online.Store(true)
	disp.OnDiscordConnected(ctx)
	disp.Flush(ctx, now)

	got := s.ownerCards()
	if len(got) != 2 {
		t.Fatalf("owner cards after 30h reconnect = %d (%+v), want 2 (pending 26h card + 1 digest)", len(got), got)
	}
	if got[0].Title != "Fresh alert at 26h" {
		t.Errorf("first card = %q, want Fresh alert at 26h", got[0].Title)
	}
	digest := got[1]
	if !strings.Contains(digest.Title, "Missed 2 owner notifications") {
		t.Errorf("digest title = %q", digest.Title)
	}
	for _, want := range []string{
		"Batman failed",
		"https://fixer.example/incidents/c6e03567-1111-2222-3333-444444444444",
		"Reporter fallback",
	} {
		if !strings.Contains(digest.Body, want) {
			t.Errorf("digest body missing %q:\n%s", want, digest.Body)
		}
	}
	if strings.Contains(digest.Body, "Still working") {
		t.Errorf("non-owner card leaked into owner digest:\n%s", digest.Body)
	}

	restarted := outbox.New(d, s, slog.New(slog.DiscardHandler))
	restarted.SetNowForTest(func() time.Time { return now })
	restarted.EnableOwnerDigest(online.Load, "https://fixer.example")
	restarted.Flush(ctx, now.Add(time.Minute))

	if after := s.ownerCards(); len(after) != 2 {
		t.Fatalf("owner cards after restart = %d, want 2 (no duplicates)", len(after))
	}
}

func TestOwnerDigest_SendFailureRetriesWithoutAdvancingCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openDB(t)

	start := t0()
	enqueueCard(t, d, "dropped-1", "", "owner", "Alert 1", start)
	now := start.Add(25 * time.Hour)

	var online atomic.Bool
	s := &recordingSender{fails: 1}
	disp := newAt(d, s, &now)
	disp.EnableOwnerDigest(online.Load, "")

	disp.Flush(ctx, now)

	online.Store(true)
	disp.Flush(ctx, now)
	if len(s.ownerCards()) != 0 {
		t.Fatalf("expected failed digest attempt to record 0 sent cards")
	}

	disp.Flush(ctx, now.Add(time.Minute))
	if got := s.ownerCards(); len(got) != 1 {
		t.Fatalf("owner cards after retry = %d, want 1", len(got))
	}

	disp.Flush(ctx, now.Add(2*time.Minute))
	if got := s.ownerCards(); len(got) != 1 {
		t.Fatalf("owner cards after second flush = %d, want 1", len(got))
	}
}
