package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/minz1/mediafixer/internal/client"
)

func TestArr_SearchSeries_NormalizedMatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		query string
	}{
		{"exact match", "The Boys"},
		{"lowercase, no article", "boys"},
		{"trailing year", "The Boys (2019)"},
		{"punctuation", "The, Boys!"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v3/series" {
					t.Errorf("unexpected path: %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode([]client.Series{
					{ID: 7, Title: "The Boys"},
					{ID: 8, Title: "Gen V"},
				})
			}))
			defer srv.Close()

			c := client.NewArr(srv.URL, "key")
			series, err := c.SearchSeries(context.Background(), tc.query)
			if err != nil {
				t.Fatalf("SearchSeries(%q): %v", tc.query, err)
			}
			if series.ID != 7 {
				t.Errorf("SearchSeries(%q) = id %d, want 7", tc.query, series.ID)
			}
		})
	}
}

func TestArr_SearchSeries_NotFound(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 1, Title: "Gen V"}})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	_, err := c.SearchSeries(context.Background(), "Completely Unrelated Show")
	if !errors.Is(err, client.ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

func TestArr_SearchMovie_NormalizedMatch(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/movie" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode([]client.Movie{
			{ID: 42, Title: "Dune", MovieFileID: 99, HasFile: true},
		})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	movie, err := c.SearchMovie(context.Background(), "dune (2021)")
	if err != nil {
		t.Fatalf("SearchMovie: %v", err)
	}
	if movie.ID != 42 || movie.MovieFileID != 99 {
		t.Errorf("got %+v", movie)
	}
}

// TestArr_PathPrefixedBase_NoDoublePrefix is a regression test for a bug
// where GetEpisodes/GetEpisodeFiles/GetMovieFiles/SeriesGrabHistory/
// MovieGrabHistory built their query string via [url.Parse](base+"/api/v3/...")
// but then passed u.RequestURI() (which already includes base's path) back
// into get(), which prepended base a second time. Against a bare-host test
// server (no path component in base) the bug was invisible; it only shows up
// with a path-prefixed base like production's "http://host:8989/sonarr" —
// exactly what this test uses.
func TestArr_PathPrefixedBase_NoDoublePrefix(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/sonarr/api/v3/episode", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("seriesId") != "7" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]client.Episode{})
	})
	mux.HandleFunc("/sonarr/api/v3/episodefile", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.EpisodeFile{})
	})
	mux.HandleFunc("/sonarr/api/v3/history/series", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.HistoryRecord{})
	})
	mux.HandleFunc("/radarr/api/v3/moviefile", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.MovieFile{})
	})
	mux.HandleFunc("/radarr/api/v3/history/movie", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.HistoryRecord{})
	})
	// Catches a doubled prefix (e.g. /sonarr/sonarr/...), which would 404 on
	// this mux and previously surfaced as an HTML error page downstream.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request path: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	sonarr := client.NewArr(srv.URL+"/sonarr", "key")
	if _, err := sonarr.GetEpisodes(context.Background(), 7, -1); err != nil {
		t.Errorf("GetEpisodes: %v", err)
	}
	if _, err := sonarr.GetEpisodeFiles(context.Background(), 7); err != nil {
		t.Errorf("GetEpisodeFiles: %v", err)
	}
	if _, err := sonarr.SeriesGrabHistory(context.Background(), 7, -1); err != nil {
		t.Errorf("SeriesGrabHistory: %v", err)
	}

	radarr := client.NewArr(srv.URL+"/radarr", "key")
	if _, err := radarr.GetMovieFiles(context.Background(), 42); err != nil {
		t.Errorf("GetMovieFiles: %v", err)
	}
	if _, err := radarr.MovieGrabHistory(context.Background(), 42); err != nil {
		t.Errorf("MovieGrabHistory: %v", err)
	}
}

func TestArr_GetEpisodeFiles(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/episodefile" || r.URL.Query().Get("seriesId") != "7" {
			t.Errorf("unexpected request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]client.EpisodeFile{
			{ID: 100, SeriesID: 7, Path: "/mnt/decypharr/__all__/The.Boys.S01/ep01.mkv", Size: 123},
		})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	files, err := c.GetEpisodeFiles(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].ID != 100 {
		t.Errorf("got %+v", files)
	}
}

func TestArr_DeleteEpisodeFile(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/v3/episodefile/100" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	if err := c.DeleteEpisodeFile(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
}

func TestArr_GetMovieFiles(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/moviefile" || r.URL.Query().Get("movieId") != "42" {
			t.Errorf("unexpected request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]client.MovieFile{{ID: 99, MovieID: 42, Path: "/data/library/movies/Dune.mkv"}})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	files, err := c.GetMovieFiles(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].ID != 99 {
		t.Errorf("got %+v", files)
	}
}

