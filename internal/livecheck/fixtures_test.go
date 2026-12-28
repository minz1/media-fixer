package livecheck_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/livecheck"
)

// TestDecypharrRepairRunning_RealShape locks in the confirmed live shape of
// decypharr's GET /api/repair/status, confirmed twice over against real
// behavior: a first attempt at this check parsed a nonexistent top-level
// "running" boolean (never tripped, letting two sweeps race). A second
// attempt parsed last_run.status == "running" — but decypharr's own source
// (pkg/manager/repair.go) explicitly excludes the active run when building
// last_run, so that field can never legitimately be "running"; the real
// in-progress signal is active_run being present and non-null.
func TestDecypharrRepairRunning_RealShape(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		raw            string
		wantRunning    bool
		wantRecognized bool
	}{
		{
			name: "active_run present",
			raw: `{"enabled":true,"active_run":{"id":"29dfb92b","status":"running","stage":"probing"},` +
				`"last_run":{"status":"completed","stage":"done"}}`,
			wantRunning:    true,
			wantRecognized: true,
		},
		{
			name:           "active_run explicit null",
			raw:            `{"enabled":true,"active_run":null,"last_run":{"status":"completed","stage":"done"}}`,
			wantRunning:    false,
			wantRecognized: true,
		},
		{
			name: "idle, no active_run key at all",
			raw: `{"enabled":true,"next_run_at":"2026-08-26T02:00:00Z",` +
				`"last_run":{"status":"completed","stage":"done"},"health_counts":{"ok":10}}`,
			wantRunning:    false,
			wantRecognized: true,
		},
		{
			// last_run.status can never actually be "running" per decypharr's
			// source, but the guard must not be fooled if it somehow were —
			// only active_run should determine the result.
			name:           "last_run.status running is not itself the signal",
			raw:            `{"enabled":true,"active_run":null,"last_run":{"status":"running"}}`,
			wantRunning:    false,
			wantRecognized: true,
		},
		{
			name:           "unrecognized shape",
			raw:            `["not", "an", "object"]`,
			wantRunning:    false,
			wantRecognized: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			running, recognized := livecheck.DecypharrRepairRunningForTest(json.RawMessage(tc.raw))
			if running != tc.wantRunning || recognized != tc.wantRecognized {
				t.Errorf(
					"got (running=%v, recognized=%v), want (%v, %v)",
					running, recognized, tc.wantRunning, tc.wantRecognized,
				)
			}
		})
	}
}

// TestFirstRepairEntryName_RealShape locks in the confirmed live shape of
// decypharr's GET /api/repair/health: a bare array of objects keyed by
// "entry_name", not "name"/"entry"/"id".
func TestFirstRepairEntryName_RealShape(t *testing.T) {
	t.Parallel()
	raw := json.RawMessage(`[
		{"entry_name": " [HatSubs] One Piece 1162 ", "protocol": "torrent", "status": "unknown"},
		{"entry_name": "Other Entry", "protocol": "torrent", "status": "ok"}
	]`)
	name, ok := livecheck.FirstRepairEntryNameForTest(raw)
	if !ok {
		t.Fatal("expected a name to be found")
	}
	if name != " [HatSubs] One Piece 1162 " {
		t.Errorf("got %q", name)
	}
}

