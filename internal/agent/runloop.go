package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

const (
	journalWriteTimeout = 5 * time.Second
	toolChoiceRequired  = "required"
	emptyReplyNudge     = "Continue: call a tool, or call complete_diagnosis with what you have."
)

type runObservations struct {
	AlignedItems       map[string]bool
	Alignment          *Alignment
	BazarrSearch       *BazarrSearchResult
	BazarrResync       *BazarrResyncResult
	DDProbed           bool
	Unreadable         bool
	DDProbes           map[string]bool
	TranscodeBypassed  bool
	TranscodeFinding   string
	TranscodeSpeedMinX float64
	TranscodeEncodeErr bool
	ReleaseHint        string
	Reporters          []string
	Pseudonymizer      *Pseudonymizer
	Target             targetTracker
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
		if dd, ok := result.(*mediaagentapi.DDTestResult); ok && dd != nil {
			path, _ := args[paramFilePath].(string)
			o.recordDD(path, dd)
		}
	case toolLokiQuery:
		if out, ok := result.(*LokiQueryOutput); ok && out != nil {
			o.recordLoki(out)
		}
	case toolJellyfinPlayback:
		if pb, ok := result.(*client.PlaybackInfoResult); ok && pb != nil {
			o.recordPlaybackInfo(pb)
		}
	}
}

func (o *runObservations) recordPlaybackInfo(pb *client.PlaybackInfoResult) {
	if o == nil || o.ReleaseHint != "" || pb == nil {
		return
	}
	for _, src := range pb.MediaSources {
		if hint := releaseHintFromPath(src.Path); hint != "" {
			o.ReleaseHint = hint
			return
		}
	}
}

func releaseHintFromPath(p string) string {
	cleaned := strings.TrimSpace(p)
	if cleaned == "" {
		return ""
	}
	dir := filepath.Base(filepath.Dir(cleaned))
	switch strings.ToLower(dir) {
	case "", ".", "/", "__all__", "movies", "movie", "tv", "shows", "series", "anime", "media", "data", "mnt":
		base := filepath.Base(cleaned)
		return strings.TrimSuffix(base, filepath.Ext(base))
	default:
		return dir
	}
}

func (o *runObservations) recordLoki(out *LokiQueryOutput) {
	for _, ts := range []*TranscodeSummary{out.Transcode, out.HistoryTranscode} {
		if ts == nil {
			continue
		}
		if ts.RemoteLimitBypassed {
			o.TranscodeBypassed = true
			if ts.Finding != "" {
				o.TranscodeFinding = ts.Finding
			}
		}
		if ts.SpeedMinX > 0 && (o.TranscodeSpeedMinX == 0 || ts.SpeedMinX < o.TranscodeSpeedMinX) {
			o.TranscodeSpeedMinX = ts.SpeedMinX
		}
	}
	for _, list := range [][]client.LokiLine{out.Lines, out.HistoryLines} {
		for _, l := range list {
			if isTranscodeEncodeErrorLine(l.Message) {
				o.TranscodeEncodeErr = true
			}
		}
	}
}

func isTranscodeEncodeErrorLine(msg string) bool {
	low := strings.ToLower(msg)
	for _, pat := range []string{
		"ffmpeg exited with code",
		"transcoding failed",
		"conversion failed",
		"error initializing",
		"device creation failed",
		"failed to create",
		"cannot open hardware",
		"vaapi",
		"qsv",
		"nvenc",
	} {
		if !strings.Contains(low, pat) {
			continue
		}
		if pat == "vaapi" || pat == "qsv" || pat == "nvenc" {
			if strings.Contains(low, "error") || strings.Contains(low, "fail") {
				return true
			}
			continue
		}
		return true
	}
	return false
}

func unreadableProbe(dd *mediaagentapi.DDTestResult) bool {
	return dd != nil && (dd.Error != "" || dd.NotFound || dd.BytesRead == 0)
}

func (o *runObservations) recordDD(path string, dd *mediaagentapi.DDTestResult) {
	o.DDProbed = true
	unreadable := unreadableProbe(dd)
	if unreadable {
		o.Unreadable = true
	}
	if path != "" {
		if o.DDProbes == nil {
			o.DDProbes = map[string]bool{}
		}
		o.DDProbes[path] = o.DDProbes[path] || unreadable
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
	path   string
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
	case toolDDReadability:
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		path, _ := args[paramFilePath].(string)
		calls[tc.ID] = seedToolCall{name: toolDDReadability, path: path}
	case toolJellyfinPlayback:
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		id, _ := args[paramItemID].(string)
		calls[tc.ID] = seedToolCall{name: toolJellyfinPlayback, itemID: id}
	case toolBazarrSearch, toolBazarrResync, toolLokiQuery:
		calls[tc.ID] = seedToolCall{name: tc.Function.Name}
	}
}

