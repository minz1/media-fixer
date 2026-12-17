package sweep_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/sweep"
	"github.com/minz1/mediafixer/internal/sweep/sweepstate"
)

func settings() sweep.Settings {
	s := sweep.DefaultSettings()
	s.Enabled = true
	s.MaxSearches, s.MaxGrabs, s.MaxLookups = 0, 5, 60
	return s
}

func TestSettings_DefaultsAndValidate(t *testing.T) {
	t.Parallel()
	s := sweep.DefaultSettings()
	want := sweep.Settings{
		MinMissing: 1, MaxGrabs: 10, MaxLookups: 40, MaxSearches: 200, IntervalHours: 6,
		BackoffBaseHours: 24, BackoffMaxDays: 30, BurstFailures: 5, StuckAfter: 3, DigestHourUTC: 9,
		Anime: true, ExcludedSeries: []int{},
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("defaults = %+v, want %+v", s, want)
	}
	if errs := s.Validate(); len(errs) != 0 {
		t.Errorf("defaults invalid: %v", errs)
	}
	bad := s
	bad.MinMissing = 0
	bad.DigestHourUTC = 24
	errs := bad.Validate()
	if errs["min_missing"] == "" || errs["digest_hour_utc"] == "" || len(errs) != 2 {
		t.Errorf("Validate = %v, want min_missing and digest_hour_utc", errs)
	}
}

func TestSettings_LoadSaveRoundTrip(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	got, err := sweep.LoadSettings(ctx, h.db)
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxGrabs != 10 {
		t.Errorf("absent settings MaxGrabs = %d, want default 10", got.MaxGrabs)
	}
	got.MaxGrabs = 2
	if err = sweep.SaveSettings(ctx, h.db, got, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	raw, _ := h.db.GetSetting(ctx, sweep.SettingsKey)
	if !strings.Contains(raw, `"max_grabs":2`) || !strings.Contains(raw, `"excluded_series":[]`) {
		t.Errorf("stored = %s", raw)
	}
	again, err := sweep.LoadSettings(ctx, h.db)
	if err != nil || again.MaxGrabs != 2 || len(again.ExcludedSeries) != 0 {
		t.Errorf("reload = %+v, %v", again, err)
	}
}

func TestRun_RefusedWhenRedownloadOn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.flags.AutoRedownloadFailed = true
	h.fake.flags.AutoRedownloadFailedFromInteractiveSearch = true
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	run := h.run(t, false, settings())
	if run.Status != "refused" || run.Reason != "autoRedownloadFailedFromInteractiveSearch is on" {
		t.Errorf("status = %s (%s)", run.Status, run.Reason)
	}
	if h.fake.lookupCount(seasonKey(1, 1)) != 0 || len(h.fake.writeLog()) != 0 {
		t.Errorf("refused run touched sonarr: lookups %d, writes %v",
			h.fake.lookupCount(seasonKey(1, 1)), h.fake.writeLog())
	}
	cards, refreshed := h.sent()
	if len(cards) != 1 || len(refreshed) != 1 {
		t.Errorf("cards = %v, refreshed = %v, want one start card and one refresh", cards, refreshed)
	}
}

func TestRun_PausedAtPreflight(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.setPaused(t, true)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	run := h.run(t, false, settings())
	if run.Status != "paused" {
		t.Errorf("status = %s", run.Status)
	}
	if h.fake.lookupCount(seasonKey(1, 1)) != 0 {
		t.Error("paused run looked up releases")
	}
}

func TestRun_SeasonImportedFirstTry(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 2, 21, 22, 23)...)
	h.fake.setReleases(seasonKey(1, 2), seasonRel("g1", "Show S02 1080p", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 2})
	run := h.run(t, false, settings())
	if run.Status != "done" {
		t.Fatalf("status = %s (%s)", run.Status, run.Reason)
	}
	if got := h.fake.countWrites("POST /release"); got != 1 {
		t.Errorf("POSTs = %d, want 1", got)
	}
	if len(run.Items) != 1 || run.Items[0].Result != "imported" || run.Items[0].Target != "s:1:2" ||
		!strings.EqualFold(run.Items[0].DownloadID, "dl-g1") {
		t.Errorf("items = %+v", run.Items)
	}
	if run.Items[0].LookupResults == nil || *run.Items[0].LookupResults != 1 {
		t.Errorf("lookup_results = %v, want 1", run.Items[0].LookupResults)
	}
	if run.Counts.Imported != 1 || run.Counts.Grabs != 1 || run.Counts.Lookups != 1 || run.Counts.MaxGrabs != 5 {
		t.Errorf("counts = %+v", run.Counts)
	}
	if cards, _ := h.sent(); len(cards) != 1 || cards[0].Path != "/maintenance" {
		t.Errorf("cards = %v", cards)
	}
	if _, active := h.runner.Progress(); active {
		t.Error("Progress reports active after the run")
	}
}

