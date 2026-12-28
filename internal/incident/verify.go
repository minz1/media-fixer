package incident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
)

type Observer interface {
	VerifyResolved(ctx context.Context, itemID, title string, pre *agent.FixSignature) bool
	VerifySubtitle(ctx context.Context, itemID, lang string) bool
	ScanRunning(ctx context.Context) bool
	CheckPendingOutcome(ctx context.Context, po *db.PendingOutcome) (*agent.PendingOutcomeObservation, error)
}

type resyncVerifier interface {
	VerifyResync(ctx context.Context, check agent.ResyncCheck) agent.ResyncProbeResult
}

func (s *Service) observer() Observer {
	if s.agent == nil {
		return nil
	}
	return s.agent
}

func (s *Service) runVerification(ctx context.Context, inc *db.Incident, gen int64, result *agent.DiagnosticResult) {
	itemID := inc.JellyfinItemID
	if itemID == "" {
		itemID = result.VerifyItemID
	}
	spec := lifecycle.VerifySpec{
		Kind: lifecycle.VerifyGeneric, ItemID: itemID, Action: result.PrimaryAction, ETAMinutes: result.UserETAMinutes,
	}
	if services, infra := agent.InfraVerification(inc, result); infra {
		spec.Kind, spec.Services = lifecycle.VerifyInfra, services
	}
	switch inc.What {
	case agent.WhatStuckRead:
		spec.Kind = lifecycle.VerifyStuckRead
	case agent.WhatSubtitles:
		if result.SubtitleItemID == "" {
			s.surfaceToOwner(ctx, inc, gen, result, " (no episode and language to verify the subtitle fix on)")
			return
		}
		spec.Kind = lifecycle.VerifySubtitles
		spec.Language = agent.SubtitleLanguage(result.VerifySubtitleLanguage)
		spec.SubtitleItemID = result.SubtitleItemID
		if r := result.SubtitleResync; r != nil && r.Submitted && !r.Synced && r.Target != "" && r.Path != "" {
			spec.Kind = lifecycle.VerifySubtitleResync
			spec.Resync = &lifecycle.ResyncVerify{
				TargetKey: r.Target,
				Path:      r.Path,
				Baseline:  r.Baseline,
				Movie:     r.Movie,
				SeriesID:  r.SeriesID,
				EpisodeID: r.EpisodeID,
				MovieID:   r.MovieID,
			}
		}
	}
	if result.PreFix != nil {
		spec.PreFix, _ = json.Marshal(result.PreFix)
	}
	ev := lifecycle.Event{Kind: lifecycle.RunFinished, Gen: gen, Outcome: lifecycle.Outcome{
		Kind: lifecycle.OutcomeVerify, Spec: spec, After: time.Duration(result.Outcome.AfterSeconds) * time.Second,
	}}
	s.applyOutcome(ctx, inc.ID, ev)
}

const (
	outcomeWriteTries = 3
	outcomeWriteGap   = time.Second
)

func (s *Service) applyOutcome(ctx context.Context, id string, ev lifecycle.Event) {
	if ctx.Err() != nil {
		s.log.InfoContext(
			ctx,
			"run outcome dropped, the run was stopped",
			"incident",
			id,
			"outcome",
			string(ev.Outcome.Kind),
		)
		return
	}
	var err error
	for try := 1; try <= outcomeWriteTries; try++ {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptWriteTimeout)
		_, err = s.applyFn(wctx, id, ev, nil)
		cancel()
		if err == nil || errors.Is(err, lifecycle.ErrStale) || errors.Is(err, lifecycle.ErrUnclaimed) {
			break
		}
		if try < outcomeWriteTries {
			s.log.WarnContext(ctx, "apply run outcome failed, retrying", "incident", id, "try", try, "error", err)
			time.Sleep(time.Duration(try) * outcomeWriteGap)
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, lifecycle.ErrStale), errors.Is(err, lifecycle.ErrUnclaimed):
		s.log.InfoContext(ctx, "run outcome not applied, incident already moved on",
			"incident", id, "outcome", string(ev.Outcome.Kind), "error", err)
	default:
		s.log.ErrorContext(ctx, "apply run outcome", "incident", id, "outcome", string(ev.Outcome.Kind), "error", err)
	}
}