func TestArr_DeleteMovieFile(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/v3/moviefile/99" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	if err := c.DeleteMovieFile(context.Background(), 99); err != nil {
		t.Fatal(err)
	}
}

func TestArr_SeriesGrabHistory(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v3/history/series" || q.Get("seriesId") != "7" ||
			q.Get("eventType") != "grabbed" || q.Get("seasonNumber") != "1" {
			t.Errorf("unexpected request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]client.HistoryRecord{
			{ID: 555, SeriesID: 7, EventType: "grabbed", SourceTitle: "The.Boys.S01E01"},
		})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	records, err := c.SeriesGrabHistory(context.Background(), 7, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].ID != 555 {
		t.Errorf("got %+v", records)
	}
}

func TestArr_SeriesGrabHistory_AllSeasons(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("seasonNumber") {
			t.Errorf("expected no seasonNumber param, got %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]client.HistoryRecord{})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	if _, err := c.SeriesGrabHistory(context.Background(), 7, -1); err != nil {
		t.Fatal(err)
	}
}

func TestArr_MovieGrabHistory(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v3/history/movie" || q.Get("movieId") != "42" || q.Get("eventType") != "grabbed" {
			t.Errorf("unexpected request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]client.HistoryRecord{{ID: 321, MovieID: 42, EventType: "grabbed"}})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	records, err := c.MovieGrabHistory(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].ID != 321 {
		t.Errorf("got %+v", records)
	}
}

func TestArr_MarkHistoryFailed(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v3/history/failed/555" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	if err := c.MarkHistoryFailed(context.Background(), 555); err != nil {
		t.Fatal(err)
	}
}

func TestArr_MarkHistoryFailed_KeepsItsConnectionsWhenTheDefaultTransportDropsIdle(t *testing.T) {
	t.Parallel()
	var (
		mu      sync.Mutex
		remotes []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		remotes = append(remotes, r.RemoteAddr)
		mu.Unlock()
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	ctx := context.Background()
	if err := c.MarkHistoryFailed(ctx, 1); err != nil {
		t.Fatal(err)
	}
	http.DefaultClient.CloseIdleConnections()
	if err := c.MarkHistoryFailed(ctx, 2); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(remotes) != 2 || remotes[0] != remotes[1] {
		t.Errorf("requests came from %v, want one reused connection: closing the shared default "+
			"transport's idle connections reached this client's pool", remotes)
	}
}

func TestArr_SeasonSearch(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["name"] != "SeasonSearch" || body["seriesId"] != float64(7) || body["seasonNumber"] != float64(1) {
			t.Errorf("unexpected body: %v", body)
		}
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	if err := c.SeasonSearch(context.Background(), 7, 1); err != nil {
		t.Fatal(err)
	}
}

func TestArr_SeriesSearch(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["name"] != "SeriesSearch" || body["seriesId"] != float64(7) {
			t.Errorf("unexpected body: %v", body)
		}
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	if err := c.SeriesSearch(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
}

// TestArr_GetQueue confirms the response envelope's "records" field is
// unwrapped correctly and progress math (size - sizeleft) is available to
// the caller via the raw Size/SizeLeft fields — the pending-outcome sweeper
// (internal/agent.CheckPendingOutcome) computes percent complete from these.
func TestArr_GetQueue(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/queue" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("includeUnknownSeriesItems") != "true" || q.Get("includeUnknownMovieItems") != "true" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"records": []client.QueueRecord{
				{ID: 1, SeriesID: 42, Title: "Rick and Morty S09E09", Status: "downloading", Size: 1000, SizeLeft: 400},
			},
		})
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	records, err := c.GetQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].SeriesID != 42 || records[0].Status != "downloading" {
		t.Errorf("got %+v", records)
	}
}

