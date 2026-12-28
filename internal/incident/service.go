package incident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/google/uuid"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/opexec"
	"github.com/minz1/mendarr/internal/outbox"
)

const SystematicIncidentThreshold = 5

// Service manages incident lifecycle and orchestrates agent runs.
type Service struct {
	db          *db.DB
	journal     *journal.Journal
	agent       AgentRunner
	exec        *opexec.Executor
	control     *agent.ControlReviewer
	notif       Notifier
	seerr       SeerrIssues
	outbox      *outbox.Dispatcher
	stuckRead   StuckReadChecker
	health      HealthProvider
	log         *slog.Logger
	runs        *runManager
	work        *workers
	llmHealth   *agent.LLMHealth
	seedTimeout time.Duration
	unit        atomic.Int64
	timersWarn  atomic.Bool
	lockAlertAt atomic.Int64
	paused      atomic.Bool
	pauseMu     sync.Mutex
	wake        chan struct{}

	beforePlanLost func(id string)
	applyFn        func(context.Context, string, lifecycle.Event, eventsFor) (db.Applied, error)

	seerrAlertMu sync.Mutex
	seerrAlertAt time.Time

	progressTimersMu sync.Mutex
	progressTimers   map[string]*time.Timer
}

type SeerrIssues interface {
	Comment(ctx context.Context, issueID, message string) error
	Resolve(ctx context.Context, issueID string) error
}

// Notifier is implemented by the Discord bot to send DMs.
type Notifier interface {
	NotifyOwner(ctx context.Context, c card.Card) error
	NotifyUser(ctx context.Context, userID string, c card.Card) error
}

// NewService wires up the incident service. base is the process-lifetime context
// (e.g. from signal.NotifyContext); all background agent runs derive from it, so
// shutdown cancels them.
func NewService(
	base context.Context,
	database *db.DB,
	jrnl *journal.Journal,
	ag AgentRunner,
	control *agent.ControlReviewer,
	_ *agent.Summarizer,
	notif Notifier,
	log *slog.Logger,
) *Service {
	work := newWorkers(base)
	s := &Service{
		db:      database,
		journal: jrnl,
		agent:   ag,
		exec:    &opexec.Executor{Store: database},
		control: control,
		notif:   notif,
		log:     log,
		runs:    newRunManager(work.base),
		wake:    make(chan struct{}, 1),
		work:    work,
	}
	s.applyFn = s.apply
	s.outbox = outbox.New(database, outboxSender{s}, log)
	s.outbox.OnFailed(s.outboxFailed)
	s.llmHealth = agent.NewLLMHealth(s.NotifyLLMAlert, log)
	s.runs.wake = s.wakeReconciler
	s.progressTimers = make(map[string]*time.Timer)
	if paused, err := database.IsAutonomousPaused(base); err == nil {
		s.paused.Store(paused)
	}
	return s
}

func (s *Service) Stop() {
	s.work.stop()
	s.stopReporterNotes()
}

func (s *Service) Shutdown(ctx context.Context) error {
	s.Stop()
	if names := s.work.wait(ctx); len(names) > 0 {
		return fmt.Errorf("%w: %s", ErrShutdownTimeout, strings.Join(names, ", "))
	}
	return nil
}

func (s *Service) minutes(n int) time.Duration {
	unit := time.Duration(s.unit.Load())
	if unit <= 0 {
		unit = time.Minute
	}
	return time.Duration(n) * unit
}

func (s *Service) timers(ctx context.Context) Timers {
	t, err := LoadTimers(ctx, s.db)
	switch {
	case err == nil:
		s.timersWarn.Store(false)
	case ctx.Err() == nil && !s.timersWarn.Swap(true):
		s.log.WarnContext(ctx, "incident timers unreadable, using defaults", "error", err)
	}
	return t
}

func (s *Service) SetSeerr(seerr SeerrIssues) {
	s.seerr = seerr
}

type ReadState int

const (
	ReadUnknown ReadState = iota
	ReadStuck
	ReadClear
)

type StuckReadChecker interface{ Clear(title string) ReadState }

const stuckReadVerifyFloorMinutes = 3

func (s *Service) SetStuckRead(c StuckReadChecker) {
	s.stuckRead = c
}