func (s *Service) runCheck(ctx context.Context, id string, gen int64, seq int, kind lifecycle.CheckKind) {
	switch kind {
	case lifecycle.CheckVerify:
		s.verifyCheck(ctx, id, gen, seq)
	case lifecycle.CheckDownload:
		s.downloadCheck(ctx, id, gen, seq)
	}
}

func (s *Service) checkTarget(ctx context.Context, id string, gen int64, want lifecycle.State) (
	lifecycle.Snapshot, *db.Incident, bool,
) {
	snap, err := s.db.GetIncidentSnapshot(ctx, id)
	if err != nil {
		s.log.ErrorContext(ctx, "check: load incident", "incident", id, "error", err)
		return snap, nil, false
	}
	if snap.Generation != gen || snap.Status != want {
		s.log.InfoContext(ctx, "check stale, incident moved on", "incident", id, "gen", gen,
			"current", snap.Generation, "status", string(snap.Status))
		return snap, nil, false
	}
	inc, err := s.db.GetIncident(ctx, id)
	if err != nil {
		s.log.ErrorContext(ctx, "check: load incident", "incident", id, "error", err)
		return snap, nil, false
	}
	return snap, inc, true
}

func (s *Service) verifyCheck(ctx context.Context, id string, gen int64, seq int) {
	snap, inc, ok := s.checkTarget(ctx, id, gen, lifecycle.Verifying)
	if !ok || snap.Verify == nil {
		return
	}
	res, scan, resyncProbe := s.observeVerify(ctx, inc, snap)
	noticeInc, finding := applyResyncProbeToFinding(inc, resyncProbe)
	ev := lifecycle.Event{
		Kind:    lifecycle.VerifyObserved,
		Gen:     gen,
		Seq:     seq,
		Verify:  res,
		Scan:    scan,
		Finding: finding,
		Notice:  s.notVerified(noticeInc),
	}
	if _, err := s.apply(ctx, id, ev, nil); err != nil {
		s.logCheckErr(ctx, id, err)
	}
}

func applyResyncProbeToFinding(inc *db.Incident, probe *agent.ResyncProbeResult) (*db.Incident, *lifecycle.Finding) {
	if probe == nil {
		return inc, nil
	}
	result, ok := agent.ParseDiagnosticResult(inc.Finding)
	if !ok || result == nil {
		return inc, nil
	}
	if result.SubtitleResync == nil {
		result.SubtitleResync = &agent.BazarrResyncResult{}
	}
	result.SubtitleResync.Synced = probe.Synced
	if probe.Status == agent.ResyncFixed {
		result.SubtitleResync.Submitted = true
	}
	if probe.Offset != "" {
		result.SubtitleResync.Offset = probe.Offset
	}
	if probe.Summary != "" {
		result.SubtitleResync.Summary = probe.Summary
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return inc, nil
	}
	copied := *inc
	copied.Finding = result
	return &copied, &lifecycle.Finding{EscalateAction: result.EscalateAction, JSON: raw}
}

func (s *Service) logCheckErr(ctx context.Context, id string, err error) {
	if errors.Is(err, lifecycle.ErrStale) {
		s.log.InfoContext(ctx, "check stale, incident moved on", "incident", id)
		return
	}
	if ctx.Err() != nil {
		s.log.InfoContext(ctx, "check result dropped, the check was stopped", "incident", id, "error", err)
		return
	}
	s.log.ErrorContext(ctx, "apply check result", "incident", id, "error", err)
}

