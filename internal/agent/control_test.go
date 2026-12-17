package agent_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/agent"
)

const (
	controlSystemPromptCanary = "DIAGNOSTIC_SYSTEM_PROMPT_SECRET_CANARY"
	systemPromptPaddingBytes  = 24000
	toolBlobPaddingBytes      = 20000
	episodeArrayCount         = 200
	episodeNoteLen            = 80
	testSeriesID              = 42
	expectedControlMessages   = 2
	expectedToolFindingsCount = 3
	maxExpectedBundleBytes    = 4096
	minExpectedReductionRatio = 10
	maxSummaryBytes           = 400
	overCapToolCallCount      = 25
	messagesPerToolRound      = 2
	expectedCappedFindings    = 20
	utf8RepeatCount           = 200
)

func buildOversizedConversation() []openai.ChatCompletionMessage {
	const (
		promptLine = "protocol rule line\n"
		traceUnit  = "trace-data-"
		streamUnit = "stream-blob-"
	)
	bigSystemPrompt := controlSystemPromptCanary + "\n" +
		strings.Repeat(promptLine, systemPromptPaddingBytes/len(promptLine))
	ddPayload, _ := json.Marshal(map[string]any{
		"path":       "/mnt/zurg/movies/Dune (2021)/Dune.mkv",
		"bytes_read": 0,
		"error":      "read /mnt/zurg/movies/Dune (2021)/Dune.mkv: input/output error",
		"raw_trace":  strings.Repeat(traceUnit, toolBlobPaddingBytes/len(traceUnit)),
	})
	episodes := make([]map[string]any, 0, episodeArrayCount)
	for i := range episodeArrayCount {
		episodes = append(episodes, map[string]any{
			"episode": i + 1,
			"title":   "Episode " + strconv.Itoa(i+1),
			"hasFile": true,
			"notes":   strings.Repeat("x", episodeNoteLen),
		})
	}
	arrPayload, _ := json.Marshal(map[string]any{
		"series_id":        testSeriesID,
		"total_episodes":   episodeArrayCount,
		"missing_episodes": 1,
		"episodes":         episodes,
	})
	jfPayload, _ := json.Marshal(map[string]any{
		"item_id": "jf-item-77",
		"status":  "ok",
		"streams": strings.Repeat(streamUnit, toolBlobPaddingBytes/len(streamUnit)),
	})

	return []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: bigSystemPrompt},
		{Role: openai.ChatMessageRoleUser, Content: "Investigate playback failure for Dune"},
		{
			Role: openai.ChatMessageRoleAssistant,
			ToolCalls: []openai.ToolCall{
				{
					ID:   "call-dd",
					Type: openai.ToolTypeFunction,
					Function: openai.FunctionCall{
						Name:      "dd_readability_test",
						Arguments: `{"path":"/mnt/zurg/movies/Dune (2021)/Dune.mkv"}`,
					},
				},
				{
					ID:   "call-arr",
					Type: openai.ToolTypeFunction,
					Function: openai.FunctionCall{
						Name:      "arr_media_status",
						Arguments: `{"media_type":"tv","title":"Dune"}`,
					},
				},
			},
		},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "call-dd", Content: string(ddPayload)},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "call-arr", Content: string(arrPayload)},
		{
			Role: openai.ChatMessageRoleAssistant,
			ToolCalls: []openai.ToolCall{
				{
					ID:   "call-jf",
					Type: openai.ToolTypeFunction,
					Function: openai.FunctionCall{
						Name:      "jellyfin_playback_info",
						Arguments: `{"item_id":"jf-item-77"}`,
					},
				},
				{
					ID:   "call-complete",
					Type: openai.ToolTypeFunction,
					Function: openai.FunctionCall{
						Name:      "complete_diagnosis",
						Arguments: `{"root_cause":"unreadable mount file"}`,
					},
				},
			},
		},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "call-jf", Content: string(jfPayload)},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "call-complete", Content: `{"status":"recorded"}`},
	}
}