func (s *Service) startRun(
	ctx context.Context,
	tok *runToken,
	inc *db.Incident,
	gen int64,
	buildSeed func(context.Context) []openai.ChatCompletionMessage,
) {
	started := s.work.goNamed("run:"+inc.ShortID(), func(context.Context) {
		defer s.runs.end(inc.ID, tok)
		if s.holdForDependency(ctx, inc, gen) {
			return
		}
		s.syncRunHealth(ctx, inc.ID, gen)
		t := s.timers(ctx)
		s.runs.setStaleFloor(tok, t.RetryFirstMinutes+t.RetrySecondMinutes+staleMargin)
		seedTimeout := s.seedTimeout
		if seedTimeout == 0 {
			seedTimeout = s.minutes(t.StaleRunMinutes)
		}
		seedCtx, cancel := context.WithTimeout(ctx, seedTimeout)
		seed := buildSeed(seedCtx)
		cancel()
		s.runAgent(ctx, inc, seed, t, s.gateFor(ctx, inc.ID, gen))
	})
	if !started {
		s.runs.end(inc.ID, tok)
		s.log.InfoContext(ctx, "run not started, shutting down", "incident", inc.ID)
	}
}

// Report is the normalised form of an incoming issue report from any source.
type Report struct {
	Source            string // "discord" | "seerr"
	ReportedBy        string
	ReporterDiscordID string // empty for non-Discord sources
	SeerrIssueID      string
	What              string // "cant_play" | "buffering" | "subtitles" | "audio" | "login_failed" | "missing_media" | "other"
	Title             string
	JellyfinItemID    string
	Details           string
	Media             *db.MediaInfo
}

// Handle processes a new report: deduplicates, creates/updates the incident,
// and starts the agent in the background if this is a new incident.
func (s *Service) Handle(ctx context.Context, r *Report) (*db.Incident, error) {
	inc, _, err := s.HandleReport(ctx, r)
	return inc, err
}

func newIncident(id string, r *Report) *db.NewIncident {
	return &db.NewIncident{
		ID:                id,
		Source:            r.Source,
		ReportedBy:        r.ReportedBy,
		ReporterDiscordID: r.ReporterDiscordID,
		SeerrIssueID:      r.SeerrIssueID,
		What:              r.What,
		Title:             r.Title,
		JellyfinItemID:    r.JellyfinItemID,
		Details:           r.Details,
		Media:             r.Media,
	}
}

func (s *Service) HandleSeerrReopen(ctx context.Context, r *Report) (*db.Incident, error) {
	if err := s.db.CancelPendingSeerrResolve(ctx, r.SeerrIssueID); err != nil {
		s.log.WarnContext(ctx, "cancel pending seerr resolve", "issue", r.SeerrIssueID, "error", err)
	}
	id, err := s.db.FindIncidentIDBySeerrIssue(ctx, r.SeerrIssueID)
	if errors.Is(err, db.ErrNotFound) {
		return s.Handle(ctx, r)
	}
	if err != nil {
		return nil, fmt.Errorf("find incident for seerr issue: %w", err)
	}
	a, err := s.foldIntoLinked(ctx, id, r)
	if err != nil {
		return nil, fmt.Errorf("record reopened report: %w", err)
	}
	inc, err := s.db.GetIncident(ctx, id)
	if err != nil {
		return nil, err
	}
	if status := a.Snap.Status; status == lifecycle.Resolved || status == lifecycle.AgentFixed {
		s.reopenLinked(ctx, inc, a.Snap.Version, r)
	} else if status == lifecycle.ManualTestNeeded {
		s.onMergedIntoWaiting(ctx, inc, a, r)
	}
	return s.db.GetIncident(ctx, id)
}

func (s *Service) foldIntoLinked(ctx context.Context, id string, r *Report) (db.Applied, error) {
	release := s.runs.reserve(id)
	defer release()
	nr := newIncident(id, r)
	render, unclaim := s.render(s.timers(ctx), r.SeerrIssueID, false)
	nr.Render = render
	a, err := s.db.MergeReport(ctx, id, nr)
	if err != nil {
		unclaim()
		return db.Applied{}, err
	}
	_ = s.db.SetIncidentSilent(ctx, id, false)
	s.afterCommit(ctx, a)
	return a, nil
}

type reopenSystemicError struct{}

func (reopenSystemicError) Error() string {
	return "reopen held back: systemic incident threshold reached"
}

