package incident_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
	"github.com/minz1/mediafixer/internal/journal"
)

const staleAge = 20 * time.Minute

func newReopenedIncident(t *testing.T, _ time.Duration) (*db.DB, *db.Incident) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reopened.db")
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "Left"}
	lifecycletest.Incident(t, database, inc)
	lifecycletest.MoveTo(t, database, inc.ID, db.StatusReopened)
	return database, inc
}

func waitForRun(t *testing.T, ag *alwaysFixedAgent) {
	t.Helper()
	select {
	case <-ag.runCalls:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for the reopened incident to be rerun")
	}
}

func TestReconciler_RelaunchesReopenedIncident(t *testing.T) {
	t.Parallel()
	database, _ := newReopenedIncident(t, 0)
	ag := newAlwaysFixedAgent()
	svc := incident.NewService(
		context.Background(), database, nil, ag, nil, nil, newSyncNotifier(), slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() { stopService(t, svc) })

	svc.ReconcileForTest(context.Background())

	waitForRun(t, ag)
}

func TestReconciler_ReopenedWithoutRunRelaunchesQuietly(t *testing.T) {
	t.Parallel()
	for _, age := range []time.Duration{time.Minute, staleAge} {
		database, _ := newReopenedIncident(t, age)
		ag := newAlwaysFixedAgent()
		notif := newSyncNotifier()
		svc := incident.NewService(
			context.Background(),
			database,
			nil,
			ag,
			nil,
			nil,
			notif,
			slog.New(slog.DiscardHandler),
		)
		t.Cleanup(func() { stopService(t, svc) })

		svc.ReconcileForTest(context.Background())

		waitForRun(t, ag)
		svc.FlushOutboxForTest(context.Background(), time.Now())
		notif.mu.Lock()
		if n := countMsgs(notif.msgs, "stopped making progress"); n != 0 {
			t.Errorf("age %v: a reopened incident without a run sent a stale card; msgs %q", age, notif.msgs)
		}
		notif.mu.Unlock()
	}
}

func TestReconciler_PausedRelaunchParks(t *testing.T) {
	t.Parallel()
	database, inc := newReopenedIncident(t, staleAge)
	ctx := context.Background()
	notif := newSyncNotifier()
	discard := slog.New(slog.DiscardHandler)
	svc := incident.NewService(ctx, database, nil, newAlwaysFixedAgent(), nil, nil, notif, discard)
	t.Cleanup(func() { stopService(t, svc) })
	if err := svc.SetAutonomousPaused(ctx, true); err != nil {
		t.Fatal(err)
	}

	svc.ReconcileForTest(ctx)
	svc.FlushOutboxForTest(ctx, time.Now())

	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	notif.mu.Lock()
	defer notif.mu.Unlock()
	if !got.Parked || len(notif.msgs) != 0 {
		t.Errorf("paused relaunch: parked=%v msgs %q", got.Parked, notif.msgs)
	}
}

func TestReconciler_LogsAFailedListing(t *testing.T) {
	t.Parallel()
	database, _ := newReopenedIncident(t, staleAge)
	logs := &syncBuffer{}
	ag := newAlwaysFixedAgent()
	svc := incident.NewService(
		context.Background(), database, nil, ag, nil, nil, newSyncNotifier(), slog.New(slog.NewTextHandler(logs, nil)),
	)
	t.Cleanup(func() { stopService(t, svc) })
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	svc.ReconcileForTest(context.Background())

	if !strings.Contains(logs.String(), "reconciler: list driven incidents") {
		t.Errorf("logs = %q, want the failed listing logged", logs.String())
	}
}

func TestSweepStaleRuns_LeavesReopenedIncidentWaitingForTheGlobalSlot(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	notif := newSyncNotifier()
	svc, database, _, _ := newRunningIncident(t, logs, notif)
	ctx := context.Background()
	waiting := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "Queued",
	}
	lifecycletest.Incident(t, database, waiting)
	if err := svc.Rerun(ctx, waiting.ID, svc.CurrentVersion(ctx, waiting.ID)); err != nil {
		t.Fatal(err)
	}

	svc.ReconcileForTest(ctx)
	svc.FlushOutboxForTest(ctx, time.Now())

	if strings.Contains(logs.String(), "recovering stale reopened incident") {
		t.Errorf("a reopened incident with a registered run was rerun; logs:\n%s", logs.String())
	}
	notif.mu.Lock()
	defer notif.mu.Unlock()
	stale := fmt.Sprintf(
		"⏱️ Incident **Queued** (#%s) stopped making progress for 15 min and is being re-run.", waiting.ID[:8])
	if n := countMsgs(notif.msgs, stale); n != 0 {
		t.Errorf("stale owner DMs = %d, want 0; msgs %q", n, notif.msgs)
	}
}

type seedCapturingAgent struct {
	*blockingAgent

	summaries chan string
	seeds     chan []openai.ChatCompletionMessage
}

func newSeedCapturingAgent() *seedCapturingAgent {
	return &seedCapturingAgent{
		blockingAgent: newBlockingAgent(),
		summaries:     make(chan string, 1),
		seeds:         make(chan []openai.ChatCompletionMessage, 1),
	}
}

