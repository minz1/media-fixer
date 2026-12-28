package livecheck_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/livecheck"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

type healthStack struct {
	down        map[string]bool
	mount       mediaagentapi.DiskMount
	writes      atomic.Int32
	seriesLists atomic.Int32
}

func healthyMount() mediaagentapi.DiskMount {
	return mediaagentapi.DiskMount{Path: "/mnt/decypharr", Accessible: true, IsMountPoint: true}
}

func (h *healthStack) handler(name string, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			h.writes.Add(1)
		}
		if r.URL.Path == "/api/v3/series" || r.URL.Path == "/api/v3/movie" {
			h.seriesLists.Add(1)
		}
		if h.down[name] {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func (h *healthStack) dispatcher(t *testing.T) *agent.Dispatcher {
	t.Helper()
	serve := func(handler http.Handler) string {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	mount, err := json.Marshal(mediaagentapi.DiskResult{Mounts: []mediaagentapi.DiskMount{h.mount}})
	if err != nil {
		t.Fatal(err)
	}
	loki, err := client.NewLoki(serve(h.handler("loki", `{"data":{"result":[]}}`)), "", "")
	if err != nil {
		t.Fatal(err)
	}
	return &agent.Dispatcher{
		Jellyfin:   client.NewJellyfin(serve(h.handler("jellyfin", `{}`)), "k"),
		Sonarr:     client.NewArr(serve(h.handler("sonarr", `{}`)), "k"),
		Radarr:     client.NewArr(serve(h.handler("radarr", `{}`)), "k"),
		Bazarr:     client.NewBazarr(serve(h.handler("bazarr", `{"data":[]}`)), "k"),
		Decypharr:  client.NewDecypharr(serve(h.handler("decypharr", `{"active_run":null}`)), "k"),
		MediaAgent: client.NewMediaAgent(serve(h.handler("media_agent", string(mount))), "k"),
		Loki:       loki,
	}
}

func okProbe(context.Context) (livecheck.ServiceStatus, string) { return livecheck.ServiceOK, "" }

func refresh(t *testing.T, m *livecheck.HealthMonitor) livecheck.HealthSnapshot {
	t.Helper()
	snap, err := m.Refresh(t.Context())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	return snap
}

func probeStack(t *testing.T, h *healthStack) livecheck.HealthSnapshot {
	t.Helper()
	m := livecheck.NewHealthMonitor(h.dispatcher(t), livecheck.HealthConfig{Discord: okProbe, Seerr: okProbe})
	t.Cleanup(m.Stop)
	return refresh(t, m)
}

func service(t *testing.T, s livecheck.HealthSnapshot, name string) livecheck.ServiceHealth {
	t.Helper()
	got, ok := s.Service(name)
	if !ok {
		t.Fatalf("no service %q in %+v", name, s.Services)
	}
	return got
}

func capability(t *testing.T, s livecheck.HealthSnapshot, id string) livecheck.CapabilityHealth {
	t.Helper()
	i := slices.IndexFunc(s.Capabilities, func(c livecheck.CapabilityHealth) bool { return c.ID == id })
	if i < 0 {
		t.Fatalf("no capability %q", id)
	}
	return s.Capabilities[i]
}

func TestHealth_AllServicesHealthy(t *testing.T) {
	t.Parallel()
	h := &healthStack{mount: healthyMount()}
	snap := probeStack(t, h)

	var names []string
	for _, s := range snap.Services {
		names = append(names, s.Name)
		if s.Status != livecheck.ServiceOK {
			t.Errorf("%s = %s (%s), want ok", s.Name, s.Status, s.Detail)
		}
		if s.Label == "" || s.CheckedAt.IsZero() {
			t.Errorf("%s: label %q checked %v", s.Name, s.Label, s.CheckedAt)
		}
		if want := s.Name == "jellyfin" || s.Name == "decypharr"; s.Restartable != want {
			t.Errorf("%s: restartable = %v, want %v", s.Name, s.Restartable, want)
		}
	}
	want := []string{
		"jellyfin", "sonarr", "radarr", "bazarr", "decypharr", "loki", "seerr", "discord", "media_agent",
	}
	if !slices.Equal(names, want) {
		t.Errorf("services = %v, want %v", names, want)
	}
	if h.writes.Load() != 0 || h.seriesLists.Load() != 0 {
		t.Errorf("probes made %d writes and %d library listings", h.writes.Load(), h.seriesLists.Load())
	}
}

func TestHealth_HealthySnapshotHasReadyCapabilities(t *testing.T) {
	t.Parallel()
	snap := probeStack(t, &healthStack{mount: healthyMount()})

	var caps []string
	for _, c := range snap.Capabilities {
		caps = append(caps, c.Label)
		if c.Status != livecheck.ServiceOK || c.Summary != "Ready" || len(c.Dependencies) == 0 {
			t.Errorf("capability %s = %s %q deps %v", c.ID, c.Status, c.Summary, c.Dependencies)
		}
	}
	wantCaps := []string{
		"Playback diagnosis", "Audio & release alternatives", "Subtitle search & resync",
		"Missing media search", "Stuck queue recovery", "Pack sweep", "User notifications",
	}
	if !slices.Equal(caps, wantCaps) {
		t.Errorf("capabilities = %v, want %v", caps, wantCaps)
	}
	if snap.DegradedCount() != 0 || snap.CheckedAt.IsZero() {
		t.Errorf("degraded = %+v, checked %v", snap.Degraded, snap.CheckedAt)
	}
	raw, err := snap.DegradedJSON()
	if err != nil || string(raw) != "[]" {
		t.Errorf("DegradedJSON = %s, %v", raw, err)
	}
}

func TestHealth_OfflineServiceDegradesItsCapabilities(t *testing.T) {
	t.Parallel()
	snap := probeStack(t, &healthStack{mount: healthyMount(), down: map[string]bool{"bazarr": true}})

	if got := service(t, snap, "bazarr"); got.Status != livecheck.ServiceOffline || got.Detail == "" {
		t.Errorf("bazarr = %+v", got)
	}
	subs := capability(t, snap, livecheck.CapSubtitles)
	if subs.Status != livecheck.ServiceOffline || subs.Summary != "Bazarr offline" {
		t.Errorf("subtitles = %s %q", subs.Status, subs.Summary)
	}
	if got := capability(t, snap, livecheck.CapMissingMedia); got.Status != livecheck.ServiceOK {
		t.Errorf("missing media = %s", got.Status)
	}
	if snap.DegradedCount() != 1 || snap.Degraded[0].Name != "bazarr" {
		t.Fatalf("degraded = %+v", snap.Degraded)
	}
	raw, err := snap.DegradedJSON()
	if err != nil {
		t.Fatal(err)
	}
	var back []livecheck.DegradedService
	if err = json.Unmarshal(raw, &back); err != nil || len(back) != 1 || back[0] != snap.Degraded[0] {
		t.Errorf("round trip %s = %+v, %v", raw, back, err)
	}
}

func TestHealth_OneArrDownOnlyDegrades(t *testing.T) {
	t.Parallel()
	snap := probeStack(t, &healthStack{mount: healthyMount(), down: map[string]bool{"sonarr": true}})

	got := capability(t, snap, livecheck.CapMissingMedia)
	if got.Status != livecheck.ServiceDegraded || got.Summary != "Sonarr offline" {
		t.Errorf("missing media = %s %q", got.Status, got.Summary)
	}
	if pack := capability(t, snap, livecheck.CapPackSweep); pack.Status != livecheck.ServiceOffline {
		t.Errorf("pack sweep = %s", pack.Status)
	}
}

func TestHealth_SupportingServiceDownDoesNotTakePlaybackOffline(t *testing.T) {
	t.Parallel()
	snap := probeStack(t, &healthStack{mount: healthyMount(), down: map[string]bool{"loki": true}})

	got := capability(t, snap, livecheck.CapPlayback)
	if got.Status != livecheck.ServiceDegraded || got.Summary != "Loki offline" {
		t.Errorf("playback = %s %q", got.Status, got.Summary)
	}
}

func TestHealth_DeadMountTakesDecypharrOffline(t *testing.T) {
	t.Parallel()
	snap := probeStack(t, &healthStack{mount: mediaagentapi.DiskMount{Path: "/mnt/decypharr", Accessible: true}})

	got := service(t, snap, "decypharr")
	if got.Status != livecheck.ServiceOffline || !strings.Contains(got.Detail, "not a mount point") {
		t.Errorf("decypharr = %s %q", got.Status, got.Detail)
	}
	if ma := service(t, snap, "media_agent"); ma.Status != livecheck.ServiceOK {
		t.Errorf("media_agent = %s", ma.Status)
	}
}

func TestHealth_UnconfiguredIsNotDegraded(t *testing.T) {
	t.Parallel()
	m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{})
	t.Cleanup(m.Stop)
	snap := refresh(t, m)

	for _, s := range snap.Services {
		if s.Status != livecheck.ServiceUnconfigured {
			t.Errorf("%s = %s", s.Name, s.Status)
		}
	}
	for _, c := range snap.Capabilities {
		if c.Status != livecheck.ServiceUnconfigured || !strings.Contains(c.Summary, "not configured") {
			t.Errorf("%s = %s %q", c.ID, c.Status, c.Summary)
		}
	}
	if snap.DegradedCount() != 0 {
		t.Errorf("degraded = %+v", snap.Degraded)
	}
}

func TestHealth_UnusableLokiIsOffline(t *testing.T) {
	t.Parallel()
	_, err := client.NewLoki("https://loki.invalid", "/nonexistent.crt", "/nonexistent.key")
	if err == nil {
		t.Fatal("want a keypair error")
	}
	m := livecheck.NewHealthMonitor(
		&agent.Dispatcher{Loki: client.NewLokiUnavailable(err)}, livecheck.HealthConfig{})
	t.Cleanup(m.Stop)

	if got := service(t, refresh(t, m), "loki"); got.Status != livecheck.ServiceOffline {
		t.Errorf("loki = %s %q", got.Status, got.Detail)
	}
}

func TestHealth_DetailIsRedactedAndShort(t *testing.T) {
	t.Parallel()
	m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{
		Discord: func(context.Context) (livecheck.ServiceStatus, string) {
			return livecheck.ServiceOffline,
				"Get http://x/y?apikey=hunter2: refused " + strings.Repeat("long ", 200)
		},
	})
	t.Cleanup(m.Stop)

	got := service(t, refresh(t, m), "discord")
	if strings.Contains(got.Detail, "hunter2") || len([]rune(got.Detail)) > 200 {
		t.Errorf("detail = %q", got.Detail)
	}
}