// TestDecypharrActiveRunStageSuffix_RealShape verifies the decypharr_repair_sweep
// skip message can tell a near-instant no-op sweep (0 candidates due, common
// since decypharr's recheck_interval is measured in days) apart from a real
// multi-minute one by surfacing active_run.stage — confirmed live to matter:
// nearly every sweep observed during heavy repair-endpoint testing was the
// fast due=0 path, which "a decypharr repair is already running" alone reads
// as more significant than it is.
func TestDecypharrActiveRunStageSuffix_RealShape(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "active run with stage",
			raw:  `{"active_run":{"id":"29dfb92b","status":"running","stage":"probing"}}`,
			want: " (stage: probing)",
		},
		{
			name: "no active run",
			raw:  `{"active_run":null,"last_run":{"status":"completed"}}`,
			want: "",
		},
		{
			name: "active run without a stage field",
			raw:  `{"active_run":{"id":"29dfb92b","status":"running"}}`,
			want: "",
		},
		{
			name: "unrecognized shape",
			raw:  `["not","an","object"]`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := livecheck.DecypharrActiveRunStageSuffixForTest(json.RawMessage(tc.raw))
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// jellyfinFixtureServer serves a Sonarr-known series "The Boys" (id 7) whose
// Jellyfin item is a Series with two episodes, so playback-item resolution
// has something real to pick a first episode from.
func jellyfinFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/sonarr/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 7, Title: "The Boys"}})
	})
	mux.HandleFunc("/radarr/api/v3/movie", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Movie{})
	})
	mux.HandleFunc("/decypharr/api/torrents", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.TorrentListResponse{})
	})
	mux.HandleFunc("/jellyfin/Items", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("searchTerm") != "The Boys" {
			t.Errorf("unexpected search term: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(client.ItemsResponse{
			Items: []client.JellyfinItem{{ID: "series-1", Name: "The Boys", Type: "Series"}},
		})
	})
	mux.HandleFunc("/jellyfin/Shows/series-1/Episodes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.ItemsResponse{
			Items: []client.JellyfinItem{
				{ID: "ep-1", Name: "Episode 1", Type: "Episode"},
				{ID: "ep-2", Name: "Episode 2", Type: "Episode"},
			},
		})
	})

	return httptest.NewServer(mux)
}

// TestDiscoverFixtures_PlaybackItem_SeriesResolvesToEpisode is a regression
// test for a real 500: jellyfin_playback_info called directly on a Series ID
// throws (InvalidCastException: Series -> IHasMediaSources) on at least one
// live Jellyfin build, even when the series has episodes indexed. Fixture
// discovery must resolve a playback-safe (episode) item ID instead of
// reusing the series ID.
func TestDiscoverFixtures_PlaybackItem_SeriesResolvesToEpisode(t *testing.T) {
	t.Parallel()
	srv := jellyfinFixtureServer(t)
	defer srv.Close()

	loki, err := client.NewLoki(srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	disp := &agent.Dispatcher{
		Sonarr:    client.NewArr(srv.URL+"/sonarr", "key"),
		Radarr:    client.NewArr(srv.URL+"/radarr", "key"),
		Decypharr: client.NewDecypharr(srv.URL+"/decypharr", "token"),
		Jellyfin:  client.NewJellyfin(srv.URL+"/jellyfin", "key"),
		Loki:      loki,
	}

	report := livecheck.New(disp, livecheck.Options{}).Run(context.Background())

	if report.Fixtures.JellyfinItemID != "series-1" {
		t.Errorf("JellyfinItemID = %q, want series-1", report.Fixtures.JellyfinItemID)
	}
	if report.Fixtures.JellyfinPlaybackItemID != "ep-1" {
		t.Errorf(
			"JellyfinPlaybackItemID = %q, want ep-1 (first episode, not the series)",
			report.Fixtures.JellyfinPlaybackItemID,
		)
	}
}

// TestDiscoverFixtures_PlaybackItem_NonSeriesPassesThrough verifies a
// non-Series item (which PlaybackInfo can be called on directly) is used
// as-is rather than triggering an unnecessary episode lookup.
func TestDiscoverFixtures_PlaybackItem_NonSeriesPassesThrough(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/sonarr/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 7, Title: "The Boys"}})
	})
	mux.HandleFunc("/radarr/api/v3/movie", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Movie{})
	})
	mux.HandleFunc("/decypharr/api/torrents", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.TorrentListResponse{})
	})
	mux.HandleFunc("/jellyfin/Items", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.ItemsResponse{
			Items: []client.JellyfinItem{{ID: "movie-1", Name: "The Boys", Type: "Movie"}},
		})
	})
	// Not stubbing /jellyfin/Shows/movie-1/Episodes on purpose: the unrelated
	// jellyfin_list_episodes check calls it too (for any item ID, Series or
	// not), so asserting "never called" here would false-positive on that.
	// The real assertion below (JellyfinPlaybackItemID == movie-1, not
	// empty) already proves discovery didn't need it: if the non-Series
	// branch had incorrectly gone down the episode-lookup path, that lookup
	// would 404 and leave JellyfinPlaybackItemID unset via fx.missing.
	srv := httptest.NewServer(mux)
	defer srv.Close()

	loki, err := client.NewLoki(srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	disp := &agent.Dispatcher{
		Sonarr:    client.NewArr(srv.URL+"/sonarr", "key"),
		Radarr:    client.NewArr(srv.URL+"/radarr", "key"),
		Decypharr: client.NewDecypharr(srv.URL+"/decypharr", "token"),
		Jellyfin:  client.NewJellyfin(srv.URL+"/jellyfin", "key"),
		Loki:      loki,
	}

	report := livecheck.New(disp, livecheck.Options{}).Run(context.Background())

	if report.Fixtures.JellyfinPlaybackItemID != "movie-1" {
		t.Errorf("JellyfinPlaybackItemID = %q, want movie-1", report.Fixtures.JellyfinPlaybackItemID)
	}
}