func (o *runObservations) hydrateSimpleReply(sc seedToolCall, content string) bool {
	switch sc.name {
	case toolDDReadability:
		var dd mediaagentapi.DDTestResult
		if json.Unmarshal([]byte(content), &dd) == nil {
			o.recordDD(sc.path, &dd)
		}
		return true
	case toolLokiQuery:
		var out LokiQueryOutput
		if json.Unmarshal([]byte(content), &out) == nil {
			o.recordLoki(&out)
		}
		return true
	case toolJellyfinPlayback:
		var pb client.PlaybackInfoResult
		if json.Unmarshal([]byte(content), &pb) == nil {
			o.recordPlaybackInfo(&pb)
			if len(pb.MediaSources) > 0 {
				o.Target.noteItem(sc.itemID, rankProbed)
			}
		}
		return true
	}
	return false
}

func (o *runObservations) hydrateToolReply(sc seedToolCall, content string) {
	if o.hydrateSimpleReply(sc, content) {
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
		o.Target.noteItem(sc.itemID, rankProbed)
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
	a           *Agent
	inc         *db.Incident
	started     bool
	replies     int
	emptyStreak int
	preFix      *FixSignature
	obs         runObservations
	tools       []openai.Tool
	messages    []openai.ChatCompletionMessage
	gate        Gate
	wire        *turnWire
}

func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), journalWriteTimeout)
}

func (l *runLoop) run(ctx context.Context, seed []openai.ChatCompletionMessage) RunExit {
	l.wire = newTurnWire()
	l.obs.Reporters, l.obs.Pseudonymizer = l.a.initPseudonymizer(ctx, l.inc)
	if state, claimErr := l.claim(ctx, seed); state != "" {
		return l.finish(ctx, state, nil, claimErr)
	}
	for round := range maxRounds {
		if exit, done := l.runRound(ctx, round); done {
			return exit
		}
	}
	return l.finish(ctx, RunExhausted, nil, nil)
}

func (l *runLoop) claim(ctx context.Context, seed []openai.ChatCompletionMessage) (RunState, error) {
	a, inc := l.a, l.inc
	a.log.InfoContext(ctx, "starting diagnostic", "incident", inc.ID, "title", inc.Title)

	if claimErr := l.gate.Claim(ctx); claimErr != nil {
		if errors.Is(claimErr, ErrIncidentNotInvestigatable) {
			a.log.WarnContext(ctx, "run could not claim incident; status changed before start", "incident", inc.ID)
			return RunNotClaimed, claimErr
		}
		if ctx.Err() != nil {
			return RunSuperseded, claimErr
		}
		return RunClaimFailed, claimErr
	}

	var obs *baselineObs
	l.preFix, obs = a.captureBaseline(ctx, inc.JellyfinItemID, inc.Title, inc.Details)
	l.preFix = keepAudioTracks(inc.What, l.preFix)
	if obs != nil && obs.ddProbed {
		dd := &mediaagentapi.DDTestResult{NotFound: obs.ddNotFound}
		path := ""
		if l.preFix != nil {
			path = l.preFix.Path
			dd.BytesRead = l.preFix.DDBytesRead
			dd.Error = l.preFix.DDError
		}
		l.obs.recordDD(path, dd)
	}
	l.tools = a.toolDefsFor(routeFor(inc))
	l.messages = a.initMessages(ctx, inc, seed, obs)
	if len(seed) > 0 {
		l.obs.hydrateFromSeed(seed)
	}
	l.messages = l.obs.Pseudonymizer.TokenizeMessages(l.messages)
	l.a.savePseudonyms(ctx, inc.ID, l.obs.Pseudonymizer)
	l.started = true
	a.recordRunStarted(ctx, inc.ID, l.gate.Gen(), l.messages)
	return "", nil
}

func isEmptyReply(msg openai.ChatCompletionMessage) bool {
	return len(msg.ToolCalls) == 0 && strings.TrimSpace(msg.Content) == "" && strings.TrimSpace(msg.Refusal) == ""
}

