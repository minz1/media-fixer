package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/journal"
)

func emptyResponse() string {
	b, _ := json.Marshal(map[string]any{
		"id": "c", "object": "chat.completion", "model": "stub",
		"choices": []map[string]any{{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant"},
		}},
	})
	return string(b)
}

type capturingLLM struct {
	mu        sync.Mutex
	responses []string
	requests  []map[string]any
}

func (c *capturingLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(raw, &req)

	c.mu.Lock()
	idx := len(c.requests)
	c.requests = append(c.requests, req)
	resp := ""
	if idx < len(c.responses) {
		resp = c.responses[idx]
	} else if len(c.responses) > 0 {
		resp = c.responses[len(c.responses)-1]
	}
	c.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(resp))
}

func (c *capturingLLM) reqs() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]map[string]any, len(c.requests))
	copy(out, c.requests)
	return out
}

func newWireTestAgent(t *testing.T, handler http.Handler, log *slog.Logger) *agent.Agent {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg := openai.DefaultConfig("test-key")
	cfg.BaseURL = srv.URL + "/v1"
	cfg.HTTPClient = &http.Client{Transport: agent.NewReasoningTransport(srv.Client().Transport)}

	database := newTestAgentDB(t)
	jrnl := journal.New(database)
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return agent.New(openai.NewClientWithConfig(cfg), "google/gemini-3.5-flash-lite",
		&agent.Dispatcher{}, database, jrnl, log)
}

func TestRun_EmptyReplyRetriedThenToolCallContinues(t *testing.T) {
	t.Parallel()
	llm := &capturingLLM{
		responses: []string{
			toolCallResponse("get_disk_info", `{}`),
			emptyResponse(),
			toolCallResponse("complete_diagnosis", diagnosisArgs),
		},
	}
	ag := newWireTestAgent(t, llm, nil)
	database := ag.DBForTest()
	inc := seedRunIncident(t, database)

	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	recordAttempt(t, database, g, exit)
	if exit.State != agent.RunConcluded {
		t.Fatalf("state = %s, want concluded (finding=%+v)", exit.State, exit.Finding)
	}
	if exit.Rounds != 3 {
		t.Fatalf("rounds = %d, want 3", exit.Rounds)
	}
	checkJ1J2(t, traceRuns(t, database, inc.ID))

	reqs := llm.reqs()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	for i, req := range reqs {
		if req["tool_choice"] != "required" {
			t.Errorf("request %d tool_choice = %v, want required", i, req["tool_choice"])
		}
	}

	msgs, _ := reqs[2]["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("round 2 had no messages")
	}
	last, _ := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "user" || !strings.Contains(last["content"].(string), "Continue:") {
		t.Errorf("expected nudge user message on retry, got %+v", last)
	}
	for i, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] == "assistant" && m["content"] == nil && m["tool_calls"] == nil {
			t.Errorf("message %d was an empty assistant message; empty reply should be omitted: %+v", i, m)
		}
	}
}

func TestRun_ThreeEmptyRepliesStopWithEmptyReason(t *testing.T) {
	t.Parallel()
	llm := &capturingLLM{
		responses: []string{emptyResponse(), emptyResponse(), emptyResponse()},
	}
	ag := newWireTestAgent(t, llm, nil)
	database := ag.DBForTest()
	inc := seedRunIncident(t, database)

	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	recordAttempt(t, database, g, exit)
	if exit.State != agent.RunEmptyReplies {
		t.Fatalf("state = %s, want %s", exit.State, agent.RunEmptyReplies)
	}
	if exit.Finding == nil || !strings.Contains(exit.Finding.RootCause, "empty replies") {
		t.Fatalf("finding = %+v, want empty replies root cause", exit.Finding)
	}
	if !strings.Contains(exit.Finding.PrimaryReason, "3 consecutive empty replies") {
		t.Errorf("PrimaryReason = %q", exit.Finding.PrimaryReason)
	}
	if got := len(llm.reqs()); got != 3 {
		t.Fatalf("requests = %d, want 3", got)
	}
	tr := traceRuns(t, database, inc.ID)
	checkJ1J2(t, tr)
	if tr.last.Exit != string(agent.RunEmptyReplies) {
		t.Errorf("run_finished exit = %q, want %q", tr.last.Exit, agent.RunEmptyReplies)
	}
}