func (a *seedCapturingAgent) Run(
	ctx context.Context, inc *db.Incident, seed []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	select {
	case a.seeds <- seed:
	default:
	}
	return a.blockingAgent.Run(ctx, inc, seed, gate)
}

func (a *seedCapturingAgent) BuildSummarySeed(
	_ context.Context, _ *db.Incident, summary string,
) []openai.ChatCompletionMessage {
	select {
	case a.summaries <- summary:
	default:
	}
	return []openai.ChatCompletionMessage{{Role: openai.ChatMessageRoleUser, Content: summary}}
}

func TestRerun_SeedsFromStoredFindingAndActionHistoryWithoutSummarizerLLM(t *testing.T) {
	t.Parallel()
	database, inc := newReopenedIncident(t, 0)
	ctx := t.Context()
	var summarizerCalls atomic.Int32
	llm := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		summarizerCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(llm.Close)
	cfg := openai.DefaultConfig("test")
	cfg.BaseURL = llm.URL

	lifecycletest.Finding(t, database, inc.ID, &agent.DiagnosticResult{
		RootCause:      "stale jellyfin cache after remux",
		Confidence:     "medium",
		PrimaryAction:  "clear_jellyfin_cache",
		PrimaryReason:  "playback info returned empty media sources",
		EscalateAction: agent.EscalateRemoveAndSearch,
		EscalateParams: map[string]any{"title": "Left", "media_type": "movie"},
		Outcome:        agent.DiagnosisOutcome{Kind: agent.DiagnosisNeedsApproval, Reason: "requires owner"},
	})
	jrnl := journal.New(database)
	if err := jrnl.LogActionGen(ctx, &db.ActionLog{
		IncidentID:  inc.ID,
		Action:      "clear_jellyfin_cache",
		TriggeredBy: "agent",
		Status:      db.ActionApplied,
		Result:      "cache cleared",
	}, false, 1, "call-1"); err != nil {
		t.Fatal(err)
	}
	attemptEv, err := journal.ActionAttemptedEvent(inc.ID, 1, "sonarr_rescan", map[string]any{"title": "Left"})
	if err != nil {
		t.Fatal(err)
	}
	if err = jrnl.Append(ctx, attemptEv); err != nil {
		t.Fatal(err)
	}

	ag := newSeedCapturingAgent()
	summarizer := agent.NewSummarizer(openai.NewClientWithConfig(cfg), "m")
	svc := incident.NewService(ctx, database, jrnl, ag, nil, summarizer, newSyncNotifier(),
		slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })

	if err = svc.Rerun(ctx, inc.ID, svc.CurrentVersion(ctx, inc.ID)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-ag.started:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("rerun did not reach diagnosis")
	}
	if got := summarizerCalls.Load(); got != 0 {
		t.Fatalf("summarizer HTTP calls = %d, want 0 on rerun", got)
	}

	var summary string
	select {
	case summary = <-ag.summaries:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("BuildSummarySeed was never called")
	}
	for _, want := range []string{
		"stale jellyfin cache after remux",
		"medium",
		"clear_jellyfin_cache",
		"playback info returned empty media sources",
		"remove file(s) and re-search (Left)",
		"sonarr_rescan",
		"outcome unknown / interrupted",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("structured rerun summary missing %q:\n%s", want, summary)
		}
	}

	select {
	case seed := <-ag.seeds:
		if len(seed) == 0 || !strings.Contains(seed[0].Content, "stale jellyfin cache after remux") {
			t.Errorf("agent did not receive structured seed: %+v", seed)
		}
	case <-time.After(notifyWaitTimeout):
		t.Fatal("agent Run never captured seed")
	}
}

