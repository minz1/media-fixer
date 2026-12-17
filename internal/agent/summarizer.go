package agent

import (
	"context"
	"fmt"
	"strings"

	openai "github.com/sashabaranov/go-openai"
)

const summaryPrompt = `You are summarizing an interrupted media diagnostic session for hand-off to a fresh agent run.

Produce a concise fact sheet in plain text covering:
- What the incident was (title, problem type, Jellyfin item ID if known)
- What was discovered (file paths, error codes, PlaybackInfo results, disk info, torrent state)
- What autonomous actions were taken and their outcomes
- What is still unresolved or uncertain and should be tried next

Be specific — include exact paths, error codes, and tool results. Omit conversational filler.`

type Summarizer struct {
	llm    *openai.Client
	model  string
	health *LLMHealth
}

func NewSummarizer(llm *openai.Client, model string) *Summarizer {
	return &Summarizer{llm: llm, model: model}
}

func (s *Summarizer) SetLLMHealth(h *LLMHealth) {
	s.health = h
}

// Summarize converts a stored conversation into a plain-text fact sheet.
// Returns ("", nil) when messages is empty.
func (s *Summarizer) Summarize(ctx context.Context, messages []openai.ChatCompletionMessage) (string, error) {
	if len(messages) == 0 {
		return "", nil
	}

	var sb strings.Builder
	for _, m := range messages {
		if m.Role == openai.ChatMessageRoleSystem {
			continue
		}
		fmt.Fprintf(&sb, "%s: ", m.Role)
		if m.Content != "" {
			sb.WriteString(m.Content)
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&sb, " [tool_call %s(%s)]", tc.Function.Name, tc.Function.Arguments)
		}
		sb.WriteString("\n")
	}

	return s.Complete(ctx, summaryPrompt, sb.String())
}

// Complete runs one tool-less completion: a system message, then a user message.
func (s *Summarizer) Complete(ctx context.Context, system, user string) (string, error) {
	resp, err := s.llm.CreateChatCompletion(ctx, openai.ChatCompletionRequest{
		Model: s.model,
		Messages: []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: system},
			{Role: openai.ChatMessageRoleUser, Content: user},
		},
	})
	if err != nil {
		if _, cfgErr, status, msg := classifyLLMError(err); cfgErr {
			ce := &LLMConfigError{
				Role: LLMRoleSummarizer, Model: s.model, StatusCode: status, Message: msg, Err: err,
			}
			s.health.ReportConfigError(ctx, ce)
			return "", fmt.Errorf("summarize: %w", ce)
		}
		return "", fmt.Errorf("summarize: %w", err)
	}
	if len(resp.Choices) == 0 {
		return "", errNoChoices
	}
	s.health.RecordSuccess(LLMRoleSummarizer, s.model)
	return resp.Choices[0].Message.Content, nil
}