func (s *Service) reopenLinked(ctx context.Context, inc *db.Incident, version int64, r *Report) {
	ev := lifecycle.Event{Kind: lifecycle.OwnerRerun, Version: version, HasVersion: true}
	_, err := s.applyGuarded(ctx, inc.ID, ev, nil, func(cur lifecycle.Snapshot) error {
		if cur.In.ActiveCount >= SystematicIncidentThreshold {
			return reopenSystemicError{}
		}
		return nil
	})
	if err == nil {
		s.log.InfoContext(ctx, "reopened incident for reopened seerr issue",
			"incident", inc.ID, "issue", r.SeerrIssueID)
		return
	}
	if !errors.As(err, new(reopenSystemicError)) {
		s.log.WarnContext(ctx, "reopen incident for seerr issue", "incident", inc.ID, "error", err)
	}
	s.notifyFoldedReport(ctx, inc, r)
}

func (s *Service) HandleReport(ctx context.Context, r *Report) (*db.Incident, bool, error) {
	nr := newIncident(uuid.New().String(), r)
	release := s.runs.reserve(nr.ID)
	defer release()
	t := s.timers(ctx)
	var unclaim func()
	nr.Render, unclaim = s.render(t, r.SeerrIssueID, false)
	a, err := s.db.CreateFromReport(ctx, nr, s.decide(lifecycle.Event{Kind: lifecycle.Reported}, s.limits(t), nil, nil))
	if err != nil {
		unclaim()
		return nil, false, fmt.Errorf("record report: %w", err)
	}
	if a.Merged {
		_ = s.db.SetIncidentSilent(ctx, a.Snap.ID, false)
		s.log.InfoContext(ctx, "duplicate report collapsed", "incident", a.Snap.ID, "reporter", r.ReportedBy)
	} else if a.Snap.Status != lifecycle.Blocked {
		s.lockAlertAt.Store(0)
	}
	if !a.Merged {
		s.recordIntakeHealth(ctx, a.Snap.ID)
	}
	s.afterCommit(ctx, a)
	inc, err := s.db.GetIncident(ctx, a.Snap.ID)
	if err == nil && a.Merged && a.Snap.Status == lifecycle.ManualTestNeeded {
		s.onMergedIntoWaiting(ctx, inc, a, r)
		if fresh, ferr := s.db.GetIncident(ctx, a.Snap.ID); ferr == nil {
			inc = fresh
		}
	}
	return inc, a.Merged, err
}

const foldedRerunCooldown = time.Hour

func (s *Service) onMergedIntoWaiting(ctx context.Context, inc *db.Incident, a db.Applied, r *Report) {
	if !s.paused.Load() && time.Since(a.MergedUpdatedAt) > foldedRerunCooldown {
		if open, err := s.db.CountOpenIncidents(ctx); err == nil && open < SystematicIncidentThreshold {
			if _, err = s.apply(
				ctx,
				a.Snap.ID,
				lifecycle.Event{Kind: lifecycle.OwnerRerun, Version: a.Snap.Version, HasVersion: true},
				nil,
			); err == nil {
				s.log.InfoContext(ctx, "reopened waiting incident on new report",
					"incident", a.Snap.ID, "reporter", r.ReportedBy)
				return
			}
		}
	}
	s.notifyFoldedReport(ctx, inc, r)
}

func (s *Service) notifyFoldedReport(ctx context.Context, inc *db.Incident, r *Report) {
	now := time.Now()
	fields := []card.Field{{Name: "Reporter", Value: r.ReportedBy + " (" + r.Source + ")"}}
	if d := strings.TrimSpace(r.Details); d != "" {
		fields = append(fields, card.Field{Name: "Details", Value: d})
	}
	c := ownerCard(inc, card.Info, fmt.Sprintf(
		"📩 Another report folded into **%s** (#%s).", inc.Title, inc.ShortID(),
	), "", fields...)
	c.Subject = card.IncidentSubject(inc.ID)
	c.Verbs = escalationVerbs()
	row := ownerRow(fmt.Sprintf("folded:%s:%d", inc.ID, now.UnixNano()), c)
	row.IncidentID, row.CreatedAt, row.NextAt = inc.ID, now, now
	if err := s.db.EnqueueOutbox(ctx, row); err != nil {
		s.log.WarnContext(ctx, "queue folded-report owner card", "incident", inc.ID, "error", err)
		return
	}
	s.outbox.Wake()
}

