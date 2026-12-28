package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/server"
	"github.com/minz1/mendarr/internal/sweep"
	"github.com/minz1/mendarr/internal/sweep/sweepstate"
)

type maintSonarr struct {
	hold      chan struct{}
	lookups   chan struct{}
	flagsDown atomic.Bool
}

func (f *maintSonarr) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	aired := time.Now().Add(-48 * time.Hour)
	var body any
	switch r.URL.Path {
	case "/api/v3/config/downloadclient":
		if f.flagsDown.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		body = client.DownloadClientConfig{AutoRedownloadFailed: true}
	case "/api/v3/queue/details":
		body = []any{}
	case "/api/v3/series":
		body = []client.Series{
			{ID: 1, Title: "Severance", Monitored: true, SeriesType: "standard"},
			{ID: 2, Title: "Andor", Monitored: true, SeriesType: "standard"},
		}
	case "/api/v3/episode":
		body = []client.Episode{
			{ID: 10, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, Monitored: true, AirDateUtc: &aired},
		}
	case "/api/v3/release":
		f.lookups <- struct{}{}
		select {
		case <-f.hold:
		case <-r.Context().Done():
			return
		}
		body = []any{}
	default:
		body = []any{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

type maintEnv struct {
	srv    *server.Server
	db     *db.DB
	sch    *sweep.Scheduler
	sonarr *maintSonarr
	cancel context.CancelFunc
}

func newMaintenanceTestServer(t *testing.T) *maintEnv {
	t.Helper()
	srv, database := newDashboardTestServer(t)
	fake := &maintSonarr{hold: make(chan struct{}), lookups: make(chan struct{}, 8)}
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	r := &sweep.Runner{
		Sonarr: client.NewArr(ts.URL, "k"), DB: database, Now: time.Now,
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	sch := sweep.NewScheduler(ctx, r, database)
	sch.Start()
	srv.SetSweep(sch)
	env := &maintEnv{srv: srv, db: database, sch: sch, sonarr: fake, cancel: cancel}
	t.Cleanup(env.stop)
	return env
}

func (e *maintEnv) stop() {
	e.cancel()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, _ := e.db.ListSweepRuns(context.Background(), 1)
		if _, active := e.sch.Runner().Progress(); !active && (len(runs) == 0 || runs[0].Status != "running") {
			e.sch.Wait()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *maintEnv) startHeldRun(t *testing.T) {
	t.Helper()
	if err := e.sch.RunNow(t.Context(), "manual", true); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	select {
	case <-e.sonarr.lookups:
	case <-time.After(5 * time.Second):
		t.Fatal("run never reached its first lookup")
	}
}

func do(t *testing.T, srv *server.Server, method, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if form != nil {
		req = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("body missing %q:\n%s", w, body)
		}
	}
}

func validSettingsForm() url.Values {
	return url.Values{
		"enabled": {"on"}, "interval_hours": {"12"}, "min_missing": {"2"}, "max_grabs": {"4"},
		"max_lookups": {"40"}, "max_searches": {"10"}, "backoff_base_hours": {"48"}, "backoff_max_days": {"20"},
		"burst_failures": {"6"}, "stuck_after": {"4"}, "digest_hour_utc": {"8"}, "anime": {"on"},
		"excluded_series": {"9"},
	}
}

func TestMaintenance_RendersTabsAndCard(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)

	rec := do(t, env.srv, http.MethodGet, "/media/maintenance", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	mustContain(t, rec.Body.String(),
		`href="/media/"`, `href="/media/maintenance"`, `href="/media/health"`,
		`name="max_grabs" value="10"`, `name="max_lookups" value="40"`, `name="interval_hours" value="6"`,
		`name="max_searches" value="200"`,
		"shows excluded", `Manage on Monitoring →`, "Run now", "Dry run")
	if strings.Contains(rec.Body.String(), "excluded_series") {
		t.Error("form still renders excluded_series")
	}
}

func TestMaintenance_FlagWarning(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)

	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	if strings.Contains(body, "autoRedownloadFailed") || strings.Contains(body, "redownload flags") {
		t.Errorf("Sonarr flag status line still rendered:\n%s", body)
	}
	if strings.Contains(body, "the sweep refuses to run") {
		t.Errorf("warning shown with the interactive flag off:\n%s", body)
	}
}

func TestDashboardIndex_HasTabBar(t *testing.T) {
	t.Parallel()
	srv, _ := newDashboardTestServer(t)

	rec := do(t, srv, http.MethodGet, "/media/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	mustContain(t, rec.Body.String(), `href="/media/"`, `href="/media/maintenance"`, `href="/media/health"`)
}

func TestSweepSave_NewFields(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	raw := `{"enabled":false,"weekday":3,"hour_utc":7,"excluded_series":[4,6]}`
	if err := env.db.SetSetting(context.Background(), sweep.SettingsKey, raw); err != nil {
		t.Fatal(err)
	}

	before := time.Now()
	rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/settings", validSettingsForm())
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	got, err := sweep.LoadSettings(context.Background(), env.db)
	if err != nil {
		t.Fatal(err)
	}
	if got.EnabledAt == nil || got.EnabledAt.Before(before) || got.EnabledAt.After(time.Now()) {
		t.Errorf("enabled_at = %v, want the save time", got.EnabledAt)
	}
	got.EnabledAt = nil
	want := sweep.Settings{
		Enabled: true, IntervalHours: 12, MinMissing: 2, MaxGrabs: 4, MaxLookups: 40,
		MaxSearches: 10, BackoffBaseHours: 48, BackoffMaxDays: 20, BurstFailures: 6, StuckAfter: 4, DigestHourUTC: 8,
		Anime: true, ExcludedSeries: []int{4, 6},
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("stored %s, want %s", gotJSON, wantJSON)
	}
	mustContain(t, rec.Body.String(), "Saved", "<b>2</b><span>shows excluded</span>", "Manage on Monitoring")
}

func TestSweepSave_ValidationErrorShowsStoredCount(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	if err := sweep.SetExcluded(context.Background(), env.db, 4, true); err != nil {
		t.Fatal(err)
	}
	form := validSettingsForm()
	form.Set("max_grabs", "101")
	rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/settings", form)
	mustContain(t, rec.Body.String(), "must be between", "<b>1</b><span>show excluded</span>")
}

func TestSweepSave_BadValues(t *testing.T) {
	t.Parallel()
	fields := map[string]string{
		"interval_hours": "169", "min_missing": "0", "max_grabs": "101", "max_lookups": "501", "max_searches": "2001",
		"backoff_base_hours": "0", "backoff_max_days": "91", "burst_failures": "1", "stuck_after": "21",
		"digest_hour_utc": "24",
	}
	for name, bad := range fields {
		for _, v := range []string{bad, "x"} {
			t.Run(name+"="+v, func(t *testing.T) {
				t.Parallel()
				env := newMaintenanceTestServer(t)
				form := validSettingsForm()
				form.Set(name, v)

				rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/settings", form)
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d", rec.Code)
				}
				body := rec.Body.String()
				if !strings.Contains(body, "must be between") && !strings.Contains(body, "must be a whole number") {
					t.Errorf("no field error shown:\n%s", body)
				}
				if v == bad {
					mustContain(t, body, `name="`+name+`" value="`+v+`"`)
				}
				if _, err := env.db.GetSetting(context.Background(), sweep.SettingsKey); err == nil {
					t.Error("invalid settings were stored")
				}
			})
		}
	}
}

func TestMaintenance_CrossOriginPostRejected(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)

	req := httptest.NewRequest(http.MethodPost, "/media/maintenance/pack-sweep/settings",
		strings.NewReader(validSettingsForm().Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("status %d, want 403", rec.Code)
	}
	if _, err := env.db.GetSetting(context.Background(), sweep.SettingsKey); err == nil {
		t.Error("cross-site POST stored settings")
	}
}

func TestMaintenanceRun_Refusals(t *testing.T) {
	t.Parallel()

	t.Run("active", func(t *testing.T) {
		t.Parallel()
		env := newMaintenanceTestServer(t)
		env.startHeldRun(t)
		rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/run", url.Values{"dry": {"1"}})
		mustContain(t, rec.Body.String(), "a run is already active")
	})

	t.Run("paused", func(t *testing.T) {
		t.Parallel()
		env := newMaintenanceTestServer(t)
		enabled := sweep.DefaultSettings()
		enabled.Enabled = true
		if err := sweep.SaveSettings(context.Background(), env.db, enabled, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := env.db.SetSetting(context.Background(), "autonomous_paused", "true"); err != nil {
			t.Fatal(err)
		}
		rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/run", url.Values{})
		mustContain(t, rec.Body.String(), "paused")
		if runs, _ := env.db.ListSweepRuns(context.Background(), 10); len(runs) != 0 {
			t.Errorf("paused Run now created %d runs", len(runs))
		}
	})

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		env := newMaintenanceTestServer(t)
		rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/run", url.Values{})
		mustContain(t, rec.Body.String(), "disabled")
		if runs, _ := env.db.ListSweepRuns(context.Background(), 10); len(runs) != 0 {
			t.Errorf("disabled Run now created %d runs", len(runs))
		}
	})
}

func TestMaintenanceRun_StartsDryRun(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)

	rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/run", url.Values{"dry": {"1"}})
	mustContain(t, rec.Body.String(), "Dry run started", `hx-trigger="every 10s"`)
	select {
	case <-env.sonarr.lookups:
	case <-time.After(5 * time.Second):
		t.Fatal("dry run never looked anything up")
	}
	runs, err := env.db.ListSweepRuns(context.Background(), 1)
	if err != nil || len(runs) != 1 || !runs[0].Dry || runs[0].Trigger != "manual" {
		t.Fatalf("runs = %+v, err %v", runs, err)
	}
}