// TestDiscoverJellyfinItem_PrefersASeriesThatActuallyHasEpisodes pins the
// fixture-discovery fix. Preferring the first Series regardless of whether
// Jellyfin had indexed it left jellyfin_playback_info permanently degraded on
// "no playback-safe item discovered" — so the one check that most needs a
// real playable file was the one check never exercised. Observed on a live
// sweep, where discovery settled on a series with no indexed episodes.
func TestDiscoverJellyfinItem_PrefersASeriesThatActuallyHasEpisodes(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/Users", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "u1"}})
	})
	mux.HandleFunc("/Items", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{
			{"Id": "empty-series", "Name": "Unindexed", "Type": "Series"},
			{"Id": "good-series", "Name": "Indexed", "Type": "Series"},
		}})
	})
	mux.HandleFunc("/Shows/empty-series/Episodes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{}})
	})
	mux.HandleFunc("/Shows/good-series/Episodes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{
			{"Id": "ep1", "Name": "S01E01", "Type": "Episode"},
		}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{Jellyfin: client.NewJellyfin(srv.URL, "key")}
	fx := livecheck.Fixtures{SeriesTitle: "Whatever"}
	livecheck.DiscoverJellyfinItemForTest(context.Background(), disp, &fx)

	if fx.JellyfinItemID != "good-series" {
		t.Errorf("JellyfinItemID = %q, want good-series: an unindexed series makes "+
			"playback_info undiagnosable", fx.JellyfinItemID)
	}
	if fx.JellyfinPlaybackItemID != "ep1" {
		t.Errorf("JellyfinPlaybackItemID = %q, want ep1", fx.JellyfinPlaybackItemID)
	}
}

// TestDiscoverJellyfinItem_EmptySearchDegradesWithANote pins the contract
// pickJellyfinFixtureItem relies on: a search matching nothing must leave the
// fixture unset and record why, not set a bogus one. It holds because
// SearchItem returns ErrNotFound rather than an empty slice, which is the
// reason pickJellyfinFixtureItem can end in items[0] without a length check.
func TestDiscoverJellyfinItem_EmptySearchDegradesWithANote(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/Users", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "u1"}})
	})
	mux.HandleFunc("/Items", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{Jellyfin: client.NewJellyfin(srv.URL, "key")}
	fx := livecheck.Fixtures{SeriesTitle: "Nothing Matches This"}
	livecheck.DiscoverJellyfinItemForTest(context.Background(), disp, &fx)

	if fx.JellyfinItemID != "" {
		t.Errorf("JellyfinItemID = %q, want empty", fx.JellyfinItemID)
	}
	if len(fx.Notes) == 0 {
		t.Error("no note recorded explaining why no fixture was found")
	}
}

func discoverTorrentNamesFromJSON(t *testing.T, body string) livecheck.Fixtures {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/decypharr/api/torrents", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{Decypharr: client.NewDecypharr(srv.URL+"/decypharr", "token")}
	fx := livecheck.Fixtures{}
	livecheck.DiscoverTorrentNamesForTest(context.Background(), disp, &fx)
	return fx
}

