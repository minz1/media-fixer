package stuckqueue

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/minz1/mediafixer/internal/card"
)

const (
	verbPropose        = "propose"
	verbImportMap      = "importmap"
	verbFindGrab       = "findgrab"
	verbGrabTop        = "grabtop"
	proposalTTL        = 5 * time.Minute
	maxPendingConfirms = 64
)

type DiscordProposal struct {
	Summary string
	Confirm func(ctx context.Context) (string, error)
}

type DiscordHelper interface {
	ProposeDiscordImport(ctx context.Context, app App, downloadID, targetsFP string) (DiscordProposal, error)
	FindDiscordGrab(ctx context.Context, app App, downloadID, targetsFP string) (DiscordProposal, error)
}

type pendingConfirm struct {
	fn        func(ctx context.Context) (string, error)
	expiresAt time.Time
}

func (s *Scheduler) SetDiscordHelper(h DiscordHelper) {
	s.mu.Lock()
	s.helper = h
	s.mu.Unlock()
	s.r.hasHelper.Store(h != nil)
}

func (s *Scheduler) discordHelper() DiscordHelper {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.helper
}

func (s *Scheduler) storePending(key string, fn func(ctx context.Context) (string, error)) {
	now := s.r.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = map[string]pendingConfirm{}
	}
	for k, v := range s.pending {
		if now.After(v.expiresAt) {
			delete(s.pending, k)
		}
	}
	if len(s.pending) >= maxPendingConfirms {
		clear(s.pending)
	}
	s.pending[key] = pendingConfirm{fn: fn, expiresAt: now.Add(proposalTTL)}
}

func (s *Scheduler) takePending(key string) (func(ctx context.Context) (string, error), bool) {
	now := s.r.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[key]
	if !ok {
		return nil, false
	}
	delete(s.pending, key)
	if now.After(p.expiresAt) {
		return nil, false
	}
	return p.fn, true
}

func appendHelperButtons(out []card.Button, key Key, fp string, actions []Action, withHelper bool) []card.Button {
	if !withHelper || len(actions) == 0 {
		return out
	}
	args := []string{appCode(key.App), key.DownloadID, fp}
	if !slices.Contains(actions, ActionImport) {
		if id, ok := card.Encode(card.Action{Kind: cardKind, Verb: verbPropose, Args: args}); ok {
			out = append(out, card.Button{Label: "Propose", Style: card.Primary, ID: id})
		}
	}
	if slices.Contains(actions, ActionRegrab) || slices.Contains(actions, ActionRemove) {
		if id, ok := card.Encode(card.Action{Kind: cardKind, Verb: verbFindGrab, Args: args}); ok {
			out = append(out, card.Button{Label: "Find & Grab", Style: card.Secondary, ID: id})
		}
	}
	return out
}

func (s *Scheduler) handleHelperVerb(
	ctx context.Context, verb string, app App, downloadID, fp string,
) (card.Result, bool) {
	switch verb {
	case verbPropose, verbFindGrab:
		return s.runHelperPrepare(ctx, verb, app, downloadID, fp), true
	case verbImportMap, verbGrabTop:
		return s.runHelperConfirm(ctx, verb, app, downloadID, fp), true
	default:
		return card.Result{}, false
	}
}

func (s *Scheduler) runHelperPrepare(
	ctx context.Context, verb string, app App, downloadID, fp string,
) card.Result {
	h := s.discordHelper()
	if h == nil {
		return card.Result{Line: refusedLine + "monitoring helper is not available"}
	}
	var prop DiscordProposal
	var err error
	confirmVerb, confirmLabel := verbImportMap, "Confirm import"
	if verb == verbPropose {
		prop, err = h.ProposeDiscordImport(ctx, app, downloadID, fp)
	} else {
		confirmVerb, confirmLabel = verbGrabTop, "Confirm grab"
		prop, err = h.FindDiscordGrab(ctx, app, downloadID, fp)
	}
	if err != nil {
		return card.Result{Line: refusedLine + err.Error()}
	}
	confirmKey := fmt.Sprintf("%s:%s:%s:%s", confirmVerb, appCode(app), downloadID, fp)
	s.storePending(confirmKey, prop.Confirm)
	id, ok := card.Encode(card.Action{
		Kind: cardKind, Verb: confirmVerb, Args: []string{appCode(app), downloadID, fp},
	})
	if !ok {
		return card.Result{Line: prop.Summary}
	}
	return card.Result{
		Line:    prop.Summary,
		Confirm: []card.Button{{Label: confirmLabel, Style: card.Danger, ID: id}},
	}
}

func (s *Scheduler) runHelperConfirm(
	ctx context.Context, verb string, app App, downloadID, fp string,
) card.Result {
	confirmKey := fmt.Sprintf("%s:%s:%s:%s", verb, appCode(app), downloadID, fp)
	fn, ok := s.takePending(confirmKey)
	if !ok {
		return card.Result{Line: refusedLine + "confirmation expired; press the button again"}
	}
	notice, err := fn(ctx)
	if err != nil {
		return card.Result{Line: refusedLine + err.Error()}
	}
	s.refresh(card.StuckSubject(appCode(app), downloadID))
	return card.Result{Line: notice}
}