func TestHealth_SnapshotCannotBeMutatedByCallers(t *testing.T) {
	t.Parallel()
	m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{
		Discord: func(context.Context) (livecheck.ServiceStatus, string) { return livecheck.ServiceOffline, "gone" },
	})
	t.Cleanup(m.Stop)
	first := refresh(t, m)
	first.Services[0].Status = livecheck.ServiceOK
	first.Degraded[0].Name = "mutated"
	first.Capabilities[0].Dependencies[0] = "mutated"

	again := m.Snapshot()
	if again.Services[0].Status != livecheck.ServiceUnconfigured || again.Degraded[0].Name != "discord" ||
		again.Capabilities[0].Dependencies[0] == "mutated" {
		t.Errorf("snapshot was mutated: %+v", again)
	}
}

func TestHealth_RefreshIsSingleFlighted(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{
			Discord: func(context.Context) (livecheck.ServiceStatus, string) {
				calls.Add(1)
				<-release
				return livecheck.ServiceOK, ""
			},
		})
		defer m.Stop()
		done := make(chan livecheck.HealthSnapshot, 3)
		for range 3 {
			go func() {
				snap, err := m.Refresh(t.Context())
				if err != nil {
					t.Error(err)
				}
				done <- snap
			}()
		}
		synctest.Wait()
		close(release)
		for range 3 {
			snap := <-done
			if got, _ := snap.Service("discord"); got.Status != livecheck.ServiceOK {
				t.Errorf("discord = %s", got.Status)
			}
		}
		if calls.Load() != 1 {
			t.Errorf("probe ran %d times, want 1", calls.Load())
		}
	})
}

