package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/journal"
	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

const (
	journalWriteTimeout = 5 * time.Second
	toolChoiceRequired  = "required"
	emptyReplyNudge     = "Continue: call a tool, or call complete_diagnosis with what you have."
)

type runObservations struct {
	AlignedItems map[string]bool
	Alignment    *Alignment
	BazarrSearch *BazarrSearchResult
	BazarrResync *BazarrResyncResult
	Unreadable   bool
}

func (o *runObservations) recordRead(tool string, args map[string]any, result any) {
	if o == nil {
		return
	}
	switch tool {
	case toolStreamAlignment:
		al, ok := result.(Alignment)
		if !ok {
			return
		}
		o.Alignment = &al
		if id, _ := args[paramItemID].(string); id != "" {
			if o.AlignedItems == nil {
				o.AlignedItems = map[string]bool{}
			}
			o.AlignedItems[id] = true
		}
	case toolDDReadability:
		if dd, ok := result.(*mediaagentapi.DDTestResult); ok && dd != nil &&
			(dd.Error != "" || dd.NotFound || dd.BytesRead == 0) {
			o.Unreadable = true
		}
	}
}

func (o *runObservations) recordWrite(tool string, result any) {
	if o == nil {
		return
	}
	switch tool {
	case toolBazarrSearch:
		if res, ok := result.(*BazarrSearchResult); ok && res != nil {
			o.BazarrSearch = res
		}
	case toolBazarrResync:
		if res, ok := result.(*BazarrResyncResult); ok && res != nil {
			o.BazarrResync = res
		}
	}
}

type seedToolCall struct {
	name   string
	itemID string
}

func (o *runObservations) hydrateFromSeed(seed []openai.ChatCompletionMessage) {
	calls := map[string]seedToolCall{}
	for _, m := range seed {
		for _, tc := range m.ToolCalls {
			o.indexSeedCall(calls, tc)
		}
		if m.Role != openai.ChatMessageRoleTool {
			continue
		}
		if sc, ok := calls[m.ToolCallID]; ok {
			o.hydrateToolReply(sc, m.Content)
		}
	}
}

func (*runObservations) indexSeedCall(calls map[string]seedToolCall, tc openai.ToolCall) {
	switch tc.Function.Name {
	case toolStreamAlignment:
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		id, _ := args[paramItemID].(string)
		calls[tc.ID] = seedToolCall{name: toolStreamAlignment, itemID: id}
	case toolBazarrSearch, toolBazarrResync, toolDDReadability:
		calls[tc.ID] = seedToolCall{name: tc.Function.Name}
	}
}

func (o *runObservations) hydrateToolReply(sc seedToolCall, content string) {
	if sc.name == toolDDReadability {
		var dd mediaagentapi.DDTestResult
		if json.Unmarshal([]byte(content), &dd) == nil && (dd.Error != "" || dd.NotFound || dd.BytesRead == 0) {
			o.Unreadable = true
		}
		return
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &probe) != nil || probe[keyError] != nil {
		return
	}
	switch sc.name {
	case toolStreamAlignment:
		var al Alignment
		if json.Unmarshal([]byte(content), &al) != nil {
			return
		}
		o.Alignment = &al
		if sc.itemID != "" {
			if o.AlignedItems == nil {
				o.AlignedItems = map[string]bool{}
			}
			o.AlignedItems[sc.itemID] = true
		}
	case toolBazarrSearch:
		var res BazarrSearchResult
		if json.Unmarshal([]byte(content), &res) == nil {
			o.BazarrSearch = &res
		}
	case toolBazarrResync:
		var res BazarrResyncResult
		if json.Unmarshal([]byte(content), &res) == nil {
			o.BazarrResync = &res
		}
	}
}

type runLoop struct {
	a         *Agent
	inc       *db.Incident
	snap      runSnapshot
	preFix    *FixSignature
	obs       runObservations
	tools     []openai.Tool
	messages  []openai.ChatCompletionMessage
	assistant openai.ChatCompletionMessage
	toolStart int
	gate      Gate
	wire      *turnWire
	journal   *db.Event
	result    *DiagnosticResult
	finding   *DiagnosticResult
	err       error
}

func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), journalWriteTimeout)
}

func (l *runLoop) run(ctx context.Context, seed []openai.ChatCompletionMessage) RunExit {
	l.wire = newTurnWire()
	l.claim(ctx, seed)
	for !RunMeta(l.snap.State).Terminal {
		if l.snap.State == RunInBatch {
			l.batch(ctx)
			continue
		}
		l.reply(ctx)
	}
	return l.exit()
}

func isEmptyReply(msg openai.ChatCompletionMessage) bool {
	return len(msg.ToolCalls) == 0 && strings.TrimSpace(msg.Content) == "" && strings.TrimSpace(msg.Refusal) == ""
}

