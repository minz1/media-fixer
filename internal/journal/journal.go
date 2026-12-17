// Package journal owns the incident_events append-only log: what each event
// Kind means, how its payload is shaped, what projection (if any) an append
// also writes, and fanning out live updates to subscribers. internal/db only
// stores and retrieves raw event rows — it has no opinion on any of that.
//
// This replaces four previously separate, hand-rolled mechanisms that each
// existed only because there was no log to query: last_disruption (a
// single-row table faking "the latest disruptive action"), last_heartbeat (a
// column touched once per LLM round to detect a hung run), conversation_history
// (a single upserted blob, overwritten every round — which is also why the
// final round's tool results were never persisted; Run returned on
// complete_diagnosis before the old SaveConversation call for that round ever
// ran), and re-deriving "what have we already tried" from actions_log alone.
// See the migBackfillIncidentEvents migration in internal/db for how existing
// data carried over.
package journal

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/db"
)

// Kind identifies what an event means and how to interpret its payload.
type Kind string

const (
	// KindIncidentCreated and KindReporterAdded are emitted once each, from
	// Service.Handle, mirroring incidents.created_at / incident_reporters —
	// purely for a complete export/transcript; nothing reads them back.
	KindIncidentCreated Kind = "incident_created"
	KindReporterAdded   Kind = "reporter_added"
	// KindRunStarted carries the seed messages a diagnostic run began from —
	// the anchor Conversation folds forward from (see its doc comment).
	KindRunStarted Kind = "run_started"
	// KindLLMRound carries one round's assistant message plus every tool
	// result it produced, appended once per round after tool calls are fully
	// processed — not before, which is what let the old per-round
	// SaveConversation call silently drop the final round's tool results.
	KindLLMRound Kind = "llm_round"
	// KindActionApplied backs the actions_log projection (see LogAction) and,
	// when tagged disruptive, LastDisruption.
	KindActionApplied Kind = "action_applied"
	// KindDiagnosisCompleted carries the full DiagnosticResult from
	// complete_diagnosis — a clean terminal marker for the transcript.
	KindDiagnosisCompleted Kind = "diagnosis_completed"
	// KindRunFinished marks a run's exit (resolved, escalated, error, or
	// superseded) and how many rounds it took.
	KindRunFinished Kind = "run_finished"
	// KindConversationImported is backfill-only: one per incident that had a
	// conversation_history row, carrying that row's raw messages verbatim
	// (see the migration). Never emitted live.
	KindConversationImported Kind = "conversation_imported"

	// KindStatusChanged marks a status (or autonomous-lock) transition —
	// purely a live-update signal for incidentEvents; no reader treats its
	// payload as authoritative.
	KindStatusChanged Kind = "status_changed"

	KindAutonomousPauseChanged Kind = "autonomous_pause_changed"

	KindActionAttempted Kind = "action_attempted"
	KindOwnerRerun      Kind = "owner_rerun"

	KindDisruptionSettled Kind = "disruption_settled"
)

// Journal owns the event log: appending (with atomic projection writes) and
// fanning out live updates to subscribers (e.g. an SSE handler).
type Journal struct {
	db *db.DB

	mu      sync.Mutex
	subs    map[string][]chan *db.Event
	allSubs []chan *db.Event
	dropped map[<-chan *db.Event]bool
}

// New builds a Journal backed by database.
func New(database *db.DB) *Journal {
	return &Journal{db: database, subs: make(map[string][]chan *db.Event), dropped: map[<-chan *db.Event]bool{}}
}

// Append writes one event, applying its projection (if any) in the same
// transaction as the event insert, then notifies live subscribers for that
// incident. The lower-level primitive every Append* convenience method below
// funnels through.
func (j *Journal) Append(ctx context.Context, e *db.Event) error {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	if err := j.db.AppendEvents(ctx, e); err != nil {
		return err
	}
	j.notify(e)
	return nil
}

// Events returns every event for incidentID, in order — the transcript page
// and the JSON export both want the whole thing.
//
// This used to take an afterSeq for an SSE reconnect/replay that was never
// built: the stream re-renders current state from the database on every
// event, so there is no delta for a reconnecting client to have missed.
func (j *Journal) Events(ctx context.Context, incidentID string) ([]*db.Event, error) {
	return j.db.EventsSince(ctx, incidentID, 0)
}