func TestHealth_CancelledCallerDoesNotPoisonTheRound(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{
			Discord: func(ctx context.Context) (livecheck.ServiceStatus, string) {
				select {
				case <-release:
					return livecheck.ServiceOK, ""
				case <-ctx.Done():
					return livecheck.ServiceOffline, ctx.Err().Error()
				}
			},
		})
		defer m.Stop()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := m.Refresh(ctx)
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; err == nil {
			t.Error("cancelled caller got no error")
		}
		close(release)
		synctest.Wait()
		if got := service(t, m.Snapshot(), "discord"); got.Status != livecheck.ServiceOK {
			t.Errorf("discord = %s %q", got.Status, got.Detail)
		}
	})
}

func TestHealth_HungProbeTimesOut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{
			Timeout: 3 * time.Second,
			Seerr: func(ctx context.Context) (livecheck.ServiceStatus, string) {
				<-ctx.Done()
				return livecheck.ServiceOffline, ctx.Err().Error()
			},
		})
		defer m.Stop()

		got := service(t, refresh(t, m), "seerr")
		if got.Status != livecheck.ServiceOffline || got.LatencyMS != 3000 {
			t.Errorf("seerr = %+v", got)
		}
	})
}

func TestHealth_StartProbesAtOnceThenEveryInterval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{
			Interval: time.Minute,
			Discord: func(context.Context) (livecheck.ServiceStatus, string) {
				calls.Add(1)
				return livecheck.ServiceOK, ""
			},
		})
		m.Start(t.Context())
		synctest.Wait()
		if calls.Load() != 1 || m.Snapshot().CheckedAt.IsZero() {
			t.Fatalf("startup probes = %d", calls.Load())
		}
		<-time.After(2*time.Minute + time.Second)
		synctest.Wait()
		if calls.Load() != 3 {
			t.Errorf("after two ticks probes = %d, want 3", calls.Load())
		}
		m.Stop()
		<-time.After(5 * time.Minute)
		if calls.Load() != 3 {
			t.Errorf("probed %d times after Stop", calls.Load()-3)
		}
		if _, err := m.Refresh(t.Context()); err == nil {
			t.Error("Refresh after Stop reported no error")
		}
	})
}