func (l *runLoop) runRound(ctx context.Context, round int) (RunExit, bool) {
	if state, stop := gateStop(l.gate.Live(ctx)); stop {
		return l.finish(ctx, state, nil, nil), true
	}
	tools := l.tools
	if tools == nil {
		tools = l.a.toolDefsFor(routeFor(l.inc))
	}
	callCtx := withTurnWire(withPseudonymizer(ctx, l.obs.Pseudonymizer), l.wire)
	resp, err := l.a.llmCall(callCtx, openai.ChatCompletionRequest{
		Model:      l.a.model,
		Messages:   l.messages,
		Tools:      tools,
		ToolChoice: toolChoiceRequired,
	})
	if err != nil {
		llmErr := fmt.Errorf("llm round %d: %w", round, err)
		if ctx.Err() != nil {
			return l.finish(ctx, RunSuperseded, nil, llmErr), true
		}
		return l.finish(ctx, RunLLMFailed, nil, llmErr), true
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
		return l.handleEmptyReply(ctx, round, msg)
	}
	return l.handleReply(ctx, round, msg, reasoningDetails)
}

func (l *runLoop) handleEmptyReply(
	ctx context.Context, round int, msg openai.ChatCompletionMessage,
) (RunExit, bool) {
	l.replies++
	l.emptyStreak++
	l.a.recordRound(ctx, l.inc.ID, round, msg, nil)
	switch {
	case ctx.Err() != nil:
		return l.finish(ctx, RunSuperseded, nil, nil), true
	case l.emptyStreak >= maxEmptyReplies:
		return l.finish(ctx, RunEmptyReplies, nil, nil), true
	case round+1 >= maxRounds:
		return l.finish(ctx, RunExhausted, nil, nil), true
	}
	l.messages = append(l.messages, openai.ChatCompletionMessage{
		Role:    openai.ChatMessageRoleUser,
		Content: emptyReplyNudge,
	})
	return RunExit{}, false
}

func (l *runLoop) handleReply(
	ctx context.Context, round int, msg openai.ChatCompletionMessage, reasoningDetails json.RawMessage,
) (RunExit, bool) {
	msgIdx := len(l.messages)
	l.messages = append(l.messages, msg)
	if len(reasoningDetails) > 0 {
		l.wire.saveReasoningDetails(msgIdx, reasoningDetails)
	}
	toolStart := len(l.messages)
	l.replies++
	l.emptyStreak = 0
	if len(msg.ToolCalls) == 0 {
		l.a.recordRound(ctx, l.inc.ID, round, msg, l.messages[toolStart:])
		if ctx.Err() != nil {
			return l.finish(ctx, RunSuperseded, nil, nil), true
		}
		return l.finish(ctx, RunStoppedNoTools, nil, nil), true
	}
	out := l.a.processToolCalls(ctx, l.inc, l.preFix, &l.obs, msg.ToolCalls, l.gate, &l.messages)
	l.a.savePseudonyms(ctx, l.inc.ID, l.obs.Pseudonymizer)
	nextState := resolveBatchState(out.state, round, ctx.Err() != nil)
	l.messages = answerPending(l.messages, msg.ToolCalls, RunMeta(nextState).NotRun)
	l.a.recordRound(ctx, l.inc.ID, round, msg, l.messages[toolStart:])
	if nextState == RunAwaitingReply {
		return RunExit{}, false
	}
	return l.finish(ctx, nextState, out.result, out.err), true
}

func resolveBatchState(state RunState, round int, cancelled bool) RunState {
	switch state {
	case RunConcluded, RunPaused, RunSuperseded:
		return state
	case RunBudgetTripped, RunBatchFailed:
		if cancelled {
			return RunSuperseded
		}
		return state
	case RunClaiming, RunAwaitingReply, RunInBatch, RunStoppedNoTools, RunEmptyReplies,
		RunExhausted, RunLLMFailed, RunNotClaimed, RunClaimFailed:
		return state
	}
	if cancelled {
		return RunSuperseded
	}
	if round+1 >= maxRounds {
		return RunExhausted
	}
	return RunAwaitingReply
}

func (l *runLoop) finish(ctx context.Context, state RunState, result *DiagnosticResult, err error) RunExit {
	if state == RunSuperseded && err == nil {
		err = ctx.Err()
	}
	var finding *DiagnosticResult
	switch {
	case state == RunConcluded:
		finding = result
	case RunMeta(state).WritesFinding:
		finding = manualFinding(state, err)
	}
	runErr := err
	if state == RunExhausted && runErr == nil {
		runErr = errLoopExhausted
	}
	if state == RunEmptyReplies && runErr == nil {
		runErr = errEmptyReplies
	}
	var jrnl *db.Event
	if l.started {
		jrnl = journal.RunFinishedEvent(l.inc.ID, l.replies, string(state), runErr)
	}
	return RunExit{
		State:        state,
		Rounds:       l.replies,
		Finding:      finding,
		Conversation: l.messages,
		Err:          err,
		Started:      l.started,
		Journal:      jrnl,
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
