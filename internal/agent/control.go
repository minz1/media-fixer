package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/db"
)

const (
	VerdictApprove            = "approve"
	VerdictSuggestAlternative = "suggest_alternative"
	VerdictEscalateToOwner    = "escalate_to_owner"
)

const (
	controlMessageCount      = 2
	maxControlToolFindings   = 20
	maxControlToolArgsLen    = 200
	maxControlToolSummaryLen = 400
	maxControlFieldValueLen  = 140
	maxControlArrayPreview   = 2
	maxControlUserDescLen    = 400
	maxControlProposalLen    = 1200
	maxControlHistoryEntries = 20
	maxControlHistoryLineLen = 220
	controlEllipsis          = "..."
	controlReviewFooter      = "\n\nPlease review and return your verdict as JSON."
	fenceLen                 = 3
	floatBitSize             = 64
)

type ControlVerdict struct {
	Verdict           string `json:"verdict"`
	Reason            string `json:"reason"`
	AlternativeAction string `json:"alternative_action,omitempty"`
}

type ControlReviewInput struct {
	IncidentID      string
	What            string
	Title           string
	MediaType       string
	UserDescription string
	JellyfinItemID  string
	Proposal        string
	Diagnosis       *DiagnosticResult
	RiskReason      string
	ActionHistory   []string
	Conversation    []openai.ChatCompletionMessage
	Reporters       []string
	Pseudonyms      []db.PseudonymEntry
}

type ControlToolFinding struct {
	Tool    string `json:"tool"`
	Args    string `json:"args,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type controlIncidentMeta struct {
	ID              string `json:"id,omitempty"`
	What            string `json:"what,omitempty"`
	Title           string `json:"title,omitempty"`
	MediaType       string `json:"media_type,omitempty"`
	UserDescription string `json:"user_description,omitempty"`
	JellyfinItemID  string `json:"jellyfin_item_id,omitempty"`
}

type controlDiagnosisSummary struct {
	RootCause        string         `json:"root_cause,omitempty"`
	Confidence       string         `json:"confidence,omitempty"`
	PrimaryAction    string         `json:"primary_action,omitempty"`
	PrimaryReason    string         `json:"primary_reason,omitempty"`
	FallbackAction   string         `json:"fallback_action,omitempty"`
	EscalateAction   string         `json:"escalate_action,omitempty"`
	EscalateParams   map[string]any `json:"escalate_params,omitempty"`
	RequiresApproval bool           `json:"requires_approval,omitempty"`
	PreFix           *FixSignature  `json:"pre_fix,omitempty"`
}

type controlBundle struct {
	Incident      controlIncidentMeta      `json:"incident,omitzero"`
	Proposal      string                   `json:"proposal,omitempty"`
	RiskReason    string                   `json:"risk_reason,omitempty"`
	Diagnosis     *controlDiagnosisSummary `json:"diagnosis,omitempty"`
	ActionHistory []string                 `json:"action_history,omitempty"`
	ToolFindings  []ControlToolFinding     `json:"tool_findings,omitempty"`
}

func extractJSONObject(content string) string {
	trimmed := strings.TrimSpace(content)
	if fenced := strings.Index(trimmed, "```"); fenced >= 0 {
		rest := trimmed[fenced+fenceLen:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			rest = rest[:end]
		}
		trimmed = strings.TrimSpace(rest)
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start < 0 || end <= start {
		return trimmed
	}
	return trimmed[start : end+1]
}

type ControlReviewer struct {
	llm    *openai.Client
	model  string
	log    *slog.Logger
	health *LLMHealth
}

func NewControlReviewer(llm *openai.Client, model string, log *slog.Logger) *ControlReviewer {
	return &ControlReviewer{llm: llm, model: model, log: log}
}

func (r *ControlReviewer) SetLLMHealth(h *LLMHealth) {
	r.health = h
}

const controlSystemPrompt = `You are a control reviewer for an automated media-stack diagnostic agent.
The diagnostic agent has examined a playback incident and reached a conclusion that a second
opinion is being requested on before it proceeds. This happens for one of two reasons, stated in
the message below: either the agent itself flagged the action as needing owner approval, or the
system flagged an otherwise-autonomous action as risky (e.g. it repeats something already tried
and failed on this incident, or the agent's own confidence is low).

Your job is to review the agent's reasoning and return one of three verdicts:

- "approve": The agent's proposal is reasonable as stated — let it proceed the way the agent
  intended (whether that means owner approval or immediate autonomous action).
- "suggest_alternative": The agent missed a less destructive fix, or is about to repeat something
  that already failed without accounting for that. Provide the alternative.
- "escalate_to_owner": Something looks wrong with the diagnosis (contradictory evidence,
  hallucinated path, repeating a failed action without acknowledging it, etc.), regardless of
  which of the two reasons triggered this review. Notify the owner with a flag that the diagnosis
  may be unreliable.

Respond with ONLY valid JSON matching this schema — no prose, no markdown:
{
  "verdict": "approve" | "suggest_alternative" | "escalate_to_owner",
  "reason": "<concise explanation>",
  "alternative_action": "<only when verdict is suggest_alternative, otherwise omit>"
}`

