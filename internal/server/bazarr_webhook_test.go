package server_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident"
	"github.com/minz1/mediafixer/internal/incident/lifecycle"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
	"github.com/minz1/mediafixer/internal/journal"
	"github.com/minz1/mediafixer/internal/operation"
	"github.com/minz1/mediafixer/internal/server"
)

func postBazarr(t *testing.T, ts *httptest.Server, query string, auth func(*http.Request)) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/ingest/bazarr"+query,
		strings.NewReader(`{"message":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if auth != nil {
		auth(req)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(50 * time.Millisecond):
		return false
	}
}

func TestC10_BazarrIngestAuth(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	if code := postBazarr(t, ts, "?ep=1", basic("b", "hook")); code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured status %d, want 503", code)
	}
	srv.SetBazarrWebhook("hook", &agent.BazarrWaits{})
	for _, tc := range []struct {
		query string
		auth  func(*http.Request)
	}{{"?ep=1", nil}, {"?ep=1", basic("b", "nope")}, {"?ep=1", bearer("hook")}, {"?ep=1&token=hook", nil}} {
		if code := postBazarr(t, ts, tc.query, tc.auth); code != http.StatusUnauthorized {
			t.Errorf("%s status %d, want 401", tc.query, code)
		}
	}
	for _, user := range []string{"bazarr", ""} {
		if code := postBazarr(t, ts, "?ep=1", basic(user, "hook")); code != http.StatusNoContent {
			t.Errorf("user %q status %d, want 204", user, code)
		}
	}
}

func TestC10_BazarrIngestWakesOnlyItsKey(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	waits := &agent.BazarrWaits{}
	srv.SetBazarrWebhook("hook", waits)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ep42, cancel42 := waits.Wait("ep:42")
	defer cancel42()
	ep43, cancel43 := waits.Wait("ep:43")
	defer cancel43()
	movie7, cancelM := waits.Wait("movie:7")
	defer cancelM()

	if code := postBazarr(t, ts, "?ep=42&series=3", basic("", "hook")); code != http.StatusNoContent {
		t.Fatalf("status %d", code)
	}
	if !closed(ep42) || closed(ep43) || closed(movie7) {
		t.Fatal("ep=42 must close only ep:42")
	}
	for _, q := range []string{"?movie=7", "?ep=&movie=7", "?ep=%7Bbazarr_episode_id%7D&movie=7"} {
		m, c := waits.Wait("movie:7")
		if code := postBazarr(t, ts, q, basic("", "hook")); code != http.StatusNoContent {
			t.Fatalf("%s status %d", q, code)
		}
		if !closed(m) {
			t.Errorf("%s did not wake movie:7", q)
		}
		c()
	}
	if code := postBazarr(t, ts, "?ep=99", basic("", "hook")); code != http.StatusNoContent {
		t.Fatalf("no-waiter status %d", code)
	}
	if closed(ep43) {
		t.Fatal("ep:43 woken by other pushes")
	}
}

func TestC10_NilWaitsSafe(t *testing.T) {
	t.Parallel()
	var w *agent.BazarrWaits
	ch, cancel := w.Wait("ep:1")
	if ch != nil {
		t.Fatal("nil Wait must return a nil channel")
	}
	cancel()
	w.Notify("ep:1")
}

type resyncWakeAgent struct {
	probed atomic.Int32
}

func (*resyncWakeAgent) Run(
	context.Context, *db.Incident, []openai.ChatCompletionMessage, agent.Gate,
) agent.RunExit {
	return agent.RunExit{}
}
func (*resyncWakeAgent) VerifyResolved(context.Context, string, string, *agent.FixSignature) bool {
	return false
}
func (*resyncWakeAgent) VerifySubtitle(context.Context, string, string) bool { return false }
func (*resyncWakeAgent) ScanRunning(context.Context) bool                    { return false }
func (*resyncWakeAgent) BuildSummarySeed(
	context.Context, *db.Incident, string,
) []openai.ChatCompletionMessage {
	return nil
}
func (*resyncWakeAgent) PlanEscalation(context.Context, *agent.DiagnosticResult, string) (any, error) {
	return struct{}{}, nil
}
func (*resyncWakeAgent) OperationFor(
	operation.Subject, *agent.DiagnosticResult, []byte,
) (operation.Spec, error) {
	return operation.Spec{}, nil
}
func (*resyncWakeAgent) CheckPendingOutcome(
	context.Context, *db.PendingOutcome,
) (*agent.PendingOutcomeObservation, error) {
	return &agent.PendingOutcomeObservation{}, nil
}
func (a *resyncWakeAgent) VerifyResync(context.Context, agent.ResyncCheck) agent.ResyncProbeResult {
	a.probed.Add(1)
	return agent.ResyncProbeResult{
		Status:  agent.ResyncFixed,
		Synced:  true,
		Summary: "Resynced en subtitles to the audio",
	}
}

func TestC10_BazarrIngestWakesVerifyingResync(t *testing.T) {
	t.Parallel()
	const (
		wakeWait = 3 * time.Second
		wakePoll = 10 * time.Millisecond
	)
	f, err := os.CreateTemp(t.TempDir(), "bazarr-wake-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	discard := slog.New(slog.DiscardHandler)
	ag := &resyncWakeAgent{}
	jrnl := journal.New(database)
	svc := incident.NewService(t.Context(), database, jrnl, ag, nil, nil, &stubNotifier{}, discard)
	t.Cleanup(func() { stopService(t, svc) })
	srv, err := server.New(":0", "/media", database, jrnl, svc, discard)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetBazarrWebhook("hook", &agent.BazarrWaits{})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	s := lifecycletest.Seed(t, database, lifecycletest.Spec{
		Title: "Show", What: agent.WhatSubtitles, State: lifecycle.Verifying,
	})
	lifecycletest.Force(t, database, s.ID, func(n *lifecycle.Snapshot) {
		n.NextCheck = time.Now().Add(time.Hour)
		n.Verify.Spec = lifecycle.VerifySpec{
			Kind:           lifecycle.VerifySubtitleResync,
			SubtitleItemID: "ep1",
			Language:       "eng",
			Resync:         &lifecycle.ResyncVerify{TargetKey: "ep:42", Path: "/tv/Show.S01E02.en.srt"},
		}
	})

	if code := postBazarr(t, ts, "?ep=42&series=1", basic("", "hook")); code != http.StatusNoContent {
		t.Fatalf("status %d, want 204", code)
	}
	deadline := time.Now().Add(wakeWait)
	for time.Now().Before(deadline) {
		got, getErr := database.GetIncidentSnapshot(t.Context(), s.ID)
		if getErr == nil && got.Status == lifecycle.AgentFixed {
			if ag.probed.Load() != 1 {
				t.Fatalf("VerifyResync calls = %d, want 1", ag.probed.Load())
			}
			return
		}
		time.Sleep(wakePoll)
	}
	got, _ := database.GetIncidentSnapshot(t.Context(), s.ID)
	t.Fatalf("incident did not resolve after /ingest/bazarr wake: status=%s probed=%d", got.Status, ag.probed.Load())
}
