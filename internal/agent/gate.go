package agent

import (
	"context"
	"errors"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/db"
)

type Verdict string

const (
	GateAllowed       Verdict = "allowed"
	GateTripped       Verdict = "tripped"
	GateDiagnosisOnly Verdict = "diagnosis_only"
	GatePaused        Verdict = "paused"
	GateSuperseded    Verdict = "superseded"
)

type callOutcome string

const (
	outcomeApplied     callOutcome = "applied"
	outcomeFailed      callOutcome = "failed"
	outcomeRefused     callOutcome = "refused"
	outcomeInterrupted callOutcome = "interrupted"
	outcomeInvalid     callOutcome = "invalid"
)

type Gate interface {
	Claim(ctx context.Context) error
	Act(ctx context.Context, tool string, params map[string]any) (Verdict, error)
	Gen() int64
	HoldStale(minutes int)
	ActionLogged(ctx context.Context)
	Live(ctx context.Context) Verdict
	Calls() []CallRecord
	Record(CallRecord)
}

type CallRecord struct {
	Tool    string
	Params  map[string]any
	Status  callOutcome
	Err     string
	Counted bool
}

const (
	notRunDiagnosisOnly = "not run: budget spent, diagnosis only"
	notRunAudioScope    = "not run: an audio report only allows a refresh of the item; " +
		"to swap the file set escalate_action=remove_and_search for the owner"
	notRunUnrecorded = "not run: could not record the action"
	notRunTripped    = "not run: autonomous action limit reached"
	notRunPaused     = "not run: autonomous actions paused"
	notRunSuperseded = "not run: the run was stopped"
)

func gateStop(v Verdict) (RunState, bool) {
	switch v {
	case GatePaused:
		return RunPaused, true
	case GateSuperseded:
		return RunSuperseded, true
	case GateAllowed, GateTripped, GateDiagnosisOnly:
	}
	return "", false
}

func verdictStop(v Verdict) RunState {
	if v == GateTripped {
		return RunBudgetTripped
	}
	state, _ := gateStop(v)
	return state
}

type batchOutcome struct {
	state  RunState
	result *DiagnosticResult
	err    error
}

func (a *Agent) conclude(
	ctx context.Context, inc *db.Incident, preFix *FixSignature, obs *runObservations, call openai.ToolCall, gate Gate,
	messages *[]openai.ChatCompletionMessage,
) batchOutcome {
	if gate.Live(ctx) == GateSuperseded {
		return batchOutcome{state: RunSuperseded}
	}
	result, err := a.handleCompleteDiagnosis(ctx, inc, preFix, call.Function.Arguments, gate, obs)
	var rejected *diagnosisRejectedError
	if err != nil && !errors.As(err, &rejected) {
		return batchOutcome{state: RunBatchFailed, err: err}
	}
	reply := jsonResult(map[string]any{keyStatus: "recorded"})
	if rejected != nil {
		reply = errorReply(rejected.Error())
	}
	*messages = append(*messages, openai.ChatCompletionMessage{
		Role:       openai.ChatMessageRoleTool,
		Content:    reply,
		ToolCallID: call.ID,
	})
	if rejected != nil {
		return batchOutcome{}
	}
	return batchOutcome{state: RunConcluded, result: result}
}
