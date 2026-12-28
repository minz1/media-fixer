package incident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
)

const (
	verbWorks               = "works"
	verbBroken              = "broken"
	kindReporterFeedback    = "reporter_feedback"
	kindReporterAddedEvent  = "reporter_added"
	reporterBrokenCooldown  = 30 * time.Minute
	msgNotIncidentReporter  = "Only reporters of this incident can use these buttons."
	msgIncidentGone         = "This incident no longer exists."
	msgFeedbackWorksDone    = "✅ Glad it's working! Marked resolved."
	msgFeedbackWorksNoted   = "✅ Thanks for confirming! We've noted it's working for you."
	msgFeedbackAlreadyFixed = "✅ Already marked resolved — glad it's working!"
	msgFeedbackPlanRunning  = "✅ Thanks for confirming! We'll finish the running update shortly."
	msgFeedbackRateLimited  = "⏳ Already re-checking this — please wait a bit before retrying."
	msgFeedbackStillActive  = "🔁 We're already working on this — we'll update you here."
	msgFeedbackReopened     = "🔁 Sorry it's still broken — taking another look now!"
	msgFeedbackHandedOwner  = "🔁 Noted — handed to the owner to take a look."
)

type reporterFeedbackPayload struct {
	UserID string    `json:"user_id"`
	Verb   string    `json:"verb"`
	At     time.Time `json:"at"`
}

func reporterFeedbackButtons(incidentID string) []card.Button {
	var out []card.Button
	if id, ok := card.Encode(card.Action{Kind: card.KindReporter, Verb: verbWorks, Args: []string{incidentID}}); ok {
		out = append(out, card.Button{Label: "Works now", Style: card.Primary, ID: id})
	}
	if id, ok := card.Encode(card.Action{Kind: card.KindReporter, Verb: verbBroken, Args: []string{incidentID}}); ok {
		out = append(out, card.Button{Label: "Still broken", Style: card.Secondary, ID: id})
	}
	return out
}

func (s *Service) ReporterFeedbackHandler() card.Handler {
	return func(ctx context.Context, a card.Action) (card.Result, error) {
		if len(a.Args) < 1 || a.UserID == "" {
			return card.Result{}, fmt.Errorf("%w: %s %v", card.ErrUnknownID, a.Verb, a.Args)
		}
		id := a.Args[0]
		inc, err := s.db.GetIncident(ctx, id)
		if errors.Is(err, db.ErrNotFound) {
			return card.Result{Line: msgIncidentGone}, nil
		}
		if err != nil {
			return card.Result{}, err
		}
		reporters, err := s.db.ListDiscordReporterIDs(ctx, id)
		if err != nil {
			return card.Result{}, err
		}
		if !slices.Contains(reporters, a.UserID) {
			return card.Result{Line: msgNotIncidentReporter}, nil
		}
		switch a.Verb {
		case verbWorks:
			return s.handleReporterWorks(ctx, id, a.UserID)
		case verbBroken:
			return s.handleReporterBroken(ctx, inc, a.UserID)
		default:
			return card.Result{}, fmt.Errorf("%w: verb %s", card.ErrUnknownID, a.Verb)
		}
	}
}

func (s *Service) handleReporterWorks(ctx context.Context, id, userID string) (card.Result, error) {
	s.recordReporterFeedback(ctx, id, userID, verbWorks)
	snap, err := s.db.GetIncidentSnapshot(ctx, id)
	if err != nil {
		return card.Result{}, err
	}
	switch snap.Status {
	case lifecycle.Resolved:
		return card.Result{Line: msgFeedbackAlreadyFixed}, nil
	case lifecycle.ExecutingPlan:
		return card.Result{Line: msgFeedbackPlanRunning}, nil
	case lifecycle.AgentFixed, lifecycle.Verifying:
		if err = s.Resolve(ctx, id, Version{N: snap.Version, Set: true}); err != nil &&
			!errors.Is(err, ErrAlreadyResolved) {
			return card.Result{}, err
		}
		return card.Result{Line: msgFeedbackWorksDone}, nil
	case lifecycle.None, lifecycle.Open, lifecycle.Reopened, lifecycle.Investigating,
		lifecycle.AwaitingDownload, lifecycle.ManualTestNeeded, lifecycle.Blocked:
		return card.Result{Line: msgFeedbackWorksNoted}, nil
	}
	return card.Result{Line: msgFeedbackWorksNoted}, nil
}