// Subscribe registers ch to receive every event appended for incidentID from
// this point on. The returned func unregisters it. Sends are non-blocking —
// a slow or wedged subscriber must never stall Append (which runs inline
// with the agent's own writes) — so a subscriber that can't keep up misses
// events; the SSE handlers re-render current state on the next event they do
// receive, so a dropped notification costs latency, never correctness.
func (j *Journal) Subscribe(incidentID string) (<-chan *db.Event, func()) {
	ch := make(chan *db.Event, subscriberBufferSize)
	j.mu.Lock()
	j.subs[incidentID] = append(j.subs[incidentID], ch)
	j.mu.Unlock()

	unsubscribe := func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.subs[incidentID] = without(j.subs[incidentID], ch)
		if len(j.subs[incidentID]) == 0 {
			delete(j.subs, incidentID)
		}
		delete(j.dropped, ch)
		close(ch)
	}
	return ch, unsubscribe
}

// SubscribeAll registers ch to receive every event appended for any
// incident — the dashboard index page's live-update signal, where a single
// per-incident Subscribe doesn't apply (a new incident starts with no
// subscriber for it yet, and the index cares about all of them at once).
// Same non-blocking-send contract as Subscribe.
func (j *Journal) SubscribeAll() (<-chan *db.Event, func()) {
	ch := make(chan *db.Event, subscriberBufferSize)
	j.mu.Lock()
	j.allSubs = append(j.allSubs, ch)
	j.mu.Unlock()

	unsubscribe := func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.allSubs = without(j.allSubs, ch)
		delete(j.dropped, ch)
		close(ch)
	}
	return ch, unsubscribe
}

// subscriberBufferSize is generous relative to how bursty a single incident's
// events actually get (a handful per LLM round) — the buffer existing at all
// is just to smooth out a slow single receive loop, not to absorb sustained
// backpressure; a subscriber that falls behind by more than this recovers via
// Since, not a bigger buffer.
const subscriberBufferSize = 32

func (j *Journal) notify(e *db.Event) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.send(j.subs[e.IncidentID], e)
	j.send(j.allSubs, e)
}

func (j *Journal) Publish(events ...*db.Event) {
	if j == nil {
		return
	}
	for _, e := range events {
		j.notify(e)
	}
}

func (j *Journal) AutonomousPauseChanged() {
	e := &db.Event{At: time.Now(), Kind: string(KindAutonomousPauseChanged)}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, subs := range j.subs {
		j.send(subs, e)
	}
	j.send(j.allSubs, e)
}

func (j *Journal) Dropped(ch <-chan *db.Event) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	d := j.dropped[ch]
	delete(j.dropped, ch)
	return d
}

func (j *Journal) send(subs []chan *db.Event, e *db.Event) {
	for _, ch := range subs {
		select {
		case ch <- e:
		default:
			j.dropped[ch] = true
		}
	}
}

func without(subs []chan *db.Event, ch chan *db.Event) []chan *db.Event {
	out := make([]chan *db.Event, 0, len(subs))
	for _, c := range subs {
		if c != ch {
			out = append(out, c)
		}
	}
	return out
}

// --- incident_created / reporter_added ---

type incidentCreatedPayload struct {
	Source     string `json:"source"`
	ReportedBy string `json:"reported_by"`
	What       string `json:"what"`
	Title      string `json:"title"`
}

// IncidentCreated appends the incident_created event for a newly-created
// incident.
func (j *Journal) IncidentCreated(ctx context.Context, inc *db.Incident) error {
	payload, err := json.Marshal(incidentCreatedPayload{
		Source: inc.Source, ReportedBy: inc.ReportedBy, What: inc.What, Title: inc.Title,
	})
	if err != nil {
		return err
	}
	return j.Append(ctx, &db.Event{
		IncidentID: inc.ID, At: inc.CreatedAt, Kind: string(KindIncidentCreated), Payload: payload,
	})
}

type reporterAddedPayload struct {
	Reporter      string `json:"reporter"`
	Source        string `json:"source"`
	DiscordUserID string `json:"discord_user_id,omitempty"`
}

// ReporterAdded appends the reporter_added event for a report collapsed into
// (or starting) an incident.
func (j *Journal) ReporterAdded(ctx context.Context, incidentID, reporter, source, discordUserID string) error {
	payload, err := json.Marshal(reporterAddedPayload{Reporter: reporter, Source: source, DiscordUserID: discordUserID})
	if err != nil {
		return err
	}
	return j.Append(ctx, &db.Event{IncidentID: incidentID, Kind: string(KindReporterAdded), Payload: payload})
}

// --- action_applied / LastDisruption ---

type actionAppliedPayload struct {
	ID          string `json:"id"`
	Action      string `json:"action"`
	Params      any    `json:"params,omitempty"`
	TriggeredBy string `json:"triggered_by"`
	Status      string `json:"status"`
	Result      string `json:"result,omitempty"`
	Error       string `json:"error,omitempty"`
	Generation  int64  `json:"generation,omitempty"`
	CallID      string `json:"call_id,omitempty"`
	// Disruptive marks a service-wide action (restart, scan, cleanup, sweep)
	// rather than an item-scoped one. LastDisruption
	// scans for the most recent event with this set, replacing the old
	// last_disruption single-row table.
	Disruptive bool `json:"disruptive"`
}