// runDiagnosis executes one agent.Run call under the process-wide diagnostic
// lock (runManager.globalSlot), so a concurrent incident's restart/scan/cleanup
// can never be observed mid-disruption by this run's evidence gathering — see
// runManager's doc comment.
func (s *Service) runDiagnosis(
	ctx context.Context, inc *db.Incident, seed []openai.ChatCompletionMessage, gate *runGate,
) agent.RunExit {
	if err := s.runs.acquireGlobal(ctx); err != nil {
		return agent.RunExit{State: agent.RunSuperseded, Err: err}
	}
	exit := func() agent.RunExit {
		defer s.runs.releaseGlobal()
		return s.agent.Run(ctx, inc, seed, gate)
	}()
	if exit.Started {
		s.attemptFinished(ctx, gate, exit)
	}
	return exit
}

// diagnosisOutcome is what runAgent's retry loop does next after evaluating
// one agent.Run result: stop (the incident reached a terminal state for this
// call) or retry with an updated seed (a control reviewer suggested trying
// something else).
type diagnosisOutcome struct {
	done bool
	seed []openai.ChatCompletionMessage
}

// evaluateDiagnosis routes one Run() result through control review — not
// only when the model itself flagged requires_approval, but also when its
// own confidence is low or it just proposed repeating an action already
// tried (and failed) on this incident. Gating review purely on the model's
// self-assessment meant the reviewer only ever saw what the model chose to
// flag about itself — in a week of production traffic, that was never once,
// even on incidents re-diagnosed three times with the same "high
// confidence" action each time.
func (s *Service) evaluateDiagnosis(
	ctx context.Context,
	inc *db.Incident,
	gen int64,
	result *agent.DiagnosticResult,
	conversation []openai.ChatCompletionMessage,
	attempt, maxAttempts int,
) diagnosisOutcome {
	owner, err := needsOwner(result.Outcome.Kind)
	if err != nil {
		s.handleAgentError(ctx, inc, gen, err)
		return diagnosisOutcome{done: true}
	}
	riskReason := s.reviewRiskReason(ctx, inc.ID, gen, result)
	if !owner && riskReason == "" {
		s.handleAgentResolved(ctx, inc, gen, result)
		return diagnosisOutcome{done: true}
	}

	if s.control == nil {
		if owner {
			s.surfaceToOwner(ctx, inc, gen, result, "")
		} else {
			// No reviewer configured to double-check a repeat/low-confidence
			// proposal the model didn't itself flag — proceed rather than block
			// on a review that can never happen.
			s.handleAgentResolved(ctx, inc, gen, result)
		}
		return diagnosisOutcome{done: true}
	}

	verdict, verdictErr := s.control.Review(
		ctx, s.buildControlReviewInput(ctx, inc, result, riskReason, conversation),
	)
	if verdictErr != nil && ctx.Err() != nil {
		return diagnosisOutcome{done: true}
	}
	if verdictErr != nil {
		// Fail closed. This branch used to apply the fix anyway when the model
		// hadn't itself asked for approval — but the only reason review was
		// running is that reviewRiskReason flagged it (low confidence, a
		// repeat of something that already failed, or several actions already
		// tried). Those are precisely the proposals that must not be
		// auto-approved because the reviewer was unreachable or returned
		// something unparseable.
		s.log.ErrorContext(ctx, "control review error", "incident", inc.ID, "error", verdictErr)
		if owner {
			s.surfaceToOwner(ctx, inc, gen, result, " (control review failed)")
		} else {
			s.surfaceToOwner(ctx, inc, gen, result, fmt.Sprintf(
				" (control review failed — flagged because %s)", riskReason))
		}
		return diagnosisOutcome{done: true}
	}

	switch verdict.Verdict {
	case agent.VerdictApprove:
		if owner {
			s.surfaceToOwner(ctx, inc, gen, result, "")
		} else {
			// The reviewer approved a fix the model didn't itself flag for
			// approval (this review was triggered by our own repeat/low-
			// confidence heuristic) — let it proceed autonomously as proposed.
			s.handleAgentResolved(ctx, inc, gen, result)
		}
		return diagnosisOutcome{done: true}

	case agent.VerdictEscalateToOwner:
		s.escalate(ctx, inc, gen, lifecycle.ReasonNeedsOwner, ownerCard(inc, card.Warn, fmt.Sprintf(
			"⚠️ Control reviewer flagged a potentially unreliable diagnosis for **%s** (#%s).",
			inc.Title,
			inc.ShortID(),
		), "", withSubtitleSearch(inc, result,
			card.Field{Name: fieldRootCause, Value: result.RootCause},
			card.Field{Name: "Concern", Value: verdict.Reason})...))
		return diagnosisOutcome{done: true}

	case agent.VerdictSuggestAlternative:
		if attempt == maxAttempts-1 {
			s.escalate(ctx, inc, gen, lifecycle.ReasonNeedsOwner, ownerCard(inc, card.Warn, fmt.Sprintf(
				"⚠️ **%s** (#%s): agent still needs approval after %d retries.",
				inc.Title, inc.ShortID(), attempt+1,
			), "", withSubtitleSearch(inc, result,
				card.Field{Name: fieldRootCause, Value: result.RootCause},
				card.Field{Name: fieldAction, Value: agent.EscalationSummary(result)})...))
			return diagnosisOutcome{done: true}
		}
		feedback := openai.ChatCompletionMessage{
			Role: openai.ChatMessageRoleUser,
			Content: fmt.Sprintf(
				"Control review suggests an alternative approach: %s\n\nPlease re-evaluate and try this approach before escalating.",
				verdict.AlternativeAction,
			),
		}
		conversation = append(conversation, feedback)
		s.log.InfoContext(ctx, "control reviewer suggested alternative, retrying",
			"incident", inc.ID,
			"attempt", attempt+1,
			"alternative", verdict.AlternativeAction,
		)
		return diagnosisOutcome{done: false, seed: conversation}
	}

	// Unreachable: ControlVerdict.Verdict is validated by ControlReviewer.Review
	// to one of the three cases above before it can ever be returned.
	return diagnosisOutcome{done: true}
}

