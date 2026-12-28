package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/server"
)

// newDashboardTestServer builds a server backed by a real DB with no agent —
// enough to render pages without ever launching a background diagnostic run.
func newDashboardTestServer(t *testing.T) (*server.Server, *db.DB) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "test-*.db")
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
	// Server and Service must share one Journal instance — see the identical
	// comment in escalation_test.go's newEscalationTestServer.
	jrnl := journal.New(database)
	svc := incident.NewService(context.Background(), database, jrnl, nil, nil, nil, &stubNotifier{}, discard)
	t.Cleanup(func() { stopService(t, svc) })
	srv, err := server.New(":0", "/media", database, jrnl, svc, discard)
	if err != nil {
		t.Fatal(err)
	}
	return srv, database
}

// TestDashboardIndex_RendersWithHtmx4AndTailwind4 is the regression test for
// the htmx 2/Tailwind-v3-CDN → htmx 4/Tailwind 4 migration: the shared "head"
// define (see dictFunc) must actually resolve and render for the plain,
// unnamed top-level template, not just the "selftest"/"incident" ones every
// other test happens to exercise.
func TestDashboardIndex_RendersWithHtmx4AndTailwind4(t *testing.T) {
	t.Parallel()
	srv, _ := newDashboardTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/media/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<title>Mendarr</title>",
		"htmx.org@4.0.0/dist/htmx.min.js",
		"htmx.org@4.0.0/dist/ext/hx-sse.js",
		"/media/static/app.css",
		"/media/static/app.js",
		"No incidents.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("index page missing %q; body:\n%s", want, body)
		}
	}
	if strings.Contains(body, "@tailwindcss/browser") {
		t.Error("index page still loads CDN Tailwind runtime")
	}
}

// TestDashboardIncident_RendersWithHtmx4AndTailwind4 covers the "incident"
// define specifically, whose <title> is built from the incident ID via
// dictFunc + printf rather than a literal string.
func TestDashboardIncident_RendersWithHtmx4AndTailwind4(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)

	inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "The Wire"}
	lifecycletest.Incident(t, database, inc)

	req := httptest.NewRequest(http.MethodGet, "/media/incidents/"+inc.ID, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<title>Incident " + inc.ID + " · Mendarr</title>",
		"htmx.org@4.0.0/dist/htmx.min.js",
		"/media/static/app.css",
		"/media/static/app.js",
		"The Wire",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("incident page missing %q; body:\n%s", want, body)
		}
	}
	if strings.Contains(body, "@tailwindcss/browser") {
		t.Error("incident page still loads CDN Tailwind runtime")
	}
}

// TestIncidentTemplate_ExecutesWithoutError directly captures
// ExecuteTemplate's error for every scenario the "incident" page (and its
// live-SSE re-render, which shares the exact same templates) can hit.
// Production handlers discard this error (`_ = s.tmpl.t.ExecuteTemplate`),
// so an HTTP-level 200-status check alone could miss a template bug that
// only manifests partway through rendering — Go's html/template writes as
// it goes, so a mid-render error still leaves a 200 already sent with
// whatever was written before the error looking like a complete page.
func TestIncidentTemplate_ExecutesWithoutError(t *testing.T) {
	t.Parallel()

	t.Run("no finding yet", func(t *testing.T) {
		t.Parallel()
		srv, database := newDashboardTestServer(t)
		inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "T"}
		lifecycletest.Incident(t, database, inc)
		mustExecuteIncidentTemplate(t, srv, inc.ID)
	})

	t.Run("remove_and_search escalation recommended", func(t *testing.T) {
		t.Parallel()
		srv, database := newDashboardTestServer(t)
		inc := newManualTestNeededIncident(t, database)
		body := mustExecuteIncidentTemplate(t, srv, inc.ID)
		if !strings.Contains(body, "remove_and_search") || !strings.Contains(body, "/escalation-preview") {
			t.Errorf("expected the escalation card to render, got:\n%s", body)
		}
	})

	t.Run("pending outcome with keep-searching", func(t *testing.T) {
		t.Parallel()
		srv, database := newDashboardTestServer(t)
		inc := seedNoRelease(t, database, "Rick and Morty")
		body := mustExecuteIncidentTemplate(t, srv, inc.ID)
		if !strings.Contains(body, "Keep searching") {
			t.Errorf("expected the keep-searching card to render, got:\n%s", body)
		}
	})

	t.Run("full transcript page", func(t *testing.T) {
		t.Parallel()
		srv, database := newDashboardTestServer(t)
		inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "T"}
		lifecycletest.Incident(t, database, inc)
		data, err := srv.BuildIncidentPageDataForTest(context.Background(), inc.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if execErr := srv.ExecuteTemplateForTest(&buf, "transcript_page", data); execErr != nil {
			t.Fatalf("template execution error: %v", execErr)
		}
	})
}