func TestRerun_InterruptedWithoutFindingSeedsFromCompactToolOutcomesWithoutSummarizerLLM(t *testing.T) {
	t.Parallel()
	database, inc := newReopenedIncident(t, 0)
	ctx := t.Context()
	var summarizerCalls atomic.Int32
	llm := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		summarizerCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(llm.Close)
	cfg := openai.DefaultConfig("test")
	cfg.BaseURL = llm.URL

	jrnl := journal.New(database)
	const systemCanary = "DIAGNOSTIC_SYSTEM_PROMPT_SHOULD_NOT_APPEAR"
	if err := jrnl.RunStarted(ctx, inc.ID, []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: systemCanary},
		{Role: openai.ChatMessageRoleUser, Content: "initial prompt"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := jrnl.LLMRound(
		ctx,
		inc.ID,
		1,
		openai.ChatCompletionMessage{
			Role: openai.ChatMessageRoleAssistant,
			ToolCalls: []openai.ToolCall{{
				ID:   "call-dd",
				Type: openai.ToolTypeFunction,
				Function: openai.FunctionCall{
					Name:      "dd_readability_test",
					Arguments: `{"path":"/mnt/zurg/Left.mkv"}`,
				},
			}},
		},
		[]openai.ChatCompletionMessage{{
			Role:       openai.ChatMessageRoleTool,
			ToolCallID: "call-dd",
			Content:    `{"path":"/mnt/zurg/Left.mkv","error":"input/output error","bytes_read":0}`,
		}},
	); err != nil {
		t.Fatal(err)
	}

	ag := newSeedCapturingAgent()
	summarizer := agent.NewSummarizer(openai.NewClientWithConfig(cfg), "m")
	svc := incident.NewService(ctx, database, jrnl, ag, nil, summarizer, newSyncNotifier(),
		slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })

	if err := svc.Rerun(ctx, inc.ID, svc.CurrentVersion(ctx, inc.ID)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-ag.started:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("interrupted rerun did not reach diagnosis")
	}
	if got := summarizerCalls.Load(); got != 0 {
		t.Fatalf("summarizer HTTP calls = %d, want 0 on interrupted rerun", got)
	}

	var summary string
	select {
	case summary = <-ag.summaries:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("BuildSummarySeed was never called for interrupted run")
	}
	if strings.Contains(summary, systemCanary) {
		t.Errorf("interrupted rerun summary leaked systemPrompt: %s", summary)
	}
	for _, want := range []string{"dd_readability_test", "/mnt/zurg/Left.mkv", "input/output error"} {
		if !strings.Contains(summary, want) {
			t.Errorf("interrupted rerun summary missing %q:\n%s", want, summary)
		}
	}
}

func TestRerun_PreservesOriginalReportDetailsAndJellyfinItemID(t *testing.T) {
	t.Parallel()
	t.Run("with prior finding includes details and jellyfin item id", testRerunPreservesSeerrDetails)
	t.Run("without prior run history stays fresh", testRerunWithoutHistoryStaysFresh)
}

func testRerunPreservesSeerrDetails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, err := db.Open(filepath.Join(t.TempDir(), "seerr-rerun.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	inc := &db.Incident{
		Status:         db.StatusOpen,
		Source:         "seerr",
		ReportedBy:     "alice",
		What:           "subtitles",
		Title:          "Andor",
		JellyfinItemID: "jf-andor-s02e05",
		Details:        "S02E05 Spanish subtitles missing after upgrade",
	}
	lifecycletest.Incident(t, database, inc)
	lifecycletest.MoveTo(t, database, inc.ID, db.StatusReopened)
	lifecycletest.Finding(t, database, inc.ID, &agent.DiagnosticResult{
		RootCause:     "spanish subtitle track absent",
		Confidence:    "medium",
		PrimaryAction: "bazarr_search_subtitles",
		PrimaryReason: "no es track present in media streams",
	})

	ag := newSeedCapturingAgent()
	svc := incident.NewService(ctx, database, journal.New(database), ag, nil, nil, newSyncNotifier(),
		slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })

	if err = svc.Rerun(ctx, inc.ID, svc.CurrentVersion(ctx, inc.ID)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-ag.started:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("seerr rerun did not reach diagnosis")
	}
	var summary string
	select {
	case summary = <-ag.summaries:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("BuildSummarySeed was never called")
	}
	for _, want := range []string{
		"Original report:",
		"S02E05 Spanish subtitles missing after upgrade",
		"jf-andor-s02e05",
		"spanish subtitle track absent",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("rerun summary missing %q:\n%s", want, summary)
		}
	}
	select {
	case seed := <-ag.seeds:
		if len(seed) == 0 ||
			!strings.Contains(seed[0].Content, "S02E05 Spanish subtitles missing after upgrade") ||
			!strings.Contains(seed[0].Content, "jf-andor-s02e05") {
			t.Errorf("seeded user message missing report context: %+v", seed)
		}
	case <-time.After(notifyWaitTimeout):
		t.Fatal("agent Run never captured seed")
	}
}

func testRerunWithoutHistoryStaysFresh(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, err := db.Open(filepath.Join(t.TempDir(), "fresh-rerun.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	inc := &db.Incident{
		Status:         db.StatusOpen,
		Source:         "seerr",
		ReportedBy:     "alice",
		What:           "subtitles",
		Title:          "Andor",
		JellyfinItemID: "jf-andor-s02e05",
		Details:        "S02E05 Spanish subtitles missing",
	}
	lifecycletest.Incident(t, database, inc)
	lifecycletest.MoveTo(t, database, inc.ID, db.StatusReopened)

	ag := newSeedCapturingAgent()
	svc := incident.NewService(ctx, database, journal.New(database), ag, nil, nil, newSyncNotifier(),
		slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })

	if err = svc.Rerun(ctx, inc.ID, svc.CurrentVersion(ctx, inc.ID)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-ag.started:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("fresh rerun did not reach diagnosis")
	}
	select {
	case seed := <-ag.seeds:
		if seed != nil {
			t.Fatalf("seed = %+v, want nil when incident has no prior finding, actions, or tool findings", seed)
		}
	case <-time.After(notifyWaitTimeout):
		t.Fatal("agent Run never captured seed")
	}
	select {
	case summary := <-ag.summaries:
		t.Fatalf("BuildSummarySeed unexpectedly called with %q", summary)
	default:
	}
}
