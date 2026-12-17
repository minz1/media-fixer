package livecheck_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/livecheck"
	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

// findCheck returns the registered check for tool, failing the test if absent.
func findCheck(
	t *testing.T, tool string,
) func(context.Context, *agent.Dispatcher, *livecheck.Fixtures, livecheck.Options) livecheck.Result {
	t.Helper()
	for _, spec := range livecheck.CheckRegistryForTest() {
		if spec.Tool == tool {
			return spec.Run
		}
	}
	t.Fatalf("no check registered for %q", tool)
	return nil
}

func TestCheckListDirectory_TriesAllCandidateDirs(t *testing.T) {
	t.Parallel()
	const (
		torrent = "[Group] The Boys S01"
		folder  = "The.Boys.S01"
	)
	wantDirs := livecheck.DecypharrCandidateDirsForTest(folder, torrent)
	if len(wantDirs) < 2 {
		t.Fatalf("expected multiple candidate dirs, got %v", wantDirs)
	}
	// Only the __all__/<original_filename> layout actually exists.
	onlyRealDir := "/mnt/decypharr/__all__/" + folder
	if !slices.Contains(wantDirs, onlyRealDir) {
		t.Fatalf("candidate dirs %v missing %s", wantDirs, onlyRealDir)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ls", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("path")
		if path != onlyRealDir {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(mediaagentapi.ErrorResponse{Error: "no such file or directory"})
			return
		}
		_ = json.NewEncoder(w).Encode(mediaagentapi.ListDirResult{
			Path:    path,
			Entries: []mediaagentapi.ListDirEntry{{Name: "ep01.mkv"}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{MediaAgent: client.NewMediaAgent(srv.URL, "key")}
	fx := livecheck.Fixtures{TorrentName: torrent, TorrentFolder: folder}

	run := findCheck(t, "list_directory")
	result := run(context.Background(), disp, &fx, livecheck.Options{})

	if result.Status != livecheck.StatusOK {
		t.Errorf("status = %s, detail = %s, err = %s", result.Status, result.Detail, result.Error)
	}
}

func TestCheckArrRemoveAndSearch_PassesArgValidation(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	disp := &agent.Dispatcher{Sonarr: client.NewArr(srv.URL, "key")}
	fx := livecheck.Fixtures{SeriesTitle: "The Legend of Korra"}

	run := findCheck(t, "arr_remove_and_search")
	result := run(context.Background(), disp, &fx, livecheck.Options{})

	if hits.Load() == 0 {
		t.Errorf("arr never contacted: status = %s, detail = %s, err = %s", result.Status, result.Detail, result.Error)
	}
}

func TestCheckRepairSweep_WaitsForActiveRunToFinish(t *testing.T) {
	t.Parallel()

	var statusCalls, runCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/repair/status", func(w http.ResponseWriter, _ *http.Request) {
		if statusCalls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"enabled":true,"active_run":{"status":"running","stage":"probing"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"enabled":true,"active_run":null}`))
	})
	mux.HandleFunc("/api/repair/run", func(w http.ResponseWriter, _ *http.Request) {
		runCalls.Add(1)
		_, _ = w.Write([]byte(`{"run_id":"r1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{Decypharr: client.NewDecypharr(srv.URL, "token")}
	run := findCheck(t, "decypharr_repair_sweep")
	result := run(context.Background(), disp, &livecheck.Fixtures{}, livecheck.Options{AllowWrite: true})

	if result.Status != livecheck.StatusOK || runCalls.Load() != 1 {
		t.Errorf("status = %s, runs = %d, detail = %s, err = %s",
			result.Status, runCalls.Load(), result.Detail, result.Error)
	}
}

func TestD10_7_CancelledRepairWaitIsNotSkipped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	var runCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/repair/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"enabled":true,"active_run":{"status":"running","stage":"probing"}}`))
	})
	mux.HandleFunc("/api/repair/run", func(w http.ResponseWriter, _ *http.Request) {
		runCalls.Add(1)
		_, _ = w.Write([]byte(`{"run_id":"r1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{Decypharr: client.NewDecypharr(srv.URL, "token")}
	run := findCheck(t, "decypharr_repair_sweep")
	result := run(ctx, disp, &livecheck.Fixtures{}, livecheck.Options{AllowWrite: true})

	if result.Status != livecheck.StatusFail || !strings.Contains(result.Error, "cancelled") || runCalls.Load() != 0 {
		t.Errorf("status = %s, runs = %d, detail = %s, err = %s",
			result.Status, runCalls.Load(), result.Detail, result.Error)
	}
}

const (
	decypharrAll   = "/mnt/decypharr/__all__"
	singleFileName = "Dragon.Ball.Super.Beerus.2026.S01E03.1080p.CR.WEB-DL.AAC2.0.H.264-AnoZu.mkv"
)

type lsStub struct {
	mu        sync.Mutex
	listings  map[string][]mediaagentapi.ListDirEntry
	requested []string
}

func (s *lsStub) handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	s.mu.Lock()
	s.requested = append(s.requested, path)
	entries, ok := s.listings[path]
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(mediaagentapi.ErrorResponse{
			Error: "open " + path + ": no such file or directory",
		})
		return
	}
	_ = json.NewEncoder(w).Encode(mediaagentapi.ListDirResult{Path: path, Entries: entries})
}

func (s *lsStub) wasRequested(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.requested, path)
}

func discoverSampleAgainst(
	t *testing.T, listings map[string][]mediaagentapi.ListDirEntry, fx livecheck.Fixtures,
) (livecheck.Fixtures, livecheck.Result, *lsStub) {
	t.Helper()
	stub := &lsStub{listings: listings}
	mux := http.NewServeMux()
	mux.HandleFunc("/ls", stub.handle)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{MediaAgent: client.NewMediaAgent(srv.URL, "key")}
	livecheck.DiscoverSamplePathForTest(context.Background(), disp, &fx)
	result := findCheck(t, "list_directory")(context.Background(), disp, &fx, livecheck.Options{})
	return fx, result, stub
}

func singleFileListings() map[string][]mediaagentapi.ListDirEntry {
	return map[string][]mediaagentapi.ListDirEntry{
		decypharrAll: {
			{Name: "Some.Season.Pack.S01", IsDir: true},
			{Name: singleFileName, IsDir: false},
			{Name: "Other.Movie.2024.mkv", IsDir: false},
		},
	}
}

func TestDiscoverSamplePath_SingleFileTorrent(t *testing.T) {
	t.Parallel()
	fx, _, _ := discoverSampleAgainst(t, singleFileListings(), livecheck.Fixtures{
		TorrentName: singleFileName, TorrentFolder: singleFileName,
	})
	if want := decypharrAll + "/" + singleFileName; fx.SamplePath != want {
		t.Errorf("SamplePath = %q, want %q (notes %q)", fx.SamplePath, want, fx.Notes)
	}
	if !fx.TorrentIsFile {
		t.Error("TorrentIsFile = false, want true")
	}
}

func TestDiscoverSamplePath_MultiFileTorrent(t *testing.T) {
	t.Parallel()
	const folder = "The.Boys.S01"
	fx, result, stub := discoverSampleAgainst(t, map[string][]mediaagentapi.ListDirEntry{
		decypharrAll + "/" + folder: {{Name: "ep01.mkv", IsDir: false}},
	}, livecheck.Fixtures{TorrentName: folder, TorrentFolder: folder})
	if want := decypharrAll + "/" + folder + "/ep01.mkv"; fx.SamplePath != want {
		t.Errorf("SamplePath = %q, want %q", fx.SamplePath, want)
	}
	if fx.TorrentIsFile {
		t.Error("TorrentIsFile = true, want false")
	}
	if result.Status != livecheck.StatusOK {
		t.Errorf("list_directory status = %s, detail = %s, err = %s", result.Status, result.Detail, result.Error)
	}
	if stub.wasRequested(decypharrAll) {
		t.Errorf("listed %s although the torrent folder listed fine", decypharrAll)
	}
}

func TestDiscoverSamplePath_NeitherFileNorListableFolder(t *testing.T) {
	t.Parallel()
	const name = "Unlistable.Pack.S02"
	cases := map[string][]mediaagentapi.ListDirEntry{
		"folder entry that cannot be listed": {{Name: name, IsDir: true}, {Name: "Other.mkv"}},
		"name absent from __all__":           {{Name: "Other.mkv"}},
	}
	for label, entries := range cases {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			fx, _, _ := discoverSampleAgainst(t, map[string][]mediaagentapi.ListDirEntry{
				decypharrAll: entries,
			}, livecheck.Fixtures{TorrentName: name, TorrentFolder: name})
			if fx.SamplePath != "" || fx.TorrentIsFile {
				t.Errorf("SamplePath = %q, TorrentIsFile = %v, want neither", fx.SamplePath, fx.TorrentIsFile)
			}
			if !slices.ContainsFunc(fx.Notes, func(n string) bool {
				return strings.Contains(n, "no readable file found")
			}) {
				t.Errorf("notes %q missing the no-readable-file note", fx.Notes)
			}
		})
	}
}