// mustExecuteIncidentTemplate builds the incident page's data and executes
// the "incident" template directly, failing the test on any execution error,
// and returns the rendered body for content assertions.
func mustExecuteIncidentTemplate(t *testing.T, srv *server.Server, incidentID string) string {
	t.Helper()
	data, err := srv.BuildIncidentPageDataForTest(context.Background(), incidentID, false)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if execErr := srv.ExecuteTemplateForTest(&buf, "incident", data); execErr != nil {
		t.Fatalf("template execution error: %v", execErr)
	}
	return buf.String()
}

// TestIncidentEvents_OpenIncidentStreamsThenClosesOnContextDone confirms a
// non-terminal incident's stream sends its initial render and then blocks
// (does not send "settled") until the request context is done, at which
// point it returns instead of leaking the goroutine indefinitely.
func TestIncidentEvents_OpenIncidentStreamsThenClosesOnContextDone(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	inc := &db.Incident{
		Status: db.StatusInvestigating, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "T",
	}
	lifecycletest.Incident(t, database, inc)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), sseEventDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/media/incidents/"+inc.ID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var body strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, sseMaxLineBytes)
	for scanner.Scan() {
		body.WriteString(scanner.Text() + "\n")
		if strings.Contains(body.String(), "incident-transcript") {
			break
		}
	}
	if !strings.Contains(body.String(), "incident-transcript") {
		t.Fatalf("expected an initial incident-transcript partial, got (%v):\n%s", scanner.Err(), body.String())
	}
	quiet := time.AfterFunc(sseQuietWindow, cancel)
	defer quiet.Stop()
	for scanner.Scan() {
		body.WriteString(scanner.Text() + "\n")
	}
	if strings.Contains(body.String(), "event: settled") {
		t.Errorf("an investigating incident must not close as settled, got:\n%s", body.String())
	}
}

const sseQuietWindow = 150 * time.Millisecond

// TestDashboardEvents_RendersIncidentsListInitially confirms the dashboard-
// wide stream sends the current incidents list immediately on connect.
func TestDashboardEvents_RendersIncidentsListInitially(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "Severance",
	}
	lifecycletest.Incident(t, database, inc)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), sseEventDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/media/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var body strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, sseMaxLineBytes)
	for scanner.Scan() {
		body.WriteString(scanner.Text() + "\n")
		if strings.Contains(body.String(), "incidents-list") && strings.Contains(body.String(), "Severance") {
			return
		}
	}
	t.Errorf("expected the incidents list partial naming the incident, got (%v):\n%s", scanner.Err(), body.String())
}

const (
	sseEventDeadline = 10 * time.Second
	sseMaxLineBytes  = 1 << 20
)

// TestIncidentTranscript_Renders confirms the full thought-process page
// renders for a real incident.
func TestIncidentTranscript_Renders(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "Chernobyl",
	}
	lifecycletest.Incident(t, database, inc)

	req := httptest.NewRequest(http.MethodGet, "/media/incidents/"+inc.ID+"/transcript", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"Chernobyl", "Thought process", "events?full=1"} {
		if !strings.Contains(body, want) {
			t.Errorf("transcript page missing %q; body:\n%s", want, body)
		}
	}
}

// TestIncidentExport_DownloadsBundleWithEventsAndActions confirms the export
// endpoint returns a well-formed, complete JSON bundle: the incident, its
// actions, and its full event log — not a hand-picked subset.
func TestIncidentExport_DownloadsBundleWithEventsAndActions(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	ctx := context.Background()
	inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "T"}
	lifecycletest.Incident(t, database, inc)
	// Use journal.LogAction, not the plain database.LogAction, to also
	// produce the action_applied event this test asserts on — production
	// code (Agent.recordCall) always goes through the journal; a bare
	// db.LogAction call is a standalone write with no event, by design.
	action := &db.ActionLog{
		IncidentID: inc.ID, Action: "clear_jellyfin_cache", TriggeredBy: "agent", Status: db.ActionApplied,
	}
	if err := journal.New(database).LogAction(ctx, action, false); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/media/incidents/"+inc.ID+"/export", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("Content-Disposition = %q, want an attachment", cd)
	}

	var bundle struct {
		Incident struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"incident"`
		Actions []struct {
			Action string `json:"action"`
		} `json:"actions"`
		Events []struct {
			Kind string `json:"kind"`
		} `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bundle); err != nil {
		t.Fatalf("export body is not valid JSON: %v\nbody: %s", err, rec.Body.String())
	}
	if bundle.Incident.ID != inc.ID || bundle.Incident.Title != "T" {
		t.Errorf("incident section wrong: %+v", bundle.Incident)
	}
	if len(bundle.Actions) != 1 || bundle.Actions[0].Action != "clear_jellyfin_cache" {
		t.Errorf("actions section wrong: %+v", bundle.Actions)
	}
	if len(bundle.Events) == 0 {
		t.Error("expected at least one event (the action_applied event LogAction wrote), got none")
	}
}