func (s *Service) handleReporterBroken(ctx context.Context, inc *db.Incident, userID string) (card.Result, error) {
	if s.brokenFeedbackRecently(ctx, inc.ID) {
		return card.Result{Line: msgFeedbackRateLimited}, nil
	}
	s.recordReporterFeedback(ctx, inc.ID, userID, verbBroken)
	s.recordBrokenFoldedNote(ctx, inc, userID)
	_ = s.db.SetIncidentSilent(ctx, inc.ID, false)

	snap, err := s.db.GetIncidentSnapshot(ctx, inc.ID)
	if err != nil {
		return card.Result{}, err
	}
	if lifecycle.IsActive(snap.Status) {
		return card.Result{Line: msgFeedbackStillActive}, nil
	}
	if !s.paused.Load() {
		if open, cerr := s.db.CountOpenIncidents(ctx); cerr == nil && open < SystematicIncidentThreshold {
			if _, rerr := s.apply(
				ctx,
				inc.ID,
				lifecycle.Event{Kind: lifecycle.OwnerRerun, Version: snap.Version, HasVersion: true},
				nil,
			); rerr == nil {
				return card.Result{Line: msgFeedbackReopened}, nil
			}
		}
	}
	s.notifyFoldedReport(ctx, inc, &Report{
		Source:     sourceDiscord,
		ReportedBy: userID,
		Details:    "Reporter clicked Still broken",
	})
	return card.Result{Line: msgFeedbackHandedOwner}, nil
}

func (s *Service) recordReporterFeedback(ctx context.Context, id, userID, verb string) {
	payload, err := json.Marshal(reporterFeedbackPayload{UserID: userID, Verb: verb, At: time.Now().UTC()})
	if err != nil {
		return
	}
	if err = s.db.AppendEvents(ctx, &db.Event{
		IncidentID: id,
		Kind:       kindReporterFeedback,
		Payload:    payload,
	}); err != nil {
		s.log.WarnContext(ctx, "record reporter feedback", "incident", id, "verb", verb, "error", err)
	}
}

func (s *Service) recordBrokenFoldedNote(ctx context.Context, inc *db.Incident, userID string) {
	payload, err := json.Marshal(db.FoldedReport{
		Reporter:       userID,
		Source:         sourceDiscord,
		DiscordUserID:  userID,
		What:           inc.What,
		Title:          inc.Title,
		Details:        "Reporter clicked Still broken",
		JellyfinItemID: inc.JellyfinItemID,
		At:             time.Now().UTC(),
	})
	if err != nil {
		return
	}
	if err = s.db.AppendEvents(ctx, &db.Event{
		IncidentID: inc.ID,
		Kind:       kindReporterAddedEvent,
		Payload:    payload,
	}); err != nil {
		s.log.WarnContext(ctx, "record broken folded note", "incident", inc.ID, "error", err)
	}
}

func (s *Service) brokenFeedbackRecently(ctx context.Context, id string) bool {
	events, err := s.db.EventsByKinds(ctx, id, kindReporterFeedback)
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(-reporterBrokenCooldown)
	for _, ev := range slices.Backward(events) {
		var p reporterFeedbackPayload
		if json.Unmarshal(ev.Payload, &p) != nil {
			continue
		}
		at := p.At
		if at.IsZero() {
			at = ev.At
		}
		if p.Verb == verbBroken && at.After(cutoff) {
			return true
		}
	}
	return false
}

func (s *Service) AutonomousPaused() bool { return s.paused.Load() }