func TestMaintenanceStatus_Fragment(t *testing.T) {
	t.Parallel()

	t.Run("running", func(t *testing.T) {
		t.Parallel()
		env := newMaintenanceTestServer(t)
		env.startHeldRun(t)
		body := do(t, env.srv, http.MethodGet, "/media/maintenance/pack-sweep/status", nil).Body.String()
		mustContain(
			t,
			body,
			"season pass",
			"Severance S01",
			"<b>1</b><small>/ 40</small><span>lookup</span>",
			"<b>0</b><small>/ 10</small><span>grabs</span>",
			"<b>0</b><small>/ 200</small><span>searches</span>",
			`hx-trigger="every 10s"`,
		)
	})

	t.Run("idle", func(t *testing.T) {
		t.Parallel()
		env := newMaintenanceTestServer(t)
		set := sweep.DefaultSettings()
		set.Enabled, set.IntervalHours = true, 12
		if err := sweep.SaveSettings(context.Background(), env.db, set, time.Now()); err != nil {
			t.Fatal(err)
		}
		body := do(t, env.srv, http.MethodGet, "/media/maintenance/pack-sweep/status", nil).Body.String()
		next := env.sch.NextRun(time.Now())
		if next == nil {
			t.Fatal("NextRun nil with the sweep enabled")
		}
		mustContain(t, body, "Idle", `title="`+next.UTC().Format("2006-01-02 15:04")+` UTC"`)
		if strings.Contains(body, "hx-trigger") {
			t.Errorf("idle fragment polls:\n%s", body)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		env := newMaintenanceTestServer(t)
		body := do(t, env.srv, http.MethodGet, "/media/maintenance/pack-sweep/status", nil).Body.String()
		mustContain(t, body, "Idle", "not scheduled (disabled)")
	})
}

func TestMaintenance_RunsAndItemsListed(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	ctx := context.Background()
	id, err := env.db.CreateSweepRun(ctx, "manual", true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	season, n, ms := 2, 1234, 56789
	if err = env.db.AddSweepItem(ctx, &db.SweepItem{
		RunID: id, Target: "s:1:2", SeriesID: 1, SeriesTitle: "Severance", Season: &season, Episodes: "1-10",
		ReleaseTitle: "Severance.S02.1080p", Indexer: "Zilean", Result: "would_grab",
		LookupResults: &n, LookupMS: &ms, At: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	counts := db.SweepCounts{Lookups: 1, MaxGrabs: 5}
	if err = env.db.FinishSweepRun(ctx, id, "done", "", counts, time.Now()); err != nil {
		t.Fatal(err)
	}

	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	mustContain(t, body, "<details", "dry", "done", "Severance", "S02", "Severance.S02.1080p", "Zilean",
		"would_grab", "1234", "56.8s")
}

func TestMaintenanceForget_DeletesOneRow(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	ctx := context.Background()
	now := time.Now()
	keep := &db.SweepRefused{TitleKey: "a", ReleaseTitle: "A.S01", Indexer: "Zilean", RefusedAt: now, Reason: "451"}
	gone := &db.SweepRefused{TitleKey: "b", ReleaseTitle: "B.S01", Indexer: "Comet", RefusedAt: now, Reason: "451"}
	for _, r := range []*db.SweepRefused{keep, gone} {
		if err := env.db.AddSweepRefused(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	mustContain(t, do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String(), "A.S01", "B.S01")

	forget := "/media/maintenance/pack-sweep/refused/" + strconv.FormatInt(gone.ID, 10) + "/forget"
	rec := do(t, env.srv, http.MethodPost, forget, url.Values{})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	left, err := env.db.ListSweepRefused(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].ID != keep.ID {
		t.Errorf("left = %+v, want only %d", left, keep.ID)
	}
	bad := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/refused/x/forget", url.Values{})
	if bad.Code != http.StatusBadRequest {
		t.Errorf("bad id status %d, want 400", bad.Code)
	}
}

func TestMaintenance_NoSweepConfigured(t *testing.T) {
	t.Parallel()
	srv, _ := newDashboardTestServer(t)

	rec := do(t, srv, http.MethodGet, "/media/maintenance", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	mustContain(t, rec.Body.String(), "sweep unavailable (Sonarr not configured)", `href="/media/"`)
	for _, p := range []string{"settings", "run", "refused/1/forget"} {
		got := do(t, srv, http.MethodPost, "/media/maintenance/pack-sweep/"+p, url.Values{})
		if got.Code != http.StatusServiceUnavailable {
			t.Errorf("POST %s status %d, want 503", p, got.Code)
		}
	}
	got := do(t, srv, http.MethodGet, "/media/maintenance/pack-sweep/status", nil)
	if got.Code != http.StatusServiceUnavailable {
		t.Errorf("GET status %d, want 503", got.Code)
	}
}

func (e *maintEnv) startHeldLiveRun(t *testing.T) {
	t.Helper()
	enabled := sweep.DefaultSettings()
	enabled.Enabled = true
	if err := sweep.SaveSettings(context.Background(), e.db, enabled, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.sch.RunNow(t.Context(), "manual", false); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	select {
	case <-e.sonarr.lookups:
	case <-time.After(5 * time.Second):
		t.Fatal("run never reached its first lookup")
	}
}

func (e *maintEnv) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if view, err := e.sch.Status(t.Context()); err == nil && !view.Active {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the run is still going 5s later")
}

func TestMaintenance_SaveDisabledStopsRun(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	env.startHeldLiveRun(t)
	form := validSettingsForm()
	form.Del("enabled")
	rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/settings", form)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	env.waitIdle(t)
	runs, err := env.db.ListSweepRuns(context.Background(), 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "interrupted" || runs[0].Reason != sweep.ErrDisabled.Error() {
		t.Errorf("runs = %+v, %v; want the live run interrupted by the disable", runs, err)
	}
}

func TestSweepSettingsSave_EnabledSaveKeepsRun(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	env.startHeldLiveRun(t)
	rec := do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/settings", validSettingsForm())
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if _, active := env.sch.Runner().Progress(); !active {
		t.Fatal("an enabled save stopped the live run")
	}
	close(env.sonarr.hold)
	env.waitIdle(t)
	runs, err := env.db.ListSweepRuns(context.Background(), 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "done" {
		t.Errorf("runs = %+v, %v; want the live run done", runs, err)
	}
}

func TestMaintenance_RefusedListShowsWhatBlocks(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	ctx := context.Background()
	for _, r := range []*db.SweepRefused{
		{TitleKey: "blocked", ReleaseTitle: "Blocked.S01.1080p", Indexer: "Comet",
			RefusedAt: time.Now().Add(-30 * 24 * time.Hour), Reason: "500 x code=torrent_blocked"},
		{TitleKey: "retry", ReleaseTitle: "Retryable.S01.1080p", Indexer: "Comet",
			RefusedAt: time.Now().Add(-time.Hour), Reason: "500 x code=provider_error"},
	} {
		if err := env.db.AddSweepRefused(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	mustContain(t, body, "Blocked.S01.1080p")
	if strings.Contains(body, "Retryable.S01.1080p") {
		t.Error("a provider_error refusal is listed, but it doesn't block the next run")
	}
	if strings.Contains(body, "last 7 days") {
		t.Error("refused heading still says last 7 days")
	}
}

func TestMaintenance_CorruptSettingsRowRendersAndSaveRepairs(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	if err := env.db.SetSetting(context.Background(), sweep.SettingsKey, `{not json`); err != nil {
		t.Fatal(err)
	}
	rec := do(t, env.srv, http.MethodGet, "/media/maintenance", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET with a corrupt row: status %d, want 200", rec.Code)
	}
	mustContain(t, rec.Body.String(), "saving replaces them")
	rec = do(t, env.srv, http.MethodPost, "/media/maintenance/pack-sweep/settings", validSettingsForm())
	if rec.Code != http.StatusOK {
		t.Fatalf("save over a corrupt row: status %d: %s", rec.Code, rec.Body.String())
	}
	mustContain(t, rec.Body.String(), "Saved")
	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	if strings.Contains(body, "saving replaces them") {
		t.Error("the unreadable-settings notice is still shown after a save")
	}
}

func TestMaintenance_RunAndForgetOnCorruptRowShowTheNotice(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	if err := env.db.SetSetting(context.Background(), sweep.SettingsKey, `{not json`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/media/maintenance/pack-sweep/run", "/media/maintenance/pack-sweep/refused/1/forget"} {
		for _, dry := range []string{"0", "1"} {
			rec := do(t, env.srv, http.MethodPost, path, url.Values{"dry": {dry}})
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, "saving replaces them") ||
				strings.Contains(body, "started.") || strings.Contains(body, "invalid character") {
				t.Errorf("POST %s dry=%s: status %d, body %q", path, dry, rec.Code, body)
			}
		}
	}
}

const sweepSettingsPath = "/media/maintenance/pack-sweep/settings"

func seedUsedToday(t *testing.T, env *maintEnv) {
	t.Helper()
	ctx := context.Background()
	set := sweep.DefaultSettings()
	set.Enabled, set.MaxGrabs, set.MaxLookups, set.MaxSearches = true, 10, 10, 10
	if err := sweep.SaveSettings(ctx, env.db, set, time.Now()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	id, err := env.db.CreateSweepRun(ctx, "scheduled", false, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	season, n := 1, 5
	for range 3 {
		if err = env.db.AddSweepItem(ctx, &db.SweepItem{
			RunID: id, Target: "s:1:1", SeriesID: 1, SeriesTitle: "Severance", Season: &season,
			ReleaseTitle: "Severance.S01", Indexer: "Zilean", Result: "grabbing", LookupResults: &n, At: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	counts := db.SweepCounts{Grabs: 3, Lookups: 3, Searched: 3}
	if err = env.db.FinishSweepRun(ctx, id, "done", "", counts, now); err != nil {
		t.Fatal(err)
	}
}

func TestSweepCard_IntervalAndUsage(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	seedUsedToday(t, env)

	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	next := `title="` + env.sch.NextRun(time.Now()).UTC().Format("2006-01-02 15:04") + ` UTC"`
	mustContain(t, body, `Enabled`, "Next run:", next)
	if got := strings.Count(body, ">3 used<"); got != 3 {
		t.Errorf("%q appears %d times, want 3 (grabs, lookups, searches)", ">3 used<", got)
	}
	if strings.Contains(body, `name="weekday"`) || strings.Contains(body, "Weekly") {
		t.Errorf("weekday select or weekly wording still rendered:\n%s", body)
	}
}

func TestSweepCard_ConfirmLeftToday(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	seedUsedToday(t, env)

	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	mustContain(t, body, "It grabs up to 7 releases (left today).")
}

var (
	formRe = regexp.MustCompile(
		`(?s)<form[^>]*` + regexp.QuoteMeta(sweepSettingsPath) + `[^>]*class="settings-form".*?</form>`,
	)
	fieldRe = regexp.MustCompile(`<(?:input|select)\b[^>]*>`)
)

func tagAttr(tag, name string) (string, bool) {
	m := regexp.MustCompile(`\b` + name + `="([^"]*)"`).FindStringSubmatch(tag)
	if m == nil {
		return "", false
	}
	return m[1], true
}

func browserForm(form string) url.Values {
	post := url.Values{}
	for _, tag := range fieldRe.FindAllString(form, -1) {
		name, ok := tagAttr(tag, "name")
		if !ok {
			continue
		}
		if typ, _ := tagAttr(tag, "type"); typ == "checkbox" && !strings.Contains(tag, "checked") {
			continue
		}
		val, has := tagAttr(tag, "value")
		if !has {
			val = "on"
		}
		post.Add(name, val)
	}
	return post
}

func TestSweepCard_FormRoundTrip(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	ctx := context.Background()
	set := sweep.DefaultSettings()
	set.Enabled, set.IntervalHours, set.MaxGrabs, set.StuckAfter = true, 12, 7, 4
	if err := sweep.SaveSettings(ctx, env.db, set, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{2, 3} {
		if err := sweep.SetExcluded(ctx, env.db, id, true); err != nil {
			t.Fatal(err)
		}
	}
	before, err := env.db.GetSetting(ctx, sweep.SettingsKey)
	if err != nil {
		t.Fatal(err)
	}

	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	form := formRe.FindString(body)
	if form == "" {
		t.Fatalf("pack-sweep settings form not found:\n%s", body)
	}
	post := browserForm(form)

	read := []string{
		"settings_fp", "enabled", "anime", "interval_hours", "min_missing", "max_grabs", "max_lookups",
		"max_searches", "backoff_base_hours", "backoff_max_days", "burst_failures", "stuck_after", "digest_hour_utc",
	}
	var rendered []string
	for k := range post {
		rendered = append(rendered, k)
	}
	for _, k := range read {
		if !slices.Contains(rendered, k) {
			t.Errorf("form does not render %q", k)
		}
	}
	for _, k := range rendered {
		if !slices.Contains(read, k) {
			t.Errorf("form renders %q, which parseSweepSettings does not read", k)
		}
	}

	rec := do(t, env.srv, http.MethodPost, sweepSettingsPath, post)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	mustContain(t, rec.Body.String(), "Saved.")
	if strings.Contains(rec.Body.String(), "text-red-600 mt-0.5") {
		t.Errorf("field errors rendered:\n%s", rec.Body.String())
	}
	after, err := env.db.GetSetting(ctx, sweep.SettingsKey)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("stored row changed:\nbefore %s\nafter  %s", before, after)
	}
}

func TestSweepCard_StuckList(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	ctx := context.Background()

	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	mustContain(t, body, "No seasons are stuck now.")

	err := env.db.UpsertSweepTarget(ctx, db.SweepTarget{
		Target: "s:1:2", SeriesID: 1, SeriesTitle: "Severance", Season: 2, Streak: 3, Missing: 9, Attempts: 5,
		LastAttempt:  time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC),
		NextEligible: time.Date(2026, 11, 3, 8, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	body = do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	mustContain(t, body, "Severance", "S02", ">9<", ">5<", "2026-10-20", "2026-11-03")
	if strings.Contains(body, "No seasons are stuck now.") {
		t.Error("empty-state text shown with a stuck season")
	}
}

func TestS4_Copies_MaintenanceStuckBoundary(t *testing.T) {
	t.Parallel()
	after := sweep.DefaultSettings().StuckAfter
	for _, streak := range []int{after - 1, after} {
		env := newMaintenanceTestServer(t)
		err := env.db.UpsertSweepTarget(context.Background(), db.SweepTarget{
			Target: "s:1:2", SeriesID: 1, SeriesTitle: "Severance", Season: 2, Streak: streak, Missing: 9,
			Attempts: 5, LastAttempt: time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC),
			NextEligible: time.Date(2026, 11, 3, 8, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatal(err)
		}
		want := db.SweepTarget{Streak: streak}.Stuck(after)
		body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
		if got := !strings.Contains(body, "No seasons are stuck now."); got != want {
			t.Errorf("streak %d: Maintenance lists it stuck = %v, want %v", streak, got, want)
		}
	}
}

func TestSweepLastRuns_MonitorTrigger(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	if _, err := env.db.CreateSweepRun(context.Background(), db.BabysitTrigger+" NOVA", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	mustContain(t, body, "Monitoring: NOVA")
	if strings.Contains(body, "babysit: NOVA") {
		t.Error("raw trigger shown")
	}
}

func TestSweepForm_Layout(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	form := formRe.FindString(body)
	if form == "" {
		t.Fatalf("pack-sweep settings form not found:\n%s", body)
	}
	if strings.Contains(form, "flex-wrap") {
		t.Error("pack-sweep form still uses flex-wrap")
	}
	d := sweep.DefaultSettings()
	for name, def := range map[string]int{
		"interval_hours": d.IntervalHours, "min_missing": d.MinMissing, "max_grabs": d.MaxGrabs,
		"max_lookups": d.MaxLookups, "max_searches": d.MaxSearches, "backoff_base_hours": d.BackoffBaseHours,
		"backoff_max_days": d.BackoffMaxDays, "burst_failures": d.BurstFailures, "stuck_after": d.StuckAfter,
		"digest_hour_utc": d.DigestHourUTC,
	} {
		mustContain(t, form, `data-reset="`+name+`" data-default="`+strconv.Itoa(def)+`"`, `for="timer-`+name+`"`)
	}
	mustContain(t, form, `class="timer-grid`, "used", `name="enabled"`, `name="anime"`, "Save changes")
}

func TestSweepCard_FlagsUnreadableNotice(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	env.sonarr.flagsDown.Store(true)
	rec := do(t, env.srv, http.MethodGet, "/media/maintenance", nil)
	mustContain(t, rec.Body.String(), "Couldn't read Sonarr's redownload flags")
}

func TestD7_6_SweepStatusSaysUnknownForUnreadableSettings(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	if err := env.db.SetSetting(context.Background(), sweep.SettingsKey, `{not json`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/media/maintenance/pack-sweep/status", "/media/maintenance"} {
		body := do(t, env.srv, http.MethodGet, path, nil).Body.String()
		if strings.Contains(body, "not scheduled (disabled)") ||
			!strings.Contains(body, `Next run: <span class="v">unknown`) {
			t.Errorf("%s: sweep status doesn't say the schedule is unknown", path)
		}
	}
}

func TestMaintenance_CrashedBadgeAndInfo(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	ctx := context.Background()
	ids := make(map[sweepstate.RunStatus]int64)
	crashed, err := env.db.CreateSweepRun(ctx, "schedule", false, time.Now().Add(-8*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = env.db.CrashRunningSweeps(ctx); err != nil {
		t.Fatal(err)
	}
	ids[sweepstate.Crashed] = crashed
	for i, status := range []sweepstate.RunStatus{
		sweepstate.Done, sweepstate.Paused, sweepstate.Refused, sweepstate.Failed, sweepstate.Interrupted,
	} {
		at := time.Now().Add(time.Duration(i-6) * time.Hour)
		id, createErr := env.db.CreateSweepRun(ctx, "schedule", false, at)
		if createErr != nil {
			t.Fatal(createErr)
		}
		reason := ""
		if status == sweepstate.Refused || status == sweepstate.Failed || status == sweepstate.Interrupted {
			reason = "test"
		}
		if err = env.db.FinishSweepRun(ctx, id, status, reason, db.SweepCounts{}, at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		ids[status] = id
	}
	if ids[sweepstate.Running], err = env.db.CreateSweepRun(ctx, "schedule", false, time.Now()); err != nil {
		t.Fatal(err)
	}

	rec := do(t, env.srv, http.MethodGet, "/media/maintenance", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	badge := regexp.MustCompile(
		`<span class="status status-(\w+)"><span class="status-dot" aria-hidden="true"></span>(\w+)</span>` +
			`(<span class="info"[^>]*>i</span>)?`,
	)
	for status, want := range map[sweepstate.RunStatus]struct {
		tone, word string
		info       bool
	}{
		sweepstate.Running:     {"blue", "running", false},
		sweepstate.Done:        {"green", "done", false},
		sweepstate.Paused:      {"yellow", "paused", false},
		sweepstate.Refused:     {"red", "refused", false},
		sweepstate.Failed:      {"red", "failed", false},
		sweepstate.Interrupted: {"yellow", "interrupted", false},
		sweepstate.Crashed:     {"yellow", "interrupted", true},
	} {
		_, rest, ok := strings.Cut(body, `<span class="mono">#`+strconv.FormatInt(ids[status], 10)+`</span>`)
		if !ok {
			t.Errorf("%s: run %d not on the page", status, ids[status])
			continue
		}
		summary, _, _ := strings.Cut(rest, "</summary>")
		m := badge.FindStringSubmatch(summary)
		if m == nil || m[1] != want.tone || m[2] != want.word || (m[3] != "") != want.info {
			t.Errorf("%s: badge = %q, want tone %s word %s info %v", status, m, want.tone, want.word, want.info)
		}
	}
}

func versionForm(t *testing.T, database *db.DB, id string) url.Values {
	t.Helper()
	s, err := database.GetIncidentSnapshot(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return url.Values{"v": {"v" + strconv.FormatInt(s.Version, 10)}}
}