func TestRun_FailedThenNextCandidate(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1),
		seasonRel("g1", "Show S01 A", "Zilean", 10),
		seasonRel("g2", "Show S01 B", "Zilean", 20))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFailed", after: 1})
	h.fake.plan("g2", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	run := h.run(t, false, settings())
	if got := itemResults(run); !slices.Equal(got, []string{"failed", "imported"}) {
		t.Errorf("results = %v", got)
	}
	if !slices.Equal(h.fake.writeLog(), []string{"POST /release g1", "POST /release g2"}) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if run.Counts.Failed != 1 || run.Counts.Imported != 1 {
		t.Errorf("counts = %+v", run.Counts)
	}
}

func TestRun_Post500NoGrab_Refused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1),
		seasonRel("g1", "Show.S01.DDP.2.0", "Comet", 10),
		seasonRel("g2", "Show S01 B", "Comet", 20))
	h.fake.plan("g1", grabPlan{status: http.StatusInternalServerError, body: "torrent_blocked"})
	h.fake.plan("g2", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	run := h.run(t, false, settings())
	if !slices.Equal(h.fake.writeLog(), []string{"POST /release g1", "POST /release g2"}) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if got := itemResults(run); !slices.Equal(got, []string{"refused", "imported"}) {
		t.Errorf("results = %v", got)
	}
	refused, err := h.db.ListSweepRefused(context.Background(), t0().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 1 || refused[0].TitleKey != sweep.NormTitle("Show.S01.DDP.2.0") ||
		!strings.Contains(refused[0].Reason, "500") || !strings.Contains(refused[0].Reason, "code=torrent_blocked") {
		t.Errorf("refused = %+v", refused)
	}
}

func TestRun_PostTimeoutButGrabbed_NoSecondCandidate(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1),
		seasonRel("g1", "Show S01 A", "Zilean", 10),
		seasonRel("g2", "Show S01 B", "Zilean", 20))
	h.fake.plan("g1", grabPlan{status: http.StatusGatewayTimeout, grabbed: true})
	run := h.run(t, false, settings())
	if !slices.Equal(h.fake.writeLog(), []string{"POST /release g1"}) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if got := itemResults(run); !slices.Equal(got, []string{"downloading"}) {
		t.Errorf("results = %v", got)
	}
}

func TestF23_GrabAccepted502NotResent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01 A", "Zilean", 10))
	h.fake.plan("g1", grabPlan{status: http.StatusBadGateway, grabbed: true})
	run := h.run(t, false, settings())
	if !slices.Equal(h.fake.writeLog(), []string{"POST /release g1"}) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if got := itemResults(run); !slices.Equal(got, []string{"downloading"}) {
		t.Errorf("results = %v", got)
	}
}

func TestF23_GrabRejected503NotResent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01 A", "Zilean", 10))
	h.fake.plan("g1", grabPlan{status: http.StatusServiceUnavailable, body: "unavailable"})
	run := h.run(t, false, settings())
	if !slices.Equal(h.fake.writeLog(), []string{"POST /release g1"}) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if got := itemResults(run); !slices.Equal(got, []string{"refused"}) {
		t.Errorf("results = %v", got)
	}
}

func TestRun_ArchiveNoImport(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01 A", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "archive", after: 1})
	run := h.run(t, false, settings())
	want := []string{"POST /release g1", "DELETE /queue/12?blocklist=true&removeFromClient=true&skipRedownload=true"}
	if !slices.Equal(h.fake.writeLog(), want) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if got := itemResults(run); !slices.Equal(got, []string{"archive"}) {
		t.Errorf("results = %v", got)
	}
}

func TestRun_ArchiveWithImport(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01 A", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "archive", after: 1, imported: true})
	run := h.run(t, false, settings())
	want := []string{"POST /release g1", "DELETE /queue/12?blocklist=true&removeFromClient=false&skipRedownload=true"}
	if !slices.Equal(h.fake.writeLog(), want) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if got := itemResults(run); !slices.Equal(got, []string{"archive"}) {
		t.Errorf("results = %v", got)
	}
}

func TestRun_TimeoutLeavesDownloading(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12, 13)...)
	h.fake.addSeries(2, "Other", missingEps(2, 1, 31, 32)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01 A", "Zilean", 10))
	h.fake.setReleases(seasonKey(2, 1), seasonRel("g2", "Other S01", "Zilean", 10))
	h.fake.plan("g2", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	start := h.clock.Now()
	run := h.run(t, false, settings())
	if got := itemResults(run); !slices.Equal(got, []string{"downloading", "imported"}) {
		t.Errorf("results = %v", got)
	}
	if run.Counts.Downloading != 1 {
		t.Errorf("counts = %+v", run.Counts)
	}
	times := h.fake.grabTimes
	if len(times) != 2 || times[0].Sub(start) > time.Minute || times[1].Sub(times[0]) < 7*time.Minute {
		t.Errorf("grab times = %v (start %v)", times, start)
	}
}

func TestRun_MaxGrabsStopsPackPass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for i := 1; i <= 3; i++ {
		h.fake.addSeries(i, "Show", missingEps(i, 1, i*10+1, i*10+2)...)
		n := strconv.Itoa(i)
		h.fake.setReleases(seasonKey(i, 1), seasonRel("g"+n, "Show "+n+" S01", "Zilean", 10))
	}
	s := settings()
	s.MaxGrabs = 2
	run := h.run(t, false, s)
	if got := h.fake.countWrites("POST /release"); got != 2 {
		t.Errorf("POSTs = %d, want 2", got)
	}
	if run.Status != "done" || run.Counts.Grabs != 2 || run.Counts.Lookups != 2 {
		t.Errorf("status %s counts %+v", run.Status, run.Counts)
	}
}

