package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/client"
)

type sweepCall struct {
	method, path, query, body string
}

func sweepServer(t *testing.T, status int, reply string) (*client.ArrClient, *[]sweepCall) {
	t.Helper()
	var calls []sweepCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, sweepCall{r.Method, r.URL.Path, r.URL.RawQuery, string(b)})
		if r.Header.Get("X-Api-Key") != "key" {
			t.Errorf("missing api key on %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return client.NewArr(srv.URL+"/sonarr", "key"), &calls
}

func wantCall(t *testing.T, calls []sweepCall, want sweepCall) {
	t.Helper()
	if len(calls) != 1 {
		t.Fatalf("calls = %+v, want exactly one", calls)
	}
	got := calls[0]
	if got.method != want.method || got.path != want.path || got.query != want.query {
		t.Errorf("call = %s %s?%s, want %s %s?%s", got.method, got.path, got.query, want.method, want.path, want.query)
	}
	if want.body != "" && !jsonEqual(got.body, want.body) {
		t.Errorf("body = %s, want %s", got.body, want.body)
	}
}

func jsonEqual(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return string(xb) == string(yb)
}

const releaseJSON = `[{"guid":"g","indexerId":4,"title":"Show S02 1080p","indexer":"Zilean","protocol":"torrent",
"fullSeason":true,"rejections":["Existing file on disk is of equal or higher preference"],"releaseWeight":30,
"seasonNumber":2,"size":123,"quality":{"quality":{"name":"WEBDL-1080p"}},"mappedEpisodeInfo":[{"id":5},{"id":6}]}]`

func TestArr_Releases(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusOK, releaseJSON)
	rels, err := c.Releases(context.Background(), 3, 2)
	if err != nil {
		t.Fatalf("Releases: %v", err)
	}
	wantCall(
		t,
		*calls,
		sweepCall{method: http.MethodGet, path: "/sonarr/api/v3/release", query: "seasonNumber=2&seriesId=3"},
	)
	if len(rels) != 1 {
		t.Fatalf("got %d releases, want 1", len(rels))
	}
	r := rels[0]
	if r.GUID != "g" || r.IndexerID != 4 || r.Indexer != "Zilean" || r.Protocol != "torrent" || !r.FullSeason ||
		r.ReleaseWeight != 30 || r.SeasonNumber != 2 || r.Size != 123 || r.Quality.Quality.Name != "WEBDL-1080p" ||
		len(r.Rejections) != 1 || len(r.MappedEpisodeInfo) != 2 || r.MappedEpisodeInfo[1].ID != 6 {
		t.Errorf("decoded release = %+v", r)
	}
}

func TestArr_EpisodeReleases(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusOK, releaseJSON)
	if _, err := c.EpisodeReleases(context.Background(), 9); err != nil {
		t.Fatalf("EpisodeReleases: %v", err)
	}
	wantCall(t, *calls, sweepCall{method: http.MethodGet, path: "/sonarr/api/v3/release", query: "episodeId=9"})
}

func TestArr_GrabRelease(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusOK, `{}`)
	if err := c.GrabRelease(context.Background(), "g", 4); err != nil {
		t.Fatalf("GrabRelease: %v", err)
	}
	wantCall(
		t,
		*calls,
		sweepCall{method: http.MethodPost, path: "/sonarr/api/v3/release", body: `{"guid":"g","indexerId":4}`},
	)
}

func TestArr_GrabRelease_StatusError(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusInternalServerError, `{"message":"451 torrent_blocked"}`)
	err := c.GrabRelease(context.Background(), "g", 4)
	var se *client.HTTPStatusError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *HTTPStatusError", err)
	}
	if se.Status != http.StatusInternalServerError || se.Body != `{"message":"451 torrent_blocked"}` {
		t.Errorf("status error = %+v", se)
	}
	if len(*calls) != 1 {
		t.Errorf("got %d POSTs, want 1 (never retried)", len(*calls))
	}
}

func TestArr_GrabRelease_SlowTimeout(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	c := client.NewArr(srv.URL, "key")
	c.SetSlowTimeout(20 * time.Millisecond)
	if err := c.GrabRelease(context.Background(), "g", 4); err == nil {
		t.Fatal("GrabRelease succeeded, want a client timeout")
	}
}

func TestArr_HistorySince(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(
		t,
		http.StatusOK,
		`[{"id":1,"episodeId":5,"sourceTitle":"Show S02","downloadId":"ABC","eventType":"grabbed","date":"2026-10-22T12:00:00Z"}]`,
	)
	since := time.Date(2026, 10, 22, 11, 55, 0, 0, time.UTC)
	recs, err := c.HistorySince(context.Background(), since)
	if err != nil {
		t.Fatalf("HistorySince: %v", err)
	}
	wantCall(
		t,
		*calls,
		sweepCall{method: http.MethodGet, path: "/sonarr/api/v3/history/since", query: "date=2026-10-22T11%3A55%3A00Z"},
	)
	if len(recs) != 1 || recs[0].DownloadID != "ABC" || !recs[0].Date.Equal(since.Add(5*time.Minute)) {
		t.Errorf("records = %+v", recs)
	}
}