func TestActionRerun_SurvivesCancelledRequest(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	ctx := context.Background()
	inc := &db.Incident{
		Status: db.StatusAgentFixed, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "Dropped",
	}
	lifecycletest.Incident(t, database, inc)
	if err := database.AddReporter(ctx, inc.ID, "alice", "discord", "u1"); err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/media/incidents/"+inc.ID+"/rerun",
		strings.NewReader(versionForm(t, database, inc.ID).Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req = req.WithContext(cancelled)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("got status %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.StatusReopened {
		t.Errorf("status = %q, want %q", got.Status, db.StatusReopened)
	}
	last, err := database.LastReporterNoteAt(ctx, inc.ID)
	if err != nil || last.IsZero() {
		t.Errorf("last_reporter_note_at = %v, %v; want set", last, err)
	}
}

func serveCancelled(t *testing.T, srv *server.Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	return serveCancelledForm(t, srv, path, nil)
}

func serveCancelledForm(t *testing.T, srv *server.Server, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req = req.WithContext(cancelled)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestActionResolve_SurvivesCancelledRequest(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	ctx := context.Background()
	inc := &db.Incident{
		Status: db.StatusManualTestNeeded, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "Dropped",
	}
	lifecycletest.Incident(t, database, inc)
	if err := database.AddReporter(ctx, inc.ID, "alice", "discord", "u1"); err != nil {
		t.Fatal(err)
	}

	rec := serveCancelled(t, srv, "/media/incidents/"+inc.ID+"/resolve")

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("got status %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.StatusResolved {
		t.Errorf("status = %q, want %q", got.Status, db.StatusResolved)
	}
	last, err := database.LastReporterNoteAt(ctx, inc.ID)
	if err != nil || last.IsZero() {
		t.Errorf("last_reporter_note_at = %v, %v; want set", last, err)
	}
}

func TestActionKeepSearching_SurvivesCancelledRequest(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	ctx := context.Background()
	inc := lifecycletest.Seed(t, database, lifecycletest.Spec{
		Title: "New Show", State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNoRelease,
	})

	rec := serveCancelledForm(t, srv, "/media/incidents/"+inc.ID+"/keep-searching",
		url.Values{"v": {curV(t, database, inc.ID)}})

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("got status %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != lifecycle.AwaitingDownload {
		t.Errorf("status = %q, want awaiting_download", got.Status)
	}
	armed, err := database.GetPendingOutcome(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !armed.KeepSearching {
		t.Error("pending outcome KeepSearching = false, want true")
	}
}

func TestEmptyStates(t *testing.T) {
	t.Parallel()
	srv, _ := newDashboardTestServer(t)
	mustContain(t, do(t, srv, http.MethodGet, "/media/", nil).Body.String(),
		`<p class="empty">No incidents.</p>`)

	e := newMonitorTestServer(t)
	body := do(t, e.srv, http.MethodGet, "/media/monitoring", nil).Body.String()
	mustContain(t, body, `<p class="empty">No monitored shows.</p>`)
	if strings.Contains(body, "Nothing to babysit") || strings.Contains(body, "Nothing to monitor") {
		t.Error("old empty copy still rendered")
	}

	raw, err := os.ReadFile("templates/dashboard.html")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "text-gray-400"); n != 0 {
		t.Errorf("%d text-gray-400 left in the template", n)
	}
}

func TestStateErrors_OneStyle(t *testing.T) {
	t.Parallel()
	inNotice := func(t *testing.T, body, msg string) {
		t.Helper()
		i := strings.Index(body, msg)
		if i < 0 {
			t.Fatalf("%q not rendered", msg)
		}
		open := strings.LastIndex(body[:i], "<")
		if !strings.HasPrefix(body[open:], `<p class="notice notice-err">`) {
			t.Errorf("%q not inside a notice-err paragraph: %s", msg, body[max(0, open-40):i+len(msg)])
		}
	}
	srv, _ := newDashboardTestServer(t)
	inNotice(
		t,
		do(t, srv, http.MethodGet, "/media/monitoring", nil).Body.String(),
		"sweep unavailable (Sonarr not configured)",
	)
	inNotice(t, do(t, srv, http.MethodGet, "/media/maintenance", nil).Body.String(), "Stuck queue unavailable")

	e := newMonitorTestServer(t)
	e.stuckSeven(t)
	e.son.down = true
	inNotice(t, do(t, e.srv, http.MethodGet, "/media/monitoring", nil).Body.String(), "Sonarr could not be read")

	env := newMaintenanceTestServer(t)
	if err := env.db.SetSetting(context.Background(), incident.TimersKey, "{"); err != nil {
		t.Fatal(err)
	}
	inNotice(
		t,
		do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String(),
		"Stored incident timers couldn",
	)
}

func TestD4_11_IncidentPagesHaveNoSSEClose(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	for _, st := range lifecycle.States() {
		s := lifecycletest.Seed(t, database, lifecycletest.Spec{Title: "Pages " + string(st), State: st})
		for _, path := range []string{"/media/incidents/" + s.ID, "/media/incidents/" + s.ID + "/transcript"} {
			body := do(t, srv, http.MethodGet, path, nil).Body.String()
			if strings.Contains(body, "hx-sse:close") {
				t.Errorf("%s (%s): the page closes its stream", path, st)
			}
		}
	}
}

func TestF9_DashboardCountsUndeliveredMessages(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	ctx := context.Background()
	now := time.Now()
	if err := database.EnqueueOutbox(ctx, db.OutboxRow{Key: "k", Target: "owner", Kind: "card", Body: "{}",
		CreatedAt: now, NextAt: now}); err != nil {
		t.Fatal(err)
	}
	rows, err := database.DueOutbox(ctx, now, 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("due rows %v %v", rows, err)
	}
	if err = database.GiveUpOutbox(ctx, rows[0].ID, now); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/", nil))
	if body := rec.Body.String(); !strings.Contains(body, "1 message could not be delivered") {
		t.Fatalf("index lacks the undelivered line; body:\n%s", body)
	}
}

func TestDashboard_DetokenizesTranscriptAndFinding(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	ctx := context.Background()
	inc := &db.Incident{
		Status: db.StatusManualTestNeeded, Source: "discord", ReportedBy: "Elian",
		What: "buffering", Title: "Knightfall",
		Finding: &agent.DiagnosticResult{
			RootCause:     "Session for user-1 on device-1 hit ip-1 (loopback)",
			PrimaryReason: "Proxy passed ip-1 (loopback) for user-1",
		},
	}
	lifecycletest.Incident(t, database, inc)
	if err := database.SaveIncidentPseudonyms(ctx, inc.ID, []db.PseudonymEntry{
		{Kind: "user", Token: "user-1", RealValue: "Elian", NormValue: "elian"},
		{Kind: "device", Token: "device-1", RealValue: "Elian AppleTV", NormValue: "elian appletv"},
		{Kind: "ip", Token: "ip-1 (loopback)", RealValue: "127.0.0.1", NormValue: "127.0.0.1"},
	}); err != nil {
		t.Fatal(err)
	}
	jrnl := journal.New(database)
	if err := jrnl.RunStarted(ctx, inc.ID, []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleUser, Content: "Reported by: user-1 on device-1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := jrnl.LLMRound(ctx, inc.ID, 0, openai.ChatCompletionMessage{
		Role:    openai.ChatMessageRoleAssistant,
		Content: "Checked user-1 from ip-1 (loopback) on device-1.",
	}, nil); err != nil {
		t.Fatal(err)
	}

	page := do(t, srv, http.MethodGet, "/media/incidents/"+inc.ID, nil).Body.String()
	for _, want := range []string{"Elian", "Elian AppleTV", "127.0.0.1"} {
		if !strings.Contains(page, want) {
			t.Errorf("incident page missing detokenized %q", want)
		}
	}
	if strings.Contains(page, "user-1") || strings.Contains(page, "device-1") || strings.Contains(page, "ip-1") {
		t.Errorf("incident page still shows raw tokens:\n%s", page)
	}

	transcript := do(t, srv, http.MethodGet, "/media/incidents/"+inc.ID+"/transcript", nil).Body.String()
	for _, want := range []string{"Elian", "Elian AppleTV", "127.0.0.1"} {
		if !strings.Contains(transcript, want) {
			t.Errorf("transcript page missing detokenized %q", want)
		}
	}
	if strings.Contains(transcript, "user-1") ||
		strings.Contains(transcript, "device-1") || strings.Contains(transcript, "ip-1") {
		t.Errorf("transcript page still shows raw tokens:\n%s", transcript)
	}
}
