package agent

import (
	"context"
	"fmt"

	openai "github.com/sashabaranov/go-openai"
)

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

func (s *Summarizer) Complete(ctx context.Context, system, user string) (string, error) {
	p := NewPseudonymizer()
	req := p.TokenizeRequest(openai.ChatCompletionRequest{
		Model: s.model,
		Messages: []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: system},
			{Role: openai.ChatMessageRoleUser, Content: user},
		},
	})
	resp, err := s.llm.CreateChatCompletion(ctx, req)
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
	return p.Detokenize(resp.Choices[0].Message.Content), nil
}