func TestArr_FailuresSince(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(
		t,
		http.StatusOK,
		`[{"id":1,"episodeId":5,"seriesId":3,"downloadId":"ABC","eventType":"downloadFailed","date":"2026-10-22T12:00:00Z","episode":{"seasonNumber":2}}]`,
	)
	since := time.Date(2026, 10, 22, 11, 55, 0, 0, time.UTC)
	recs, err := c.FailuresSince(context.Background(), since)
	if err != nil {
		t.Fatalf("FailuresSince: %v", err)
	}
	wantCall(t, *calls, sweepCall{
		method: http.MethodGet,
		path:   "/sonarr/api/v3/history/since",
		query:  "date=2026-10-22T11%3A55%3A00Z&eventType=downloadFailed&includeEpisode=true",
	})
	if len(recs) != 1 || recs[0].Episode == nil || recs[0].Episode.SeasonNumber != 2 {
		t.Errorf("records = %+v", recs)
	}
}

func TestArr_ListSeries_Added(t *testing.T) {
	t.Parallel()
	c, _ := sweepServer(t, http.StatusOK, `[{"id":3,"title":"Show","added":"2024-05-01T00:00:00Z"}]`)
	series, err := c.ListSeries(context.Background())
	if err != nil {
		t.Fatalf("ListSeries: %v", err)
	}
	if len(series) != 1 || !series[0].Added.Equal(time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("series = %+v", series)
	}
}

func TestArr_QueueDetails(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusOK, `[{"id":12,"downloadId":"ABC","seriesId":3,"episodeId":5,"seasonNumber":2,
"title":"Show S02","trackedDownloadState":"importPending",
"statusMessages":[{"title":"Show S02E01","messages":["Not an upgrade for existing episode file(s)"]}]}]`)
	qs, err := c.QueueDetails(context.Background())
	if err != nil {
		t.Fatalf("QueueDetails: %v", err)
	}
	wantCall(
		t,
		*calls,
		sweepCall{method: http.MethodGet, path: "/sonarr/api/v3/queue/details", query: "includeEpisode=true"},
	)
	if len(qs) != 1 {
		t.Fatalf("got %d records, want 1", len(qs))
	}
	q := qs[0]
	if q.ID != 12 || q.DownloadID != "ABC" || q.SeriesID != 3 || q.EpisodeID != 5 || q.SeasonNumber != 2 ||
		q.TrackedDownloadState != "importPending" || len(q.StatusMessages) != 1 ||
		q.StatusMessages[0].Messages[0] != "Not an upgrade for existing episode file(s)" {
		t.Errorf("decoded queue detail = %+v", q)
	}
}

func TestArr_RemoveQueueItem(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusOK, ``)
	if err := c.RemoveQueueItem(context.Background(), 12, false, true, true); err != nil {
		t.Fatalf("RemoveQueueItem: %v", err)
	}
	wantCall(t, *calls, sweepCall{method: http.MethodDelete, path: "/sonarr/api/v3/queue/12",
		query: "blocklist=true&removeFromClient=false&skipRedownload=true"})
}

func TestArr_RemoveQueueItem_NotFound(t *testing.T) {
	t.Parallel()
	c, _ := sweepServer(t, http.StatusNotFound, ``)
	err := c.RemoveQueueItem(context.Background(), 12, false, false, false)
	if !errors.Is(err, client.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestArr_SearchEpisodes(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusCreated, `{"id":77,"name":"EpisodeSearch"}`)
	id, err := c.SearchEpisodes(context.Background(), []int{1, 2})
	if err != nil {
		t.Fatalf("SearchEpisodes: %v", err)
	}
	wantCall(
		t,
		*calls,
		sweepCall{
			method: http.MethodPost,
			path:   "/sonarr/api/v3/command",
			body:   `{"name":"EpisodeSearch","episodeIds":[1,2]}`,
		},
	)
	if id != 77 {
		t.Errorf("command id = %d, want 77", id)
	}
}

func TestArr_Command(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusOK, `{"id":77,"status":"completed"}`)
	status, err := c.Command(context.Background(), 77)
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	wantCall(t, *calls, sweepCall{method: http.MethodGet, path: "/sonarr/api/v3/command/77"})
	if status != "completed" {
		t.Errorf("status = %q, want completed", status)
	}
}

