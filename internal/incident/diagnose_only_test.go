package incident_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

const (
	diagOnlyTurn1JSON = `{"id":"r1","object":"chat.completion","choices":[{"index":0,` +
		`"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[` +
		`{"id":"c1","type":"function","function":{"name":"dd_readability_test",` +
		`"arguments":"{\"file_path\":\"/mnt/decypharr/__all__/Knightfall.mkv\"}"}},` +
		`{"id":"c2","type":"function","function":{"name":"restart_jellyfin","arguments":"{}"}}]}}]}`
	diagOnlyTurn2JSON = `{"id":"r2","object":"chat.completion","choices":[{"index":0,` +
		`"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[` +
		`{"id":"c3","type":"function","function":{"name":"complete_diagnosis",` +
		`"arguments":"{\"root_cause\":\"Read speed healthy; restart skipped in diagnosis-only mode\",` +
		`\"confidence\":\"high\",\"primary_action\":\"manual_investigation\",` +
		`\"primary_reason\":\"owner check\",\"escalate_action\":\"manual_investigation\"}"}}]}}]}`
)

type diagOnlyHarness struct {
	svc          *incident.Service
	db           *db.DB
	jrnl         *journal.Journal
	ddCalls      *atomic.Int32
	restartCalls *atomic.Int32
	llmTurn      *atomic.Int32
}

func newDiagOnlyHarness(t *testing.T) *diagOnlyHarness {
	t.Helper()
	var ddCalls, restartCalls, llmTurn atomic.Int32
	maSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dd-test":
			ddCalls.Add(1)
			_ = json.NewEncoder(w).Encode(mediaagentapi.DDTestResult{BytesRead: 1048576, SpeedMBs: 80})
		case "/restart-service":
			restartCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"service": "jellyfin", "status": "restarted"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(maSrv.Close)

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if llmTurn.Add(1) == 1 {
			_, _ = w.Write([]byte(diagOnlyTurn1JSON))
			return
		}
		_, _ = w.Write([]byte(diagOnlyTurn2JSON))
	}))
	t.Cleanup(llmSrv.Close)

	database, err := db.Open(filepath.Join(t.TempDir(), "diagnose_only.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	jrnl := journal.New(database)
	log := slog.New(slog.DiscardHandler)
	cfg := openai.DefaultConfig("test-key")
	cfg.BaseURL = llmSrv.URL
	disp := &agent.Dispatcher{MediaAgent: client.NewMediaAgent(maSrv.URL, "k")}
	ag := agent.New(openai.NewClientWithConfig(cfg), "test-model", disp, database, jrnl, log)

	base, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	svc := incident.NewService(base, database, jrnl, ag, nil, nil, &captureNotifier{}, log)
	t.Cleanup(func() { stopService(t, svc) })
	return &diagOnlyHarness{
		svc: svc, db: database, jrnl: jrnl,
		ddCalls: &ddCalls, restartCalls: &restartCalls, llmTurn: &llmTurn,
	}
}

func TestRerunDiagnoseOnly_BlocksWriteToolsAndAllowsReads(t *testing.T) {
	t.Parallel()
	h := newDiagOnlyHarness(t)
	s := lifecycletest.SeedReport(t, h.db, lcReport("Knightfall"), lifecycletest.Spec{
		State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner,
	})
	if err := h.svc.RerunWithOptions(t.Context(), s.ID, h.svc.CurrentVersion(t.Context(), s.ID), incident.RerunOptions{
		Silent:       true,
		DiagnoseOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "diagnose-only rerun concluded", func() bool {
		snap, snapErr := h.db.GetIncidentSnapshot(t.Context(), s.ID)
		return snapErr == nil && snap.Status == lifecycle.ManualTestNeeded && h.llmTurn.Load() >= 2
	})

	if h.ddCalls.Load() == 0 {
		t.Error("dd_readability_test did not run during diagnose_only rerun")
	}
	if h.restartCalls.Load() != 0 {
		t.Errorf("MediaAgent.RestartService called %d times during diagnose_only rerun, want 0", h.restartCalls.Load())
	}
	inc, err := h.db.GetIncident(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inc.ActionCount != 0 {
		t.Errorf("ActionCount = %d, want 0", inc.ActionCount)
	}
	actions, err := h.db.ListActions(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 0 {
		t.Errorf("logged actions = %d, want 0", len(actions))
	}
	assertDiagnoseOnlyJournal(t, h, s.ID)
}

func assertDiagnoseOnlyJournal(t *testing.T, h *diagOnlyHarness, id string) {
	t.Helper()
	events, err := h.db.EventsByKinds(t.Context(), id, string(journal.KindOwnerRerun))
	if err != nil || len(events) == 0 {
		t.Fatalf("owner_rerun events = %d err=%v, want >= 1", len(events), err)
	}
	lastPayload := string(events[len(events)-1].Payload)
	if !strings.Contains(lastPayload, `"diagnose_only":true`) || !strings.Contains(lastPayload, `"silent":true`) {
		t.Errorf("owner_rerun payload = %s, want diagnose_only:true and silent:true", lastPayload)
	}
	var parsed struct {
		Generation int64 `json:"generation"`
	}
	if err = json.Unmarshal(events[len(events)-1].Payload, &parsed); err != nil {
		t.Fatal(err)
	}
	if !h.jrnl.IsDiagnosisOnlyGeneration(t.Context(), id, parsed.Generation) {
		t.Errorf("generation %d not marked diagnose_only in owner_rerun journal", parsed.Generation)
	}
	if h.jrnl.IsDiagnosisOnlyGeneration(t.Context(), id, parsed.Generation+1) {
		t.Errorf("next generation %d unexpectedly marked diagnose_only", parsed.Generation+1)
	}
	if !h.jrnl.LatestRunIsDiagnosisOnly(t.Context(), id) {
		t.Error("LatestRunIsDiagnosisOnly = false after diagnose_only rerun, want true")
	}
}

func TestGate_FailsClosedOnDiagnoseOnlyLookupError(t *testing.T) {
	t.Parallel()
	h := newDiagOnlyHarness(t)
	s := lifecycletest.SeedReport(t, h.db, lcReport("LookupErr"), lifecycletest.Spec{
		State: lifecycle.Investigating,
	})
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	g := h.svc.GateForContextTest(canceled, s.ID, s.Generation)
	if v, err := g.Act(t.Context(), "restart_jellyfin", nil); err != nil || v != agent.GateDiagnosisOnly {
		t.Fatalf("Act after canceled diagnose_only lookup = (%q, %v), want (%q, nil)", v, err, agent.GateDiagnosisOnly)
	}
}
