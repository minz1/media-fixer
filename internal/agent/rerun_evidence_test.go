package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

func callLokiOutput(
	t *testing.T, disp *agent.Dispatcher, scope agent.Scope, args map[string]any,
) *agent.LokiQueryOutput {
	t.Helper()
	res, err := disp.CallScoped(context.Background(), scope, "loki_query", args)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := res.(*agent.LokiQueryOutput)
	if !ok {
		t.Fatalf("result type %T, want *agent.LokiQueryOutput", res)
	}
	return out
}

func TestLokiQuery_RerunDefaultsToNowWindow(t *testing.T) {
	t.Parallel()
	old := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

	t.Run("generation_gt_1_anchors_now", func(t *testing.T) {
		t.Parallel()
		loki, _, _ := lokiCapturingServer(t)
		before := time.Now()
		out := callLokiOutput(t, &agent.Dispatcher{Loki: loki}, agent.Scope{ReportedAt: old, Generation: 2},
			map[string]any{"units": `{unit=~"decypharr.service"}`, "minutes_back": float64(30)})
		after := time.Now()
		if out.Anchor != "now" {
			t.Errorf("Anchor = %q, want now", out.Anchor)
		}
		if out.WindowTo.Before(before.Add(-time.Second)) || out.WindowTo.After(after.Add(time.Second)) {
			t.Errorf("end = %v, want near now [%v, %v]", out.WindowTo, before, after)
		}
		if span := out.WindowTo.Sub(out.WindowFrom); span < 29*time.Minute || span > 31*time.Minute {
			t.Errorf("window span = %v, want ~30m", span)
		}
	})

	t.Run("generation_gt_1_explicit_around_incident_true", func(t *testing.T) {
		t.Parallel()
		loki, got, _ := lokiCapturingServer(t)
		out := callLokiOutput(t, &agent.Dispatcher{Loki: loki}, agent.Scope{ReportedAt: old, Generation: 2},
			map[string]any{
				"units": `{unit=~"decypharr.service"}`, "minutes_back": float64(30), "around_incident": true,
			})
		if out.Anchor != "reported_at" {
			t.Fatalf("Anchor = %q, want reported_at", out.Anchor)
		}
		start, end := parseLokiWindow(t, *got)
		if start.Sub(old.Add(-15*time.Minute)).Abs() > time.Second ||
			end.Sub(old.Add(15*time.Minute)).Abs() > time.Second {
			t.Errorf("window = [%v, %v], want centered on %v", start, end, old)
		}
	})

	t.Run("generation_1_anchors_reported_at", func(t *testing.T) {
		t.Parallel()
		loki, _, _ := lokiCapturingServer(t)
		out := callLokiOutput(t, &agent.Dispatcher{Loki: loki}, agent.Scope{ReportedAt: old, Generation: 1},
			map[string]any{"units": `{unit=~"decypharr.service"}`, "minutes_back": float64(30)})
		if out.Anchor != "reported_at" {
			t.Fatalf("Anchor = %q, want reported_at", out.Anchor)
		}
	})
}

func fakeMediaAgent(t *testing.T, dd mediaagentapi.DDTestResult) *client.MediaAgentClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dd-test" {
			_ = json.NewEncoder(w).Encode(dd)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return client.NewMediaAgent(srv.URL, "k")
}

const (
	sbS01E01Arg      = `{"file_path":"/mnt/decypharr/__all__/SpongeBob/SpongeBob.S01E01.mkv"}`
	sbS02E01Arg      = `{"file_path":"/mnt/decypharr/__all__/SpongeBob/SpongeBob.S02E01.mkv"}`
	removeUnreadable = `{
		"root_cause": "dead debrid file",
		"confidence": "high",
		"primary_action": "remove_and_search",
		"primary_reason": "file unreadable",
		"escalate_action": "remove_and_search",
		"escalate_params": {
			"media_type": "tv",
			"title": "SpongeBob",
			"scope": "episode",
			"season": 2,
			"episode": 1,
			"reason": "unreadable"
		},
		"requires_approval": true
	}`
	removeWrongContent = `{
		"root_cause": "wrong episode file",
		"confidence": "high",
		"primary_action": "remove_and_search",
		"primary_reason": "wrong episode",
		"escalate_action": "remove_and_search",
		"escalate_params": {
			"media_type": "tv",
			"title": "SpongeBob",
			"scope": "episode",
			"season": 2,
			"episode": 1,
			"reason": "wrong_content"
		},
		"requires_approval": true
	}`
)

