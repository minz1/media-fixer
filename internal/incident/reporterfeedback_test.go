package incident_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
)

func TestReporterFeedback_NonReporterRefused(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(blockOnCtx)
	env := newRoutingEnv(t, ag, nil, nil)
	rep := lcReport("Feedback Auth")
	rep.ReporterDiscordID = "reporter-1"
	s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{State: lifecycle.AgentFixed})

	res, err := env.svc.ReporterFeedbackHandler()(t.Context(), card.Action{
		Kind: card.KindReporter, Verb: "works", Args: []string{s.ID}, UserID: "stranger-99",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Line, "Only reporters") {
		t.Errorf("line = %q, want refusal for non-reporter", res.Line)
	}
	if got := env.snap(t, s.ID).Status; got != lifecycle.AgentFixed {
		t.Errorf("status = %s, want agent_fixed unchanged", got)
	}
}

func TestReporterFeedback_WorksNowResolves(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(blockOnCtx)
	env := newRoutingEnv(t, ag, nil, nil)
	rep := lcReport("Feedback Works")
	rep.ReporterDiscordID = "reporter-1"
	s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{State: lifecycle.AgentFixed})

	res, err := env.svc.ReporterFeedbackHandler()(t.Context(), card.Action{
		Kind: card.KindReporter, Verb: "works", Args: []string{s.ID}, UserID: "reporter-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Line, "resolved") {
		t.Errorf("line = %q, want resolved confirmation", res.Line)
	}
	if got := env.snap(t, s.ID).Status; got != lifecycle.Resolved {
		t.Errorf("status = %s, want resolved", got)
	}
}

func TestReporterFeedback_WorksNowDoesNotCloseManualReview(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(blockOnCtx)
	env := newRoutingEnv(t, ag, nil, nil)
	rep := lcReport("Feedback Owner Pending")
	rep.ReporterDiscordID = "reporter-1"
	s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{
		State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
	})

	res, err := env.svc.ReporterFeedbackHandler()(t.Context(), card.Action{
		Kind: card.KindReporter, Verb: "works", Args: []string{s.ID}, UserID: "reporter-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Line, "noted") {
		t.Errorf("line = %q, want noted confirmation", res.Line)
	}
	if got := env.snap(t, s.ID).Status; got != lifecycle.ManualTestNeeded {
		t.Errorf("status = %s, want manual_test_needed preserved for owner decision", got)
	}
}

