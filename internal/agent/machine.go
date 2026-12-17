package agent

import (
	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/db"
)

type RunState string

const (
	RunClaiming       RunState = "claiming"
	RunAwaitingReply  RunState = "awaiting_reply"
	RunInBatch        RunState = "in_batch"
	RunConcluded      RunState = "concluded"
	RunBudgetTripped  RunState = "budget_tripped"
	RunStoppedNoTools RunState = "stopped_no_tools"
	RunEmptyReplies   RunState = "empty_replies"
	RunExhausted      RunState = "exhausted"
	RunLLMFailed      RunState = "llm_failed"
	RunBatchFailed    RunState = "batch_failed"
	RunSuperseded     RunState = "superseded"
	RunNotClaimed     RunState = "not_claimed"
	RunClaimFailed    RunState = "claim_failed"
	RunPaused         RunState = "paused"
)

const maxEmptyReplies = 3

type RunStateMeta struct {
	Terminal      bool
	WritesFinding bool
	Label         string
	Reason        string
	NotRun        string
}

type RunExit struct {
	State        RunState
	Rounds       int
	Finding      *DiagnosticResult
	Conversation []openai.ChatCompletionMessage
	Err          error
	Started      bool
	Journal      *db.Event
}

func RunMeta(s RunState) RunStateMeta {
	switch s {
	case RunClaiming:
		return RunStateMeta{Label: "claiming"}
	case RunAwaitingReply:
		return RunStateMeta{Label: "awaiting reply", NotRun: "not answered"}
	case RunInBatch:
		return RunStateMeta{Label: "running tools"}
	case RunConcluded:
		return RunStateMeta{Terminal: true, Label: "concluded", NotRun: "complete_diagnosis ended the run"}
	case RunBudgetTripped:
		return RunStateMeta{
			Terminal: true, WritesFinding: true, Label: "action limit reached",
			Reason: "max autonomous actions reached without resolution", NotRun: "autonomous action limit reached",
		}
	case RunStoppedNoTools:
		return RunStateMeta{
			Terminal: true, WritesFinding: true, Label: "stopped without a diagnosis",
			Reason: "the agent stopped without calling complete_diagnosis",
		}
	case RunEmptyReplies:
		return RunStateMeta{
			Terminal: true, WritesFinding: true, Label: "empty model replies",
			Reason: "the model returned empty replies",
		}
	case RunExhausted:
		return RunStateMeta{
			Terminal: true, WritesFinding: true, Label: "round limit reached",
			Reason: "diagnostic loop exhausted without conclusion", NotRun: "round limit reached",
		}
	case RunLLMFailed:
		return RunStateMeta{Terminal: true, WritesFinding: true, Label: "LLM failed", Reason: "the LLM call failed"}
	case RunBatchFailed:
		return RunStateMeta{
			Terminal: true, WritesFinding: true, Label: "diagnosis not recorded",
			Reason: "the diagnosis could not be recorded", NotRun: "the run failed",
		}
	case RunSuperseded:
		return RunStateMeta{Terminal: true, Label: "stopped", NotRun: "the run was stopped"}
	case RunNotClaimed:
		return RunStateMeta{Terminal: true, Label: "not claimed"}
	case RunClaimFailed:
		return RunStateMeta{
			Terminal: true, WritesFinding: true, Label: "claim failed", Reason: "the run could not claim the incident",
		}
	case RunPaused:
		return RunStateMeta{Terminal: true, Label: "paused", NotRun: "autonomous actions paused"}
	}
	return RunStateMeta{}
}

func runStates() []RunState {
	return []RunState{
		RunClaiming, RunAwaitingReply, RunInBatch, RunConcluded, RunBudgetTripped, RunStoppedNoTools,
		RunEmptyReplies, RunExhausted, RunLLMFailed, RunBatchFailed, RunSuperseded, RunNotClaimed,
		RunClaimFailed, RunPaused,
	}
}