func TestRemoveAndSearch_RequiresFreshDDReadabilityInRun(t *testing.T) {
	t.Parallel()

	t.Run("rejected_without_dd_then_accepted_after_failed_dd", func(t *testing.T) {
		t.Parallel()
		ma := fakeMediaAgent(t, mediaagentapi.DDTestResult{BytesRead: 0, Error: "input/output error"})
		ag, database := newRunTestAgent(t, &scriptedLLM{
			responses: []string{
				toolCallResponse("complete_diagnosis", removeUnreadable),
				toolCallResponse("dd_readability_test", sbS02E01Arg),
				toolCallResponse("complete_diagnosis", removeUnreadable),
			},
		}, func(d *agent.Dispatcher) {
			d.MediaAgent = ma
		})
		inc := seedRunIncident(t, database)
		g := newRecGate(database, inc)
		exit := ag.Run(context.Background(), inc, nil, g)
		if exit.State != agent.RunConcluded || exit.Finding == nil {
			t.Fatalf("exit %s: %v", exit.State, exit.Err)
		}
		if exit.Finding.Outcome.Kind != agent.DiagnosisNeedsApproval {
			t.Fatalf("outcome = %+v, want DiagnosisNeedsApproval", exit.Finding.Outcome)
		}
		replies := toolReplies(exit.Conversation)
		if len(replies) < 3 || !strings.Contains(replies[0], "dd_readability_test") {
			t.Errorf("first reply = %q, want rejection asking for dd_readability_test", replies)
		}
	})

	t.Run("unreadable_rejected_when_fresh_dd_succeeded", func(t *testing.T) {
		t.Parallel()
		ma := fakeMediaAgent(t, mediaagentapi.DDTestResult{BytesRead: 104857600, SpeedMBs: 80})
		ag, database := newRunTestAgent(t, &scriptedLLM{
			responses: []string{
				toolCallResponse("dd_readability_test", sbS02E01Arg),
				toolCallResponse("complete_diagnosis", removeUnreadable),
				toolCallResponse("complete_diagnosis", removeWrongContent),
			},
		}, func(d *agent.Dispatcher) {
			d.MediaAgent = ma
		})
		inc := seedRunIncident(t, database)
		g := newRecGate(database, inc)
		exit := ag.Run(context.Background(), inc, nil, g)
		if exit.State != agent.RunConcluded || exit.Finding == nil {
			t.Fatalf("exit %s: %v", exit.State, exit.Err)
		}
		if exit.Finding.EscalateParams["reason"] != "wrong_content" {
			t.Fatalf(
				"reason = %v, want wrong_content after unreadable was rejected",
				exit.Finding.EscalateParams["reason"],
			)
		}
		replies := toolReplies(exit.Conversation)
		if len(replies) < 3 || !strings.Contains(replies[1], "contradicted") {
			t.Errorf("second reply = %v, want contradiction rejection", replies)
		}
	})

	t.Run("exempt_for_stuck_read", func(t *testing.T) {
		t.Parallel()
		ma := fakeMediaAgent(t, mediaagentapi.DDTestResult{BytesRead: 104857600, SpeedMBs: 80})
		ag, database := newRunTestAgent(t, &scriptedLLM{
			responses: []string{toolCallResponse("complete_diagnosis", removeUnreadable)},
		}, func(d *agent.Dispatcher) {
			d.MediaAgent = ma
		})
		inc := seedRunIncident(t, database)
		inc.What = agent.WhatStuckRead
		g := newRecGate(database, inc)
		exit := ag.Run(context.Background(), inc, nil, g)
		if exit.State != agent.RunConcluded || exit.Finding == nil ||
			exit.Finding.Outcome.Kind != agent.DiagnosisNeedsApproval {
			t.Fatalf("stuck_read exit = %s finding=%+v err=%v", exit.State, exit.Finding, exit.Err)
		}
	})
}

func TestRemoveAndSearch_RejectsWrongEpisodeProbe(t *testing.T) {
	t.Parallel()
	ma := fakeMediaAgent(t, mediaagentapi.DDTestResult{BytesRead: 0, Error: "input/output error"})
	ag, database := newRunTestAgent(t, &scriptedLLM{
		responses: []string{
			toolCallResponse("dd_readability_test", sbS01E01Arg),
			toolCallResponse("complete_diagnosis", removeUnreadable),
			toolCallResponse("dd_readability_test", sbS02E01Arg),
			toolCallResponse("complete_diagnosis", removeUnreadable),
		},
	}, func(d *agent.Dispatcher) {
		d.MediaAgent = ma
	})
	inc := seedRunIncident(t, database)
	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	replies := toolReplies(exit.Conversation)
	if len(replies) < 4 || !strings.Contains(replies[1], "dd_readability_test") {
		t.Errorf("second reply = %v, want rejection when only S01E01 was probed for S02E01 target", replies)
	}
}