func TestRun_ZeroGrabBudgetNoLookups(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	s := settings()
	s.MaxGrabs = 0
	run := h.run(t, false, s)
	if got := h.fake.countWrites("POST /release"); got != 0 || h.fake.lookupCount(seasonKey(1, 1)) != 0 {
		t.Errorf("POSTs = %d, lookups = %d, want none", got, h.fake.lookupCount(seasonKey(1, 1)))
	}
	if run.Status != "done" || run.Counts.Lookups != 0 {
		t.Errorf("status %s counts %+v", run.Status, run.Counts)
	}
}

func TestRun_MaxLookupsStopsPackPass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for i := 1; i <= 3; i++ {
		h.fake.addSeries(i, "Show", missingEps(i, 1, i*10+1, i*10+2)...)
	}
	s := settings()
	s.MaxLookups = 2
	run := h.run(t, false, s)
	total := 0
	for i := 1; i <= 3; i++ {
		total += h.fake.lookupCount(seasonKey(i, 1))
	}
	if total != 2 || run.Counts.Lookups != 2 || run.Counts.NoPack != 2 {
		t.Errorf("lookups = %d, counts %+v", total, run.Counts)
	}
}

func TestRun_PauseMidRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12, 13)...)
	h.fake.addSeries(2, "Other", missingEps(2, 1, 31, 32)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.setReleases(seasonKey(2, 1), seasonRel("g2", "Other S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "archive", after: 1})
	h.fake.beforePost = func() { h.setPaused(t, true) }
	run := h.run(t, false, settings())
	if !slices.Equal(h.fake.writeLog(), []string{"POST /release g1"}) {
		t.Errorf("writes = %v", h.fake.writeLog())
	}
	if run.Status != "paused" {
		t.Errorf("status = %s", run.Status)
	}
}

func TestRun_GetRetriesThroughOutage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.seriesDownTil = t0().Add(3 * time.Minute)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	run := h.run(t, false, settings())
	if run.Status != "done" || run.Counts.Imported != 1 {
		t.Errorf("status %s (%s) counts %+v", run.Status, run.Reason, run.Counts)
	}
}

func TestRun_GetFailsAfterTenMinutes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.seriesDownTil = t0().Add(time.Hour)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	run := h.run(t, false, settings())
	if run.Status != "failed" || !strings.Contains(run.Reason, "503") {
		t.Errorf("status %s (%s)", run.Status, run.Reason)
	}
	if elapsed := h.clock.Now().Sub(t0()); elapsed < 10*time.Minute || elapsed > 11*time.Minute {
		t.Errorf("gave up after %v", elapsed)
	}
}

func TestRun_ReleaseNotRetriedOnTimeout(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.runner.Sonarr.SetSlowTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil || r.URL.Query().Get("seriesId") != "1" {
			return resp, err
		}
		_ = resp.Body.Close()
		return nil, os.ErrDeadlineExceeded
	}))
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12, 13)...)
	h.fake.addSeries(2, "Other", missingEps(2, 1, 31, 32)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.setReleases(seasonKey(2, 1), seasonRel("g2", "Other S01", "Zilean", 10))
	h.fake.plan("g2", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	run := h.run(t, false, settings())
	if got := h.fake.lookupCount(seasonKey(1, 1)); got != 1 {
		t.Errorf("lookups for timed-out season = %d, want 1", got)
	}
	if got := itemResults(run); !slices.Equal(got, []string{"failed", "imported"}) {
		t.Errorf("results = %v", got)
	}
	if run.Status != "done" {
		t.Errorf("status = %s (%s)", run.Status, run.Reason)
	}
}

func TestRun_ItemWrittenBeforePost(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	var seen []string
	h.fake.beforePost = func() {
		runs, err := h.db.ListSweepRuns(context.Background(), 1)
		if err != nil || len(runs) == 0 {
			t.Errorf("list runs: %v", err)
			return
		}
		seen = itemResults(runs[0])
	}
	h.run(t, false, settings())
	if !slices.Equal(seen, []string{"grabbing"}) {
		t.Errorf("items at POST time = %v, want [grabbing]", seen)
	}
}

func TestRun_DryRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12, 13)...)
	h.fake.addSeries(2, "Other", missingEps(2, 1, 31, 32)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	run := h.run(t, true, settings())
	if len(h.fake.writeLog()) != 0 {
		t.Errorf("dry run wrote %v", h.fake.writeLog())
	}
	if got := itemResults(run); !slices.Equal(got, []string{"would_grab", "no_pack"}) {
		t.Errorf("results = %v", got)
	}
	if !run.Dry || run.Counts.Grabs != 1 {
		t.Errorf("dry %v counts %+v", run.Dry, run.Counts)
	}
}