func TestArr_DownloadClientConfig(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(
		t,
		http.StatusOK,
		`{"autoRedownloadFailed":true,"autoRedownloadFailedFromInteractiveSearch":true}`,
	)
	cfg, err := c.DownloadClientConfig(context.Background())
	if err != nil {
		t.Fatalf("DownloadClientConfig: %v", err)
	}
	wantCall(t, *calls, sweepCall{method: http.MethodGet, path: "/sonarr/api/v3/config/downloadclient"})
	if !cfg.AutoRedownloadFailed || !cfg.AutoRedownloadFailedFromInteractiveSearch {
		t.Errorf("config = %+v, want both flags on", cfg)
	}
}

func TestArr_SweepGet_StatusError(t *testing.T) {
	t.Parallel()
	c, _ := sweepServer(t, http.StatusServiceUnavailable, `down`)
	_, err := c.QueueDetails(context.Background())
	var se *client.HTTPStatusError
	if !errors.As(err, &se) || se.Status != http.StatusServiceUnavailable {
		t.Errorf("err = %v, want *HTTPStatusError 503", err)
	}
}

func TestArr_SweepFieldsDecoded(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"id":3,"title":"Show","monitored":true,"seriesType":"anime"}]`)
	})
	mux.HandleFunc("/api/v3/episode", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(
			w,
			`[{"id":5,"monitored":true,"airDateUtc":"2026-10-01T00:00:00Z","absoluteEpisodeNumber":601}]`,
		)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := client.NewArr(srv.URL, "key")

	series, err := c.ListSeries(context.Background())
	if err != nil {
		t.Fatalf("ListSeries: %v", err)
	}
	if len(series) != 1 || !series[0].Monitored || series[0].SeriesType != "anime" {
		t.Errorf("series = %+v", series)
	}
	eps, err := c.GetEpisodes(context.Background(), 3, -1)
	if err != nil {
		t.Fatalf("GetEpisodes: %v", err)
	}
	if len(eps) != 1 || !eps[0].Monitored || eps[0].AbsoluteEpisodeNumber != 601 || eps[0].AirDateUtc == nil ||
		!eps[0].AirDateUtc.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("episodes = %+v", eps)
	}
}

func TestArr_SearchSeries_HTTP404IsNotErrNotFound(t *testing.T) {
	t.Parallel()
	c, _ := sweepServer(t, http.StatusNotFound, `not here`)
	_, err := c.SearchSeries(context.Background(), "The Boys")
	if err == nil || errors.Is(err, client.ErrNotFound) {
		t.Errorf("err = %v, want a status error that is not ErrNotFound", err)
	}
}

func TestArr_SearchEpisodes_UndecodableReply(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{"", "<html>proxy</html>"} {
		c, _ := sweepServer(t, http.StatusCreated, reply)
		if id, err := c.SearchEpisodes(context.Background(), []int{1}); err == nil {
			t.Errorf("reply %q: id %d, nil error; want the decode error", reply, id)
		}
	}
}

func TestDo_KeepsDecypharrCodeBeyondBodyLimit(t *testing.T) {
	t.Parallel()
	body := `{"message":"Failed to connect to qBittorrent, check your settings.","description":"` +
		strings.Repeat("at NzbDrone.Core.Download.Clients ", 20) +
		`HttpException: HTTP request failed: [502:BadGateway] [POST] at [http://127.0.0.1:8282/api/v2/torrents/add] ` +
		`{\"error\": \"x has error\", \"code\": \"provider_error\", \"retryable\": true, \"permanent\": false}"}`
	c, _ := sweepServer(t, http.StatusInternalServerError, body)
	err := c.GrabRelease(context.Background(), "g", 4)
	var se *client.HTTPStatusError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *HTTPStatusError", err)
	}
	if len(se.Body) != 200 || se.Code != client.CodeProviderError {
		t.Errorf("body len = %d, code = %q; want 200 and %q", len(se.Body), se.Code, client.CodeProviderError)
	}
}

func TestDo_CodeWordPrecedence(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		`provider_error then torrent_blocked`: client.CodeTorrentBlocked,
		`no code here`:                        "",
	} {
		c, _ := sweepServer(t, http.StatusInternalServerError, body)
		var se *client.HTTPStatusError
		if !errors.As(c.GrabRelease(context.Background(), "g", 4), &se) {
			t.Fatalf("%q: want *HTTPStatusError", body)
		}
		if se.Code != want {
			t.Errorf("%q: code = %q, want %q", body, se.Code, want)
		}
	}
}