func ExtractToolFindings(conversation []openai.ChatCompletionMessage) []ControlToolFinding {
	if len(conversation) == 0 {
		return nil
	}
	findings := make([]ControlToolFinding, 0)
	byCallID := make(map[string]int)
	for _, msg := range conversation {
		switch msg.Role {
		case openai.ChatMessageRoleAssistant:
			for _, tc := range msg.ToolCalls {
				if tc.Function.Name == "" || tc.Function.Name == toolCompleteDiagnosis {
					continue
				}
				idx := len(findings)
				findings = append(findings, ControlToolFinding{
					Tool: tc.Function.Name,
					Args: compactToolArgs(tc.Function.Arguments),
				})
				if tc.ID != "" {
					byCallID[tc.ID] = idx
				}
			}
		case openai.ChatMessageRoleTool:
			idx, ok := byCallID[msg.ToolCallID]
			if !ok {
				continue
			}
			findings[idx].Summary = compactToolOutput(msg.Content)
		}
	}
	if len(findings) > maxControlToolFindings {
		findings = findings[len(findings)-maxControlToolFindings:]
	}
	return findings
}

func buildControlReviewMessage(input ControlReviewInput) string {
	bundle := controlBundle{
		Incident: controlIncidentMeta{
			ID:              input.IncidentID,
			What:            input.What,
			Title:           input.Title,
			MediaType:       input.MediaType,
			UserDescription: collapseAndTruncate(input.UserDescription, maxControlUserDescLen),
			JellyfinItemID:  input.JellyfinItemID,
		},
		Proposal:      truncateUTF8(strings.TrimSpace(input.Proposal), maxControlProposalLen),
		RiskReason:    strings.TrimSpace(input.RiskReason),
		ActionHistory: compactHistoryEntries(input.ActionHistory),
		ToolFindings:  ExtractToolFindings(input.Conversation),
	}
	if input.Diagnosis != nil {
		bundle.Diagnosis = &controlDiagnosisSummary{
			RootCause:        input.Diagnosis.RootCause,
			Confidence:       input.Diagnosis.Confidence,
			PrimaryAction:    input.Diagnosis.PrimaryAction,
			PrimaryReason:    input.Diagnosis.PrimaryReason,
			FallbackAction:   input.Diagnosis.FallbackAction,
			EscalateAction:   input.Diagnosis.EscalateAction,
			EscalateParams:   input.Diagnosis.EscalateParams,
			RequiresApproval: input.Diagnosis.RequiresApproval,
			PreFix:           input.Diagnosis.PreFix,
		}
	}
	payload, err := json.Marshal(bundle)
	if err != nil {
		return bundle.Proposal + controlReviewFooter
	}
	return string(payload) + controlReviewFooter
}

func compactHistoryEntries(entries []string) []string {
	if len(entries) == 0 {
		return nil
	}
	start := 0
	if len(entries) > maxControlHistoryEntries {
		start = len(entries) - maxControlHistoryEntries
	}
	out := make([]string, 0, len(entries)-start)
	for _, entry := range entries[start:] {
		cleaned := collapseAndTruncate(entry, maxControlHistoryLineLen)
		if cleaned != "" {
			out = append(out, cleaned)
		}
	}
	return out
}

func compactToolArgs(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
		return summarizeJSONObject(obj, maxControlToolArgsLen)
	}
	return collapseAndTruncate(trimmed, maxControlToolArgsLen)
}

func compactToolOutput(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var val any
	if err := json.Unmarshal([]byte(trimmed), &val); err != nil {
		return collapseAndTruncate(trimmed, maxControlToolSummaryLen)
	}
	switch v := val.(type) {
	case map[string]any:
		return summarizeJSONObject(v, maxControlToolSummaryLen)
	case []any:
		return summarizeJSONArray(v, maxControlToolSummaryLen)
	default:
		return collapseAndTruncate(trimmed, maxControlToolSummaryLen)
	}
}

func priorityOutputKeys() []string {
	return []string{
		"error", "err", "ok", "status", "state", "found", "exists", "has_file",
		"transcode", "history_transcode", "anchor", "window_from", "window_to",
		"history_window_from", "history_window_to",
		"path", "file_path", "item_id", "id", "series_id", "movie_id", "episode_id",
		"title", "count", "total", "bytes_read", "missing_episodes", "total_episodes",
		"broken_count", "reason", "message", "action", "truncated",
	}
}

