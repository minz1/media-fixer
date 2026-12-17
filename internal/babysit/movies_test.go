package babysit_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/babysit"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

func newFakeRadarrServer(t *testing.T, grabbedBody *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			_ = json.NewEncoder(w).Encode([]client.Movie{
				{ID: 10, Title: "Dune", HasFile: false, Monitored: true},
				{ID: 11, Title: "Arrival", HasFile: true, Monitored: true},
				{ID: 12, Title: "Ignored", HasFile: false, Monitored: false},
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
					"outputPath":            "/downloads/Dune",
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/manualimport":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"path": "/downloads/Dune/sample.mkv", "size": 1000, "movieId": 10},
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
			_ = json.NewDecoder(r.Body).Decode(grabbedBody)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRadarr_ListShowProposeFindGrab(t *testing.T) {
	t.Parallel()
	var grabbedBody map[string]any
	radarrSrv := newFakeRadarrServer(t, &grabbedBody)
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/series" {
			_ = json.NewEncoder(w).Encode([]client.Series{})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(sonarrSrv.Close)

	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	svc := &babysit.Service{
		DB:     database,
		Sonarr: client.NewArr(sonarrSrv.URL, "k"),
		Radarr: client.NewArr(radarrSrv.URL, "k"),
		State: func() (stuckqueue.Result, bool, bool) {
			return stuckqueue.Result{
				Apps: []stuckqueue.AppResult{{
					App: stuckqueue.AppRadarr,
					Items: []stuckqueue.Item{{
						App:        stuckqueue.AppRadarr,
						DownloadID: "DL-DUNE",
						Title:      "Dune.2021.1080p",
						Records:    []client.QueueEntry{{MovieID: 10, DownloadID: "DL-DUNE"}},
					}},
				}},
			}, true, false
		},
		Now: time.Now,
	}

	list, err := svc.List(t.Context())
	if err != nil || len(list.Movies) != 1 || list.Movies[0].Title != "Dune" || list.Movies[0].QueueItems != 1 {
		t.Fatalf("list.Movies = %+v (err=%v), want [Dune with QueueItems=1]", list.Movies, err)
	}
	sh, err := svc.ShowMovie(t.Context(), 10)
	if err != nil || sh.Movie == nil || sh.Movie.Title != "Dune" || len(sh.Live) != 1 {
		t.Fatalf("ShowMovie = %+v (err=%v), want Dune with 1 live stuck download", sh, err)
	}
	prop, err := svc.ProposeMovieImport(t.Context(), 10, "DL-DUNE")
	if err != nil || !prop.Importable() || len(prop.Rows) != 2 {
		t.Fatalf("ProposeMovieImport = %+v (err=%v), want 2 rows", prop, err)
	}
	if prop.Rows[0].Skip == "" || prop.Rows[0].Ticked || !prop.Rows[1].Ticked || prop.Rows[1].Rel != "Dune.2021.mkv" {
		t.Errorf("proposal rows = %+v, want sample skipped and Dune.2021.mkv ticked", prop.Rows)
	}
	found, err := svc.FindMovieReleases(t.Context(), 10)
	if err != nil || len(found.Releases) != 1 || found.Releases[0].GUID != "g-dune-1" {
		t.Fatalf("FindMovieReleases = %+v (err=%v)", found, err)
	}
	notice, err := svc.GrabMovie(t.Context(), 10, babysit.GrabRequest{
		GUID: "g-dune-1", IndexerID: 3, Title: "Dune.2021.2160p",
	})
	if err != nil || !strings.Contains(notice, "Radarr") || grabbedBody["guid"] != "g-dune-1" {
		t.Fatalf("GrabMovie = %q (err=%v) body=%+v", notice, err, grabbedBody)
	}
}