func TestControlReviewer_CompactBundleExcludesSystemPromptAndBoundsToolPayloads(t *testing.T) {
	t.Parallel()
	var capturedBody []byte
	var capturedReq openai.ChatCompletionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBody, _ = io.ReadAll(r.Body)
		_ = json.Unmarshal(capturedBody, &capturedReq)
		writeChatReply(w, `{"verdict":"approve","reason":"evidence matches proposal"}`)
	}))
	t.Cleanup(srv.Close)

	conv := buildOversizedConversation()
	rawConvBytes, err := json.Marshal(conv)
	if err != nil {
		t.Fatal(err)
	}

	ctrl := agent.NewControlReviewer(newTestLLMClient(srv), "control-model", slog.New(slog.DiscardHandler))
	verdict, reviewErr := ctrl.Review(t.Context(), agent.ControlReviewInput{
		IncidentID:      "inc-12345678",
		What:            "cant_play",
		Title:           "Dune",
		MediaType:       "movie",
		UserDescription: "Playback spins forever on Apple TV",
		JellyfinItemID:  "jf-item-77",
		Proposal:        "The agent proposes to autonomously apply \"decypharr_repair_sweep\"",
		RiskReason:      "the agent's own confidence in this diagnosis is low",
		Diagnosis: &agent.DiagnosticResult{
			RootCause:      "unreadable mount file",
			Confidence:     "low",
			PrimaryAction:  "decypharr_repair_sweep",
			PrimaryReason:  "dd_readability_test returned input/output error",
			FallbackAction: "remove_and_search",
		},
		ActionHistory: []string{"clear_jellyfin_cache (applied)"},
		Conversation:  conv,
	})
	if reviewErr != nil {
		t.Fatalf("Review returned error: %v", reviewErr)
	}
	if verdict.Verdict != agent.VerdictApprove {
		t.Fatalf("verdict = %q, want %q", verdict.Verdict, agent.VerdictApprove)
	}
	if len(capturedReq.Messages) != expectedControlMessages {
		t.Fatalf("sent %d messages, want %d (system + compact bundle)",
			len(capturedReq.Messages), expectedControlMessages)
	}
	if strings.Contains(string(capturedBody), controlSystemPromptCanary) {
		t.Fatal("control review request leaked diagnostic systemPrompt")
	}

	userMsg := capturedReq.Messages[1].Content
	t.Logf("control payload: raw_conv=%d bytes, compact=%d bytes, http_body=%d bytes (%.1fx reduction)",
		len(rawConvBytes), len(userMsg), len(capturedBody), float64(len(rawConvBytes))/float64(len(userMsg)))
	if len(userMsg) > maxExpectedBundleBytes {
		t.Fatalf("compact bundle len = %d bytes, want <= %d", len(userMsg), maxExpectedBundleBytes)
	}
	if ratio := len(rawConvBytes) / len(userMsg); ratio < minExpectedReductionRatio {
		t.Fatalf("payload reduction ratio = %dx (raw=%d, compact=%d), want >= %dx",
			ratio, len(rawConvBytes), len(userMsg), minExpectedReductionRatio)
	}

	assertControlBundleContents(t, userMsg)
}