func orderedObjectKeys(obj map[string]any) []string {
	keys := make([]string, 0, len(obj))
	seen := make(map[string]bool, len(obj))
	for _, k := range priorityOutputKeys() {
		if _, ok := obj[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	rest := make([]string, 0, len(obj)-len(seen))
	for k := range obj {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	slices.Sort(rest)
	return append(keys, rest...)
}

func summarizeJSONObject(obj map[string]any, maxLen int) string {
	if len(obj) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, k := range orderedObjectKeys(obj) {
		entry := k + "=" + compactJSONValue(obj[k])
		sep := ""
		if i > 0 {
			sep = ", "
		}
		if sb.Len()+len(sep)+len(entry) > maxLen {
			if sb.Len() == 0 {
				return truncateUTF8(entry, maxLen)
			}
			sb.WriteString(", " + controlEllipsis)
			break
		}
		sb.WriteString(sep)
		sb.WriteString(entry)
	}
	return sb.String()
}

func summarizeJSONArray(arr []any, maxLen int) string {
	n := len(arr)
	if n == 0 {
		return "[]"
	}
	limit := min(n, maxControlArrayPreview)
	parts := make([]string, 0, limit)
	for i := range limit {
		parts = append(parts, compactJSONValue(arr[i]))
	}
	body := strings.Join(parts, "; ")
	if n > limit {
		body += "; " + controlEllipsis
	}
	return truncateUTF8("["+strconv.Itoa(n)+" items: "+body+"]", maxLen)
}

func compactJSONValue(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case string:
		return collapseAndTruncate(val, maxControlFieldValueLen)
	case bool:
		return strconv.FormatBool(val)
	case float64:
		return strconv.FormatFloat(val, 'f', -1, floatBitSize)
	case []any:
		return summarizeJSONArray(val, maxControlFieldValueLen)
	case map[string]any:
		return "{" + summarizeJSONObject(val, maxControlFieldValueLen) + "}"
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return ""
		}
		return collapseAndTruncate(string(b), maxControlFieldValueLen)
	}
}

func collapseAndTruncate(s string, maxBytes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	return truncateUTF8(collapsed, maxBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(controlEllipsis) {
		return controlEllipsis[:maxBytes]
	}
	limit := maxBytes - len(controlEllipsis)
	cut := 0
	for i := range s {
		if i > limit {
			break
		}
		cut = i
	}
	return s[:cut] + controlEllipsis
}

func (r *ControlReviewer) Review(
	ctx context.Context,
	input ControlReviewInput,
) (*ControlVerdict, error) {
	messages := make([]openai.ChatCompletionMessage, 0, controlMessageCount)
	messages = append(messages,
		openai.ChatCompletionMessage{
			Role:    openai.ChatMessageRoleSystem,
			Content: controlSystemPrompt,
		},
		openai.ChatCompletionMessage{
			Role:    openai.ChatMessageRoleUser,
			Content: buildControlReviewMessage(input),
		},
	)

	p := LoadPseudonymizer(input.Pseudonyms)
	for _, rep := range input.Reporters {
		p.TokenForUser(rep)
	}
	req := p.TokenizeRequest(openai.ChatCompletionRequest{
		Model:    r.model,
		Messages: messages,
		ResponseFormat: &openai.ChatCompletionResponseFormat{
			Type: openai.ChatCompletionResponseFormatTypeJSONObject,
		},
	})
	resp, err := r.llm.CreateChatCompletion(ctx, req)
	if err != nil {
		if _, cfgErr, status, msg := classifyLLMError(err); cfgErr {
			ce := &LLMConfigError{
				Role: LLMRoleControl, Model: r.model, StatusCode: status, Message: msg, Err: err,
			}
			r.health.ReportConfigError(ctx, ce)
			return nil, fmt.Errorf("control review llm: %w", ce)
		}
		return nil, fmt.Errorf("control review llm: %w", err)
	}

	if len(resp.Choices) == 0 {
		return nil, errNoChoices
	}
	r.health.RecordSuccess(LLMRoleControl, r.model)
	raw := extractJSONObject(p.Detokenize(resp.Choices[0].Message.Content))
	var verdict ControlVerdict
	if decodeErr := json.Unmarshal([]byte(raw), &verdict); decodeErr != nil {
		r.log.WarnContext(ctx, "control reviewer returned non-JSON", "raw", raw, "error", decodeErr)
		return nil, fmt.Errorf("control review parse: %w", decodeErr)
	}

	switch verdict.Verdict {
	case VerdictApprove, VerdictSuggestAlternative, VerdictEscalateToOwner:
	default:
		return nil, fmt.Errorf("control review: unexpected verdict %q", verdict.Verdict)
	}

	r.log.InfoContext(ctx, "control review complete", "verdict", verdict.Verdict, "reason", verdict.Reason)

	return &verdict, nil
}
