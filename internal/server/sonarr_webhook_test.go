package server_test

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident"
	"github.com/minz1/mediafixer/internal/journal"
	"github.com/minz1/mediafixer/internal/server"
)

func sonarrFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "sonarr", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func postSonarr(t *testing.T, ts *httptest.Server, body []byte, auth func(*http.Request)) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/ingest/sonarr",
		bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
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

func bearer(secret string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+secret) }
}

func basic(user, secret string) func(*http.Request) {
	return func(r *http.Request) { r.SetBasicAuth(user, secret) }
}

func TestE1_AuthMissingSecret503(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	if code := postSonarr(t, ts, sonarrFixture(t, "test"), bearer("")); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
}

func TestE1_AuthWrongSecret401(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	srv.SetSonarrWebhookSecret("hook")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	for _, auth := range []func(*http.Request){nil, bearer("nope"), basic("sonarr", "nope"), bearer(testWebhookSecret)} {
		if code := postSonarr(t, ts, sonarrFixture(t, "test"), auth); code != http.StatusUnauthorized {
			t.Errorf("status %d, want 401", code)
		}
	}
}

func TestE1_AuthBasicAndBearerAccepted(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	srv.SetSonarrWebhookSecret("hook")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	for _, auth := range []func(*http.Request){bearer("hook"), basic("sonarr", "hook"), basic("", "hook")} {
		if code := postSonarr(t, ts, sonarrFixture(t, "test"), auth); code != http.StatusNoContent {
			t.Errorf("status %d, want 204", code)
		}
	}
}

func TestE1_ParsePayloadFromFixture(t *testing.T) {
	t.Parallel()
	cases := []struct {
		fixture, kind string
		episodes      [][2]int
	}{
		{"grab", "grab", [][2]int{{2, 3}}},
		{"import", "import", [][2]int{{2, 3}}},
		{"import_complete", "import", [][2]int{{2, 3}, {2, 4}}},
		{"manual_interaction", "manual-interaction", [][2]int{{2, 3}}},
		{"test", "test", [][2]int{{1, 1}}},
		{"health", "other", nil},
	}
	for _, tc := range cases {
		ev, err := server.ParseSonarrForTest(sonarrFixture(t, tc.fixture))
		if err != nil {
			t.Fatalf("%s: %v", tc.fixture, err)
		}
		if ev.Kind != tc.kind || !slices.Equal(ev.Episodes, tc.episodes) {
			t.Errorf("%s: %+v, want kind %s episodes %v", tc.fixture, ev, tc.kind, tc.episodes)
		}
		if tc.kind != "other" && tc.kind != "test" && (ev.Title != "Andor" || ev.DownloadID != "ABCDEF0123456789") {
			t.Errorf("%s: title %q download %q", tc.fixture, ev.Title, ev.DownloadID)
		}
	}
	if _, err := server.ParseSonarrForTest([]byte(`{"eventType":`)); err == nil {
		t.Error("a truncated body parsed")
	}
}

func TestE1_EachRoutingPathWakesItsConsumer(t *testing.T) {
	t.Parallel()
	want := map[string][]string{
		"grab":               {"grab-wait"},
		"import":             {"download", "grab-wait"},
		"manual-interaction": {"download", "stuck-queue"},
		"download-failed":    {"download", "grab-wait", "stuck-queue"},
		"test":               nil,
		"other":              nil,
	}
	for kind, consumers := range want {
		if got := server.SonarrConsumersForTest(kind); !slices.Equal(got, consumers) {
			t.Errorf("%s wakes %v, want %v", kind, got, consumers)
		}
	}

	for _, tc := range []struct {
		fixture string
		runs    bool
	}{{"manual_interaction", true}, {"grab", false}} {
		env := newStuckEnv(t)
		env.srv.SetSonarrWebhookSecret("hook")
		ts := httptest.NewServer(env.srv.Handler())
		if code := postSonarr(t, ts, sonarrFixture(t, tc.fixture), bearer("hook")); code != http.StatusNoContent {
			t.Fatalf("%s: status %d, want 204", tc.fixture, code)
		}
		ts.Close()
		env.sch.Wait()
		if ran := !env.sch.StartedAt().IsZero(); ran != tc.runs {
			t.Errorf("%s: stuck queue ran %v, want %v", tc.fixture, ran, tc.runs)
		}
	}
}