func TestGetSeries(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/series/7" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":7,"title":"The Boys"}`))
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	s, err := c.GetSeries(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != 7 || s.Title != "The Boys" {
		t.Errorf("got %+v", s)
	}
	if _, err = c.GetSeries(context.Background(), 8); !errors.Is(err, client.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestSeriesHistory(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v3/history/series" || q.Get("seriesId") != "7" ||
			q.Get("includeEpisode") != "true" || q.Has("eventType") || q.Has("seasonNumber") {
			t.Errorf("unexpected request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`[
{"id":1,"eventType":"grabbed","episode":{"seasonNumber":2,"episodeNumber":5},
 "data":{"indexer":"Nyaa","message":"x","downloadUrl":"http://p/?apikey=SECRET"}},
{"id":2,"eventType":"seriesFolderImported"},
{"id":3,"eventType":"downloadFailed",
 "data":{"message":"fetch http://idx/x?apikey=SECRET&x=1 failed passkey=P2 ?access_token=AT9&authkey=AK9&torrent_pass=TP9 rsskey=RK9 u=%3Fapikey%3DEN9 X-Api-Key: HD9 {\"apikey\":\"JS9\"} apikey = SP9 apikey%3dLC9 Authorization: Bearer BR9 http://user:UI9@host/x X-Api-Key: Bearer BR1 https://nzb/getnzb/a.nzb&i=1&r=NZ9"}}]`))
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	events, err := c.SeriesHistory(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events", len(events))
	}
	if e := events[0]; e.Episode == nil || e.Episode.SeasonNumber != 2 || e.Episode.EpisodeNumber != 5 ||
		e.Indexer != "Nyaa" || e.Message != "x" {
		t.Errorf("event 0 = %+v", e)
	}
	if e := events[1]; e.Episode != nil || e.Indexer != "" || e.Message != "" {
		t.Errorf("event 1 = %+v", e)
	}
	if m := events[2].Message; !strings.Contains(m, "apikey=REDACTED&x=1") || !strings.Contains(m, "passkey=REDACTED") {
		t.Errorf("message = %q", m)
	}
	all := fmt.Sprintf("%+v", events)
	for _, secret := range []string{"SECRET", "P2", "AT9", "AK9", "TP9", "RK9", "EN9", "HD9", "JS9", "SP9", "LC9", "BR9", "UI9", "BR1", "NZ9"} {
		if strings.Contains(all, secret) {
			t.Errorf("secret %s leaked: %s", secret, all)
		}
	}
	if !strings.Contains(all, "X-Api-Key=REDACTED") {
		t.Errorf("header form not redacted: %s", all)
	}
}

func TestRedactCredentialsGaps(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"newline":        "fetch apikey=\nNL1 failed",
		"tab":            "fetch apikey:\t\tTB1 failed",
		"basic auth":     "Authorization: Basic dXNlcjpCQTE=",
		"secret param":   "?client_secret=SC1&x=1",
		"auth param":     "?auth=AU1&x=1",
		"sig param":      "?sig=SG1&x=1",
		"sid param":      "?sid=SD1&x=1",
		"cookie header":  "Cookie: session=CK1; other=CK2",
		"double encoded": "u=%3Fapikey%253DDE1",
		"quoted spaces":  `token: "QS1 QS2"`,
		"single quoted":  `{'apikey': 'SQ1'}`,
		"raw @ password": "http://user:PW1@PW2@host/x",
		"empty user":     "http://:EU1@host/x",
		"token scheme":   "Authorization: Token TK1",
		"apostrophe":     "apikey=abc'AP1",
		"@ in username":  "http://me@mail.com:UP1@host/x",
		"quoted cookie":  `Cookie: "a=CQ1"`,
		"quoted header":  `{"Authorization": "Token JT1"}`,
		"digest":         `Authorization: Digest username="u", realm="r", nonce="n", uri="/x", response="DG1", cnonce="DG2"`,
		"quoted secret":  `{"secret": "QT1"}`,
		"compact secret": "secret:CS1",
		"header secret":  "X-Secret: HS1",
		"js secret":      "{ clientSecret: 'JQ1' }",
		"quoted auth":    `auth: "AQ1"`,
		"spaced colon":   "secret :SK1",
		"bare jwt":       "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJqd3QxIn0.c2lnbmF0dXJlMTIzNDU",
		"url passkey":    "https://tracker.example/passkey/0123456789abcdef0123456789abcdef/download.torrent",
		"announce key":   "https://tracker.example/announce/abcdef0123456789abcdef0123456789",
	}
	for name, in := range cases {
		out := client.RedactCredentials(in)
		for _, secret := range []string{"NL1", "TB1", "dXNlcjpCQTE", "SC1", "AU1", "SG1", "SD1", "CK1", "CK2", "DE1", "QS1", "QS2", "SQ1", "PW1", "PW2", "EU1", "TK1", "AP1", "UP1", "CQ1", "JT1", "DG1", "DG2", "QT1", "CS1", "HS1", "JQ1", "AQ1", "SK1", "eyJhbGciOiJIUzI1NiJ9", "0123456789abcdef0123456789abcdef", "abcdef0123456789abcdef0123456789"} {
			if strings.Contains(out, secret) {
				t.Errorf("%s: %q leaked %s: %q", name, in, secret, out)
			}
		}
	}
	for _, plain := range []string{"No files found are eligible for import in /data/x", "Found inside: the folder", "design: done",
		"Indexer returned 401 Unauthorized: invalid api key", "Authentication: failed", "Author: John",
		"Basic authentication failed for indexer", "http://sonarr:8989?email=me@x.com",
		"Import of Secrets: The Movie failed", "sid: 5 episodes", "Digest authentication failed",
		"Token: expired", "Token: invalid", "Key: missing",
	} {
		if got := client.RedactCredentials(plain); got != plain {
			t.Errorf("plain message changed: %q -> %q", plain, got)
		}
	}
}

func TestSeriesGrabHistoryUnchanged(t *testing.T) {
	t.Parallel()
	var raw []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		raw = append(raw, r.URL.RawQuery)
		mu.Unlock()
		_, _ = w.Write([]byte(`[{"id":1,"eventType":"grabbed","data":{"downloadUrl":"http://p/?apikey=SECRET"}}]`))
	}))
	defer srv.Close()

	c := client.NewArr(srv.URL, "key")
	recs, err := c.SeriesGrabHistory(context.Background(), 7, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.SeriesGrabHistory(context.Background(), 7, -1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw[0], "eventType=grabbed") || !strings.Contains(raw[0], "seasonNumber=3") {
		t.Errorf("season query = %s", raw[0])
	}
	if !strings.Contains(raw[1], "eventType=grabbed") || strings.Contains(raw[1], "seasonNumber") {
		t.Errorf("all-seasons query = %s", raw[1])
	}
	b, _ := json.Marshal(recs)
	if strings.Contains(string(b), "data") || strings.Contains(string(b), "downloadUrl") {
		t.Errorf("marshalled record leaks data: %s", b)
	}
}

func TestB7_HistoryDecodesScore(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":9,"episodeId":3,"seriesId":7,"sourceTitle":"Show.S01E06.AnoZu",
"quality":{"quality":{"id":7,"name":"WEBDL-1080p"}},"customFormats":[{"id":1,"name":"x"}],
"customFormatScore":507,"qualityCutoffNotMet":false,"date":"2026-11-01T10:00:00Z",
"downloadId":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","eventType":"grabbed",
"episode":{"seasonNumber":1,"episodeNumber":6},"data":{"indexer":"Nyaa"}}]`))
	}))
	defer srv.Close()

	events, err := client.NewArr(srv.URL, "key").SeriesHistory(context.Background(), 7)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %v, err = %v", events, err)
	}
	if events[0].CustomFormatScore != 507 {
		t.Errorf("score = %d, want 507", events[0].CustomFormatScore)
	}
}

