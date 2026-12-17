package incident_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/incident"
	"github.com/minz1/mediafixer/internal/incident/lifecycle"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
)

type silentSeerrStub struct {
	comments atomic.Int32
	resolves atomic.Int32
}

func (s *silentSeerrStub) Comment(_ context.Context, _, _ string) error {
	s.comments.Add(1)
	return nil
}

func (s *silentSeerrStub) Resolve(_ context.Context, _ string) error {
	s.resolves.Add(1)
	return nil
}

func TestRerunSilent_SuppressesReporterAndSeerrNotifications(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(func(ctx context.Context, gate agent.Gate) agent.RunExit {
		if err := gate.Claim(ctx); err != nil {
			return agent.RunExit{State: agent.RunNotClaimed, Err: err}
		}
		return agent.RunExit{
			State:   agent.RunConcluded,
			Started: true,
			Finding: &agent.DiagnosticResult{
				RootCause:        "still broken",
				Confidence:       "high",
				PrimaryAction:    agent.EscalateManualInvestigation,
				PrimaryReason:    "needs owner",
				EscalateAction:   agent.EscalateManualInvestigation,
				RequiresApproval: true,
				Outcome:          agent.DiagnosisOutcome{Kind: agent.DiagnosisManual, Reason: "needs owner"},
			},
		}
	})
	env := newRoutingEnv(t, ag, nil, nil)
	seerr := &silentSeerrStub{}
	env.svc.SetSeerr(seerr)
	rep := lcReport("Silent Show")
	rep.ReporterDiscordID = "user-123"
	rep.SeerrIssueID = "42"
	s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{
		State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
	})
	env.svc.Outbox().Flush(t.Context(), time.Now())
	baseUser := len(env.notif.userCards())
	baseOwner := len(env.notif.ownerCards())
	baseSeerr := seerr.comments.Load() + seerr.resolves.Load()

	if err := env.svc.RerunSilent(t.Context(), s.ID, env.svc.CurrentVersion(t.Context(), s.ID)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "silent rerun concluded", func() bool {
		return env.snap(t, s.ID).Status == lifecycle.ManualTestNeeded && ag.runs.Load() == 1
	})
	env.svc.Outbox().Flush(t.Context(), time.Now())

	if got := len(env.notif.userCards()) - baseUser; got != 0 {
		t.Errorf("silent rerun sent %d reporter DMs, want 0", got)
	}
	if got := (seerr.comments.Load() + seerr.resolves.Load()) - baseSeerr; got != 0 {
		t.Errorf("silent rerun sent %d seerr notifications, want 0", got)
	}
	if got := len(env.notif.ownerCards()) - baseOwner; got == 0 {
		t.Errorf("silent rerun sent 0 owner DMs, want owner still notified")
	}

	if err := env.svc.Rerun(t.Context(), s.ID, env.svc.CurrentVersion(t.Context(), s.ID)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "normal rerun concluded", func() bool {
		return env.snap(t, s.ID).Status == lifecycle.ManualTestNeeded && ag.runs.Load() == 2
	})
	env.svc.Outbox().Flush(t.Context(), time.Now())

	if got := len(env.notif.userCards()) - baseUser; got == 0 {
		t.Errorf("normal rerun after silent rerun sent 0 reporter DMs, want >0")
	}
}

func TestRerunSilent_RestoresStateOnStaleVersion(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(blockOnCtx)
	env := newRoutingEnv(t, ag, nil, nil)
	s := lifecycletest.SeedReport(t, env.db, lcReport("Stale Silent"), lifecycletest.Spec{
		State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
	})
	stale := incident.Version{N: s.Version + 99, Set: true}
	if err := env.svc.RerunSilent(t.Context(), s.ID, stale); err == nil {
		t.Fatal("expected stale version error")
	}
	if env.db.IsIncidentSilent(context.Background(), s.ID) {
		t.Error("failed RerunSilent left incident marked silent")
	}
	if err := env.db.SetIncidentSilent(context.Background(), s.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := env.svc.Resolve(t.Context(), s.ID, env.svc.CurrentVersion(t.Context(), s.ID)); err != nil {
		t.Fatal(err)
	}
	if env.db.IsIncidentSilent(context.Background(), s.ID) {
		t.Error("Resolve did not clear silent flag")
	}
}
