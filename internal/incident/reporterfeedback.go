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
	detailsWorks            = "Reporter clicked Works now"
	detailsBroken           = "Reporter clicked Still broken"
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
			return s.handleReporterWorks(ctx, inc, a.UserID)
		case verbBroken:
			return s.handleReporterBroken(ctx, inc, a.UserID)
		default:
			return card.Result{}, fmt.Errorf("%w: verb %s", card.ErrUnknownID, a.Verb)
		}
	}
}

type staleFeedbackVersionError struct{}

func (staleFeedbackVersionError) Error() string {
	return "incident changed before reporter feedback resolved it"
}

func (s *Service) handleReporterWorks(ctx context.Context, inc *db.Incident, userID string) (card.Result, error) {
	snap, err := s.db.GetIncidentSnapshot(ctx, inc.ID)
	if err != nil {
		return card.Result{}, err
	}
	line := msgFeedbackWorksNoted
	resolve := false
	switch snap.Status {
	case lifecycle.Resolved:
		line = msgFeedbackAlreadyFixed
	case lifecycle.AgentFixed, lifecycle.Verifying:
		line, resolve = msgFeedbackWorksDone, true
	case lifecycle.ExecutingPlan:
		line = msgFeedbackPlanRunning
	case lifecycle.None, lifecycle.Open, lifecycle.Reopened, lifecycle.Investigating,
		lifecycle.AwaitingDownload, lifecycle.ManualTestNeeded, lifecycle.Blocked:
	}
	s.recordReporterFeedback(ctx, inc.ID, userID, verbWorks)
	if resolve {
		ev := lifecycle.Event{Kind: lifecycle.OwnerResolve, Version: snap.Version, HasVersion: true}
		_, err = s.applyGuarded(ctx, inc.ID, ev, nil, func(cur lifecycle.Snapshot) error {
			if cur.Version != snap.Version ||
				(cur.Status != lifecycle.AgentFixed && cur.Status != lifecycle.Verifying) {
				return staleFeedbackVersionError{}
			}
			return nil
		})
		if errors.As(err, new(staleFeedbackVersionError)) {
			return card.Result{Line: msgFeedbackWorksNoted}, nil
		}
		if err != nil && !errors.Is(err, ErrAlreadyResolved) {
			return card.Result{}, err
		}
	}
	return card.Result{Line: line}, nil
}

func (s *Service) handleReporterBroken(ctx context.Context, inc *db.Incident, userID string) (card.Result, error) {
	if s.feedbackRecently(ctx, inc.ID, "", verbBroken) {
		return card.Result{Line: msgFeedbackRateLimited}, nil
	}
	s.recordFoldedNote(ctx, inc, userID, detailsBroken)
	s.recordReporterFeedback(ctx, inc.ID, userID, verbBroken)
	_ = s.db.SetIncidentSilent(ctx, inc.ID, false)

	snap, err := s.db.GetIncidentSnapshot(ctx, inc.ID)
	if err != nil {
		return card.Result{}, err
	}
	if lifecycle.IsActive(snap.Status) {
		return card.Result{Line: msgFeedbackStillActive}, nil
	}
	if !s.paused.Load() && (snap.Status == lifecycle.Resolved || snap.Status == lifecycle.AgentFixed) {
		ev := lifecycle.Event{Kind: lifecycle.OwnerRerun, Version: snap.Version, HasVersion: true}
		_, err = s.applyGuarded(ctx, inc.ID, ev, nil, belowSystemicThreshold)
		if err == nil {
			return card.Result{Line: msgFeedbackReopened}, nil
		}
		if !errors.As(err, new(reopenSystemicError)) {
			s.log.WarnContext(ctx, "reopen incident for reporter feedback", "incident", inc.ID, "error", err)
		}
	}
	s.notifyFoldedReport(ctx, inc, &Report{
		Source:     sourceDiscord,
		ReportedBy: s.reporterName(ctx, inc.ID, userID),
		Details:    detailsBroken,
	})
	return card.Result{Line: msgFeedbackHandedOwner}, nil
}

func belowSystemicThreshold(cur lifecycle.Snapshot) error {
	if cur.In.ActiveCount >= SystematicIncidentThreshold {
		return reopenSystemicError{}
	}
	return nil
}

func (s *Service) reporterName(ctx context.Context, id, userID string) string {
	name, err := s.db.ReporterNameByDiscordID(ctx, id, userID)
	if err == nil {
		return name
	}
	if !errors.Is(err, db.ErrNotFound) {
		s.log.WarnContext(ctx, "look up reporter name", "incident", id, "error", err)
	}
	return userID
}

func (s *Service) recordReporterFeedback(ctx context.Context, id, userID, verb string) {
	s.appendReporterEvent(ctx, id, kindReporterFeedback,
		reporterFeedbackPayload{UserID: userID, Verb: verb, At: time.Now().UTC()})
}

func (s *Service) recordFoldedNote(ctx context.Context, inc *db.Incident, userID, details string) {
	s.appendReporterEvent(ctx, inc.ID, kindReporterAddedEvent, db.FoldedReport{
		Reporter:       s.reporterName(ctx, inc.ID, userID),
		Source:         sourceDiscord,
		DiscordUserID:  userID,
		What:           inc.What,
		Title:          inc.Title,
		Details:        details,
		JellyfinItemID: inc.JellyfinItemID,
		At:             time.Now().UTC(),
	})
}

func (s *Service) appendReporterEvent(ctx context.Context, id, kind string, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		s.log.WarnContext(ctx, "encode reporter event", "incident", id, "kind", kind, "error", err)
		return
	}
	ev := &db.Event{IncidentID: id, Kind: kind, Payload: payload}
	if err = s.db.AppendEvents(ctx, ev); err != nil {
		s.log.WarnContext(ctx, "record reporter event", "incident", id, "kind", kind, "error", err)
		return
	}
	s.journal.Publish(ev)
}

func (s *Service) feedbackRecently(ctx context.Context, id, userID, verb string) bool {
	events, err := s.db.EventsByKinds(ctx, id, kindReporterFeedback, "status_changed")
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(-reporterBrokenCooldown)
	for _, ev := range slices.Backward(events) {
		if ev.Kind == "status_changed" {
			var st struct {
				Status lifecycle.State `json:"status"`
			}
			if json.Unmarshal(ev.Payload, &st) == nil &&
				(st.Status == lifecycle.Resolved || st.Status == lifecycle.AgentFixed) {
				return false
			}
			continue
		}
		var p reporterFeedbackPayload
		if json.Unmarshal(ev.Payload, &p) != nil {
			continue
		}
		at := p.At
		if at.IsZero() {
			at = ev.At
		}
		if p.Verb == verb && (userID == "" || p.UserID == userID) && at.After(cutoff) {
			return true
		}
	}
	return false
}

func (s *Service) AutonomousPaused() bool { return s.paused.Load() }