func TestArr_GetQueue_PaginatesPast250AndDeduplicates(t *testing.T) {
	t.Parallel()
	const pageSize = 250
	const total = 260
	var mu sync.Mutex
	var pages []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/queue" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			return
		}
		q := r.URL.Query()
		if q.Get("pageSize") != "250" ||
			q.Get("includeUnknownSeriesItems") != "true" ||
			q.Get("includeUnknownMovieItems") != "true" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		page, _ := strconv.Atoi(q.Get("page"))
		mu.Lock()
		pages = append(pages, page)
		mu.Unlock()

		recs := makeQueuePageRecords(page, pageSize, total)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"page":         page,
			"totalRecords": total,
			"records":      recs,
		})
	}))
	defer srv.Close()

	records, err := client.NewArr(srv.URL, "key").GetQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != total {
		t.Fatalf("records = %d, want %d", len(records), total)
	}
	if len(pages) != 2 || pages[0] != 1 || pages[1] != 2 {
		t.Fatalf("pages = %v, want [1 2]", pages)
	}
	assertUniqueQueueIDs(t, records)
	last := records[total-1]
	if last.ID != total || last.SeriesID != 100+total || last.EpisodeID != 1000+total ||
		last.MovieID != 2000+total || last.Size != 2000 || last.SizeLeft != 500 || last.Status != "downloading" {
		t.Errorf("last record = %+v", last)
	}
}

func makeQueuePageRecords(page, pageSize, total int) []client.QueueRecord {
	var recs []client.QueueRecord
	switch page {
	case 1:
		for i := 1; i <= pageSize; i++ {
			recs = append(recs, client.QueueRecord{
				ID:        i,
				SeriesID:  100 + i,
				EpisodeID: 1000 + i,
				Title:     fmt.Sprintf("Show %d", i),
				Status:    "downloading",
				Size:      1000,
				SizeLeft:  float64(i),
			})
		}
	case 2:
		for i := pageSize - 2; i <= total; i++ {
			recs = append(recs, client.QueueRecord{
				ID:        i,
				SeriesID:  100 + i,
				EpisodeID: 1000 + i,
				MovieID:   2000 + i,
				Title:     fmt.Sprintf("Show %d", i),
				Status:    "downloading",
				Size:      2000,
				SizeLeft:  500,
			})
		}
	}
	return recs
}

func assertUniqueQueueIDs(t *testing.T, records []client.QueueRecord) {
	t.Helper()
	seen := make(map[int]bool, len(records))
	for _, rec := range records {
		if seen[rec.ID] {
			t.Fatalf("duplicate record ID %d", rec.ID)
		}
		seen[rec.ID] = true
	}
}
