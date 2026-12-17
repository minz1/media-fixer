package agent_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
	"github.com/minz1/mediafixer/internal/journal"
)

type alertCapture struct {
	mu    sync.Mutex
	cards []card.Card
	keys  []string
}

func (a *alertCapture) notify(_ context.Context, key string, c card.Card) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keys = append(a.keys, key)
	a.cards = append(a.cards, c)
	return nil
}

func (a *alertCapture) list() []card.Card {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]card.Card, len(a.cards))
	copy(out, a.cards)
	return out
}

func newTestLLMClient(srv *httptest.Server) *openai.Client {
	cfg := openai.DefaultConfig("test-key")
	cfg.BaseURL = srv.URL + "/v1"
	cfg.HTTPClient = srv.Client()
	return openai.NewClientWithConfig(cfg)
}

func writeOpenAIError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "invalid_request_error",
			"code":    status,
		},
	})
}

func writeChatReply(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "chatcmpl-1",
		"choices": []map[string]any{
			{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"},
		},
	})
}

type noopGate struct{}

func (noopGate) Claim(context.Context) error { return nil }
func (noopGate) Act(context.Context, string, map[string]any) (agent.Verdict, error) {
	return agent.GateAllowed, nil
}
func (noopGate) Gen() int64                         { return 1 }
func (noopGate) HoldStale(int)                      {}
func (noopGate) ActionLogged(context.Context)       {}
func (noopGate) Live(context.Context) agent.Verdict { return agent.GateAllowed }
func (noopGate) Calls() []agent.CallRecord          { return nil }
func (noopGate) Record(agent.CallRecord)            {}

func TestLLMCall_PermanentErrorsNotRetried(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		status    int
		wantAlert bool
	}{
		{"400 bad request", http.StatusBadRequest, false},
		{"401 unauthorized", http.StatusUnauthorized, true},
		{"402 payment required", http.StatusPaymentRequired, true},
		{"403 forbidden", http.StatusForbidden, true},
		{"404 model gone", http.StatusNotFound, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writeOpenAIError(w, tc.status, "model unavailable")
			}))
			defer srv.Close()

			database := newTestAgentDB(t)
			jrnl := journal.New(database)
			inc := &db.Incident{Status: db.StatusOpen, Source: "discord", What: "cant_play", Title: "Batman"}
			lifecycletest.Incident(t, database, inc)

			alerts := &alertCapture{}
			health := agent.NewLLMHealth(alerts.notify, slog.New(slog.DiscardHandler))
			ag := agent.New(newTestLLMClient(srv), "google/gemini-2.5-flash",
				&agent.Dispatcher{}, database, jrnl, slog.New(slog.DiscardHandler))
			ag.SetLLMHealth(health)
			ag.SetLLMRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})

			exit := ag.Run(context.Background(), inc, nil, noopGate{})
			if exit.State != agent.RunLLMFailed {
				t.Fatalf("state = %s, want %s", exit.State, agent.RunLLMFailed)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("http calls = %d, want 1 (permanent error must not retry)", got)
			}
			_, isCfg := agent.LLMConfigErrorOf(exit.Err)
			if isCfg != tc.wantAlert {
				t.Fatalf("isConfigError = %v, want %v (err=%v)", isCfg, tc.wantAlert, exit.Err)
			}
			gotAlerts := alerts.list()
			if tc.wantAlert && len(gotAlerts) != 1 {
				t.Fatalf("alerts = %d, want 1", len(gotAlerts))
			}
			if !tc.wantAlert && len(gotAlerts) != 0 {
				t.Fatalf("alerts = %d, want 0", len(gotAlerts))
			}
		})
	}
}

func TestLLMCall_TransientErrorsRetried(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writeOpenAIError(w, status, "try again")
			}))
			defer srv.Close()

			database := newTestAgentDB(t)
			jrnl := journal.New(database)
			inc := &db.Incident{Status: db.StatusOpen, Source: "discord", What: "cant_play", Title: "Dune"}
			lifecycletest.Incident(t, database, inc)

			alerts := &alertCapture{}
			health := agent.NewLLMHealth(alerts.notify, slog.New(slog.DiscardHandler))
			ag := agent.New(newTestLLMClient(srv), "google/gemini-3.5-flash-lite",
				&agent.Dispatcher{}, database, jrnl, slog.New(slog.DiscardHandler))
			ag.SetLLMHealth(health)
			ag.SetLLMRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})

			exit := ag.Run(context.Background(), inc, nil, noopGate{})
			if exit.State != agent.RunLLMFailed {
				t.Fatalf("state = %s, want %s", exit.State, agent.RunLLMFailed)
			}
			if got := calls.Load(); got != 3 {
				t.Fatalf("http calls = %d, want 3 (transient error must retry)", got)
			}
			if len(alerts.list()) != 0 {
				t.Fatalf("transient error must not send LLM misconfigured alert")
			}
		})
	}
}