func assertControlBundleContents(t *testing.T, userMsg string) {
	t.Helper()
	jsonPart, _, found := strings.Cut(userMsg, "\n\n")
	if !found {
		t.Fatalf("unexpected user message layout: %q", userMsg)
	}
	var bundle struct {
		Incident struct {
			ID              string `json:"id"`
			What            string `json:"what"`
			Title           string `json:"title"`
			MediaType       string `json:"media_type"`
			UserDescription string `json:"user_description"`
			JellyfinItemID  string `json:"jellyfin_item_id"`
		} `json:"incident"`
		Proposal   string `json:"proposal"`
		RiskReason string `json:"risk_reason"`
		Diagnosis  struct {
			RootCause     string `json:"root_cause"`
			Confidence    string `json:"confidence"`
			PrimaryAction string `json:"primary_action"`
		} `json:"diagnosis"`
		ActionHistory []string                   `json:"action_history"`
		ToolFindings  []agent.ControlToolFinding `json:"tool_findings"`
	}
	if unmarshalErr := json.Unmarshal([]byte(jsonPart), &bundle); unmarshalErr != nil {
		t.Fatalf("unmarshal compact bundle: %v\nraw=%s", unmarshalErr, jsonPart)
	}

	if bundle.Incident.ID != "inc-12345678" || bundle.Incident.Title != "Dune" ||
		bundle.Incident.What != "cant_play" || bundle.Incident.MediaType != "movie" ||
		bundle.Incident.JellyfinItemID != "jf-item-77" ||
		!strings.Contains(bundle.Incident.UserDescription, "Apple TV") {
		t.Errorf("incident metadata mismatch: %+v", bundle.Incident)
	}
	if bundle.Diagnosis.RootCause != "unreadable mount file" ||
		bundle.Diagnosis.PrimaryAction != "decypharr_repair_sweep" {
		t.Errorf("diagnosis mismatch: %+v", bundle.Diagnosis)
	}
	if len(bundle.ActionHistory) != 1 || bundle.ActionHistory[0] != "clear_jellyfin_cache (applied)" {
		t.Errorf("action_history = %v", bundle.ActionHistory)
	}
	if len(bundle.ToolFindings) != expectedToolFindingsCount {
		t.Fatalf("tool_findings len = %d, want %d (excluding complete_diagnosis): %+v",
			len(bundle.ToolFindings), expectedToolFindingsCount, bundle.ToolFindings)
	}
	for _, tf := range bundle.ToolFindings {
		if tf.Tool == "complete_diagnosis" {
			t.Errorf("complete_diagnosis should not appear in tool_findings: %+v", tf)
		}
		if len(tf.Summary) > maxSummaryBytes {
			t.Errorf("tool %s summary len = %d, want <= %d", tf.Tool, len(tf.Summary), maxSummaryBytes)
		}
	}
	if !strings.Contains(bundle.ToolFindings[0].Summary, "input/output error") ||
		!strings.Contains(bundle.ToolFindings[0].Summary, "/mnt/zurg/movies/Dune (2021)/Dune.mkv") {
		t.Errorf("dd_readability_test summary lost error or path: %q", bundle.ToolFindings[0].Summary)
	}
	if !strings.Contains(bundle.ToolFindings[1].Summary, "missing_episodes=1") ||
		!strings.Contains(bundle.ToolFindings[1].Summary, "total_episodes=200") {
		t.Errorf("arr_media_status summary lost counts: %q", bundle.ToolFindings[1].Summary)
	}
}

func TestControlReviewer_VerdictValidationAndFencedJSON(t *testing.T) {
	t.Parallel()
	fencedSuggest := "```json\n" +
		`{"verdict":"suggest_alternative","reason":"repeat","alternative_action":"check_logs"}` +
		"\n```"
	cases := []struct {
		name        string
		reply       string
		wantVerdict string
		wantAlt     string
		wantErr     bool
	}{
		{
			name:        "fenced suggest_alternative",
			reply:       fencedSuggest,
			wantVerdict: agent.VerdictSuggestAlternative,
			wantAlt:     "check_logs",
		},
		{
			name:        "escalate_to_owner",
			reply:       `{"verdict":"escalate_to_owner","reason":"hallucinated path"}`,
			wantVerdict: agent.VerdictEscalateToOwner,
		},
		{
			name:    "unknown verdict rejected",
			reply:   `{"verdict":"maybe","reason":"unsure"}`,
			wantErr: true,
		},
		{
			name:    "non json rejected",
			reply:   "looks fine to me",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeChatReply(w, tc.reply)
			}))
			t.Cleanup(srv.Close)

			ctrl := agent.NewControlReviewer(newTestLLMClient(srv), "control-model", slog.New(slog.DiscardHandler))
			verdict, err := ctrl.Review(t.Context(), agent.ControlReviewInput{Proposal: "test proposal"})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got verdict %+v, want error", verdict)
				}
				return
			}
			if err != nil {
				t.Fatalf("Review error: %v", err)
			}
			if verdict.Verdict != tc.wantVerdict || verdict.AlternativeAction != tc.wantAlt {
				t.Errorf("verdict = %+v, want (%q, alt=%q)", verdict, tc.wantVerdict, tc.wantAlt)
			}
		})
	}
}