func (s *Service) buildControlReviewInput(
	ctx context.Context,
	inc *db.Incident,
	result *agent.DiagnosticResult,
	riskReason string,
	conversation []openai.ChatCompletionMessage,
) agent.ControlReviewInput {
	proposal := controlProposal(result, riskReason, s.actionHistorySummary(ctx, inc.ID))
	mediaType, _ := result.EscalateParams["media_type"].(string)
	reporters := []string{inc.ReportedBy}
	if reps, err := s.db.ListReporters(ctx, inc.ID); err == nil {
		reporters = append(reporters, reps...)
	}
	if ids, err := s.db.ListDiscordReporterIDs(ctx, inc.ID); err == nil {
		reporters = append(reporters, ids...)
	}
	pseudonyms, _ := s.db.ListIncidentPseudonyms(ctx, inc.ID)
	return agent.ControlReviewInput{
		IncidentID:      inc.ID,
		What:            inc.What,
		Title:           inc.Title,
		MediaType:       mediaType,
		UserDescription: inc.Details,
		JellyfinItemID:  inc.JellyfinItemID,
		Proposal:        proposal,
		Diagnosis:       result,
		RiskReason:      riskReason,
		ActionHistory:   s.actionHistoryLines(ctx, inc.ID),
		Conversation:    conversation,
		Reporters:       reporters,
		Pseudonyms:      pseudonyms,
	}
}

// reviewRiskReason reports why an otherwise-autonomous diagnosis (one the
// model itself didn't flag requires_approval for) should still be routed
// through control review, or "" if it shouldn't need one. Checked in addition
// to the outcome kind in evaluateDiagnosis.
func (s *Service) reviewRiskReason(
	ctx context.Context, incidentID string, gen int64, result *agent.DiagnosticResult,
) string {
	if strings.EqualFold(result.Confidence, "low") {
		return "the agent's own confidence in this diagnosis is low"
	}
	if s.actionAlreadyTried(ctx, incidentID, gen, result.PrimaryAction) {
		return fmt.Sprintf("%q was already applied on this incident and did not resolve it", result.PrimaryAction)
	}
	// Catches ladder-climbing that actionAlreadyTried can't: each rung is a
	// *new* action (clear cache, then scan, then restart...), so the exact
	// same-action check above never fires even though the pattern — working
	// down a priority list rather than following new evidence — is exactly
	// what the systemPrompt tells the model not to do. This doesn't try to
	// judge whether THIS proposal is evidenced; it just makes sure a human
	// reviewer looks once the incident has already burned through a couple
	// of distinct fixes.
	if n := s.distinctAppliedActionCount(ctx, incidentID); n >= ladderClimbActionThreshold {
		return fmt.Sprintf(
			"%d different actions have already been tried on this incident without resolving it, and this "+
				"would be another new one — worth confirming it's grounded in evidence from this run rather "+
				"than a mechanical walk down the priority list",
			n,
		)
	}
	return ""
}

