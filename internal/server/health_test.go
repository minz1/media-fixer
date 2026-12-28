package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/discord"
	"github.com/minz1/mendarr/internal/livecheck"
	"github.com/minz1/mendarr/internal/server"
)

type stubHealth struct {
	refreshes atomic.Int32
	err       error
}

func (s *stubHealth) Snapshot() livecheck.HealthSnapshot {
	status := livecheck.ServiceOffline
	if s.refreshes.Load() > 0 {
		status = livecheck.ServiceOK
	}
	return livecheck.HealthSnapshot{
		CheckedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
		Services: []livecheck.ServiceHealth{
			{Name: "bazarr", Label: "Bazarr", Status: status, Detail: "connection <refused>"},
		},
		Capabilities: []livecheck.CapabilityHealth{
			{ID: "subtitles", Label: "Subtitle search", Status: status, Summary: "Bazarr " + string(status)},
		},
	}
}

func (s *stubHealth) Refresh(context.Context) (livecheck.HealthSnapshot, error) {
	if s.err != nil {
		return livecheck.HealthSnapshot{}, s.err
	}
	s.refreshes.Add(1)
	return s.Snapshot(), nil
}

func healthRequest(srv *server.Server, method, path string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestHealthPage_ShowsServicesAndCapabilities(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	srv.SetHealthMonitor(&stubHealth{})

	for _, path := range []string{"/media/health", "/media/selftest"} {
		rec := healthRequest(srv, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		mustContain(
			t,
			rec.Body.String(),
			`id="health-status"`,
			"Bazarr",
			"status-red",
			"offline",
			"connection &lt;refused&gt;",
			"Subtitle search",
			"Deep tool check",
			`hx-post="/media/health/refresh"`,
			`id="pause-toggle"`,
		)
	}
}

func TestHealthPage_WithoutMonitorStillRenders(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	rec := healthRequest(srv, http.MethodGet, "/media/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /media/health: %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, `id="health-status"`) || !strings.Contains(body, "not configured") {
		t.Errorf("unexpected page:\n%s", body)
	}
}

func TestHealthRefresh_ReturnsTheNewReading(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	stub := &stubHealth{}
	srv.SetHealthMonitor(stub)

	rec := healthRequest(srv, http.MethodPost, "/media/health/refresh", "Sec-Fetch-Site", "same-origin")
	if rec.Code != http.StatusOK || stub.refreshes.Load() != 1 {
		t.Fatalf("status %d, refreshes %d", rec.Code, stub.refreshes.Load())
	}
	body := rec.Body.String()
	mustContain(
		t, body, `id="health-status"`, "status-green",
		`id="health-live-badges" hx-swap-oob="innerHTML"`,
		`id="topbar-discord-conn" hx-swap-oob="innerHTML"`,
	)
	if strings.Contains(body, "<html") {
		t.Errorf("refresh returned a whole page")
	}
}

func TestHealthRefresh_JSON(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	srv.SetHealthMonitor(&stubHealth{})

	for _, req := range []struct{ method, path string }{
		{http.MethodPost, "/media/health/refresh"},
		{http.MethodGet, "/media/health"},
	} {
		rec := healthRequest(srv, req.method, req.path, "Accept", "application/json")
		if ct := rec.Header().Get("Content-Type"); rec.Code != http.StatusOK || ct != "application/json" {
			t.Fatalf("%s %s: %d %s", req.method, req.path, rec.Code, ct)
		}
		var got livecheck.HealthSnapshot
		body, _ := io.ReadAll(rec.Body)
		if err := json.Unmarshal(body, &got); err != nil || len(got.Services) != 1 || got.Services[0].Name != "bazarr" {
			t.Errorf("%s %s: %s (%v)", req.method, req.path, body, err)
		}
	}
}

func TestHealthRefresh_Refusals(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	rec := healthRequest(srv, http.MethodPost, "/media/health/refresh")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no monitor: %d", rec.Code)
	}
	mustContain(t, rec.Body.String(), `class="notice notice-err"`)

	stopped := &stubHealth{err: livecheck.ErrHealthStopped}
	srv.SetHealthMonitor(stopped)
	if rec = healthRequest(srv, http.MethodPost, "/media/health/refresh"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("stopped monitor: %d", rec.Code)
	}

	stub := &stubHealth{}
	srv.SetHealthMonitor(stub)
	rec = healthRequest(srv, http.MethodPost, "/media/health/refresh", "Sec-Fetch-Site", "cross-site")
	if rec.Code != http.StatusForbidden || stub.refreshes.Load() != 0 {
		t.Errorf("cross-site: %d, refreshes %d", rec.Code, stub.refreshes.Load())
	}
	if rec = healthRequest(srv, http.MethodGet, "/media/health/refresh"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET refresh: %d", rec.Code)
	}
}

func TestDiscordProbe_MapsGatewayState(t *testing.T) {
	t.Parallel()
	for state, want := range map[discord.ConnState]livecheck.ServiceStatus{
		discord.ConnConnected:    livecheck.ServiceOK,
		discord.ConnIdle:         livecheck.ServiceDegraded,
		discord.ConnConnecting:   livecheck.ServiceDegraded,
		discord.ConnReconnecting: livecheck.ServiceDegraded,
		discord.ConnBackoff:      livecheck.ServiceOffline,
		discord.ConnClosed:       livecheck.ServiceOffline,
	} {
		probe := server.DiscordProbe(func() discord.Conn { return discord.Conn{State: state, Err: "boom"} })
		status, detail := probe(t.Context())
		if status != want || (want == livecheck.ServiceOK) != (detail == "") {
			t.Errorf("%s = %s %q, want %s", state, status, detail, want)
		}
		if state == discord.ConnBackoff && detail != "boom" {
			t.Errorf("backoff detail = %q", detail)
		}
	}
}