func TestExtractToolFindings_BoundsCountAndPreservesUTF8(t *testing.T) {
	t.Parallel()
	conv := make([]openai.ChatCompletionMessage, 0, overCapToolCallCount*messagesPerToolRound)
	bigUTF8 := strings.Repeat("日本語エラー", utf8RepeatCount)
	for i := range overCapToolCallCount {
		id := "call-" + strconv.Itoa(i)
		conv = append(conv,
			openai.ChatCompletionMessage{
				Role: openai.ChatMessageRoleAssistant,
				ToolCalls: []openai.ToolCall{{
					ID:   id,
					Type: openai.ToolTypeFunction,
					Function: openai.FunctionCall{
						Name:      "tool_" + strconv.Itoa(i),
						Arguments: `{"note":"` + bigUTF8 + `"}`,
					},
				}},
			},
			openai.ChatCompletionMessage{
				Role:       openai.ChatMessageRoleTool,
				ToolCallID: id,
				Content:    bigUTF8,
			},
		)
	}

	findings := agent.ExtractToolFindings(conv)
	if len(findings) != expectedCappedFindings {
		t.Fatalf("findings len = %d, want %d", len(findings), expectedCappedFindings)
	}
	if findings[0].Tool != "tool_5" || findings[len(findings)-1].Tool != "tool_24" {
		t.Errorf("kept tools [%s .. %s], want [tool_5 .. tool_24]",
			findings[0].Tool, findings[len(findings)-1].Tool)
	}
	for _, f := range findings {
		if !utf8.ValidString(f.Args) || !utf8.ValidString(f.Summary) {
			t.Errorf("invalid UTF-8 in finding %+v", f)
		}
		if len(f.Summary) > maxSummaryBytes {
			t.Errorf("summary len = %d, want <= %d", len(f.Summary), maxSummaryBytes)
		}
	}
}

func TestControlReviewer_IncludesPreFixBaselineWithoutToolCalls(t *testing.T) {
	t.Parallel()
	const (
		preFixEpisodeCount = 10
		preFixBytesRead    = int64(4096)
	)
	var capturedReq openai.ChatCompletionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &capturedReq)
		writeChatReply(w, `{"verdict":"approve","reason":"pre_fix baseline supports proposal"}`)
	}))
	t.Cleanup(srv.Close)

	wantPreFix := &agent.FixSignature{
		Path:         "/mnt/zurg/tv/Andor/Andor.S02E05.mkv",
		SourceCount:  1,
		EpisodeCount: preFixEpisodeCount,
		DDBytesRead:  preFixBytesRead,
		DDError:      "input/output error after 4096 bytes",
		ArrChecked:   true,
		ArrHasFile:   true,
	}
	ctrl := agent.NewControlReviewer(newTestLLMClient(srv), "control-model", slog.New(slog.DiscardHandler))
	verdict, err := ctrl.Review(t.Context(), agent.ControlReviewInput{
		IncidentID: "inc-prefix-1",
		What:       "cant_play",
		Title:      "Andor",
		Proposal:   "The agent proposes to autonomously apply \"decypharr_repair_sweep\"",
		RiskReason: "the agent's own confidence in this diagnosis is low",
		Diagnosis: &agent.DiagnosticResult{
			RootCause:     "corrupted debrid mount stream from baseline probe",
			Confidence:    "low",
			PrimaryAction: "decypharr_repair_sweep",
			PrimaryReason: "baseline dd probe failed with I/O error",
			PreFix:        wantPreFix,
		},
		Conversation: []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: controlSystemPromptCanary},
			{Role: openai.ChatMessageRoleUser, Content: "Baseline pre-fix probe already injected"},
		},
	})
	if err != nil {
		t.Fatalf("Review error: %v", err)
	}
	if verdict.Verdict != agent.VerdictApprove {
		t.Fatalf("verdict = %q, want %q", verdict.Verdict, agent.VerdictApprove)
	}
	if len(capturedReq.Messages) != expectedControlMessages {
		t.Fatalf("messages = %d, want %d", len(capturedReq.Messages), expectedControlMessages)
	}

	jsonPart, _, found := strings.Cut(capturedReq.Messages[1].Content, "\n\n")
	if !found {
		t.Fatalf("unexpected user message layout: %q", capturedReq.Messages[1].Content)
	}
	var bundle struct {
		Diagnosis struct {
			PreFix *agent.FixSignature `json:"pre_fix"`
		} `json:"diagnosis"`
		ToolFindings []agent.ControlToolFinding `json:"tool_findings"`
	}
	if unmarshalErr := json.Unmarshal([]byte(jsonPart), &bundle); unmarshalErr != nil {
		t.Fatalf("unmarshal bundle: %v\nraw=%s", unmarshalErr, jsonPart)
	}
	if len(bundle.ToolFindings) != 0 {
		t.Fatalf("tool_findings = %+v, want empty when baseline reused without tool calls", bundle.ToolFindings)
	}
	if bundle.Diagnosis.PreFix == nil {
		t.Fatalf("diagnosis.pre_fix missing from control bundle:\n%s", jsonPart)
	}
	if *bundle.Diagnosis.PreFix != *wantPreFix {
		t.Errorf("diagnosis.pre_fix = %+v, want %+v", *bundle.Diagnosis.PreFix, *wantPreFix)
	}
}