func TestRun_HistoryQueriedFromFiveMinutesBefore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 2})
	h.run(t, false, settings())
	if len(h.fake.grabTimes) != 1 || len(h.fake.historyDates) == 0 {
		t.Fatalf("grabs %v history queries %v", h.fake.grabTimes, h.fake.historyDates)
	}
	for _, d := range h.fake.historyDates {
		if d.After(h.fake.grabTimes[0].Add(-5 * time.Minute)) {
			t.Errorf("history since %v, grab at %v", d, h.fake.grabTimes[0])
		}
	}
}

func searchSettings() sweep.Settings {
	s := settings()
	s.MaxSearches = 50
	return s
}

func TestRun_AnimeUsesEpisodeLookupsOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addAnime(1, "Anime", missingEps(1, 1, 1, 2, 3)...)
	h.fake.setReleases("e1", animeRel("Anime 01-03", 1, 2, 3))
	h.fake.plan("Anime 01-03", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	run := h.run(t, false, searchSettings())
	h.fake.mu.Lock()
	lookups := maps.Clone(h.fake.lookups)
	h.fake.mu.Unlock()
	if !maps.Equal(lookups, map[string]int{"e1": 1}) {
		t.Errorf("lookups = %v, want only e1", lookups)
	}
	for _, w := range h.fake.writeLog() {
		if strings.Contains(w, "SeasonSearch") {
			t.Errorf("anime got a season search: %s", w)
		}
	}
	if got := itemResults(run); !slices.Equal(got, []string{"imported"}) || run.Items[0].Target != "e:1" {
		t.Errorf("items = %+v", run.Items)
	}
}

func TestRun_AnimeBatchMarksCovered(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addAnime(1, "Anime", missingEps(1, 1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)...)
	h.fake.setReleases("e1", animeRel("Anime 02-10", 2, 3, 4, 5, 6, 7, 8, 9, 10))
	h.fake.plan("Anime 02-10", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	run := h.run(t, false, settings())
	for id := 2; id <= 10; id++ {
		if n := h.fake.lookupCount("e" + strconv.Itoa(id)); n != 0 {
			t.Errorf("episode %d looked up %d times after the batch covered it", id, n)
		}
	}
	if got := itemResults(run); !slices.Equal(got, []string{"imported"}) {
		t.Errorf("results = %v", got)
	}
}

func TestRun_AnimeOff(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addAnime(1, "Anime", missingEps(1, 1, 1, 2, 3)...)
	h.fake.setReleases("e1", animeRel("Anime 01-03", 1, 2, 3))
	s := searchSettings()
	s.Anime = false
	h.run(t, false, s)
	h.fake.mu.Lock()
	lookups := len(h.fake.lookups)
	h.fake.mu.Unlock()
	if lookups != 0 || len(h.fake.writeLog()) != 0 {
		t.Errorf("anime off: lookups %d, writes %v", lookups, h.fake.writeLog())
	}
}

func TestRun_EpisodePassWaitsForCommand(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", append(missingEps(1, 1, 11, 12), missingEps(1, 2, 21, 22)...)...)
	h.fake.addAnime(2, "Anime", missingEps(2, 1, 101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111, 112)...)
	h.fake.commandNeeds = 3
	run := h.run(t, false, searchSettings())
	want := [][]int{{11, 12}, {21, 22}, {101, 102, 103, 104, 105, 106, 107, 108, 109, 110}, {111, 112}}
	if got := h.fake.commands(); !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("commands = %v, want %v", got, want)
	}
	h.fake.mu.Lock()
	times, done := h.fake.commandTimes, maps.Clone(h.fake.completedAt)
	h.fake.mu.Unlock()
	for i := 1; i < len(times); i++ {
		prev, ok := done[100+i]
		if !ok || times[i].Sub(prev) < time.Minute {
			t.Errorf("command %d sent at %v, previous completed at %v (seen %v)", i, times[i], prev, ok)
		}
	}
	if run.Counts.Searched != 16 || run.Status != "done" {
		t.Errorf("status %s counts %+v", run.Status, run.Counts)
	}
	if got := itemResults(run); slices.Index(got, "searched") < 0 {
		t.Errorf("results = %v, want searched items", got)
	}
}

func TestRun_MaxSearchesCountsEpisodes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := make([]int, 0, 25)
	for i := 1; i <= 25; i++ {
		ids = append(ids, i)
	}
	h.fake.addSeries(1, "Show", append(missingEps(1, 1, ids[:15]...), missingEps(1, 2, ids[15:]...)...)...)
	s := settings()
	s.MaxSearches = 20
	run := h.run(t, false, s)
	total := 0
	for _, c := range h.fake.commands() {
		total += len(c)
	}
	if total != 20 || run.Counts.Searched != 20 {
		t.Errorf("ids sent %d, searched %d, want 20", total, run.Counts.Searched)
	}
}

