package agent

import (
	"context"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

// Exported for internal/agent/registry_test.go (package agent_test).

// ToolSpec re-exports toolSpec; its fields (Name, Def, Risk, Handler) are
// already capitalized, so only the type name itself needs exporting.
type ToolSpec = toolSpec

func ToolRegistry() []ToolSpec       { return toolRegistry() }
func ToolDefsForTest() []openai.Tool { return toolDefs() }
func ToolDefsForWhatTest(what string, d *Dispatcher) []openai.Tool {
	return toolDefsFromSpecs(toolRegistry(), what, d)
}
func SystemPromptForTest() string                               { return systemPromptFor("", nil) }
func SystemPromptForWhatTest(what string, d *Dispatcher) string { return systemPromptFor(what, d) }
func EscalateActionEnumForTest() []string                       { return escalateActionEnum() }
func RouteForTest(inc *db.Incident) string                      { return routeFor(inc) }
func (a *Agent) ToolDefsForTest(what string) []openai.Tool      { return a.toolDefsFor(what) }
func ToolGroupNamesForTest() [][]string {
	groups := toolGroups()
	out := make([][]string, len(groups))
	for i, g := range groups {
		out[i] = g.names
	}
	return out
}

func LokiFilterRegexForTest(terms []string) string { return lokiFilterRegex(terms) }

func SpecByNameForTest(name string) (ToolSpec, bool)     { return fullSpecByName(name) }
func SpecMetaByNameForTest(name string) (ToolSpec, bool) { return specByName(name) }

// Risk classification constants, re-exported for assertions in package agent_test.
const (
	RiskRead     = riskRead
	RiskWrite    = riskWrite
	RiskApproval = riskApproval
	RiskControl  = riskControl
)

// ToolArrRemoveAndSearchName is the arr_remove_and_search tool's registry name.
const ToolArrRemoveAndSearchName = toolArrRemoveAndSearch

// JSONSchemaTypeKey/JSONSchemaTypeObject let external tests validate a
// schema's "type": "object" pair without hardcoding a literal that would
// duplicate the one in jsonSchema/objectParam.
const (
	JSONSchemaTypeKey    = jsonSchemaTypeKey
	JSONSchemaTypeObject = jsonSchemaTypeObject
)

// WaitUntilReadyForTest exposes waitUntilReady for tools_test.go.
func WaitUntilReadyForTest(
	ctx context.Context, timeout, interval time.Duration, probe func(context.Context) error,
) error {
	return waitUntilReady(ctx, timeout, interval, probe)
}

// AttemptHistoryForTest exposes Agent.attemptHistory for agent_test.go.
func (a *Agent) AttemptHistoryForTest(ctx context.Context, incidentID string) string {
	return a.attemptHistory(ctx, incidentID)
}

// ActionAlreadyAppliedForTest exposes Agent.actionAlreadyApplied for agent_test.go.
func (a *Agent) ActionAlreadyAppliedForTest(ctx context.Context, incidentID, action, argsJSON string) bool {
	return a.actionAlreadyApplied(ctx, incidentID, 0, action, argsJSON)
}

// CaptureSignatureForTest exposes Agent.captureSignature for agent_test.go.
func (a *Agent) CaptureSignatureForTest(ctx context.Context, itemID, title string) *FixSignature {
	return a.captureSignature(ctx, itemID, title)
}

// ImprovedForTest exposes the improved helper for agent_test.go.
func ImprovedForTest(pre, post *FixSignature) bool { return improved(pre, post) }

// DisruptionNoteForTest exposes Agent.disruptionNote for agent_test.go.
func (a *Agent) DisruptionNoteForTest(ctx context.Context, incidentID string) string {
	return a.disruptionNote(ctx, incidentID)
}

const MaxRoundsForTest = maxRounds

func RunStates() []RunState { return runStates() }

func AnswerPendingForTest(
	messages []openai.ChatCompletionMessage, calls []openai.ToolCall, reason string,
) []openai.ChatCompletionMessage {
	return answerPending(messages, calls, reason)
}

func (a *Agent) DBForTest() *db.DB { return a.db }

const ImpactNone = impactNone

func DisruptiveForTest(s ToolSpec) bool { return s.disruptive() }

type CallOutcome = callOutcome

const (
	OutcomeApplied     = outcomeApplied
	OutcomeFailed      = outcomeFailed
	OutcomeRefused     = outcomeRefused
	OutcomeInterrupted = outcomeInterrupted
	OutcomeInvalid     = outcomeInvalid
)

func (d *Dispatcher) CallScoped(ctx context.Context, s Scope, name string, args map[string]any) (any, error) {
	return d.call(ctx, &toolCall{scope: s}, name, args)
}

func (d *Dispatcher) CallGated(ctx context.Context, s Scope, g Gate, name string, args map[string]any) (any, error) {
	return d.call(ctx, &toolCall{scope: s, gate: g}, name, args)
}

func (a *Agent) SetReadinessForTest(timeout, interval time.Duration) {
	a.readyTimeout, a.readyInterval = timeout, interval
}

func (a *Agent) SetSideEffectBoundForTest(d time.Duration) { a.sideBound = d }

func (a *Agent) SetLLMRetryDelaysForTest(delays []time.Duration) { a.retryDelays = delays }

func BoundForTest(s ToolSpec) time.Duration { return s.bound() }

const JournalWriteTimeoutForTest = journalWriteTimeout

func (a *Agent) RefuseForTest(ctx context.Context, inc *db.Incident, tool, reason string, g Gate) string {
	return a.recordRefusal(ctx, inc.ID, tool, nil, refuse(reason), g, "")
}

func ManualFindingForTest(s RunState, err error) *DiagnosticResult { return manualFinding(s, err) }

func (a *Agent) FetchQueueForTest(ctx context.Context, mediaType string) ([]client.QueueRecord, error) {
	return a.fetchQueue(ctx, mediaType)
}

func AlignStreamsForTest(file []mediaagentapi.ProbeStream, jf []client.MediaStream, wantISO2 string) Alignment {
	return alignStreams(file, jf, wantISO2)
}

func LangCodesForTest(s string) (string, string, bool) { return langCodes(s) }

func DetectLanguageForTest(text string) string { return detectLanguage(text) }

func CueLinesForTest(srt string, n int) []string { return cueLines(srt, n) }

type RunObservations = runObservations

func (a *Agent) ConcludeForTest(
	ctx context.Context, inc *db.Incident, obs *RunObservations, call openai.ToolCall, gate Gate,
	messages *[]openai.ChatCompletionMessage,
) (*DiagnosticResult, error) {
	out := a.conclude(ctx, inc, nil, obs, call, gate, messages)
	return out.result, out.err
}

func AlternativesForTest(events []client.SeriesEvent, season, episode int, cached map[string]bool) []Alternative {
	return alternatives(events, season, episode, cached)
}

func IsAutonomousActionForTest(tool string) bool { return isAutonomousAction(tool) }

func (d *Dispatcher) CallPolledForTest(
	ctx context.Context, every, total time.Duration, name string, args map[string]any,
) (any, error) {
	return d.call(ctx, &toolCall{pollEvery: every, pollFor: total}, name, args)
}

func (d *Dispatcher) CallScopedPolledForTest(
	ctx context.Context, what string, g Gate, every, total time.Duration, name string, args map[string]any,
) (any, error) {
	return d.call(ctx, &toolCall{scope: Scope{What: what}, gate: g, pollEvery: every, pollFor: total}, name, args)
}

func (d *Dispatcher) CallDesyncSearchForTest(
	ctx context.Context, incidentID string, every, total time.Duration, args map[string]any,
) (any, error) {
	c := &toolCall{
		scope:     Scope{IncidentID: incidentID, What: WhatSubtitles, Desync: true},
		pollEvery: every, pollFor: total,
	}
	return d.call(ctx, c, toolBazarrSearch, args)
}