func TestCheckListDirectory_SingleFileTorrentListsItsFolder(t *testing.T) {
	t.Parallel()
	fx, result, stub := discoverSampleAgainst(t, singleFileListings(), livecheck.Fixtures{
		TorrentName: singleFileName, TorrentFolder: singleFileName,
	})
	if !fx.TorrentIsFile {
		t.Fatalf("TorrentIsFile = false, notes %q", fx.Notes)
	}
	if result.Status != livecheck.StatusOK {
		t.Errorf("list_directory status = %s, detail = %s, err = %s", result.Status, result.Detail, result.Error)
	}
	if !stub.wasRequested(decypharrAll) {
		t.Errorf("list_directory never listed %s", decypharrAll)
	}
}

func TestDiscoverSamplePath_PackWithOnlySubfoldersDoesNotListAll(t *testing.T) {
	t.Parallel()
	const folder = "Show.Complete.Pack"
	fx, _, stub := discoverSampleAgainst(t, map[string][]mediaagentapi.ListDirEntry{
		decypharrAll + "/" + folder: {{Name: "Season 01", IsDir: true}},
	}, livecheck.Fixtures{TorrentName: folder, TorrentFolder: folder})
	if fx.SamplePath != "" || fx.TorrentIsFile {
		t.Errorf("SamplePath = %q, TorrentIsFile = %v, want neither", fx.SamplePath, fx.TorrentIsFile)
	}
	if stub.wasRequested(decypharrAll) {
		t.Errorf("listed %s although the torrent folder listed fine", decypharrAll)
	}
}