func TestRun_CancelInSearchGapCountsOnlySentSearches(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 1, 2, 3)...)
	h.fake.addSeries(2, "Other", missingEps(2, 1, 4, 5)...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sleep := h.runner.Sleep
	h.runner.Sleep = func(c context.Context, d time.Duration) error {
		if d > 15*time.Second && len(h.fake.commands()) > 0 {
			cancel()
		}
		return sleep(c, d)
	}
	s := settings()
	s.MaxSearches = 20
	id, err := h.runner.Run(ctx, "manual", false, s)
	if err == nil {
		t.Fatal("Run after cancel returned no error")
	}
	run, err := h.db.GetSweepRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	sent := 0
	for _, c := range h.fake.commands() {
		sent += len(c)
	}
	if sent == 0 || run.Counts.Searched != sent {
		t.Errorf("searched %d, ids sent %d; want equal and > 0", run.Counts.Searched, sent)
	}
}

func TestRun_LeftoverCleanupAllMatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1, leftover: []string{
		"Not an upgrade for existing episode file(s). Existing quality: WEBDL-1080p.",
		"Not a Custom Format upgrade for existing episode file(s). New: [] do not improve on Existing: []",
	}})
	h.fake.deleteStatus = http.StatusNotFound
	run := h.run(t, false, settings())
	var deletes []string
	for _, w := range h.fake.writeLog() {
		if strings.HasPrefix(w, "DELETE") {
			deletes = append(deletes, w)
		}
	}
	if len(deletes) != 1 || !strings.HasPrefix(deletes[0], "DELETE /queue/3") ||
		!strings.HasSuffix(deletes[0], "?blocklist=false&removeFromClient=false&skipRedownload=false") {
		t.Errorf("deletes = %v", deletes)
	}
	if run.Status != "done" {
		t.Errorf("status = %s (%s), 404 should be tolerated", run.Status, run.Reason)
	}
}

func TestRun_LeftoverCleanupMixedSkipped(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1, leftover: []string{
		"Not an upgrade for existing episode file(s). Existing quality: WEBDL-1080p.",
		"No files found are eligible for import",
	}})
	h.run(t, false, settings())
	if n := h.fake.countWrites("DELETE"); n != 0 {
		t.Errorf("writes = %v, want no DELETE", h.fake.writeLog())
	}
}

func TestRun_ExcludedSeriesUntouched(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Excluded", missingEps(1, 1, 11, 12)...)
	h.fake.addAnime(2, "Excluded anime", missingEps(2, 1, 21, 22)...)
	h.fake.addSeries(3, "Kept", missingEps(3, 1, 31, 32)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Excluded S01", "Zilean", 10))
	h.fake.setReleases("e21", animeRel("Excluded anime 01-02", 21, 22))
	s := searchSettings()
	s.ExcludedSeries = []int{1, 2}
	h.run(t, false, s)
	h.fake.mu.Lock()
	lookups := maps.Clone(h.fake.lookups)
	h.fake.mu.Unlock()
	if !maps.Equal(lookups, map[string]int{seasonKey(3, 1): 1}) {
		t.Errorf("lookups = %v, want only the kept series", lookups)
	}
	if n := h.fake.countWrites("POST /release"); n != 0 {
		t.Errorf("grabs = %d", n)
	}
	if got := h.fake.commands(); !slices.EqualFunc(got, [][]int{{31, 32}}, slices.Equal) {
		t.Errorf("commands = %v, want only the kept series", got)
	}
}

func TestRun_DryRunEpisodePass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.addAnime(2, "Anime", missingEps(2, 1, 1, 2, 3, 4)...)
	h.fake.setReleases("e1", animeRel("Anime 01-03", 1, 2, 3))
	run := h.run(t, true, searchSettings())
	if len(h.fake.writeLog()) != 0 {
		t.Errorf("dry run wrote %v", h.fake.writeLog())
	}
	want := []string{"no_pack", "would_grab", "no_pack", "would_search", "would_search"}
	if got := itemResults(run); !slices.Equal(got, want) {
		t.Fatalf("results = %v, want %v", got, want)
	}
	if run.Items[4].Episodes != "4" || run.Counts.Searched != 3 {
		t.Errorf("anime search item %+v, counts %+v", run.Items[4], run.Counts)
	}
}

func TestRun_SkipsReleaseBlockedThirtyDaysAgo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1),
		seasonRel("g1", "Show.S01.Blocked", "Comet", 10),
		seasonRel("g2", "Show.S01.Other", "Comet", 20))
	h.fake.plan("g2", grabPlan{grabbed: true, outcome: "downloadFolderImported", after: 1})
	if err := h.db.AddSweepRefused(context.Background(), &db.SweepRefused{
		TitleKey: sweep.NormTitle("Show.S01.Blocked"), ReleaseTitle: "Show.S01.Blocked", Indexer: "Comet",
		RefusedAt: t0().Add(-30 * 24 * time.Hour), Reason: "500 x code=torrent_blocked",
	}); err != nil {
		t.Fatal(err)
	}
	h.run(t, false, settings())
	if got := h.fake.writeLog(); !slices.Equal(got, []string{"POST /release g2"}) {
		t.Errorf("writes = %v, want only g2 (g1 was blocked 30 days ago)", got)
	}
}

