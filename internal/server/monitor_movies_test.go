package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/babysit"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

func TestMonitorMovies_Routes(t *testing.T) {
	t.Parallel()
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			_ = json.NewEncoder(w).Encode([]client.Movie{
				{ID: 10, Title: "Dune", HasFile: false, Monitored: true},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie/10":
			_ = json.NewEncoder(w).Encode(client.Movie{ID: 10, Title: "Dune", HasFile: false, Monitored: true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/queue":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"totalRecords": 1,
				"records": []map[string]any{{
					"id":                    1,
					"movieId":               10,
					"title":                 "Dune.2021.1080p",
					"downloadId":            "DL-DUNE",
					"status":                "completed",
					"trackedDownloadState":  "importBlocked",
					"trackedDownloadStatus": "warning",
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/manualimport":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"path": "/downloads/Dune/Dune.2021.mkv", "size": 5000000, "movieId": 10},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/release":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"guid":      "g-dune-1",
				"indexerId": 3,
				"title":     "Dune.2021.2160p",
				"size":      10000000,
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/release":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(radarrSrv.Close)

	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/series" {
			_ = json.NewEncoder(w).Encode([]client.Series{})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(sonarrSrv.Close)

	srv, database := newTestServer(t)
	srv.SetBabysit(&babysit.Service{
		DB:     database,
		Sonarr: client.NewArr(sonarrSrv.URL, "k"),
		Radarr: client.NewArr(radarrSrv.URL, "k"),
		State:  func() (stuckqueue.Result, bool, bool) { return stuckqueue.Result{}, false, false },
		Now:    time.Now,
	})

	rec := do(t, srv, http.MethodGet, "/media/monitoring/movies/10", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Dune") ||
		!strings.Contains(rec.Body.String(), "/media/monitoring/movies/10/import/propose") {
		t.Fatalf("GET movie page = %d: %s", rec.Code, rec.Body.String())
	}

	prop := do(t, srv, http.MethodPost, "/media/monitoring/movies/10/import/propose",
		url.Values{"download_id": {"DL-DUNE"}})
	if prop.Code != http.StatusOK || !strings.Contains(prop.Body.String(), "Dune.2021.mkv") {
		t.Fatalf("POST propose = %d: %s", prop.Code, prop.Body.String())
	}

	rels := do(t, srv, http.MethodPost, "/media/monitoring/movies/10/releases", url.Values{})
	if rels.Code != http.StatusOK || !strings.Contains(rels.Body.String(), "Dune.2021.2160p") {
		t.Fatalf("POST releases = %d: %s", rels.Code, rels.Body.String())
	}

	grab := do(t, srv, http.MethodPost, "/media/monitoring/movies/10/grab",
		url.Values{"guid": {"g-dune-1"}, "indexer_id": {"3"}, "title": {"Dune.2021.2160p"}})
	if grab.Code != http.StatusOK || !strings.Contains(grab.Body.String(), "Grabbed.") {
		t.Fatalf("POST grab = %d: %s", grab.Code, grab.Body.String())
	}
}