func TestE1_StuckQueueWakeWithoutScheduler(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	srv.SetSonarrWebhookSecret("hook")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	for _, f := range []string{"grab", "import", "manual_interaction"} {
		if code := postSonarr(t, ts, sonarrFixture(t, f), bearer("hook")); code != http.StatusNoContent {
			t.Errorf("%s: status %d, want 204", f, code)
		}
	}
}

type webhookLogCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func (c *webhookLogCounter) Enabled(context.Context, slog.Level) bool { return true }

func (c *webhookLogCounter) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.counts[r.Message]++
	c.mu.Unlock()
	return nil
}

func (c *webhookLogCounter) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *webhookLogCounter) WithGroup(string) slog.Handler      { return c }

func (c *webhookLogCounter) count(msg string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[msg]
}

func TestSonarrWebhook_MultiEpisodePackLoadsOnce(t *testing.T) {
	t.Parallel()
	f, err := os.CreateTemp(t.TempDir(), "sonarr-pack-*.db")
	if err != nil {
		t.Fatal(err)
	}
	dbPath := f.Name()
	f.Close()
	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	counter := &webhookLogCounter{counts: map[string]int{}}
	log := slog.New(counter)
	jrnl := journal.New(database)
	svc := incident.NewService(context.Background(), database, jrnl, nil, nil, nil, &stubNotifier{}, log)
	t.Cleanup(func() { stopService(t, svc) })
	srv, err := server.New(":0", "/media", database, jrnl, svc, log)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetSonarrWebhookSecret("hook")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec(`DROP TABLE incidents`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	raw.Close()

	packPayload := []byte(`{
		"eventType": "Download",
		"series": {"title": "Andor"},
		"downloadId": "PACK123",
		"episodes": [
			{"seasonNumber": 2, "episodeNumber": 1},
			{"seasonNumber": 2, "episodeNumber": 2},
			{"seasonNumber": 2, "episodeNumber": 3},
			{"seasonNumber": 2, "episodeNumber": 4},
			{"seasonNumber": 2, "episodeNumber": 5},
			{"seasonNumber": 2, "episodeNumber": 6}
		]
	}`)
	if code := postSonarr(t, ts, packPayload, bearer("hook")); code != http.StatusNoContent {
		t.Fatalf("pack status = %d, want 204", code)
	}
	if got := counter.count("sonarr webhook: download wake"); got != 1 {
		t.Fatalf("download wake error count = %d, want 1 for 6-episode pack", got)
	}

	emptyPayload := []byte(`{"eventType": "Download", "series": {"title": "Andor"}, "episodes": []}`)
	if code := postSonarr(t, ts, emptyPayload, bearer("hook")); code != http.StatusNoContent {
		t.Fatalf("empty status = %d, want 204", code)
	}
	if got := counter.count("sonarr webhook: download wake"); got != 1 {
		t.Fatalf("download wake error count after empty payload = %d, want 1", got)
	}
}

func TestSonarrWebhook_DownloadFailedWakesAllConsumers(t *testing.T) {
	t.Parallel()
	for _, evType := range []string{"DownloadFailed", "ImportFailed"} {
		payload := []byte(`{"eventType":"` + evType + `","series":{"title":"Andor"},` +
			`"downloadId":"FAIL-1","episodes":[{"seasonNumber":2,"episodeNumber":5}]}`)
		ev, err := server.ParseSonarrForTest(payload)
		if err != nil {
			t.Fatalf("%s: %v", evType, err)
		}
		if ev.Kind != "download-failed" || ev.DownloadID != "FAIL-1" {
			t.Errorf("%s: got %+v, want kind=download-failed download=FAIL-1", evType, ev)
		}
		env := newStuckEnv(t)
		env.srv.SetSonarrWebhookSecret("hook")
		ts := httptest.NewServer(env.srv.Handler())
		if code := postSonarr(t, ts, payload, bearer("hook")); code != http.StatusNoContent {
			t.Fatalf("%s: status = %d, want 204", evType, code)
		}
		ts.Close()
		env.sch.Wait()
		if env.sch.StartedAt().IsZero() {
			t.Errorf("%s: expected stuck-queue wake to run", evType)
		}
	}
}
