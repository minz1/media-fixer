package incident_test

import (
	"strings"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
)

func TestHandleReport_FoldIntoManualTestNeededBehavior(t *testing.T) {
	t.Parallel()

	t.Run("recent_pings_owner_without_rerun", func(t *testing.T) {
		t.Parallel()
		ag := newGateAgent(blockOnCtx)
		env := newRoutingEnv(t, ag, nil, nil)
		rep := lcReport("SpongeBob")
		rep.JellyfinItemID = "item-sb-1"
		s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{
			State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
		})
		env.svc.Outbox().Flush(t.Context(), time.Now())
		baseOwner := len(env.notif.ownerCards())

		inc, merged, err := env.svc.HandleReport(t.Context(), &incident.Report{
			Source: "seerr", ReportedBy: "bob", What: "cant_play",
			Title: "SpongeBob", JellyfinItemID: "item-sb-1", Details: "still broken",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !merged || inc.ID != s.ID {
			t.Fatalf("merged=%v id=%s, want merged into %s", merged, inc.ID, s.ID)
		}
		if inc.Status != lifecycle.ManualTestNeeded {
			t.Fatalf("status = %s, want manual_test_needed for recent fold", inc.Status)
		}
		env.svc.Outbox().Flush(t.Context(), time.Now())
		if len(env.notif.ownerCards()) <= baseOwner {
			t.Error("expected owner notification when report folded into recent manual_test_needed")
		}
	})

	t.Run("stale_reopens_and_reruns", func(t *testing.T) {
		t.Parallel()
		ag := newGateAgent(blockOnCtx)
		env := newRoutingEnv(t, ag, nil, nil)
		rep := lcReport("SpongeBob Old")
		rep.JellyfinItemID = "item-sb-old"
		s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{
			State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
		})
		twoHoursAgo := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02 15:04:05")
		env.exec(t, `UPDATE incidents SET updated_at = ? WHERE id = ?`, twoHoursAgo, s.ID)

		inc, merged, err := env.svc.HandleReport(t.Context(), &incident.Report{
			Source: "seerr", ReportedBy: "bob", What: "cant_play",
			Title: "SpongeBob Old", JellyfinItemID: "item-sb-old", Details: "retrying today",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !merged || inc.ID != s.ID {
			t.Fatalf("merged=%v id=%s, want merged into %s", merged, inc.ID, s.ID)
		}
		waitGateStart(t, ag)
		if got := env.snap(t, s.ID); got.Status != lifecycle.Investigating {
			t.Fatalf("status = %s, want investigating after stale fold reopen", got.Status)
		}
	})
}

func TestCardRenderer_ShowsSiblingIncidents(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, nil)
	a := lifecycletest.SeedReport(t, env.db, &db.NewIncident{
		Source: "seerr", ReportedBy: "alice", What: "cant_play",
		Title: "SpongeBob S01E01", JellyfinItemID: "item-dup",
	}, lifecycletest.Spec{State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner})
	b := lifecycletest.SeedReport(t, env.db, &db.NewIncident{
		Source: "seerr", ReportedBy: "bob", What: "subtitles",
		Title: "SpongeBob S01E01", JellyfinItemID: "item-dup",
	}, lifecycletest.Spec{State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner})

	res, err := env.svc.CardRenderer()(t.Context(), card.IncidentSubject(a.ID))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.Update.Sections {
		if f.Name == "Related" && strings.Contains(f.Value, b.ID[:8]) {
			found = true
		}
	}
	if !found {
		t.Errorf("card sections = %+v, want Related field mentioning sibling %s", res.Update.Sections, b.ID[:8])
	}
}

func TestHandleReport_TitleOnlyFoldsIntoWaiting(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, nil)
	s := lifecycletest.SeedReport(t, env.db, lcReport("Severance"), lifecycletest.Spec{
		State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
	})

	inc, merged, err := env.svc.HandleReport(t.Context(), &incident.Report{
		Source: "discord", ReportedBy: "bob", What: "other", Title: "Severance (2022)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !merged || inc.ID != s.ID {
		t.Fatalf("merged=%v id=%s, want merged into %s", merged, inc.ID, s.ID)
	}
}