// ladderClimbActionThreshold is the number of distinct already-applied
// actions on an incident that triggers control review for any further new
// action, regardless of the model's own confidence.
const ladderClimbActionThreshold = 2

// actionAlreadyTried reports whether action has already been logged as
// successfully applied on this incident.
func (s *Service) actionAlreadyTried(ctx context.Context, incidentID string, gen int64, action string) bool {
	if action == "" {
		return false
	}
	if action == agent.ToolArrSearchMissing && s.journal != nil {
		attempts, err := s.journal.ActionAttempts(ctx, incidentID)
		hist, herr := s.db.SearchHistory(ctx, incidentID)
		noRelease := herr == nil && len(hist.NoReleaseDates) > 0
		if err == nil && attempts.OwnerRerun > 0 && attempts.OwnerRerun == gen && !noRelease {
			return slices.ContainsFunc(attempts.Applied, func(a journal.AppliedAction) bool {
				return a.Generation >= gen && a.Action == action && a.Status == string(db.ActionApplied)
			})
		}
	}
	actions, err := s.db.ListActions(ctx, incidentID)
	if err != nil {
		return false
	}
	for _, act := range actions {
		if act.Action == action && act.Status == db.ActionApplied {
			return true
		}
	}
	return false
}

// distinctAppliedActionCount counts how many different action names have
// been successfully applied on this incident (not how many times — three
// applications of the same action count as one).
func (s *Service) distinctAppliedActionCount(ctx context.Context, incidentID string) int {
	actions, err := s.db.ListActions(ctx, incidentID)
	if err != nil {
		return 0
	}
	seen := make(map[string]bool)
	for _, act := range actions {
		if act.Status == db.ActionApplied {
			seen[act.Action] = true
		}
	}
	return len(seen)
}

// actionHistorySummary renders the distinct actions already applied on this
// incident, for the control reviewer's context — it needs to see the pattern
// it's being asked to judge (see distinctAppliedActionCount's ladder-climbing
// trigger above), not just this one proposal in isolation.
func (s *Service) actionHistorySummary(ctx context.Context, incidentID string) string {
	actions, err := s.db.ListActions(ctx, incidentID)
	if err != nil || len(actions) == 0 {
		return ""
	}
	var applied []string
	for _, act := range actions {
		if act.Status == db.ActionApplied {
			applied = append(applied, act.Action)
		}
	}
	if len(applied) == 0 {
		return ""
	}
	return "\nActions already applied on this incident (none resolved it): " + strings.Join(applied, ", ")
}

// controlProposal builds the description of what's being reviewed and why,
// passed to ControlReviewer.Review — see controlSystemPrompt in
// internal/agent/control.go for how the two trigger cases are meant to read.
func controlProposal(result *agent.DiagnosticResult, riskReason, actionHistory string) string {
	if owner, _ := needsOwner(result.Outcome.Kind); owner {
		return fmt.Sprintf(
			"The agent wants to escalate the following action for owner approval:\n\n%s%s",
			agent.EscalationSummary(result), actionHistory,
		)
	}
	return fmt.Sprintf(
		"The agent proposes to autonomously apply %q (not flagged for owner approval), but this "+
			"review was triggered because %s.\n\nRoot cause: %s\nReason: %s%s",
		result.PrimaryAction, riskReason, result.RootCause, result.PrimaryReason, actionHistory,
	)
}

var errRunNotExited = errors.New("the agent run returned without an exit")

var errUnclassified = errors.New("the diagnosis has no outcome")

func needsOwner(k agent.DiagnosisKind) (bool, error) {
	switch k {
	case agent.DiagnosisNeedsApproval, agent.DiagnosisManual:
		return true, nil
	case agent.DiagnosisFixNow, agent.DiagnosisDeferredVerify, agent.DiagnosisAwaitDownload:
		return false, nil
	}
	return false, fmt.Errorf("%w: kind %q", errUnclassified, k)
}