func TestArr_ThinCalls_KeepErrorPrefixes(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		c, _ := sweepServer(t, status, `boom`)
		ctx := context.Background()
		_, getErr := c.ListSeries(ctx)
		for prefix, err := range map[string]error{
			"arr GET /api/v3/series: ":            getErr,
			"arr POST /api/v3/history/failed/9: ": c.MarkHistoryFailed(ctx, 9),
			"arr POST /api/v3/command: ":          c.SeasonSearch(ctx, 3, 2),
		} {
			if err == nil || !strings.HasPrefix(err.Error(), prefix) || errors.Is(err, client.ErrNotFound) {
				t.Errorf("status %d: err = %v, want prefix %q and not ErrNotFound", status, err, prefix)
			}
		}
	}
}

func TestRelease_KeepsRawQualityAndLanguages(t *testing.T) {
	t.Parallel()
	const q = `{"quality":{"name":"WEBDL-1080p"},"revision":{"version":1}}`
	const l = `[{"id":1,"name":"English"}]`
	var r client.Release
	if err := json.Unmarshal([]byte(`{"guid":"g","quality":`+q+`,"languages":`+l+`}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.GUID != "g" || r.Quality.Quality.Name != "WEBDL-1080p" {
		t.Fatalf("release = %+v", r)
	}
	if !jsonEqual(string(r.QualityJSON), q) || !jsonEqual(string(r.Languages), l) {
		t.Fatalf("raw quality %s languages %s", r.QualityJSON, r.Languages)
	}
}

func TestGrabReleaseOverride_Body(t *testing.T) {
	t.Parallel()
	c, calls := sweepServer(t, http.StatusOK, `{}`)
	q, l := json.RawMessage(`{"quality":{"name":"HDTV-720p"}}`), json.RawMessage(`[{"id":1}]`)
	if err := c.GrabReleaseOverride(context.Background(), "g", 3, 7, []int{11, 12}, q, l); err != nil {
		t.Fatal(err)
	}
	wantCall(t, *calls, sweepCall{
		method: http.MethodPost, path: "/sonarr/api/v3/release",
		body: `{"guid":"g","indexerId":3,"shouldOverride":true,"seriesId":7,"episodeIds":[11,12],` +
			`"quality":{"quality":{"name":"HDTV-720p"}},"languages":[{"id":1}]}`,
	})
}

func TestReleaseExpired(t *testing.T) {
	t.Parallel()
	expired := &client.HTTPStatusError{
		Status: 404, Body: "Couldn't find requested release in cache, try searching again",
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"expired", expired, true},
		{"wrapped", fmt.Errorf("grab: %w", expired), true},
		{"unparsable", &client.HTTPStatusError{Status: 404, Body: "Unable to parse episodes in the release"}, false},
		{"conflict", &client.HTTPStatusError{Status: 409, Body: "in cache"}, false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		if got := client.ReleaseExpired(tt.err); got != tt.want {
			t.Errorf("%s: ReleaseExpired = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestCommand_NotFoundIsErrNotFound(t *testing.T) {
	t.Parallel()
	c, _ := sweepServer(t, http.StatusNotFound, `{}`)
	_, err := c.Command(context.Background(), 77)
	if !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if _, ok := errors.AsType[*client.HTTPStatusError](err); !ok {
		t.Fatalf("err = %v does not wrap the HTTPStatusError", err)
	}
}

func TestArr_ReleaseCarriesScoreAndHash(t *testing.T) {
	t.Parallel()
	c, _ := sweepServer(t, http.StatusOK,
		`[{"guid":"g","title":"Show.S01E02.MULTi","customFormatScore":-120,"infoHash":"ABC","size":9}]`)
	rels, err := c.EpisodeReleases(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 || rels[0].CustomFormatScore != -120 || rels[0].InfoHash != "ABC" {
		t.Fatalf("releases = %+v", rels)
	}
}

func TestArr_FileScores(t *testing.T) {
	t.Parallel()
	const reply = `[{"id":1,"customFormatScore":40},{"id":2,"customFormatScore":0},{"id":3}]`
	want := map[int]int{1: 40, 2: 0}
	c, calls := sweepServer(t, http.StatusOK, reply)
	got, err := c.EpisodeFileScores(t.Context(), 42)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("episode scores = %v, %v; want %v", got, err, want)
	}
	wantCall(t, *calls, sweepCall{http.MethodGet, "/sonarr/api/v3/episodefile", "seriesId=42", ""})
	c, calls = sweepServer(t, http.StatusOK, reply)
	got, err = c.MovieFileScores(t.Context(), 5)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("movie scores = %v, %v; want %v", got, err, want)
	}
	wantCall(t, *calls, sweepCall{http.MethodGet, "/sonarr/api/v3/moviefile", "movieId=5", ""})
	c, _ = sweepServer(t, http.StatusInternalServerError, "")
	if _, err = c.EpisodeFileScores(t.Context(), 42); err == nil {
		t.Fatal("a failed lookup returned no error")
	}
}