func TestLLMHealth_DedupsResetsAndCoversSecondaryCallers(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			writeOpenAIError(w, http.StatusNotFound, "retired")
			return
		}
		writeChatReply(w, `{"verdict":"approve","reason":"ok"}`)
	}))
	defer srv.Close()

	alerts := &alertCapture{}
	health := agent.NewLLMHealth(alerts.notify, slog.New(slog.DiscardHandler))
	client := newTestLLMClient(srv)

	sum := agent.NewSummarizer(client, "bad/model")
	sum.SetLLMHealth(health)
	_, err1 := sum.Complete(context.Background(), "sys", "u1")
	_, err2 := sum.Complete(context.Background(), "sys", "u2")
	if _, ok := agent.LLMConfigErrorOf(err1); !ok {
		t.Fatalf("summarizer err1 = %v, want LLMConfigError", err1)
	}
	if _, ok := agent.LLMConfigErrorOf(err2); !ok {
		t.Fatalf("summarizer err2 = %v, want LLMConfigError", err2)
	}
	if got := len(alerts.list()); got != 1 {
		t.Fatalf("alerts after 2 identical summarizer 404s = %d, want 1", got)
	}

	fail.Store(false)
	if _, err := sum.Complete(context.Background(), "sys", "u3"); err != nil {
		t.Fatalf("summarizer recovery failed: %v", err)
	}
	fail.Store(true)
	if _, err := sum.Complete(context.Background(), "sys", "u4"); err == nil {
		t.Fatal("expected error after regression")
	}
	if got := len(alerts.list()); got != 2 {
		t.Fatalf("alerts after recovery+regression = %d, want 2", got)
	}

	ctrl := agent.NewControlReviewer(client, "bad/control", slog.New(slog.DiscardHandler))
	ctrl.SetLLMHealth(health)
	_, errCtrl := ctrl.Review(context.Background(), agent.ControlReviewInput{Proposal: "prop"})
	if _, ok := agent.LLMConfigErrorOf(errCtrl); !ok {
		t.Fatalf("control err = %v, want LLMConfigError", errCtrl)
	}
	if got := len(alerts.list()); got != 3 {
		t.Fatalf("alerts including control reviewer 404 = %d, want 3", got)
	}
}

func TestManualFinding_LLMConfigError(t *testing.T) {
	t.Parallel()
	ce := &agent.LLMConfigError{
		Role: agent.LLMRoleAgent, Model: "google/gemini-2.5-flash",
		StatusCode: http.StatusNotFound, Message: "no provider serves this model",
	}
	f := agent.ManualFindingForTest(agent.RunLLMFailed, ce)
	if !strings.Contains(f.RootCause, "LLM misconfigured (HTTP 404)") {
		t.Errorf("RootCause = %q", f.RootCause)
	}
	if !strings.Contains(f.PrimaryReason, "Rerun") {
		t.Errorf("PrimaryReason = %q, want guidance to Rerun after fixing config", f.PrimaryReason)
	}
}

func TestModelProbe(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	t.Run("missing model alerts once", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "google/gemini-3.5-flash-lite"}},
			})
		}))
		defer srv.Close()

		alerts := &alertCapture{}
		health := agent.NewLLMHealth(alerts.notify, slog.New(slog.DiscardHandler))
		probe := &agent.ModelProbe{
			Targets: []agent.ModelTarget{{
				Role: agent.LLMRoleAgent, BaseURL: srv.URL + "/v1", APIKey: "k", Model: "google/gemini-2.5-flash",
			}},
			Health: health,
			Client: srv.Client(),
			Now:    func() time.Time { return now },
		}
		probe.ProbeOnce(context.Background())
		probe.ProbeOnce(context.Background())
		got := alerts.list()
		if len(got) != 1 {
			t.Fatalf("alerts = %d, want 1", len(got))
		}
		if !strings.Contains(got[0].Title, "google/gemini-2.5-flash") {
			t.Errorf("title = %q", got[0].Title)
		}
	})

	t.Run("expiring soon alerts once and far expiry stays quiet", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "model/soon", "expiration_date": "2026-12-25"},
					{"id": "model/later", "expiration_date": "2027-06-01"},
					{"id": "model/nitro-base"},
				},
			})
		}))
		defer srv.Close()

		alerts := &alertCapture{}
		health := agent.NewLLMHealth(alerts.notify, slog.New(slog.DiscardHandler))
		probe := &agent.ModelProbe{
			Targets: []agent.ModelTarget{
				{Role: agent.LLMRoleAgent, BaseURL: srv.URL + "/v1", Model: "model/soon"},
				{Role: agent.LLMRoleControl, BaseURL: srv.URL + "/v1", Model: "model/later"},
				{Role: "extra", BaseURL: srv.URL + "/v1", Model: "model/nitro-base:nitro"},
			},
			Health: health,
			Client: srv.Client(),
			Now:    func() time.Time { return now },
		}
		probe.ProbeOnce(context.Background())
		probe.ProbeOnce(context.Background())
		got := alerts.list()
		if len(got) != 1 {
			t.Fatalf("alerts = %d, want 1 (%+v)", len(got), got)
		}
		if !strings.Contains(got[0].Title, "model/soon") || !strings.Contains(got[0].Title, "2026-12-25") {
			t.Errorf("title = %q", got[0].Title)
		}
	})

	t.Run("failed probe does not alert", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()

		alerts := &alertCapture{}
		health := agent.NewLLMHealth(alerts.notify, slog.New(slog.DiscardHandler))
		probe := &agent.ModelProbe{
			Targets: []agent.ModelTarget{{
				Role: agent.LLMRoleAgent, BaseURL: srv.URL + "/v1", Model: "google/gemini-3.5-flash-lite",
			}},
			Health: health,
			Client: srv.Client(),
			Now:    func() time.Time { return now },
		}
		probe.ProbeOnce(context.Background())
		if got := len(alerts.list()); got != 0 {
			t.Fatalf("failed probe alerts = %d, want 0", got)
		}
	})
}