func TestReporterFeedback_StillBrokenReopensAndRateLimits(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(blockOnCtx)
	env := newRoutingEnv(t, ag, nil, nil)
	rep := lcReport("Feedback Broken")
	rep.ReporterDiscordID = "reporter-1"
	s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{State: lifecycle.AgentFixed})

	h := env.svc.ReporterFeedbackHandler()
	res, err := h(t.Context(), card.Action{
		Kind: card.KindReporter, Verb: "broken", Args: []string{s.ID}, UserID: "reporter-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Line, "taking another look") {
		t.Errorf("line = %q, want reopen message", res.Line)
	}
	waitGateStart(t, ag)
	if got := env.snap(t, s.ID).Status; got != lifecycle.Investigating {
		t.Errorf("status = %s, want investigating", got)
	}

	folded, err := env.db.ListFoldedReports(t.Context(), s.ID)
	if err != nil || len(folded) == 0 || !strings.Contains(folded[0].Details, "Still broken") {
		t.Errorf("folded reports = %+v (err %v), want Still broken entry", folded, err)
	}

	res2, err := h(t.Context(), card.Action{
		Kind: card.KindReporter, Verb: "broken", Args: []string{s.ID}, UserID: "reporter-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res2.Line, "wait") {
		t.Errorf("second click line = %q, want rate-limit refusal", res2.Line)
	}
}

func TestNoteFixed_AttachesReporterFeedbackButtons(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(func(ctx context.Context, gate agent.Gate) agent.RunExit {
		if err := gate.Claim(ctx); err != nil {
			return agent.RunExit{State: agent.RunNotClaimed, Err: err}
		}
		return agent.RunExit{
			State:   agent.RunConcluded,
			Started: true,
			Finding: &agent.DiagnosticResult{
				RootCause:     "stale link",
				Confidence:    "high",
				PrimaryAction: "refresh_decypharr_links",
				PrimaryReason: "refreshed",
				Outcome:       agent.DiagnosisOutcome{Kind: agent.DiagnosisFixNow},
			},
		}
	})
	env := newRoutingEnv(t, ag, nil, nil)
	id := env.report(t, "Fixed Card Buttons")
	eventually(t, "incident fixed", func() bool {
		return env.snap(t, id).Status == lifecycle.AgentFixed
	})
	env.svc.Outbox().Flush(t.Context(), time.Now())
	cards := env.notif.userCards()
	if len(cards) == 0 {
		t.Fatal("expected fixed reporter card")
	}
	last := cards[len(cards)-1]
	if len(last.Buttons) != 2 || last.Buttons[0].Label != "Works now" || last.Buttons[1].Label != "Still broken" {
		t.Errorf("fixed card buttons = %+v, want [Works now, Still broken]", last.Buttons)
	}
}

func feedbackClick(t *testing.T, svc *incident.Service, verb, incidentID string) card.Result {
	t.Helper()
	res, err := svc.ReporterFeedbackHandler()(t.Context(), card.Action{
		Kind: card.KindReporter, Verb: verb, Args: []string{incidentID}, UserID: "90210",
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func waitingIncident(t *testing.T, env *lcEnv, title string) lifecycle.Snapshot {
	t.Helper()
	rep := lcReport(title)
	rep.ReportedBy, rep.ReporterDiscordID = "Sam", "90210"
	return lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{
		State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
	})
}

func TestReporterFeedback_WorksOnWaitingIncidentShowsOnOwnerCard(t *testing.T) {
	t.Parallel()
	env := newRoutingEnv(t, newGateAgent(blockOnCtx), nil, nil)
	s := waitingIncident(t, env, "Confirmed By Name")

	feedbackClick(t, env.svc, "works", s.ID)
	feedbackClick(t, env.svc, "works", s.ID)

	folded, err := env.db.ListFoldedReports(t.Context(), s.ID)
	if err != nil || len(folded) != 0 {
		t.Fatalf("folded = %+v (err %v), want no inflated folded reports", folded, err)
	}
	r, err := env.svc.CardRenderer()(t.Context(), card.IncidentSubject(s.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(r.Update.Sections, func(f card.Field) bool {
		return f.Name == "Feedback" && f.Value == "Sam — Reporter clicked Works now"
	}) {
		t.Errorf("card sections = %+v, want Feedback section", r.Update.Sections)
	}
}

func TestReporterFeedback_StillBrokenOnWaitingKeepsOwnerHandoff(t *testing.T) {
	t.Parallel()
	env := newRoutingEnv(t, newGateAgent(blockOnCtx), nil, nil)
	s := waitingIncident(t, env, "Owner Pending")

	res := feedbackClick(t, env.svc, "broken", s.ID)
	if !strings.Contains(res.Line, "handed to the owner") {
		t.Errorf("line = %q, want owner handoff", res.Line)
	}
	if got := env.snap(t, s.ID).Status; got != lifecycle.ManualTestNeeded {
		t.Errorf("status = %s, want manual_test_needed preserved", got)
	}
}

func TestReporterFeedback_BrokenCooldownResetsAfterResolve(t *testing.T) {
	t.Parallel()
	env := newRoutingEnv(t, newGateAgent(blockOnCtx), nil, nil)
	s := waitingIncident(t, env, "Resolved Later")

	feedbackClick(t, env.svc, "broken", s.ID)
	if err := env.svc.Resolve(
		t.Context(),
		s.ID,
		incident.Version{N: env.snap(t, s.ID).Version, Set: true},
	); err != nil {
		t.Fatal(err)
	}
	res := feedbackClick(t, env.svc, "broken", s.ID)
	if !strings.Contains(res.Line, "taking another look") {
		t.Errorf("line = %q, want reopen after new resolution", res.Line)
	}
}

func TestReporterFeedback_StillBrokenUnderSystemicLoadNamesReporter(t *testing.T) {
	t.Parallel()
	env := newRoutingEnv(t, newGateAgent(blockOnCtx), nil, nil)
	rep := lcReport("Held Back")
	rep.ReportedBy, rep.ReporterDiscordID = "Sam", "90210"
	s := lifecycletest.SeedReport(t, env.db, rep, lifecycletest.Spec{State: lifecycle.AgentFixed})
	for i := range incident.SystematicIncidentThreshold {
		lifecycletest.SeedReport(t, env.db, lcReport(fmt.Sprintf("Load %d", i)),
			lifecycletest.Spec{State: lifecycle.Investigating})
	}

	res := feedbackClick(t, env.svc, "broken", s.ID)
	if !strings.Contains(res.Line, "handed to the owner") {
		t.Errorf("line = %q, want the owner handoff", res.Line)
	}
	if got := env.snap(t, s.ID).Status; got != lifecycle.AgentFixed {
		t.Errorf("status = %s, want agent_fixed held by the systemic guard", got)
	}
	env.svc.Outbox().Flush(t.Context(), time.Now())
	cards := env.notif.ownerCards()
	if len(cards) == 0 {
		t.Fatal("no owner card")
	}
	last := cards[len(cards)-1]
	if !slices.ContainsFunc(last.Fields, func(f card.Field) bool {
		return f.Name == "Reporter" && f.Value == "Sam (discord)"
	}) {
		t.Errorf("owner card fields = %+v, want the display name", last.Fields)
	}
}
