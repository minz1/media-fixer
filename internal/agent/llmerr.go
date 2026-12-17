package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/card"
)

const (
	LLMRoleAgent      = "agent"
	LLMRoleSummarizer = "summarizer"
	LLMRoleControl    = "control"

	maxLLMMessageLen = 280
)

type LLMConfigError struct {
	Role       string
	Model      string
	StatusCode int
	Message    string
	Err        error
}

func (e *LLMConfigError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("llm misconfigured (%s, model %s, HTTP %d): %s", e.Role, e.Model, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("llm misconfigured (%s, model %s, HTTP %d)", e.Role, e.Model, e.StatusCode)
}

func (e *LLMConfigError) Unwrap() error {
	return e.Err
}

func LLMConfigErrorOf(err error) (*LLMConfigError, bool) {
	return errors.AsType[*LLMConfigError](err)
}

func classifyLLMError(err error) (bool, bool, int, string) {
	if err == nil || errors.Is(err, errNoChoices) {
		return false, false, 0, ""
	}
	if apiErr, ok := errors.AsType[*openai.APIError](err); ok {
		return classifyHTTPStatus(apiErr.HTTPStatusCode, apiErr.Message)
	}
	if reqErr, ok := errors.AsType[*openai.RequestError](err); ok {
		msg := strings.TrimSpace(string(reqErr.Body))
		if msg == "" {
			msg = reqErr.HTTPStatus
		}
		if msg == "" && reqErr.Err != nil {
			msg = reqErr.Err.Error()
		}
		return classifyHTTPStatus(reqErr.HTTPStatusCode, msg)
	}
	return false, false, 0, ""
}

func classifyHTTPStatus(status int, message string) (bool, bool, int, string) {
	if status == 0 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError {
		return false, false, status, message
	}
	if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		cfg := status == http.StatusUnauthorized ||
			status == http.StatusPaymentRequired ||
			status == http.StatusForbidden ||
			status == http.StatusNotFound
		return true, cfg, status, message
	}
	return false, false, status, message
}

func shortLLMMessage(msg string) string {
	clean := strings.Join(strings.Fields(msg), " ")
	runes := []rune(clean)
	if len(runes) <= maxLLMMessageLen {
		return clean
	}
	return string(runes[:maxLLMMessageLen-1]) + "…"
}

type LLMAlertFunc func(ctx context.Context, key string, c card.Card) error

type LLMHealth struct {
	mu      sync.Mutex
	alerted map[string]bool
	seq     int64
	notify  LLMAlertFunc
	now     func() time.Time
	log     *slog.Logger
}

func NewLLMHealth(notify LLMAlertFunc, log *slog.Logger) *LLMHealth {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &LLMHealth{
		alerted: make(map[string]bool),
		notify:  notify,
		now:     time.Now,
		log:     log,
	}
}

func (h *LLMHealth) ReportConfigError(ctx context.Context, ce *LLMConfigError) {
	if h == nil || ce == nil {
		return
	}
	dedupKey := fmt.Sprintf("%s\x00%s\x00%d", ce.Role, ce.Model, ce.StatusCode)
	msg := shortLLMMessage(ce.Message)
	title := fmt.Sprintf("LLM misconfigured: %d", ce.StatusCode)
	if msg != "" {
		title = fmt.Sprintf("LLM misconfigured: %d %s", ce.StatusCode, msg)
	}
	body := fmt.Sprintf(
		"Role: %s · Model: %s\nAffected incidents were sent to manual review and can be re-run once fixed.",
		ce.Role, ce.Model,
	)
	h.alertOnce(ctx, dedupKey, "llm-config", card.Card{
		Tone:  card.Alert,
		Title: title,
		Body:  body,
	})
}

func (h *LLMHealth) ReportProbeFinding(ctx context.Context, role, model, condition string, c card.Card) {
	if h == nil {
		return
	}
	dedupKey := role + "\x00" + model + "\x00probe:" + condition
	h.alertOnce(ctx, dedupKey, "llm-probe-"+condition, c)
}

func (h *LLMHealth) RecordSuccess(role, model string) {
	if h == nil {
		return
	}
	prefix := role + "\x00" + model + "\x00"
	h.mu.Lock()
	defer h.mu.Unlock()
	for k := range h.alerted {
		if strings.HasPrefix(k, prefix) && !strings.HasPrefix(k, prefix+"probe:") {
			delete(h.alerted, k)
		}
	}
}

func (h *LLMHealth) ClearProbeFindings(role, model string) {
	if h == nil {
		return
	}
	prefix := role + "\x00" + model + "\x00probe:"
	h.mu.Lock()
	defer h.mu.Unlock()
	for k := range h.alerted {
		if strings.HasPrefix(k, prefix) {
			delete(h.alerted, k)
		}
	}
}

func (h *LLMHealth) alertOnce(ctx context.Context, dedupKey, keyPrefix string, c card.Card) {
	h.mu.Lock()
	if h.alerted[dedupKey] || h.notify == nil {
		h.mu.Unlock()
		return
	}
	h.seq++
	outboxKey := fmt.Sprintf("%s:%d:%d", keyPrefix, h.now().UnixNano(), h.seq)
	h.alerted[dedupKey] = true
	notify := h.notify
	h.mu.Unlock()

	if err := notify(context.WithoutCancel(ctx), outboxKey, c); err != nil {
		h.mu.Lock()
		delete(h.alerted, dedupKey)
		h.mu.Unlock()
		h.log.WarnContext(ctx, "enqueue llm alert failed", "key", outboxKey, "error", err)
	}
}