// LogAction appends an action_applied event and writes its actions_log
// projection atomically — the shared writer for Agent.recordCall
// (agent-triggered, applied, failed or refused) and Service.logEscalation
// (owner-triggered, may log status=failed
// with a Result/Error already known). a.AppliedAt, if nil, defaults to now;
// a.ID, if empty, is generated here (not left to the actions_log projection
// to generate its own — the event and its projection must share one ID so an
// export or a future cross-reference can tie them together).
func (j *Journal) LogAction(ctx context.Context, a *db.ActionLog, disruptive bool) error {
	return j.LogActionGen(ctx, a, disruptive, 0, "")
}

func (j *Journal) LogActionGen(
	ctx context.Context, a *db.ActionLog, disruptive bool, generation int64, callID string,
) error {
	if a.ID == "" {
		a.ID = uuid.New().String()
	}
	at := time.Now()
	if a.AppliedAt != nil {
		at = *a.AppliedAt
	}
	payload, err := json.Marshal(actionAppliedPayload{
		ID: a.ID, Action: a.Action, Params: a.Params, TriggeredBy: a.TriggeredBy,
		Status: string(a.Status), Result: a.Result, Error: a.Error, Disruptive: disruptive,
		Generation: generation, CallID: callID,
	})
	if err != nil {
		return err
	}
	row := *a
	row.AppliedAt = &at
	return j.Append(ctx, &db.Event{
		IncidentID: a.IncidentID, At: at, Kind: string(KindActionApplied), Payload: payload, ActionLog: &row,
	})
}

// Disruption is the most recent service-wide disruptive action found in the
// log — the replacement for the old last_disruption table.
type Disruption struct {
	Action     string
	IncidentID string
	At         time.Time
	Generation int64
	CallID     string
}

// lastDisruptionScanLimit bounds LastDisruption's scan over the most recent
// action_applied events. Not every action is disruptive, so this can't be a
// LIMIT 1 SQL query without db knowing what "disruptive" means (a domain
// concept that belongs here, not in storage) — 200 is generous enough that,
// given this app's actual traffic (a handful of incidents a day), any
// disruption still within it is also comfortably within
// Agent.disruptionNote's own staleness window, and any disruption old enough
// to fall outside it is stale enough that missing it changes nothing.
const lastDisruptionScanLimit = 200

// LastDisruption returns the most recent action tagged disruptive by LogAction,
// or db.ErrNotFound if none has been recorded (within the scan window above).
func (j *Journal) LastDisruption(ctx context.Context) (*Disruption, error) {
	events, err := j.db.EventsByKind(ctx, string(KindActionApplied), lastDisruptionScanLimit)
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		var p actionAppliedPayload
		if unmarshalErr := json.Unmarshal(e.Payload, &p); unmarshalErr != nil || !p.Disruptive {
			continue
		}
		return &Disruption{
			Action: p.Action, IncidentID: e.IncidentID, At: e.At, Generation: p.Generation, CallID: p.CallID,
		}, nil
	}
	return nil, db.ErrNotFound
}

type disruptionSettledPayload struct {
	Action     string `json:"action"`
	IncidentID string `json:"incident_id"`
	Generation int64  `json:"generation"`
	CallID     string `json:"call_id,omitempty"`
}

func (j *Journal) SettleDisruption(ctx context.Context, d Disruption) error {
	payload, _ := json.Marshal(disruptionSettledPayload{
		Action: d.Action, IncidentID: d.IncidentID, Generation: d.Generation, CallID: d.CallID,
	})
	return j.Append(ctx, &db.Event{IncidentID: d.IncidentID, Kind: string(KindDisruptionSettled), Payload: payload})
}

func (j *Journal) DisruptionSettledAt(ctx context.Context, callID string) (time.Time, bool) {
	if callID == "" {
		return time.Time{}, false
	}
	events, err := j.db.EventsByKind(ctx, string(KindDisruptionSettled), lastDisruptionScanLimit)
	if err != nil {
		return time.Time{}, false
	}
	for _, e := range events {
		var p disruptionSettledPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.CallID != callID {
			continue
		}
		return e.At, true
	}
	return time.Time{}, false
}

// --- run_started / llm_round / Conversation ---

type runStartedPayload struct {
	Seed []openai.ChatCompletionMessage `json:"seed"`
}

// RunStarted appends the seed messages a diagnostic run begins from — either
// the fresh [system, user] pair or a resumed BuildSummarySeed result.
// Conversation folds forward from the most recent one of these.
func (j *Journal) RunStarted(ctx context.Context, incidentID string, seed []openai.ChatCompletionMessage) error {
	payload, err := json.Marshal(runStartedPayload{Seed: seed})
	if err != nil {
		return err
	}
	return j.Append(ctx, &db.Event{IncidentID: incidentID, Kind: string(KindRunStarted), Payload: payload})
}