func TestRun_StartCardThenRefresh(t *testing.T) {
	t.Parallel()
	for _, dry := range []bool{false, true} {
		h := newHarness(t)
		var statusAtRefresh sweepstate.RunStatus
		h.runner.Refresh = func(subject string) {
			h.mu.Lock()
			h.refreshed = append(h.refreshed, subject)
			h.mu.Unlock()
			id, _ := strconv.ParseInt(strings.TrimPrefix(subject, "sweep:"), 10, 64)
			if sr, err := h.db.GetSweepRun(context.Background(), id); err == nil {
				statusAtRefresh = sr.Status
			}
		}
		s := settings()
		s.MaxGrabs, s.MaxLookups, s.MaxSearches = 3, 7, 9
		run := h.run(t, dry, s)
		cards, refreshed := h.sent()
		title := "Pack sweep started"
		if dry {
			title = "Pack sweep dry run started"
		}
		if len(cards) != 1 {
			t.Fatalf("dry=%v: cards = %+v, want only the start card", dry, cards)
		}
		c := cards[0]
		if c.Subject != card.SweepSubject(run.ID) || c.Title != title || c.Tone != card.Info ||
			c.Path != "/maintenance" || !strings.Contains(c.Plain(), "manual") ||
			!strings.Contains(c.Plain(), "3 grabs, 7 lookups, 9 searches") {
			t.Errorf("dry=%v: start card = %+v\n%s", dry, c, c.Plain())
		}
		if !slices.Equal(refreshed, []string{card.SweepSubject(run.ID)}) || statusAtRefresh != "done" {
			t.Errorf("dry=%v: refreshed = %v, status at refresh %q", dry, refreshed, statusAtRefresh)
		}
	}
}

func TestRun_StartSendFailsSummaryAsNewCard(t *testing.T) {
	t.Parallel()
	for _, startErr := range []error{errors.New("discord down"), fmt.Errorf("%w", card.ErrUntracked)} {
		h := newHarness(t)
		h.startErr = startErr
		h.run(t, false, settings())
		cards, refreshed := h.sent()
		if len(cards) != 2 || cards[1].Subject != "" || !strings.HasPrefix(cards[1].Title, "Pack sweep done") ||
			len(refreshed) != 0 {
			t.Errorf("%v: cards = %+v, refreshed = %v", startErr, cards, refreshed)
		}
	}
}

func twoGrabbableSeries(h *harness) {
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12, 13)...)
	h.fake.addSeries(2, "Other", missingEps(2, 1, 31, 32)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "Show S01", "Zilean", 10))
	h.fake.setReleases(seasonKey(2, 1), seasonRel("g2", "Other S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "archive", after: 1})
	h.fake.plan("g2", grabPlan{grabbed: true, outcome: "archive", after: 1})
}

func onSecondLookup(h *harness, f func()) {
	n := 0
	h.fake.beforeLookup = func() {
		if n++; n == 2 {
			f()
		}
	}
}

func assertLookupsStored(t *testing.T, h *harness, run db.SweepRun) {
	t.Helper()
	ctx := context.Background()
	stored, err := h.db.LiveLookupsSince(ctx, t0().Add(-time.Hour))
	if err != nil || run.Counts.Lookups != 2 || stored != 2 {
		t.Errorf("lookups: counted %d, stored %d (%v); want 2 and 2", run.Counts.Lookups, stored, err)
	}
	grabs, gerr := h.db.LiveGrabsSince(ctx, t0().Add(-time.Hour))
	if gerr != nil || grabs != 1 {
		t.Errorf("stored grabs = %d, %v; want 1", grabs, gerr)
	}
}

func TestRun_PauseBeforeGrabKeepsLookup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	twoGrabbableSeries(h)
	onSecondLookup(h, func() { h.setPaused(t, true) })
	run := h.run(t, false, settings())
	if run.Status != "paused" || slices.Contains(h.fake.writeLog(), "POST /release g2") {
		t.Fatalf("status %s writes %v; want paused before g2", run.Status, h.fake.writeLog())
	}
	assertLookupsStored(t, h, run)
}

func TestRun_CancelInGrabGapKeepsLookup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	twoGrabbableSeries(h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	armed := false
	onSecondLookup(h, func() { armed = true })
	sleep := h.runner.Sleep
	h.runner.Sleep = func(c context.Context, d time.Duration) error {
		if armed {
			cancel()
		}
		return sleep(c, d)
	}
	id, err := h.runner.Run(ctx, "manual", false, settings())
	if err == nil {
		t.Fatal("Run after cancel returned no error")
	}
	run, err := h.db.GetSweepRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "interrupted" || slices.Contains(h.fake.writeLog(), "POST /release g2") {
		t.Fatalf("status %s writes %v; want interrupted before g2", run.Status, h.fake.writeLog())
	}
	assertLookupsStored(t, h, run)
}