func TestRun_EmptyStreakResetsAfterToolCall(t *testing.T) {
	t.Parallel()
	llm := &capturingLLM{
		responses: []string{
			emptyResponse(),
			emptyResponse(),
			toolCallResponse("get_disk_info", `{}`),
			emptyResponse(),
			emptyResponse(),
			toolCallResponse("complete_diagnosis", diagnosisArgs),
		},
	}
	ag := newWireTestAgent(t, llm, nil)
	database := ag.DBForTest()
	inc := seedRunIncident(t, database)

	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	recordAttempt(t, database, g, exit)
	if exit.State != agent.RunConcluded {
		t.Fatalf("state = %s, want concluded", exit.State)
	}
	if exit.Rounds != 6 {
		t.Fatalf("rounds = %d, want 6", exit.Rounds)
	}
	checkJ1J2(t, traceRuns(t, database, inc.ID))
}

func TestRun_LogsFinishReasonUsageAndPreservesReasoningDetails(t *testing.T) {
	t.Parallel()
	round0, _ := json.Marshal(map[string]any{
		"id": "c0", "object": "chat.completion", "model": "google/gemini-3.5-flash-lite",
		"usage": map[string]any{
			"prompt_tokens": 120, "completion_tokens": 45, "total_tokens": 165,
			"completion_tokens_details": map[string]any{"reasoning_tokens": 12},
		},
		"choices": []map[string]any{{
			"index": 0, "finish_reason": "tool_calls", "native_finish_reason": "STOP",
			"message": map[string]any{
				"role": "assistant",
				"reasoning_details": []map[string]any{
					{"type": "reasoning.encrypted", "data": "sig-round-0"},
				},
				"tool_calls": []map[string]any{{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "get_disk_info",
						"arguments": `{}`,
					},
				}},
			},
		}},
	})
	round1, _ := json.Marshal(map[string]any{
		"id": "c1", "object": "chat.completion", "model": "google/gemini-3.5-flash-lite",
		"usage": map[string]any{"prompt_tokens": 200, "completion_tokens": 30, "total_tokens": 230},
		"choices": []map[string]any{{
			"index": 0, "finish_reason": "tool_calls", "native_finish_reason": "STOP",
			"message": map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id":   "call_2",
					"type": "function",
					"function": map[string]any{
						"name":      "complete_diagnosis",
						"arguments": diagnosisArgs,
					},
				}},
			},
		}},
	})

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	llm := &capturingLLM{responses: []string{string(round0), string(round1)}}
	ag := newWireTestAgent(t, llm, logger)
	database := ag.DBForTest()
	inc := seedRunIncident(t, database)

	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	recordAttempt(t, database, g, exit)
	if exit.State != agent.RunConcluded {
		t.Fatalf("state = %s, want concluded", exit.State)
	}

	reqs := llm.reqs()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	msgs, _ := reqs[1]["messages"].([]any)
	foundSig := false
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] != "assistant" {
			continue
		}
		b, _ := json.Marshal(m["reasoning_details"])
		if strings.Contains(string(b), "sig-round-0") {
			foundSig = true
		}
	}
	if !foundSig {
		t.Fatalf("round 1 outgoing messages lost reasoning_details:\n%v", msgs)
	}

	logged := logBuf.String()
	for _, want := range []string{
		`"finish_reason":"tool_calls"`,
		`"native_finish_reason":"STOP"`,
		`"has_reasoning_details":true`,
		`"prompt_tokens":120`,
		`"completion_tokens":45`,
		`"total_tokens":165`,
		`"reasoning_tokens":12`,
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("agent_turn log missing %s:\n%s", want, logged)
		}
	}
}
