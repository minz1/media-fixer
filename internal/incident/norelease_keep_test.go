package incident_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident/lifecycle"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
)

func TestNoReleaseRerun_PreservesReasonAndKeepSearchingButton(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(func(ctx context.Context, gate agent.Gate) agent.RunExit {
		if err := gate.Claim(ctx); err != nil {
			return agent.RunExit{State: agent.RunNotClaimed, Err: err}
		}
		return agent.RunExit{
			State:   agent.RunConcluded,
			Started: true,
			Finding: &agent.DiagnosticResult{
				RootCause:        "Searched previously with no_release outcomes",
				Confidence:       "high",
				PrimaryAction:    agent.EscalateManualInvestigation,
				PrimaryReason:    "No releases available on indexers",
				EscalateAction:   agent.EscalateManualInvestigation,
				RequiresApproval: true,
				Outcome:          agent.DiagnosisOutcome{Kind: agent.DiagnosisManual, Reason: "no release"},
			},
		}
	})
	env := newRoutingEnv(t, ag, nil, nil)
	s := lifecycletest.Seed(t, env.db, lifecycletest.Spec{
		Title:  "Regular Show",
		State:  lifecycle.ManualTestNeeded,
		Reason: lifecycle.ReasonNoRelease,
	})
	appliedAt := time.Now().Add(-24 * time.Hour)
	if err := env.db.LogAction(t.Context(), &db.ActionLog{
		IncidentID: s.ID, Action: "arr_search_missing",
		Params: map[string]any{
			"media_type": "tv", "title": "Regular Show", "season": 4, "episode": 12,
		},
		Status: db.ActionApplied, AppliedAt: &appliedAt,
	}); err != nil {
		t.Fatal(err)
	}
	pNoRel, _ := json.Marshal(map[string]any{
		"status": string(lifecycle.ManualTestNeeded), "version": 1, "reason": string(lifecycle.ReasonNoRelease),
	})
	if err := env.db.AppendEvents(t.Context(), &db.Event{
		IncidentID: s.ID, At: appliedAt.Add(time.Hour), Kind: "status_changed", Payload: pNoRel,
	}); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.RerunSilent(t.Context(), s.ID, env.svc.CurrentVersion(t.Context(), s.ID)); err != nil {
		t.Fatalf("RerunSilent: %v", err)
	}
	eventually(t, "returned to manual_test_needed", func() bool {
		cur := env.snap(t, s.ID)
		return cur.Status == lifecycle.ManualTestNeeded && cur.Generation > s.Generation
	})

	cur := env.snap(t, s.ID)
	if cur.Reason != lifecycle.ReasonNoRelease {
		t.Fatalf("reason = %s, want %s", cur.Reason, lifecycle.ReasonNoRelease)
	}
	if cur.Download == nil || cur.Download.Title != "Regular Show" ||
		cur.Download.Season != 4 || cur.Download.Episode != 12 {
		t.Fatalf("download target = %+v, want Regular Show S04E12", cur.Download)
	}
	if !lifecycle.Offers(cur, time.Now(), lifecycle.ActKeepSearching) {
		t.Error("expected ActKeepSearching to remain offered after rerun")
	}
}

func TestNoReleaseRerun_LegacyHistoryWorksWhileReopenedAndRestoresKeepSearching(t *testing.T) {
	t.Parallel()
	var seenWhileInvestigating int
	var database *db.DB
	var incID string
	ag := newGateAgent(func(ctx context.Context, gate agent.Gate) agent.RunExit {
		if err := gate.Claim(ctx); err != nil {
			return agent.RunExit{State: agent.RunNotClaimed, Err: err}
		}
		if hist, err := database.SearchHistory(ctx, incID); err == nil {
			seenWhileInvestigating = len(hist.NoReleaseDates)
		}
		return agent.RunExit{
			State:   agent.RunConcluded,
			Started: true,
			Finding: &agent.DiagnosticResult{
				RootCause:        "Searched previously with no_release outcomes",
				Confidence:       "high",
				PrimaryAction:    agent.EscalateManualInvestigation,
				PrimaryReason:    "No releases available on indexers",
				EscalateAction:   agent.EscalateManualInvestigation,
				RequiresApproval: true,
				Outcome:          agent.DiagnosisOutcome{Kind: agent.DiagnosisManual, Reason: "no release"},
			},
		}
	})
	env := newRoutingEnv(t, ag, nil, nil)
	database = env.db
	s := lifecycletest.Seed(t, env.db, lifecycletest.Spec{
		Title:  "Regular Show",
		State:  lifecycle.ManualTestNeeded,
		Reason: lifecycle.ReasonNeedsOwner,
	})
	incID = s.ID
	appliedAt := time.Now().Add(-48 * time.Hour)
	if err := env.db.LogAction(t.Context(), &db.ActionLog{
		IncidentID: s.ID, Action: "arr_search_missing",
		Params: map[string]any{
			"media_type": "tv", "title": "Regular Show", "season": 4, "episode": 12,
		},
		Status: db.ActionApplied, AppliedAt: &appliedAt,
	}); err != nil {
		t.Fatal(err)
	}
	pAwait, _ := json.Marshal(map[string]any{"status": string(lifecycle.AwaitingDownload), "version": 1})
	pLegacyManual, _ := json.Marshal(map[string]any{"status": string(lifecycle.ManualTestNeeded), "version": 2})
	if err := env.db.AppendEvents(t.Context(),
		&db.Event{IncidentID: s.ID, At: appliedAt, Kind: "status_changed", Payload: pAwait},
		&db.Event{IncidentID: s.ID, At: appliedAt.Add(time.Hour), Kind: "status_changed", Payload: pLegacyManual},
	); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.RerunSilent(t.Context(), s.ID, env.svc.CurrentVersion(t.Context(), s.ID)); err != nil {
		t.Fatalf("RerunSilent: %v", err)
	}
	eventually(t, "returned to manual_test_needed", func() bool {
		cur := env.snap(t, s.ID)
		return cur.Status == lifecycle.ManualTestNeeded && cur.Generation > s.Generation
	})

	if seenWhileInvestigating != 1 {
		t.Errorf("NoReleaseDates while investigating = %d, want 1", seenWhileInvestigating)
	}
	cur := env.snap(t, s.ID)
	if cur.Reason != lifecycle.ReasonNoRelease || !lifecycle.Offers(cur, time.Now(), lifecycle.ActKeepSearching) {
		t.Fatalf("after legacy rerun: reason=%s keep_offered=%v, want no_release + Keep searching",
			cur.Reason, lifecycle.Offers(cur, time.Now(), lifecycle.ActKeepSearching))
	}
}