func (s *Service) observeVerify(ctx context.Context, inc *db.Incident, snap lifecycle.Snapshot) (
	lifecycle.VerifyResult, bool, *agent.ResyncProbeResult,
) {
	spec := snap.Verify.Spec
	if spec.Kind == lifecycle.VerifyStuckRead {
		if s.stuckRead == nil {
			return lifecycle.VerifyUnknown, false, nil
		}
		switch s.stuckRead.Clear(inc.Title) {
		case ReadClear:
			return lifecycle.VerifyFixed, false, nil
		case ReadStuck:
			return lifecycle.VerifyNotYet, false, nil
		case ReadUnknown:
			return lifecycle.VerifyUnknown, false, nil
		}
		return lifecycle.VerifyUnknown, false, nil
	}
	obs := s.observer()
	if obs == nil {
		return lifecycle.VerifyUnknown, false, nil
	}
	if spec.Kind == lifecycle.VerifyInfra {
		return verifyInfra(ctx, obs, spec.Services), false, nil
	}
	if spec.Kind == lifecycle.VerifySubtitleResync {
		return s.observeResyncVerify(ctx, spec, obs)
	}
	if spec.Kind == lifecycle.VerifySubtitles {
		if obs.VerifySubtitle(ctx, spec.SubtitleItemID, agent.SubtitleLanguage(spec.Language)) {
			return lifecycle.VerifyFixed, false, nil
		}
		if snap.Verify.ChecksLeft > 1 {
			return lifecycle.VerifyNotYet, false, nil
		}
		return lifecycle.VerifyNotYet, obs.ScanRunning(ctx), nil
	}
	var pre *agent.FixSignature
	if len(spec.PreFix) > 0 {
		_ = json.Unmarshal(spec.PreFix, &pre)
	}
	if obs.VerifyResolved(ctx, spec.ItemID, inc.Title, pre) {
		return lifecycle.VerifyFixed, false, nil
	}
	if snap.Verify.ChecksLeft > 1 {
		return lifecycle.VerifyNotYet, false, nil
	}
	return lifecycle.VerifyNotYet, obs.ScanRunning(ctx), nil
}

func (s *Service) observeResyncVerify(
	ctx context.Context, spec lifecycle.VerifySpec, obs Observer,
) (lifecycle.VerifyResult, bool, *agent.ResyncProbeResult) {
	if spec.Resync == nil {
		return lifecycle.VerifyUnknown, false, &agent.ResyncProbeResult{
			Status:  agent.ResyncUnknown,
			Summary: "Subtitle resync verification details are missing",
		}
	}
	rv, ok := obs.(resyncVerifier)
	if !ok {
		return lifecycle.VerifyUnknown, false, &agent.ResyncProbeResult{
			Status:  agent.ResyncUnknown,
			Summary: "Subtitle resync verification is unavailable",
		}
	}
	probe := rv.VerifyResync(ctx, agent.ResyncCheck{
		Target: client.BazarrTarget{
			Movie:     spec.Resync.Movie,
			SeriesID:  spec.Resync.SeriesID,
			EpisodeID: spec.Resync.EpisodeID,
			MovieID:   spec.Resync.MovieID,
		},
		Path:     spec.Resync.Path,
		Baseline: spec.Resync.Baseline,
		ItemID:   spec.SubtitleItemID,
		Language: spec.Language,
	})
	switch probe.Status {
	case agent.ResyncFixed:
		return lifecycle.VerifyFixed, false, &probe
	case agent.ResyncNotYet:
		return lifecycle.VerifyNotYet, false, &probe
	case agent.ResyncUnknown:
		return lifecycle.VerifyUnknown, false, &probe
	}
	return lifecycle.VerifyUnknown, false, &probe
}