// endLockEpisode re-arms the lock alert once under the threshold, since reopen and rerun raise the count without Handle.
func (s *Service) endLockEpisode(ctx context.Context) {
	prev := s.lockAlertAt.Load()
	if prev == 0 {
		return
	}
	n, err := s.db.CountOpenIncidents(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "count active incidents", "error", err)
		return
	}
	if n < SystematicIncidentThreshold {
		s.lockAlertAt.CompareAndSwap(prev, 0)
	}
}

// SetAutonomousPaused toggles the global pause switch.
func (s *Service) SetAutonomousPaused(ctx context.Context, paused bool) error {
	leave, err := s.ownerSection("pause", "")
	if err != nil {
		return err
	}
	defer leave()
	v := "false"
	if paused {
		v = "true"
	}
	s.pauseMu.Lock()
	err = s.db.SetSetting(ctx, "autonomous_paused", v)
	if err == nil {
		s.paused.Store(paused)
	}
	s.pauseMu.Unlock()
	if err != nil {
		return err
	}
	if !paused {
		s.wakeReconciler()
	}
	if s.journal != nil {
		s.journal.AutonomousPauseChanged()
	}
	return nil
}

func (s *Service) refreshPaused(ctx context.Context) {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	if paused, err := s.db.IsAutonomousPaused(ctx); err == nil {
		s.paused.Store(paused)
	}
}

const (
	maxActionParamLen  = 120
	maxActionResultLen = 140
	maxActionErrorLen  = 160
	rerunEllipsis      = "..."
)

func (s *Service) buildReinvestigateSeed(
	ctx context.Context,
	id string,
	inc *db.Incident,
) []openai.ChatCompletionMessage {
	if s.agent == nil {
		return nil
	}
	summary := s.buildRerunSummary(ctx, id, inc)
	if summary == "" {
		return nil
	}
	s.log.InfoContext(ctx, "reinvestigate with summary seed", "incident", id, "summary_len", len(summary))
	return s.agent.BuildSummarySeed(ctx, inc, summary)
}

func (s *Service) buildRerunSummary(ctx context.Context, id string, inc *db.Incident) string {
	var sections []string
	var hasFinding bool
	if inc != nil {
		if finding, ok := agent.ParseDiagnosticResult(inc.Finding); ok {
			if section := formatFindingSummary(finding); section != "" {
				sections = append(sections, section)
				hasFinding = true
			}
		}
	}
	if actions := s.actionHistoryLines(ctx, id); len(actions) > 0 {
		sections = append(sections, "Prior actions:\n  - "+strings.Join(actions, "\n  - "))
	}
	if !hasFinding && s.journal != nil {
		if obs := s.interruptedToolObservations(ctx, id); obs != "" {
			sections = append(sections, obs)
		}
	}
	if len(sections) == 0 {
		return ""
	}
	if report := formatOriginalReportContext(inc); report != "" {
		sections = append([]string{report}, sections...)
	}
	return strings.Join(sections, "\n\n")
}

func formatOriginalReportContext(inc *db.Incident) string {
	if inc == nil {
		return ""
	}
	var lines []string
	if details := strings.TrimSpace(inc.Details); details != "" {
		lines = append(lines, "  Details: "+details)
	}
	if itemID := strings.TrimSpace(inc.JellyfinItemID); itemID != "" {
		lines = append(lines, "  Jellyfin item ID: "+itemID)
	}
	if len(lines) == 0 {
		return ""
	}
	return "Original report:\n" + strings.Join(lines, "\n")
}

func formatFindingSummary(finding *agent.DiagnosticResult) string {
	var lines []string
	if finding.RootCause != "" {
		lines = append(lines, "  Root cause: "+finding.RootCause)
	}
	if finding.Confidence != "" {
		lines = append(lines, "  Confidence: "+finding.Confidence)
	}
	if finding.PrimaryAction != "" {
		lines = append(lines, "  Primary action: "+finding.PrimaryAction)
	}
	if finding.PrimaryReason != "" {
		lines = append(lines, "  Reason: "+finding.PrimaryReason)
	}
	if finding.FallbackAction != "" {
		lines = append(lines, "  Fallback action: "+finding.FallbackAction)
	}
	if finding.EscalateAction != "" {
		lines = append(lines, "  Escalation: "+agent.EscalationSummary(finding))
	}
	if finding.Outcome.Kind != "" {
		outcome := string(finding.Outcome.Kind)
		if finding.Outcome.Reason != "" {
			outcome += " (" + finding.Outcome.Reason + ")"
		}
		lines = append(lines, "  Outcome: "+outcome)
	}
	if len(lines) == 0 {
		return ""
	}
	return "Prior diagnosis:\n" + strings.Join(lines, "\n")
}

