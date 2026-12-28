package server_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/livecheck"
	"github.com/minz1/mendarr/internal/server"
)

// TestSelftestIndex_Unconfigured verifies the page renders gracefully (not a
// 500) when no checker has been wired up via Server.SetChecker.
func TestSelftestIndex_Unconfigured(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := ts.Client().Get(ts.URL + "/media/selftest")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "not configured") {
		t.Errorf("expected unconfigured message, got: %s", body)
	}
}

// TestSelftestRun_Unconfigured verifies POSTing to run checks without a
// configured checker fails clearly instead of panicking on a nil dispatcher,
// and — the regression test for the htmx 2→4 migration, which made htmx swap
// every non-204/304 response instead of only 2xx — that the 503 body is a
// styled fragment, not the unstyled plain text [http.Error] used to produce
// (invisible under htmx 2's old swap-only-on-2xx default, but landing
// directly in #selftest-results verbatim under htmx 4's).
func TestSelftestRun_Unconfigured(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := ts.Client().Post(ts.URL+"/media/selftest/run", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
	if !strings.Contains(string(body), `class="notice notice-err"`) {
		t.Errorf("expected a styled error fragment, got: %s", body)
	}
	if !strings.Contains(string(body), "not configured") {
		t.Errorf("expected the not-configured message, got: %s", body)
	}
}

// TestSelftestRun_Configured verifies the full async route wiring: POST starts
// the run and returns the polling panel fragment immediately, and once the
// background run completes, GET /selftest/status renders the report table
// without further polling.
func TestSelftestRun_Configured(t *testing.T) {
	t.Parallel()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.Write([]byte("[]"))
			return
		}
		w.Write([]byte("{}"))
	}))
	defer stub.Close()

	loki, err := client.NewLoki(stub.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}

	srv, _ := newTestServer(t)
	srv.SetChecker(&agent.Dispatcher{
		Decypharr: client.NewDecypharr(stub.URL, ""),
		Jellyfin:  client.NewJellyfin(stub.URL, ""),
		Sonarr:    client.NewArr(stub.URL, ""),
		Radarr:    client.NewArr(stub.URL, ""),
		Loki:      loki,
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := ts.Client().Post(ts.URL+"/media/selftest/run", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	for _, want := range []string{`id="selftest-panel"`, `hx-get="/media/selftest/status"`, `hx-trigger="every 2s"`, "Running…", "disabled"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("POST /selftest/run response missing %q:\n%s", want, body)
		}
	}

	srv.WaitSelftestForTest()

	statusResp, err := ts.Client().Get(ts.URL + "/media/selftest/status")
	if err != nil {
		t.Fatal(err)
	}
	defer statusResp.Body.Close()
	statusBody, _ := io.ReadAll(statusResp.Body)
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("status endpoint code = %d, body = %s", statusResp.StatusCode, statusBody)
	}
	if !strings.Contains(string(statusBody), "write=false") {
		t.Errorf("expected rendered report table, got: %s", statusBody)
	}
	if strings.Contains(string(statusBody), `hx-trigger="every`) || strings.Contains(string(statusBody), "Running…") {
		t.Errorf("completed status fragment still polls or shows Running…: %s", statusBody)
	}
}

