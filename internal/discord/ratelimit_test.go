package discord_test

import (
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/discord"
)

func TestUpdater_DefersSiblingChannelEditsAfterRateLimit(t *testing.T) {
	t.Parallel()
	e, _ := logEnv(t)
	discord.SetCardRetryForTest(e.bot, 20*time.Millisecond, time.Second)
	e.trackInc("m1", "inc:1")
	e.trackInc("m2", "inc:2")
	r := newRenderer(true)
	r.set("inc:1", card.Update{Status: "updated 1"})
	r.set("inc:2", card.Update{Status: "updated 2"})
	e.api.errQueue = []error{rateLimited(80 * time.Millisecond)}
	e.start(map[string]card.Renderer{"inc": r.render})

	e.waitPassAtLeast(1)
	if edits := e.api.editList(); len(edits) != 1 || edits[0].ID != "m1" {
		t.Fatalf("first pass edits = %d, want only 1 (m2 deferred on same-channel 429)", len(edits))
	}

	e.waitEdits(3)
	seen := map[string]int{}
	for _, ed := range e.api.editList() {
		seen[ed.ID]++
	}
	if seen["m1"] < 2 || seen["m2"] < 1 {
		t.Errorf("after retry_after edits = %v, want m1 retried and m2 edited", seen)
	}
}
