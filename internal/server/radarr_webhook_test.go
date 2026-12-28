package server_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/server"
)

func postRadarr(t *testing.T, ts *httptest.Server, body string, auth func(*http.Request)) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/ingest/radarr",
		bytes.NewReader([]byte(body)))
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

func radarrBody(eventType string) string {
	return `{"eventType":"` + eventType + `","movie":{"id":1,"title":"Arrival","tmdbId":329865},"downloadId":"ABC"}`
}

func TestRadarrWebhook_Auth(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	if code := postRadarr(t, ts, radarrBody("Test"), bearer("")); code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured: status %d, want 503", code)
	}

	srv.SetRadarrWebhookSecret("hook")
	for _, auth := range []func(*http.Request){nil, bearer("nope"), basic("radarr", "nope"), bearer(testWebhookSecret)} {
		if code := postRadarr(t, ts, radarrBody("Test"), auth); code != http.StatusUnauthorized {
			t.Errorf("status %d, want 401", code)
		}
	}
	for _, auth := range []func(*http.Request){bearer("hook"), basic("radarr", "hook"), basic("", "hook")} {
		if code := postRadarr(t, ts, radarrBody("Test"), auth); code != http.StatusNoContent {
			t.Errorf("status %d, want 204", code)
		}
	}
	if code := postRadarr(t, ts, `{"eventType":`, bearer("hook")); code != http.StatusBadRequest {
		t.Errorf("truncated body: status %d, want 400", code)
	}
}

func TestRadarrWebhook_WakesStuckQueue(t *testing.T) {
	t.Parallel()
	for event, runs := range map[string]bool{
		"ManualInteractionRequired": true, "ImportFailed": true,
		"Download": false, "MovieFileDelete": false, "Grab": false, "Test": false, "Health": false,
	} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			env := newStuckEnv(t)
			env.srv.SetRadarrWebhookSecret("hook")
			ts := httptest.NewServer(env.srv.Handler())
			defer ts.Close()
			if code := postRadarr(t, ts, radarrBody(event), bearer("hook")); code != http.StatusNoContent {
				t.Fatalf("status %d, want 204", code)
			}
			env.sch.Wait()
			if ran := !env.sch.StartedAt().IsZero(); ran != runs {
				t.Errorf("stuck queue ran %v, want %v", ran, runs)
			}
		})
	}
}

func TestRadarrWebhook_DownloadEventsWakePendingOutcomes(t *testing.T) {
	t.Parallel()
	f, err := os.CreateTemp(t.TempDir(), "radarr-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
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
	srv.SetRadarrWebhookSecret("hook")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	if err = database.Close(); err != nil {
		t.Fatal(err)
	}
	const failed = "radarr webhook: download wake"
	for i, event := range []string{"Download", "MovieFileDelete", "ManualInteractionRequired", "ImportFailed"} {
		if code := postRadarr(t, ts, radarrBody(event), bearer("hook")); code != http.StatusNoContent {
			t.Fatalf("%s: status %d, want 204", event, code)
		}
		if got := counter.count(failed); got != i+1 {
			t.Errorf("%s: download wake attempts = %d, want %d", event, got, i+1)
		}
	}
	for _, body := range []string{radarrBody("Grab"), radarrBody("Test"), `{"eventType":"Download"}`} {
		if code := postRadarr(t, ts, body, bearer("hook")); code != http.StatusNoContent {
			t.Fatalf("status %d, want 204", code)
		}
	}
	if got := counter.count(failed); got != 4 {
		t.Errorf("download wake attempts = %d after non-waking events, want 4", got)
	}
}