func TestDiscoverSamplePath_SingleFileMatchesNameOrOriginalFilename(t *testing.T) {
	t.Parallel()
	const (
		name     = "Display.Name.2026.mkv"
		original = "Original.File.2026.mkv"
	)
	for label, onDisk := range map[string]string{"name": name, "original_filename": original} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			fx, _, _ := discoverSampleAgainst(t, map[string][]mediaagentapi.ListDirEntry{
				decypharrAll: {{Name: "Other.mkv"}, {Name: onDisk}},
			}, livecheck.Fixtures{TorrentName: name, TorrentFolder: original})
			if want := decypharrAll + "/" + onDisk; fx.SamplePath != want || !fx.TorrentIsFile {
				t.Errorf("SamplePath = %q, TorrentIsFile = %v, want %q and true", fx.SamplePath, fx.TorrentIsFile, want)
			}
		})
	}
}

func TestD11_3_UnconfiguredArrShowsAsUnconfigured(t *testing.T) {
	t.Parallel()
	disp := &agent.Dispatcher{
		Decypharr: client.NewDecypharr("", "key"), Jellyfin: client.NewJellyfin("", "key"),
		Sonarr: client.NewArr("", "key"), Radarr: client.NewArr("", "key"),
	}

	var fx livecheck.Fixtures
	livecheck.DiscoverArrTitlesForTest(context.Background(), disp, &fx)
	if !slices.Contains(fx.Notes, "sonarr not configured") || !slices.Contains(fx.Notes, "radarr not configured") {
		t.Errorf("fixture notes = %q", fx.Notes)
	}

	tools := []string{
		"arr_media_status", "arr_grab_history", "sonarr_rescan", "radarr_rescan",
		"arr_search_missing", "arr_remove_and_search",
	}
	for _, tool := range tools {
		result := runTool(t, disp, tool)
		if result.Status != livecheck.StatusUnconfigured {
			t.Errorf("%s: status = %s, detail = %s, err = %s", tool, result.Status, result.Detail, result.Error)
		}
	}
}

func TestRunOne_TierFromRegistry(t *testing.T) {
	t.Parallel()
	cases := []struct {
		tool   string
		opts   livecheck.Options
		risk   string
		detail string
	}{
		{"clear_jellyfin_cache", livecheck.Options{}, "write", "needs -write"},
		{"refresh_decypharr_links", livecheck.Options{}, "write", "needs -write"},
		{"jellyfin_library_scan", livecheck.Options{AllowWrite: true}, "disrupt", "needs -disruptive"},
		{"restart_jellyfin", livecheck.Options{AllowWrite: true}, "disrupt", "needs -disruptive"},
		{"restart_decypharr", livecheck.Options{}, "disrupt", "needs -disruptive"},
	}
	for _, tc := range cases {
		runner := livecheck.New(&agent.Dispatcher{}, tc.opts)
		result, found := livecheck.RunOneForTest(context.Background(), runner, tc.tool)
		if !found {
			t.Fatalf("no check registered for %q", tc.tool)
		}
		tier, ok := agent.LiveTierOf(tc.tool)
		if !ok || string(tier) != tc.risk {
			t.Errorf("%s: LiveTierOf = %q, %v; want %q", tc.tool, tier, ok, tc.risk)
		}
		if result.Status != livecheck.StatusSkipped || result.Risk != tc.risk || result.Detail != tc.detail {
			t.Errorf("%s: status = %s, risk = %s, detail = %s", tc.tool, result.Status, result.Risk, result.Detail)
		}
	}
}

