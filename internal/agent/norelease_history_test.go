package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident/lifecycle"
	"github.com/minz1/mediafixer/internal/journal"
)

func TestNoReleaseHistory_SurfacesCountAndBlocksRepeatSearchOnOwnerRerun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, srv := newCallServer(t)
	ag, database, inc := newRig(t, srv.URL, script("arr_search_missing", searchEpisode7), rigOpts{})

	applied := map[string]any{"media_type": "tv", "title": "Rick and Morty", "season": 9, "episode": 7}
	seedApplied(t, database, inc.ID, 1, "arr_search_missing", applied)
	t1 := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	pAwait, _ := json.Marshal(map[string]any{"status": string(lifecycle.AwaitingDownload), "version": 1})
	pManualLegacy, _ := json.Marshal(map[string]any{"status": string(lifecycle.ManualTestNeeded), "version": 2})
	pManualExplicit, _ := json.Marshal(map[string]any{
		"status": string(lifecycle.ManualTestNeeded), "version": 3, "reason": string(lifecycle.ReasonNoRelease),
	})
	if err := database.AppendEvents(ctx,
		&db.Event{IncidentID: inc.ID, At: t1, Kind: "status_changed", Payload: pAwait},
		&db.Event{IncidentID: inc.ID, At: t1.Add(time.Hour), Kind: "status_changed", Payload: pManualLegacy},
		&db.Event{IncidentID: inc.ID, At: t2, Kind: "status_changed", Payload: pManualExplicit},
	); err != nil {
		t.Fatal(err)
	}

	histText := ag.AttemptHistoryForTest(ctx, inc.ID)
	for _, want := range []string{"searched 1 time(s)", "1 no_release outcome(s)", "2026-11-20"} {
		if !strings.Contains(histText, want) {
			t.Errorf("attemptHistory missing %q:\n%s", want, histText)
		}
	}
	if strings.Contains(histText, "2026-11-16") {
		t.Errorf("legacy transition without current reason=no_release should not be counted:\n%s", histText)
	}

	ev, err := journal.OwnerRerunEvent(inc.ID, inc.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err = database.AppendEvents(ctx, ev); err != nil {
		t.Fatal(err)
	}

	g := newRecGate(database, inc)
	exit := runGated(ctx, t, ag, database, inc, g)
	if exit.State != agent.RunConcluded {
		t.Fatalf("exit = %s: %v", exit.State, exit.Err)
	}
	replies := toolReplies(exit.Conversation)
	if len(replies) == 0 || !strings.Contains(replies[0], "already applied on this incident") {
		t.Errorf("owner rerun after no_release was not blocked; replies = %v", replies)
	}
}