func TestDiscoverTorrentNames_SkipsBadEntries(t *testing.T) {
	t.Parallel()
	fx := discoverTorrentNamesFromJSON(t, `{"torrents":[`+
		`{"name":"Bad.Show.S01E03.mkv","original_filename":"Bad.Show.S01E03.mkv","bad":true},`+
		`{"name":"Good.Show.S01","original_filename":"Good.Show.S01","bad":false}],"total":2}`)
	if fx.TorrentName != "Good.Show.S01" || fx.TorrentFolder != "Good.Show.S01" {
		t.Errorf("TorrentName = %q, TorrentFolder = %q, want Good.Show.S01", fx.TorrentName, fx.TorrentFolder)
	}
}

func TestDiscoverTorrentNames_AllBadRecordsANote(t *testing.T) {
	t.Parallel()
	fx := discoverTorrentNamesFromJSON(t, `{"torrents":[`+
		`{"name":"Bad.One.mkv","bad":true},{"name":"Bad.Two","bad":true}],"total":2}`)
	if fx.TorrentName != "" {
		t.Errorf("TorrentName = %q, want empty", fx.TorrentName)
	}
	if !slices.ContainsFunc(fx.Notes, func(n string) bool { return strings.Contains(n, "bad") }) {
		t.Errorf("notes %q do not mention bad entries", fx.Notes)
	}
}

func TestDiscoverTorrentNames_PrefersNonNZB(t *testing.T) {
	t.Parallel()
	fx := discoverTorrentNamesFromJSON(t, `{"torrents":[`+
		`{"name":"Audiobook.2018.nzb","original_filename":"Audiobook.2018.nzb","bad":false},`+
		`{"name":"Good.Show.S01","original_filename":"Good.Show.S01","bad":false}],"total":2}`)
	if fx.TorrentName != "Good.Show.S01" {
		t.Errorf("TorrentName = %q, want Good.Show.S01 (prefer non-nzb over nzb)", fx.TorrentName)
	}
}

func TestDiscoverTorrentNames_SkipsErroredBlankAndPrefersCompletedVideo(t *testing.T) {
	t.Parallel()
	fx := discoverTorrentNamesFromJSON(t, `{"torrents":[`+
		`{"name":"Book","protocol":"nzb","state":"error","status":"error","bad":false},`+
		`{"name":"fe772fb57467a9b1259c7c96a7573f43057d65be","protocol":"torrent","state":"error","status":"error","progress":0,"bad":false},`+
		`{"name":"","original_filename":"","protocol":"torrent","state":"pausedUP","status":"downloaded","bad":false},`+
		`{"name":"Audiobook.MP3","category":"bindery","protocol":"torrent","state":"pausedUP","status":"downloaded","progress":1,"bad":false},`+
		`{"name":"Dragon Ball Recut (Complete) v2","category":"custom-tv","protocol":"torrent","state":"pausedUP","status":"downloaded","progress":1,"bad":false}`+
		`],"total":5}`)
	if fx.TorrentName != "Dragon Ball Recut (Complete) v2" {
		t.Errorf("TorrentName = %q, want completed video torrent", fx.TorrentName)
	}
}