func (s *Service) WakeBazarrResync(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	incs, err := s.db.FindByStatus(ctx, lifecycle.Verifying)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, inc := range incs {
		snap, loadErr := s.db.GetIncidentSnapshot(ctx, inc.ID)
		if loadErr != nil {
			s.log.ErrorContext(ctx, "wake bazarr resync: load incident", "incident", inc.ID, "error", loadErr)
			continue
		}
		if snap.Verify == nil || snap.Verify.Spec.Kind != lifecycle.VerifySubtitleResync ||
			snap.Verify.Spec.Resync == nil || snap.Verify.Spec.Resync.TargetKey != key {
			continue
		}
		s.scheduleCheckEarlier(inc.ID, lifecycle.Effect{
			Kind:  lifecycle.ScheduleCheck,
			Gen:   snap.Generation,
			Seq:   snap.CheckSeq(),
			At:    now,
			Check: lifecycle.CheckVerify,
		})
	}
	return nil
}

func (s *Service) ArmStuckReadClear(ctx context.Context, title string) error {
	incs, err := s.db.FindByStatus(ctx, lifecycle.Verifying)
	if err != nil {
		return err
	}
	now := time.Now()
	floor := s.minutes(stuckReadVerifyFloorMinutes)
	for _, inc := range incs {
		if inc.Title != title {
			continue
		}
		snap, loadErr := s.db.GetIncidentSnapshot(ctx, inc.ID)
		if loadErr != nil {
			s.log.ErrorContext(ctx, "arm stuck-read clear: load incident", "incident", inc.ID, "error", loadErr)
			continue
		}
		if snap.Verify == nil || snap.Verify.Spec.Kind != lifecycle.VerifyStuckRead ||
			snap.Verify.Spec.VerifyEnteredAt.IsZero() {
			continue
		}
		at := snap.Verify.Spec.VerifyEnteredAt.Add(floor)
		if at.Before(now) {
			at = now
		}
		s.scheduleCheckEarlier(inc.ID, lifecycle.Effect{
			Kind:  lifecycle.ScheduleCheck,
			Gen:   snap.Generation,
			Seq:   snap.CheckSeq(),
			At:    at,
			Check: lifecycle.CheckVerify,
		})
	}
	return nil
}

func (s *Service) ArmScanSettled(ctx context.Context, ended time.Time) error {
	incs, err := s.db.FindByStatus(ctx, lifecycle.Verifying)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, inc := range incs {
		snap, loadErr := s.db.GetIncidentSnapshot(ctx, inc.ID)
		if loadErr != nil {
			s.log.ErrorContext(ctx, "arm scan settled: load incident", "incident", inc.ID, "error", loadErr)
			continue
		}
		if snap.Verify == nil || snap.Verify.Spec.Kind != lifecycle.VerifyGeneric || !snap.Verify.Spec.ETANoted {
			continue
		}
		s.scheduleCheckEarlier(inc.ID, lifecycle.Effect{
			Kind:  lifecycle.ScheduleCheck,
			Gen:   snap.Generation,
			Seq:   snap.CheckSeq(),
			At:    now,
			Check: lifecycle.CheckVerify,
		})
	}
	return s.settleScan(ctx, ended)
}

const scanAction = "jellyfin_library_scan"

func (s *Service) settleScan(ctx context.Context, ended time.Time) error {
	if s.journal == nil {
		return nil
	}
	d, err := s.journal.LastDisruption(ctx)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if d.Action != scanAction || !ended.After(d.At) {
		return nil
	}
	if _, settled := s.journal.DisruptionSettledAt(ctx, d.CallID); settled {
		return nil
	}
	return s.journal.SettleDisruption(ctx, *d)
}

func (s *Service) notVerified(inc *db.Incident) lifecycle.Notice {
	fields := []card.Field{}
	if result, ok := agent.ParseDiagnosticResult(inc.Finding); ok {
		fields = withSubtitleSearch(inc, result,
			card.Field{Name: fieldRootCause, Value: result.RootCause},
			card.Field{Name: fieldAction, Value: agent.EscalationSummary(result)},
			card.Field{Name: fieldReason, Value: result.PrimaryReason})
	}
	return noticeOf(ownerCard(inc, card.Warn, fmt.Sprintf(
		"🔍 Incident **%s** (#%s) needs your attention (autonomous fix applied but could not be verified).",
		inc.Title, inc.ShortID()), "", fields...))
}