// TestSelftestRun_ConcurrentRequestsAreSingleFlighted is a regression test:
// two overlapping POST /selftest/run requests (a double-click, a page retry)
// previously both ran independently and could each call
// refresh_decypharr_links/decypharr_repair_sweep, racing each other into
// decypharr's own single-flight repair lock — confirmed live via decypharr's
// persisted run history showing two runs 5s apart from the same source, one
// of which decypharr correctly, but confusingly, rejected with 409. The
// second concurrent request here must now be rejected by mediafixer itself
// before ever reaching a backend.
func TestSelftestRun_ConcurrentRequestsAreSingleFlighted(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	mux := http.NewServeMux()
	// Sonarr's ListSeries is the first live call inside Run() (fixture
	// discovery); blocking it holds the whole run open long enough to prove
	// a second concurrent request gets rejected rather than also proceeding.
	mux.HandleFunc("/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.Write([]byte("[]"))
			return
		}
		w.Write([]byte("{}"))
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()

	loki, err := client.NewLoki(stub.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}

	srv, _ := newTestServer(t)
	srv.SetChecker(&agent.Dispatcher{
		Decypharr: client.NewDecypharr(stub.URL, ""),
		Jellyfin:  client.NewJellyfin(stub.URL, ""),
		Sonarr:    client.NewArr(stub.URL, ""),
		Radarr:    client.NewArr(stub.URL, ""),
		Loki:      loki,
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp1, err := ts.Client().Post(ts.URL+"/media/selftest/run", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", resp1.StatusCode)
	}

	<-started // the background run is now blocked inside Run()

	resp2, err := ts.Client().Post(ts.URL+"/media/selftest/run", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Errorf("second concurrent request status = %d, want 409", resp2.StatusCode)
	}

	close(release) // let the background run finish
	srv.WaitSelftestForTest()
}

type blockedSelftest struct {
	srv     *server.Server
	ts      *httptest.Server
	started chan struct{}
	release chan struct{}
}

func newBlockedSelftest(t *testing.T, waitForCtx bool) *blockedSelftest {
	t.Helper()
	b := &blockedSelftest{started: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/series", func(w http.ResponseWriter, r *http.Request) {
		first := false
		once.Do(func() { first = true; close(b.started) })
		if first {
			if waitForCtx {
				select {
				case <-r.Context().Done():
				case <-b.release:
				case <-time.After(3 * time.Second):
				}
			} else {
				<-b.release
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{"id":1,"title":"Korra"}]`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.Write([]byte("[]"))
			return
		}
		w.Write([]byte("{}"))
	})
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	loki, err := client.NewLoki(stub.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	b.srv, _ = newTestServer(t)
	b.srv.SetChecker(&agent.Dispatcher{
		Decypharr: client.NewDecypharr(stub.URL, ""),
		Jellyfin:  client.NewJellyfin(stub.URL, ""),
		Sonarr:    client.NewArr(stub.URL, ""),
		Radarr:    client.NewArr(stub.URL, ""),
		Loki:      loki,
	})
	b.ts = httptest.NewServer(b.srv.Handler())
	t.Cleanup(b.ts.Close)
	return b
}

func (b *blockedSelftest) page(t *testing.T) string {
	t.Helper()
	resp, err := b.ts.Client().Get(b.ts.URL + "/media/selftest")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func (b *blockedSelftest) status(t *testing.T) string {
	t.Helper()
	resp, err := b.ts.Client().Get(b.ts.URL + "/media/selftest/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func TestD6_6_SelftestRunSurvivesClosedTab(t *testing.T) {
	t.Parallel()
	b := newBlockedSelftest(t, false)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/media/selftest/run", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	b.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /selftest/run status = %d, body = %s", rec.Code, rec.Body.String())
	}

	<-b.started
	cancel()
	close(b.release)
	b.srv.WaitSelftestForTest()

	body := b.page(t)
	if !strings.Contains(body, `sonarr="Korra"`) || strings.Contains(body, "context canceled") {
		t.Errorf("closing the tab cut the stored run short: %s", resultsSection(body))
	}
}

func TestD6_6_TimedOutRunIsNotStored(t *testing.T) {
	t.Parallel()
	b := newBlockedSelftest(t, true)
	b.srv.SetSelftestTimeoutForTest(100 * time.Millisecond)

	resp, err := b.ts.Client().Post(b.ts.URL+"/media/selftest/run", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	runBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(runBody), "Running…") {
		t.Fatalf("initial POST = %d, body = %s", resp.StatusCode, runBody)
	}

	b.srv.WaitSelftestForTest()

	statusBody := b.status(t)
	if !strings.Contains(statusBody, `class="notice notice-err"`) ||
		!strings.Contains(statusBody, "check run timed out") {
		t.Errorf("timed-out status fragment missing timeout notice: %s", statusBody)
	}
	if strings.Contains(statusBody, `hx-trigger="every`) || strings.Contains(statusBody, "write=false") {
		t.Errorf("timed-out status fragment still polls or rendered a report: %s", statusBody)
	}
	if body := b.page(t); strings.Contains(body, "write=false") {
		t.Errorf("timed-out run was stored as the last report: %s", resultsSection(body))
	}
}

func TestD6_1_IndexShowsRunInProgress(t *testing.T) {
	t.Parallel()
	b := newBlockedSelftest(t, false)

	resp, err := b.ts.Client().Post(b.ts.URL+"/media/selftest/run", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /selftest/run status = %d", resp.StatusCode)
	}

	<-b.started
	running := b.page(t)
	close(b.release)
	b.srv.WaitSelftestForTest()

	if !strings.Contains(running, "Running…") || !strings.Contains(running, `hx-trigger="every 2s"`) {
		t.Errorf("page does not show the run in progress and polling: %s", resultsSection(running))
	}
	idle := b.page(t)
	if strings.Contains(idle, "Running…") || strings.Contains(idle, `hx-trigger="every 2s"`) {
		t.Errorf("page still shows a run in progress after it finished: %s", resultsSection(idle))
	}
}

func TestSelftestRun_ShutdownAbortsWithoutStoring(t *testing.T) {
	t.Parallel()
	b := newBlockedSelftest(t, true)

	resp, err := b.ts.Client().Post(b.ts.URL+"/media/selftest/run", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /selftest/run status = %d", resp.StatusCode)
	}

	<-b.started
	b.srv.BeginShutdownForTest()
	b.srv.WaitSelftestForTest()

	statusBody := b.status(t)
	if !strings.Contains(statusBody, "No checks run yet.") {
		t.Errorf("expected empty state after shutdown-aborted run, got: %s", statusBody)
	}
	if strings.Contains(statusBody, "check run timed out") || strings.Contains(statusBody, "write=false") {
		t.Errorf("shutdown-aborted run stored an error or report: %s", statusBody)
	}
}

func resultsSection(body string) string {
	_, after, _ := strings.Cut(body, `id="selftest-results"`)
	if len(after) > 600 {
		after = after[:600]
	}
	return after
}

// TestSelftestTable_PopulatedFixturesRendersCleanly is a regression test:
// selftest_table previously referenced the removed Fixtures.ReaddTorrentName
// field, causing html/template to fail and truncate /media/health whenever
// any fixture was populated.
func TestSelftestTable_PopulatedFixturesRendersCleanly(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	report := &livecheck.Report{
		StartedAt: time.Date(2026, 12, 28, 18, 7, 55, 0, time.UTC),
		Options:   livecheck.Options{AllowWrite: true},
		Fixtures: livecheck.Fixtures{
			SeriesTitle: "The Legend of Korra",
			MovieTitle:  "The Silence of the Lambs",
			TorrentName: "Sample.Show.S01",
			SamplePath:  "/mnt/decypharr/__all__/Sample.Show.S01/ep01.mkv",
			Notes:       []string{"note one"},
		},
		Results: []livecheck.Result{
			{Tool: "list_directory", Risk: "read", Status: livecheck.StatusOK, LatencyMS: 12, Detail: "ok"},
		},
		Env: []livecheck.Result{
			{Tool: "disk_free", Status: livecheck.StatusOK, Detail: "90% free"},
		},
	}

	var frag bytes.Buffer
	if err := srv.ExecuteTemplateForTest(&frag, "selftest_table", report); err != nil {
		t.Fatalf("ExecuteTemplate(selftest_table) error: %v", err)
	}
	for _, want := range []string{
		`sonarr="The Legend of Korra"`,
		`radarr="The Silence of the Lambs"`,
		`torrent="Sample.Show.S01"`,
		`file=/mnt/decypharr/__all__/Sample.Show.S01/ep01.mkv`,
		"list_directory",
		"disk_free",
		"note one",
	} {
		if !strings.Contains(frag.String(), want) {
			t.Errorf("selftest_table output missing %q:\n%s", want, frag.String())
		}
	}

	var page bytes.Buffer
	if err := srv.ExecuteTemplateForTest(&page, "health", map[string]any{
		"BaseURL":    "/media",
		"Configured": true,
		"Report":     report,
		"Running":    false,
		"Paused":     false,
	}); err != nil {
		t.Fatalf("ExecuteTemplate(health) error: %v", err)
	}
	for _, want := range []string{`id="selftest-panel"`, `data-preserve-check="selftest-write"`, "</html>", "list_directory"} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("health page missing %q", want)
		}
	}
}