func TestDiscoverTorrentAndSample_IndexesAllOnceBeyondFiveMisses(t *testing.T) {
	t.Parallel()
	var allCalls int
	var probed []string
	mux := http.NewServeMux()
	mux.HandleFunc("/decypharr/api/torrents", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"torrents":[` +
			`{"name":"Missing.1","status":"downloaded","bad":false},` +
			`{"name":"Missing.2","status":"downloaded","bad":false},` +
			`{"name":"Missing.3","status":"downloaded","bad":false},` +
			`{"name":"Missing.4","status":"downloaded","bad":false},` +
			`{"name":"Missing.5","status":"downloaded","bad":false},` +
			`{"name":"Missing.6","status":"downloaded","bad":false},` +
			`{"name":"Mounted.Show.S01","status":"downloaded","bad":false}],"total":7}`))
	})
	mux.HandleFunc("/ls", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		probed = append(probed, p)
		w.Header().Set("Content-Type", "application/json")
		switch p {
		case "/mnt/decypharr/__all__":
			allCalls++
			_, _ = w.Write([]byte(`{"entries":[{"name":"Mounted.Show.S01","is_dir":true}]}`))
		case "/mnt/decypharr/__all__/Mounted.Show.S01":
			_, _ = w.Write(
				[]byte(`{"entries":[{"name":"readme.nfo","is_dir":false},{"name":"ep01.mkv","is_dir":false}]}`),
			)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{
		Decypharr:  client.NewDecypharr(srv.URL+"/decypharr", "token"),
		MediaAgent: client.NewMediaAgent(srv.URL, "key"),
	}
	var fx livecheck.Fixtures
	livecheck.DiscoverTorrentAndSampleForTest(t.Context(), disp, &fx)
	if fx.TorrentName != "Mounted.Show.S01" || fx.SamplePath != "/mnt/decypharr/__all__/Mounted.Show.S01/ep01.mkv" {
		t.Errorf("fx = %+v, want Mounted.Show.S01 + ep01.mkv (preferring video over .nfo)", fx)
	}
	if allCalls != 1 {
		t.Errorf("__all__ listed %d times, want 1 (probed: %v)", allCalls, probed)
	}
	if slices.Contains(probed, "/mnt/decypharr/__all__/Missing.2") {
		t.Errorf("probed unmounted Missing.2 despite __all__ index: %v", probed)
	}
}

func TestDiscoverTorrentAndSample_FastPathSkipsAllRootListing(t *testing.T) {
	t.Parallel()
	var allCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("/decypharr/api/torrents", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"torrents":[{"name":"Top.Show.S01","status":"downloaded","bad":false}],"total":1}`))
	})
	mux.HandleFunc("/ls", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("path") {
		case "/mnt/decypharr/__all__":
			allCalls++
			_, _ = w.Write([]byte(`{"entries":[]}`))
		case "/mnt/decypharr/__all__/Top.Show.S01":
			_, _ = w.Write([]byte(`{"entries":[{"name":"ep01.mkv","is_dir":false}]}`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	disp := &agent.Dispatcher{
		Decypharr:  client.NewDecypharr(srv.URL+"/decypharr", "token"),
		MediaAgent: client.NewMediaAgent(srv.URL, "key"),
	}
	var fx livecheck.Fixtures
	livecheck.DiscoverTorrentAndSampleForTest(t.Context(), disp, &fx)
	if fx.SamplePath != "/mnt/decypharr/__all__/Top.Show.S01/ep01.mkv" {
		t.Errorf("SamplePath = %q, want ep01.mkv", fx.SamplePath)
	}
	if allCalls != 0 {
		t.Errorf("__all__ listed %d times, want 0 on direct hit", allCalls)
	}
}

func TestRunner_OnlyScopesFixtureDiscovery(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		opts           livecheck.Options
		wantPrefixes   []string
		forbidPrefixes []string
	}{
		{
			name:           "loki_query probes only loki",
			opts:           livecheck.Options{Only: []string{"loki_query"}},
			wantPrefixes:   []string{"/loki/"},
			forbidPrefixes: []string{"/sonarr/", "/radarr/", "/jellyfin/", "/decypharr/", "/mediaagent/"},
		},
		{
			name:           "sonarr_rescan probes only sonarr",
			opts:           livecheck.Options{AllowWrite: true, Only: []string{"sonarr_rescan"}},
			wantPrefixes:   []string{"/sonarr/"},
			forbidPrefixes: []string{"/radarr/", "/jellyfin/", "/decypharr/", "/mediaagent/", "/loki/"},
		},
		{
			name:           "radarr_rescan probes only radarr",
			opts:           livecheck.Options{AllowWrite: true, Only: []string{"radarr_rescan"}},
			wantPrefixes:   []string{"/radarr/"},
			forbidPrefixes: []string{"/sonarr/", "/jellyfin/", "/decypharr/", "/mediaagent/", "/loki/"},
		},
		{
			name:         "get_torrent_state probes only decypharr torrents",
			opts:         livecheck.Options{Only: []string{"get_torrent_state"}},
			wantPrefixes: []string{"/decypharr/api/torrents"},
			forbidPrefixes: []string{
				"/sonarr/", "/radarr/", "/jellyfin/", "/mediaagent/", "/loki/", "/decypharr/api/repair/",
			},
		},
		{
			name:           "skipped write check skips fixture discovery",
			opts:           livecheck.Options{Only: []string{"decypharr_recheck"}},
			forbidPrefixes: []string{"/sonarr/", "/radarr/", "/jellyfin/", "/decypharr/", "/mediaagent/", "/loki/"},
		},
		{
			name:         "decypharr_recheck probes only repair endpoints",
			opts:         livecheck.Options{AllowWrite: true, Only: []string{"decypharr_recheck"}},
			wantPrefixes: []string{"/decypharr/api/repair/health"},
			forbidPrefixes: []string{
				"/sonarr/", "/radarr/", "/jellyfin/", "/mediaagent/", "/loki/", "/decypharr/api/torrents",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			disp, gotPaths := newScopedFixtureDispatcher(t)

			report := livecheck.New(disp, tc.opts).Run(t.Context())
			if len(report.Results) != len(tc.opts.Only) {
				t.Fatalf("results = %d, want %d", len(report.Results), len(tc.opts.Only))
			}

			assertPathPrefixes(t, gotPaths(), tc.wantPrefixes, tc.forbidPrefixes)
		})
	}
}

func newScopedFixtureDispatcher(t *testing.T) (*agent.Dispatcher, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		writeScopedFixtureResponse(w, r.URL.Path)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	loki, err := client.NewLoki(srv.URL+"/loki", "", "")
	if err != nil {
		t.Fatal(err)
	}
	disp := &agent.Dispatcher{
		Sonarr:     client.NewArr(srv.URL+"/sonarr", "k"),
		Radarr:     client.NewArr(srv.URL+"/radarr", "k"),
		Decypharr:  client.NewDecypharr(srv.URL+"/decypharr", "k"),
		Jellyfin:   client.NewJellyfin(srv.URL+"/jellyfin", "k"),
		MediaAgent: client.NewMediaAgent(srv.URL+"/mediaagent", "k"),
		Loki:       loki,
	}
	return disp, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(paths)
	}
}

func writeScopedFixtureResponse(w http.ResponseWriter, path string) {
	switch {
	case strings.HasPrefix(path, "/sonarr/api/v3/series"):
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 7, Title: "The Boys"}})
	case strings.HasPrefix(path, "/sonarr/api/v3/command"):
		_ = json.NewEncoder(w).Encode(map[string]int{"id": 1})
	case strings.HasPrefix(path, "/radarr/api/v3/movie"):
		_ = json.NewEncoder(w).Encode([]client.Movie{{ID: 9, Title: "Dune"}})
	case strings.HasPrefix(path, "/radarr/api/v3/command"):
		_ = json.NewEncoder(w).Encode(map[string]int{"id": 2})
	case strings.HasPrefix(path, "/decypharr/api/torrents"):
		_ = json.NewEncoder(w).Encode(client.TorrentListResponse{
			Torrents: []*client.TorrentEntry{{Name: "Good.Show.S01"}},
			Total:    1,
		})
	case strings.HasPrefix(path, "/decypharr/api/repair/health"):
		_, _ = w.Write([]byte(`[{"entry_name":"Entry.One"}]`))
	case strings.HasPrefix(path, "/decypharr/api/repair/"):
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	case strings.HasPrefix(path, "/loki/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"result": []any{}}})
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

func assertPathPrefixes(t *testing.T, gotPaths, wantPrefixes, forbidPrefixes []string) {
	t.Helper()
	for _, want := range wantPrefixes {
		if !slices.ContainsFunc(gotPaths, func(p string) bool { return strings.HasPrefix(p, want) }) {
			t.Errorf("expected request with prefix %q, got %v", want, gotPaths)
		}
	}
	for _, forbid := range forbidPrefixes {
		if slices.ContainsFunc(gotPaths, func(p string) bool { return strings.HasPrefix(p, forbid) }) {
			t.Errorf("unexpected request with forbidden prefix %q in %v", forbid, gotPaths)
		}
	}
}