func TestCheckBazarr_ProbesRealAPIsWithoutTriggeringWrites(t *testing.T) {
	t.Parallel()
	var subCalls, historyCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/sonarr/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 7, Title: "The Boys"}})
	})
	mux.HandleFunc("/sonarr/api/v3/episode", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Episode{
			{ID: 101, SeriesID: 7, SeasonNumber: 1, EpisodeNumber: 1, HasFile: false},
			{ID: 102, SeriesID: 7, SeasonNumber: 1, EpisodeNumber: 2, HasFile: true},
		})
	})
	mux.HandleFunc("/bazarr/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected non-GET bazarr request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/bazarr/api/episodes":
			subCalls.Add(1)
			if got := r.URL.Query().Get("episodeid[]"); got != "102" {
				t.Errorf("episodeid[] = %q, want 102 (episode with file)", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"subtitles": []map[string]any{
						{"code2": "en", "path": "/media/ep2.en.srt", "file_size": 1234},
					},
				}},
			})
		case "/bazarr/api/episodes/history":
			historyCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"action": 5, "subtitles_path": "/media/ep2.en.srt", "description": "synced"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{
		Sonarr: client.NewArr(srv.URL+"/sonarr", "key"),
		Bazarr: client.NewBazarr(srv.URL+"/bazarr", "bkey"),
	}
	fx := livecheck.Fixtures{SeriesTitle: "The Boys"}

	opts := livecheck.Options{AllowWrite: true}
	searchRes := findCheck(t, "bazarr_search_subtitles")(t.Context(), disp, &fx, opts)
	if searchRes.Status != livecheck.StatusOK {
		t.Errorf("search status = %s, detail = %q, err = %q", searchRes.Status, searchRes.Detail, searchRes.Error)
	}
	resyncRes := findCheck(t, "bazarr_resync_subtitle")(t.Context(), disp, &fx, opts)
	if resyncRes.Status != livecheck.StatusOK {
		t.Errorf("resync status = %s, detail = %q, err = %q", resyncRes.Status, resyncRes.Detail, resyncRes.Error)
	}
	if subCalls.Load() != 2 || historyCalls.Load() != 1 {
		t.Errorf("subCalls = %d, historyCalls = %d; want 2 and 1", subCalls.Load(), historyCalls.Load())
	}
}

func TestCheckBazarr_FailsWhenBazarrErrors(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/sonarr/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 7, Title: "The Boys"}})
	})
	mux.HandleFunc("/sonarr/api/v3/episode", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Episode{{ID: 102, SeriesID: 7, HasFile: true}})
	})
	mux.HandleFunc("/bazarr/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{
		Sonarr: client.NewArr(srv.URL+"/sonarr", "key"),
		Bazarr: client.NewBazarr(srv.URL+"/bazarr", "bad"),
	}
	fx := livecheck.Fixtures{SeriesTitle: "The Boys"}

	for _, tool := range []string{"bazarr_search_subtitles", "bazarr_resync_subtitle"} {
		res := findCheck(t, tool)(t.Context(), disp, &fx, livecheck.Options{AllowWrite: true})
		if res.Status != livecheck.StatusFail {
			t.Errorf("%s: status = %s, detail = %q, err = %q; want fail",
				tool, res.Status, res.Detail, res.Error)
		}
	}
}

func TestCheckBazarr_DegradesWhenUnknownOrNoFixture(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/radarr/api/v3/movie", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Movie{{ID: 42, Title: "Dune", HasFile: true}})
	})
	mux.HandleFunc("/bazarr/api/movies", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{
		Radarr: client.NewArr(srv.URL+"/radarr", "key"),
		Bazarr: client.NewBazarr(srv.URL+"/bazarr", "bkey"),
	}
	opts := livecheck.Options{AllowWrite: true}
	for _, tool := range []string{"bazarr_search_subtitles", "bazarr_resync_subtitle"} {
		noFx := findCheck(t, tool)(t.Context(), disp, &livecheck.Fixtures{}, opts)
		if noFx.Status != livecheck.StatusDegraded {
			t.Errorf("%s (no fixture): status = %s, want degraded", tool, noFx.Status)
		}
		unknown := findCheck(t, tool)(t.Context(), disp, &livecheck.Fixtures{MovieTitle: "Dune"}, opts)
		if unknown.Status != livecheck.StatusDegraded {
			t.Errorf("%s (unknown item): status = %s, want degraded", tool, unknown.Status)
		}
	}
}