type llmRoundPayload struct {
	Round            int                            `json:"round"`
	AssistantMessage openai.ChatCompletionMessage   `json:"assistant_message"`
	ToolMessages     []openai.ChatCompletionMessage `json:"tool_messages,omitempty"`
}

// LLMRound appends one round's assistant message plus every tool result it
// produced. Called once per round after tool calls are fully processed, so —
// unlike the old per-round SaveConversation, which ran before tool results
// were appended and was never called again after complete_diagnosis returned
// — the final round's tool results are never lost.
func (j *Journal) LLMRound(
	ctx context.Context, incidentID string, round int,
	assistant openai.ChatCompletionMessage, toolMessages []openai.ChatCompletionMessage,
) error {
	payload, err := json.Marshal(llmRoundPayload{Round: round, AssistantMessage: assistant, ToolMessages: toolMessages})
	if err != nil {
		return err
	}
	return j.Append(ctx, &db.Event{IncidentID: incidentID, Kind: string(KindLLMRound), Payload: payload})
}

type conversationImportedPayload struct {
	Messages []openai.ChatCompletionMessage `json:"messages"`
}

// Conversation reconstructs the most recent run's conversation: the seed from
// the latest run_started event, followed by every llm_round event's messages
// after it, in order. A legacy incident with only a backfilled
// conversation_imported event (no run_started/llm_round events, since those
// postdate this package) returns that blob's messages verbatim instead.
// Returns db.ErrNotFound if nothing has been recorded — mirroring the old
// LoadConversation's contract, since this has the same one caller
// (Service.buildReinvestigateSeed) expecting it.
func (j *Journal) Conversation(ctx context.Context, incidentID string) ([]openai.ChatCompletionMessage, error) {
	out, _, err := j.ConversationRun(ctx, incidentID)
	return out, err
}

func (j *Journal) ConversationRun(
	ctx context.Context, incidentID string,
) ([]openai.ChatCompletionMessage, int64, error) {
	anchors := []string{string(KindRunStarted), string(KindConversationImported)}
	include := []string{string(KindRunStarted), string(KindLLMRound), string(KindConversationImported)}
	events, err := j.db.EventsFromLatestKind(ctx, incidentID, anchors, include)
	if err != nil {
		return nil, 0, err
	}
	var out []openai.ChatCompletionMessage
	var run int64
	for _, e := range events {
		switch e.Kind {
		case string(KindRunStarted):
			var p runStartedPayload
			if json.Unmarshal(e.Payload, &p) == nil {
				out, run = p.Seed, e.Seq // reset: only the latest run's conversation matters
			}
		case string(KindLLMRound):
			var p llmRoundPayload
			if json.Unmarshal(e.Payload, &p) == nil {
				out = append(out, p.AssistantMessage)
				out = append(out, p.ToolMessages...)
			}
		case string(KindConversationImported):
			var p conversationImportedPayload
			if json.Unmarshal(e.Payload, &p) == nil {
				out, run = p.Messages, e.Seq // also a reset, same "latest wins" semantics
			}
		}
	}
	if len(out) == 0 {
		return nil, 0, db.ErrNotFound
	}
	return out, run, nil
}

// --- diagnosis_completed / run_finished ---

// DiagnosisCompleted appends the full complete_diagnosis result as a clean
// terminal marker for the transcript. result is stored as-is (already
// JSON-marshalable — agent.DiagnosticResult) rather than a typed field, since
// journal cannot import internal/agent without an import cycle (agent imports
// journal to emit these events in the first place).
func (j *Journal) DiagnosisCompleted(ctx context.Context, incidentID string, result any) error {
	payload, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return j.Append(ctx, &db.Event{IncidentID: incidentID, Kind: string(KindDiagnosisCompleted), Payload: payload})
}

type runFinishedPayload struct {
	Rounds int    `json:"rounds"`
	Error  string `json:"error,omitempty"`
	Exit   string `json:"exit,omitempty"`
}

// RunFinished marks a run's exit, successful or not, and how many rounds it
// took.
func (j *Journal) RunFinished(ctx context.Context, incidentID string, rounds int, runErr error) error {
	return j.Append(ctx, RunFinishedEvent(incidentID, rounds, "", runErr))
}

func RunFinishedEvent(incidentID string, rounds int, exit string, runErr error) *db.Event {
	p := runFinishedPayload{Rounds: rounds, Exit: exit}
	if runErr != nil {
		p.Error = runErr.Error()
	}
	payload, _ := json.Marshal(p)
	return &db.Event{IncidentID: incidentID, At: time.Now(), Kind: string(KindRunFinished), Payload: payload}
}