func TestRun_CancelDuringLookupKeepsLookup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	twoGrabbableSeries(h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onSecondLookup(h, cancel)
	id, err := h.runner.Run(ctx, "manual", false, settings())
	if err == nil {
		t.Fatal("Run after cancel returned no error")
	}
	run, err := h.db.GetSweepRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "interrupted" {
		t.Fatalf("status %s, want interrupted", run.Status)
	}
	assertLookupsStored(t, h, run)
}

func TestRun_CancelAfterLookupAnswerKeepsLookup(t *testing.T) {
	t.Parallel()
	for k := int32(1); k <= 4; k++ {
		t.Run(strconv.Itoa(int(k)), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			twoGrabbableSeries(h)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var answered atomic.Bool
			var reads atomic.Int32
			onSecondLookup(h, func() { answered.Store(true) })
			h.runner.Now = func() time.Time {
				if answered.Load() && reads.Add(1) == k {
					cancel()
				}
				return h.clock.Now()
			}
			id, err := h.runner.Run(ctx, "manual", false, settings())
			if err == nil {
				t.Fatal("Run after cancel returned no error")
			}
			run, err := h.db.GetSweepRun(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != "interrupted" {
				t.Errorf("status %s, want interrupted", run.Status)
			}
			assertLookupsStored(t, h, run)
		})
	}
}

func TestRun_ProgressStartedIsRunStart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	var seen sweep.Progress
	notify := h.runner.Notify
	h.runner.Notify = func(ctx context.Context, c card.Card) error {
		seen, _ = h.runner.Progress()
		return notify(ctx, c)
	}
	run := h.run(t, false, settings())
	if seen.RunID == 0 || !seen.Started.Equal(run.StartedAt) {
		t.Errorf("Progress.Started = %v (run %d), want %v", seen.Started, seen.RunID, run.StartedAt)
	}
}

