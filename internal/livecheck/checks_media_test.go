package livecheck_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/livecheck"
)

func jsonStub(t *testing.T, routes map[string]string, writes *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		body, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func radarrStub(t *testing.T, releases string, writes *atomic.Int32) *agent.Dispatcher {
	t.Helper()
	routes := map[string]string{
		"GET /api/v3/movie":         `[{"id":7,"title":"Arrival"}]`,
		"GET /api/v3/moviefile":     `[{"id":1,"movieId":7,"path":"/data/a.mkv","size":1}]`,
		"GET /api/v3/history/movie": `[]`,
	}
	if releases != "" {
		routes["GET /api/v3/release"] = releases
	}
	return &agent.Dispatcher{Radarr: client.NewArr(jsonStub(t, routes, writes).URL, "k")}
}

func runCheck(t *testing.T, disp *agent.Dispatcher, tool string, fx livecheck.Fixtures) livecheck.Result {
	t.Helper()
	return findCheck(t, tool)(t.Context(), disp, &fx, livecheck.Options{AllowWrite: true})
}

func TestCheckCompareReleases(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		releases string
		want     livecheck.Status
		detail   string
	}{
		"offers":        {`[{"title":"Arrival.2016","indexer":"x"}]`, livecheck.StatusOK, "1 candidate"},
		"no offers":     {`[]`, livecheck.StatusDegraded, "no releases"},
		"search failed": {"", livecheck.StatusFail, "release search failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var writes atomic.Int32
			got := runCheck(t, radarrStub(t, tc.releases, &writes), "compare_releases",
				livecheck.Fixtures{MovieTitle: "Arrival", SeriesTitle: "Korra"})
			if got.Status != tc.want || !strings.Contains(got.Detail+got.Error, tc.detail) {
				t.Errorf("%s: detail %q error %q, want %s %q", got.Status, got.Detail, got.Error, tc.want, tc.detail)
			}
			if writes.Load() != 0 {
				t.Errorf("compare_releases wrote %d times", writes.Load())
			}
		})
	}
}

func TestCheckCompareReleases_NoFixture(t *testing.T) {
	t.Parallel()
	got := runCheck(t, &agent.Dispatcher{}, "compare_releases", livecheck.Fixtures{})
	if got.Status != livecheck.StatusDegraded || !strings.Contains(got.Detail, "no fixture") {
		t.Errorf("%s %q", got.Status, got.Detail)
	}
}

func TestCheckRefreshItem(t *testing.T) {
	t.Parallel()
	var writes atomic.Int32
	srv := jsonStub(t, map[string]string{
		"GET /Items":                  `{"Items":[{"Id":"e1","Type":"Episode"}]}`,
		"POST /Items/e1/Refresh":      `{}`,
		"GET /Users":                  `[{"Id":"u1","Name":"admin"}]`,
		"POST /Items/e1/PlaybackInfo": `{"MediaSources":[{"Path":"/data/a.mkv"}]}`,
	}, &writes)
	disp := &agent.Dispatcher{Jellyfin: client.NewJellyfin(srv.URL, "k")}

	got := runCheck(t, disp, "jellyfin_refresh_item", livecheck.Fixtures{JellyfinPlaybackItemID: "e1"})
	if got.Status != livecheck.StatusOK || writes.Load() == 0 {
		t.Errorf("%s: detail %q error %q, writes %d", got.Status, got.Detail, got.Error, writes.Load())
	}

	missing := runCheck(t, disp, "jellyfin_refresh_item", livecheck.Fixtures{})
	if missing.Status != livecheck.StatusDegraded || !strings.Contains(missing.Detail, "no fixture") {
		t.Errorf("%s %q", missing.Status, missing.Detail)
	}

	unverifiedSrv := jsonStub(t, map[string]string{
		"POST /Items/e1/Refresh": `{}`,
	}, &writes)
	unverifiedDisp := &agent.Dispatcher{Jellyfin: client.NewJellyfin(unverifiedSrv.URL, "k")}
	unverified := runCheck(t, unverifiedDisp, "jellyfin_refresh_item", livecheck.Fixtures{JellyfinPlaybackItemID: "e1"})
	if unverified.Status != livecheck.StatusDegraded || !strings.Contains(unverified.Detail, "not verified") {
		t.Errorf("unverified refresh = %s %q, want degraded", unverified.Status, unverified.Detail)
	}
}

func TestCheckCompareReleases_SonarrDiscoversActualEpisode(t *testing.T) {
	t.Parallel()
	var writes atomic.Int32
	srv := jsonStub(t, map[string]string{
		"GET /api/v3/series":         `[{"id":9,"title":"Korra"}]`,
		"GET /api/v3/episode":        `[{"id":55,"seasonNumber":2,"episodeNumber":5,"hasFile":true,"episodeFileId":3}]`,
		"GET /api/v3/episodefile":    `[{"id":3,"seasonNumber":2,"path":"/data/s2e5.mkv","size":1}]`,
		"GET /api/v3/history/series": `[]`,
		"GET /api/v3/release":        `[{"title":"Korra.S02E05","indexer":"x"}]`,
	}, &writes)
	disp := &agent.Dispatcher{Sonarr: client.NewArr(srv.URL, "k")}
	got := runCheck(t, disp, "compare_releases",
		livecheck.Fixtures{MovieTitle: "IgnoredWithoutRadarr", SeriesTitle: "Korra"})
	if got.Status != livecheck.StatusOK || !strings.Contains(got.Detail, "1 candidate") {
		t.Errorf("got = %s detail=%q err=%q, want ok", got.Status, got.Detail, got.Error)
	}
}
