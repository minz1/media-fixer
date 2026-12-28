package discord_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/discord"
)

type editStamps struct {
	mu  sync.Mutex
	ids []string
	at  []time.Time
}

func (s *editStamps) record(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, id)
	s.at = append(s.at, time.Now())
	return nil
}

func (s *editStamps) snapshot() ([]string, []time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ids...), append([]time.Time(nil), s.at...)
}

func pacedEnv(t *testing.T) (*cardEnv, *editStamps, *fakeRenderer) {
	t.Helper()
	e := newCardEnv(t, "")
	stamps := &editStamps{}
	e.api.hold = stamps.record
	discord.SetEditGapForTest(e.bot, discord.ChannelEditGapForTest)
	return e, stamps, newRenderer(true)
}

func settleFor(d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	<-timer.C
	synctest.Wait()
}

func TestPacing_BatchEditsAreSpacedAndAllDelivered(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, stamps, r := pacedEnv(t)
		subjects := []string{"1", "2", "3", "4", "5", "6"}
		for _, s := range subjects {
			e.trackInc("m"+s, "inc:"+s)
			r.set("inc:"+s, card.Update{Status: "resolved " + s})
		}
		e.start(map[string]card.Renderer{"inc": r.render})
		settleFor(time.Minute)

		ids, at := stamps.snapshot()
		if got := strings.Join(ids, ","); got != "m1,m2,m3,m4,m5,m6" {
			t.Fatalf("edited %s, want each card once in order", got)
		}
		for i := 1; i < len(at); i++ {
			if gap := at[i].Sub(at[i-1]); gap < discord.ChannelEditGapForTest {
				t.Errorf("edit %d followed after %v, want at least %v", i, gap, discord.ChannelEditGapForTest)
			}
		}
	})
}

func TestPacing_BurstOnOneCardCoalescesToLatestState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, stamps, r := pacedEnv(t)
		e.trackInc("m1", "inc:1")
		r.set("inc:1", card.Update{Status: "state 0"})
		e.start(map[string]card.Renderer{"inc": r.render})
		synctest.Wait()

		for _, status := range []string{"state 1", "state 2", "state 3", "state 4"} {
			r.set("inc:1", card.Update{Status: status})
			e.bot.Refresh("inc:1")
			synctest.Wait()
		}
		if ids, _ := stamps.snapshot(); len(ids) != 1 {
			t.Fatalf("edits inside the gap = %d, want 1", len(ids))
		}
		settleFor(time.Minute)

		edits := e.api.editList()
		if len(edits) != 2 {
			t.Fatalf("edits = %d, want the first and one coalesced", len(edits))
		}
		if got := editJSON(t, edits[1]); !strings.Contains(got, "state 4") {
			t.Errorf("coalesced edit = %s, want the latest state", got)
		}
	})
}

func TestPacing_WaitsForLongestRetryAfterHint(t *testing.T) {
	t.Parallel()
	cases := map[string]error{
		"body": &discordgo.RESTError{
			Response: &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"30"}},
			},
			ResponseBody: []byte(`{"retry_after": 45.5}`),
		},
		"header": &discordgo.RESTError{
			Response: &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"45.5"}},
			},
		},
		"reset after header": &discordgo.RESTError{
			Response: &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"X-Ratelimit-Reset-After": {"45.5"}},
			},
		},
		"rate limit error": rateLimited(45500 * time.Millisecond),
	}
	const hint = 45500 * time.Millisecond
	for name, limited := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				e, stamps, r := pacedEnv(t)
				discord.SetCardRetryForTest(e.bot, time.Second, time.Hour)
				e.trackInc("m1", "inc:1")
				e.trackInc("m2", "inc:2")
				r.set("inc:1", card.Update{Status: "one"})
				r.set("inc:2", card.Update{Status: "two"})
				e.api.errQueue = []error{limited}
				e.start(map[string]card.Renderer{"inc": r.render})
				settleFor(5 * time.Minute)

				ids, at := stamps.snapshot()
				if got := strings.Join(ids, ","); got != "m1,m1,m2" {
					t.Fatalf("edits = %s, want m1 retried then m2", got)
				}
				if wait := at[1].Sub(at[0]); wait < hint {
					t.Errorf("retried after %v, want at least %v", wait, hint)
				}
			})
		})
	}
}

func TestPacing_CloseWithDeferredEditsReturns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, stamps, r := pacedEnv(t)
		e.trackInc("m1", "inc:1")
		e.trackInc("m2", "inc:2")
		r.set("inc:1", card.Update{Status: "one"})
		r.set("inc:2", card.Update{Status: "two"})
		e.start(map[string]card.Renderer{"inc": r.render})
		synctest.Wait()
		before := time.Now()
		if err := e.bot.Disconnect(context.Background()); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(before); waited != 0 {
			t.Errorf("shutdown waited %v for a paced edit", waited)
		}
		if ids, _ := stamps.snapshot(); len(ids) != 1 {
			t.Errorf("edits = %d, want only the first", len(ids))
		}
	})
}