func (l *runLoop) reply(ctx context.Context) {
	if kind, stop := gateStop(l.gate.Live(ctx)); stop {
		l.fire(ctx, runEvent{kind: kind})
		return
	}
	round := l.snap.Round
	tools := l.tools
	if tools == nil {
		tools = l.a.toolDefsFor(l.inc.What)
	}
	resp, err := l.a.llmCall(withTurnWire(ctx, l.wire), openai.ChatCompletionRequest{
		Model:      l.a.model,
		Messages:   l.messages,
		Tools:      tools,
		ToolChoice: toolChoiceRequired,
	})
	if err != nil {
		l.fire(ctx, runEvent{kind: evLLMFailed, err: fmt.Errorf("llm round %d: %w", round, err)})
		return
	}
	choice := resp.Choices[0]
	msg := choice.Message
	nativeFinish, reasoningDetails := l.wire.take()
	l.a.logTurn(ctx, l.inc.ID, round, msg, turnMeta{
		FinishReason:        string(choice.FinishReason),
		NativeFinishReason:  nativeFinish,
		Usage:               resp.Usage,
		HasReasoningDetails: len(reasoningDetails) > 0,
	})
	if isEmptyReply(msg) {
		l.assistant = msg
		l.toolStart = len(l.messages)
		l.fire(ctx, runEvent{kind: evEmptyReply})
		if l.snap.State == RunAwaitingReply {
			l.messages = append(l.messages, openai.ChatCompletionMessage{
				Role:    openai.ChatMessageRoleUser,
				Content: emptyReplyNudge,
			})
		}
		return
	}
	msgIdx := len(l.messages)
	l.messages = append(l.messages, msg)
	if len(reasoningDetails) > 0 {
		l.wire.saveReasoningDetails(msgIdx, reasoningDetails)
	}
	l.assistant = msg
	l.toolStart = len(l.messages)
	if len(msg.ToolCalls) == 0 {
		l.fire(ctx, runEvent{kind: evTextOnly})
		return
	}
	l.fire(ctx, runEvent{kind: evToolCalls})
}

func (l *runLoop) batch(ctx context.Context) {
	ev, result := l.a.processToolCalls(
		ctx, l.inc, l.preFix, &l.obs, l.assistant.ToolCalls, l.gate, &l.messages,
	)
	l.result = result
	l.fire(ctx, ev)
}

func (l *runLoop) fire(ctx context.Context, ev runEvent) {
	ev.cancelled = ctx.Err() != nil
	before := l.snap
	next, effs, err := nextRun(before, ev)
	if err == nil {
		err = checkRun(next)
	}
	if err != nil {
		l.a.log.ErrorContext(ctx, "agent run machine refused a step",
			"incident", l.inc.ID, "state", string(before.State), "event", string(ev.kind), "error", err)
		ev.err = errors.Join(ev.err, err)
		next, effs = failRun(before, ev)
	}
	if ev.err != nil {
		l.err = ev.err
	}
	l.snap = next
	for _, eff := range effs {
		l.effect(ctx, eff, before)
	}
}

func (l *runLoop) finish(ctx context.Context) {
	state := l.snap.State
	meta := RunMeta(state)
	if state == RunSuperseded && l.err == nil {
		l.err = ctx.Err()
	}
	l.finding = nil
	if state == RunConcluded {
		l.finding = l.result
	}
	if meta.WritesFinding {
		l.finding = manualFinding(state, l.err)
	}
	runErr := l.err
	if state == RunExhausted && runErr == nil {
		runErr = errLoopExhausted
	}
	if state == RunEmptyReplies && runErr == nil {
		runErr = errEmptyReplies
	}
	if l.snap.Started {
		l.journal = journal.RunFinishedEvent(l.inc.ID, l.snap.Replies, string(state), runErr)
	}
}

func (l *runLoop) exit() RunExit {
	return RunExit{
		State:        l.snap.State,
		Rounds:       l.snap.Replies,
		Finding:      l.finding,
		Conversation: l.messages,
		Err:          l.err,
		Started:      l.snap.Started,
		Journal:      l.journal,
	}
}

func manualFinding(s RunState, err error) *DiagnosticResult {
	if ce, ok := LLMConfigErrorOf(err); ok {
		root := fmt.Sprintf("LLM misconfigured (HTTP %d)", ce.StatusCode)
		if msg := shortLLMMessage(ce.Message); msg != "" {
			root = fmt.Sprintf("LLM misconfigured (HTTP %d): %s", ce.StatusCode, msg)
		}
		return &DiagnosticResult{
			RootCause:        root,
			Confidence:       confidenceLow,
			PrimaryAction:    EscalateManualInvestigation,
			PrimaryReason:    "Not an incident failure — fix the LLM configuration and click Rerun.",
			EscalateAction:   EscalateManualInvestigation,
			RequiresApproval: true,
		}
	}
	root := RunMeta(s).Reason
	if err != nil && (s == RunLLMFailed || s == RunBatchFailed || s == RunClaimFailed) {
		root += ": " + err.Error()
	}
	reason := ""
	if s == RunBudgetTripped {
		reason = "agent tried 3 autonomous actions without confirming a fix"
	}
	if s == RunExhausted {
		reason = "agent did not reach a conclusion within iteration limit"
	}
	if s == RunEmptyReplies {
		reason = "model returned 3 consecutive empty replies without calling a tool"
	}
	return &DiagnosticResult{
		RootCause:        root,
		Confidence:       confidenceLow,
		PrimaryAction:    EscalateManualInvestigation,
		PrimaryReason:    reason,
		EscalateAction:   EscalateManualInvestigation,
		RequiresApproval: true,
		Outcome:          DiagnosisOutcome{Kind: DiagnosisManual, Reason: RunMeta(s).Reason},
	}
}