func (s *Service) interruptedToolObservations(ctx context.Context, id string) string {
	conv, loadErr := s.journal.Conversation(ctx, id)
	if errors.Is(loadErr, db.ErrNotFound) || len(conv) == 0 {
		return ""
	}
	if loadErr != nil {
		s.log.WarnContext(
			ctx,
			"load conversation failed, reinvestigating without prior tool findings",
			"incident",
			id,
			"error",
			loadErr,
		)
		return ""
	}
	findings := agent.ExtractToolFindings(conv)
	if len(findings) == 0 {
		return ""
	}
	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		entry := f.Tool
		if f.Args != "" {
			entry += "(" + f.Args + ")"
		}
		if f.Summary != "" {
			entry += ": " + f.Summary
		}
		lines = append(lines, "  - "+entry)
	}
	return "Prior tool observations (interrupted run):\n" + strings.Join(lines, "\n")
}

func (s *Service) actionHistoryLines(ctx context.Context, incidentID string) []string {
	var lines []string
	if s.db != nil {
		if actions, listErr := s.db.ListActions(ctx, incidentID); listErr == nil {
			for _, act := range actions {
				lines = append(lines, formatLoggedAction(act))
			}
		}
	}
	if s.journal == nil {
		return lines
	}
	attempts, err := s.journal.ActionAttempts(ctx, incidentID)
	if err != nil {
		return lines
	}
	if len(lines) == 0 {
		for _, done := range attempts.Applied {
			lines = append(lines, formatAppliedAttempt(done))
		}
	}
	for _, at := range unpairedAttempts(attempts) {
		line := at.Tool
		if params := formatActionParams(at.Params); params != "" {
			line += " " + params
		}
		lines = append(lines, line+" (outcome unknown / interrupted)")
	}
	return lines
}

func unpairedAttempts(log journal.AttemptLog) []journal.Attempt {
	paired := make([]bool, len(log.Attempts))
	for _, done := range log.Applied {
		if done.Status == string(db.ActionRefused) {
			continue
		}
		for i, at := range log.Attempts {
			if !paired[i] && at.Generation == done.Generation && at.Tool == done.Action {
				paired[i] = true
				break
			}
		}
	}
	var out []journal.Attempt
	for i, at := range log.Attempts {
		if !paired[i] {
			out = append(out, at)
		}
	}
	return out
}

func formatLoggedAction(act *db.ActionLog) string {
	var sb strings.Builder
	sb.WriteString(act.Action)
	if params := formatActionParams(act.Params); params != "" {
		sb.WriteByte(' ')
		sb.WriteString(params)
	}
	sb.WriteString(" (")
	sb.WriteString(string(act.Status))
	if act.Error != "" {
		sb.WriteString(": ")
		sb.WriteString(compactActionText(act.Error, maxActionErrorLen))
	}
	sb.WriteByte(')')
	if act.Result != "" {
		sb.WriteString(" -> ")
		sb.WriteString(compactActionText(act.Result, maxActionResultLen))
	}
	return sb.String()
}

func formatAppliedAttempt(done journal.AppliedAction) string {
	line := done.Action
	if params := formatActionParams(done.Params); params != "" {
		line += " " + params
	}
	if done.Status != "" {
		line += " (" + done.Status + ")"
	}
	return line
}

func formatActionParams(params any) string {
	if params == nil {
		return ""
	}
	b, err := json.Marshal(params)
	if err != nil {
		return ""
	}
	s := string(b)
	if s == "{}" || s == "null" {
		return ""
	}
	return compactActionText(s, maxActionParamLen)
}

func compactActionText(s string, maxBytes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if len(collapsed) <= maxBytes {
		return collapsed
	}
	limit := maxBytes - len(rerunEllipsis)
	cut := 0
	for i := range collapsed {
		if i > limit {
			break
		}
		cut = i
	}
	return collapsed[:cut] + rerunEllipsis
}

func (s *Service) SetOpPorts(p opexec.Ports) {
	s.exec.Ports = p
}