func TestHealth_StopCancelsAHungRound(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := livecheck.NewHealthMonitor(&agent.Dispatcher{}, livecheck.HealthConfig{
			Timeout: time.Hour,
			Discord: func(ctx context.Context) (livecheck.ServiceStatus, string) {
				<-ctx.Done()
				return livecheck.ServiceOffline, "cancelled"
			},
		})
		m.Start(t.Context())
		synctest.Wait()
		began := time.Now()
		m.Stop()
		if time.Since(began) != 0 {
			t.Errorf("Stop waited %s", time.Since(began))
		}
		if !m.Snapshot().CheckedAt.IsZero() {
			t.Error("a cancelled round was published")
		}
	})
}

func TestHealth_SeerrProbeIsAReadOnlyAuthenticatedCheck(t *testing.T) {
	t.Parallel()
	var path, key, method atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		key.Store(r.Header.Get("X-Api-Key"))
		method.Store(r.Method)
		if r.Header.Get("X-Api-Key") != "good" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	t.Cleanup(srv.Close)

	if status, detail := livecheck.SeerrProbe(srv.URL+"/", "good")(t.Context()); status != livecheck.ServiceOK {
		t.Errorf("good key: %s %q", status, detail)
	}
	if path.Load() != "/api/v1/auth/me" || key.Load() != "good" || method.Load() != http.MethodGet {
		t.Errorf("request %v %v key %v", method.Load(), path.Load(), key.Load())
	}
	if status, detail := livecheck.SeerrProbe(srv.URL, "bad")(t.Context()); status != livecheck.ServiceOffline ||
		detail != "HTTP 403" {
		t.Errorf("bad key: %s %q", status, detail)
	}
	if livecheck.SeerrProbe("", "k") != nil {
		t.Error("an unconfigured seerr has a probe")
	}
}

func TestHealth_SeerrProbeRejectsRedirectsAndHTML(t *testing.T) {
	t.Parallel()
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" {
			leaked.Store(true)
		}
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	t.Cleanup(other.Close)

	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/login", http.StatusFound)
	}))
	t.Cleanup(redir.Close)

	if status, detail := livecheck.SeerrProbe(redir.URL, "secret")(t.Context()); status != livecheck.ServiceOffline ||
		detail != "HTTP 302" {
		t.Errorf("redirect: %s %q, want offline HTTP 302", status, detail)
	}
	if leaked.Load() {
		t.Error("Seerr API key was forwarded across redirect")
	}

	login := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body>Sign in</body></html>`))
	}))
	t.Cleanup(login.Close)
	if status, _ := livecheck.SeerrProbe(login.URL, "secret")(t.Context()); status != livecheck.ServiceOffline {
		t.Errorf("HTML login page = %s, want offline", status)
	}
}

func TestHealth_MalformedLokiURLDoesNotPanic(t *testing.T) {
	t.Parallel()
	loki, err := client.NewLoki("http://[loki", "", "")
	if err != nil {
		t.Fatalf("unexpected constructor error: %v", err)
	}
	m := livecheck.NewHealthMonitor(&agent.Dispatcher{Loki: loki}, livecheck.HealthConfig{})
	t.Cleanup(m.Stop)
	if got := service(t, refresh(t, m), "loki"); got.Status != livecheck.ServiceOffline {
		t.Errorf("loki = %s %q, want offline", got.Status, got.Detail)
	}
}

func TestHealth_FailedMediaAgentDegradesDecypharr(t *testing.T) {
	t.Parallel()
	snap := probeStack(t, &healthStack{mount: healthyMount(), down: map[string]bool{"media_agent": true}})
	got := service(t, snap, "decypharr")
	if got.Status != livecheck.ServiceDegraded || got.Detail != "mount check unavailable" {
		t.Errorf("decypharr = %s %q, want degraded mount check unavailable", got.Status, got.Detail)
	}
}

func TestHealth_SubtitlesRequiresConfiguredArr(t *testing.T) {
	t.Parallel()
	h := &healthStack{mount: healthyMount()}
	disp := h.dispatcher(t)
	disp.Sonarr, disp.Radarr = nil, nil
	m := livecheck.NewHealthMonitor(disp, livecheck.HealthConfig{})
	t.Cleanup(m.Stop)
	subs := capability(t, refresh(t, m), livecheck.CapSubtitles)
	if subs.Status != livecheck.ServiceUnconfigured {
		t.Errorf("subtitles without Arr = %s %q, want unconfigured", subs.Status, subs.Summary)
	}
}