func TestS3_11_FailedTargetUpsertCountsNoSearch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.fake.addSeries(1, "Show", missingEps(1, 1, 11, 12)...)
	h.rawExec(t, `CREATE TRIGGER target_fail BEFORE INSERT ON sweep_targets
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	s := settings()
	s.MaxSearches, s.MaxLookups = 20, 0
	run := h.run(t, false, s)
	if n := len(h.fake.commands()); n != 0 {
		t.Fatalf("commands = %d, want none after the target upsert failed", n)
	}
	if run.Counts.Searched != 0 || slices.Contains(itemResults(run), "searched") {
		t.Errorf("searched %d, results %v; want nothing counted or stored as searched",
			run.Counts.Searched, itemResults(run))
	}
	used, _, err := h.db.LiveSearchesSince(context.Background(), t0().Add(-24*time.Hour))
	if err != nil || used != 0 {
		t.Errorf("LiveSearchesSince = %d, %v; want 0", used, err)
	}
}

func blockingSleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func TestE1_WakeDownloadEndsTheGrabPollEarly(t *testing.T) {
	t.Parallel()
	r := &sweep.Runner{Sleep: blockingSleep}
	done := make(chan error, 1)
	go func() { done <- sweep.PauseForTest(t.Context(), r, time.Hour) }()
	deadline := time.After(5 * time.Second)
	for {
		sweep.NewScheduler(t.Context(), r, nil).WakeDownload()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("a woken pause = %v, want nil", err)
			}
			return
		case <-deadline:
			t.Fatal("the wake did not end the poll")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestE1_PauseStillStopsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := sweep.PauseForTest(ctx, &sweep.Runner{Sleep: blockingSleep}, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled pause = %v, want context.Canceled", err)
	}
}

func TestE1_WakeWithNoRunIsANoop(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.run(t, false, settings())
	h.runner.WakeDownload()
	h.runner.WakeDownload()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func instrumentEpisodeFetches(t *testing.T, h *harness) func(seriesID int) int {
	t.Helper()
	var mu sync.Mutex
	fetches := map[int]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.TrimPrefix(r.URL.Path, "/sonarr/api/v3") == "/episode" {
			id, _ := strconv.Atoi(r.URL.Query().Get("seriesId"))
			mu.Lock()
			fetches[id]++
			mu.Unlock()
		}
		h.fake.handle(w, r)
	}))
	t.Cleanup(srv.Close)
	h.runner.Sonarr = client.NewArr(srv.URL+"/sonarr", "key")
	return func(seriesID int) int {
		mu.Lock()
		defer mu.Unlock()
		return fetches[seriesID]
	}
}

func TestRun_CachesEpisodesAcrossBurstSeasonAndEpisodePasses(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fetches := instrumentEpisodeFetches(t, h)

	h.fake.addSeries(1, "BurstShow", missingEps(1, 1, 11, 12)...)
	h.fake.addSeries(2, "PlainShow", missingEps(2, 1, 21, 22)...)
	h.fake.addAnime(3, "BurstAnime", missingEps(3, 1, 31, 32)...)
	for i := range 5 {
		h.fake.addFailure(1, 11, 1, fmt.Sprintf("b1-%d", i), t0().Add(-time.Hour))
		h.fake.addFailure(3, 31, 1, fmt.Sprintf("b3-%d", i), t0().Add(-time.Hour))
	}

	s := settings()
	s.MaxSearches = 20
	s.Anime = true
	run := h.run(t, false, s)
	if run.Status != "done" {
		t.Fatalf("status = %s (%s)", run.Status, run.Reason)
	}
	for _, id := range []int{1, 2, 3} {
		if got := fetches(id); got != 1 {
			t.Errorf("series %d episode fetches = %d, want 1", id, got)
		}
	}
}

func TestRun_InvalidatesEpisodeCacheOnlyForMutatedSeries(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fetches := instrumentEpisodeFetches(t, h)

	h.fake.addSeries(1, "GrabbedShow", missingEps(1, 1, 11, 12)...)
	h.fake.addSeries(2, "RefusedShow", missingEps(2, 1, 21, 22)...)
	h.fake.addSeries(3, "IdleShow", missingEps(3, 1, 31, 32)...)

	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "GrabbedShow S01", "Zilean", 10))
	h.fake.plan("g1", grabPlan{grabbed: true, outcome: "downloadFailed", after: 1})
	h.fake.setReleases(seasonKey(2, 1), seasonRel("g2", "RefusedShow S01", "Zilean", 10))
	h.fake.plan("g2", grabPlan{status: http.StatusBadRequest, body: "refused", grabbed: false})

	h.fake.beforePost = func() {
		h.fake.mu.Lock()
		for i := range h.fake.episodes[1] {
			if h.fake.episodes[1][i].ID == 12 {
				h.fake.episodes[1][i].HasFile = true
			}
		}
		h.fake.mu.Unlock()
	}

	s := settings()
	s.MaxSearches = 20
	run := h.run(t, false, s)
	if run.Status != "done" {
		t.Fatalf("status = %s (%s)", run.Status, run.Reason)
	}
	if got := fetches(1); got != 2 {
		t.Errorf("grabbed series 1 episode fetches = %d, want 2", got)
	}
	if got := fetches(2); got != 1 {
		t.Errorf("refused series 2 episode fetches = %d, want 1", got)
	}
	if got := fetches(3); got != 1 {
		t.Errorf("idle series 3 episode fetches = %d, want 1", got)
	}
	cmds := h.fake.commands()
	if !slices.ContainsFunc(cmds, func(ids []int) bool { return slices.Equal(ids, []int{11}) }) {
		t.Errorf("commands = %v, want series 1 search narrowed to [11] after cache invalidation", cmds)
	}
}

func TestRun_DryRunKeepsEpisodeCacheAcrossPasses(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fetches := instrumentEpisodeFetches(t, h)

	h.fake.addSeries(1, "DryShow", missingEps(1, 1, 11, 12)...)
	h.fake.setReleases(seasonKey(1, 1), seasonRel("g1", "DryShow S01", "Zilean", 10))

	s := settings()
	s.MaxSearches = 20
	run := h.run(t, true, s)
	if run.Status != "done" {
		t.Fatalf("status = %s (%s)", run.Status, run.Reason)
	}
	if got := fetches(1); got != 1 {
		t.Errorf("dry-run episode fetches = %d, want 1", got)
	}
}

func TestRun_InvalidatesEpisodeCacheWhenQueuedEpisodeLeavesQueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fetches := instrumentEpisodeFetches(t, h)

	h.fake.addSeries(1, "QueuedShow", missingEps(1, 1, 11)...)
	h.fake.addSeries(2, "IdleShow", missingEps(2, 1, 21, 22)...)
	h.fake.mu.Lock()
	h.fake.queue = []client.QueueDetail{{ID: 1, SeriesID: 1, EpisodeID: 11}}
	h.fake.mu.Unlock()

	var imported sync.Once
	h.fake.beforeLookup = func() {
		imported.Do(func() {
			h.fake.mu.Lock()
			h.fake.episodes[1][0].HasFile = true
			h.fake.queue = nil
			h.fake.mu.Unlock()
		})
	}

	s := settings()
	s.MaxSearches = 20
	run := h.run(t, false, s)
	if run.Status != "done" {
		t.Fatalf("status = %s (%s)", run.Status, run.Reason)
	}
	if got := fetches(1); got != 2 {
		t.Errorf("series 1 episode fetches = %d, want 2 after queue departure", got)
	}
	if got := fetches(2); got != 1 {
		t.Errorf("series 2 episode fetches = %d, want 1 (unchanged cache hit)", got)
	}
	cmds := h.fake.commands()
	if len(cmds) != 1 || !slices.Equal(cmds[0], []int{21, 22}) {
		t.Errorf("commands = %v, want only [[21 22]] (imported ep 11 must not be searched)", cmds)
	}
}
