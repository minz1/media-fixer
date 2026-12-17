package babysit_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/babysit"
	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

func newFakeDiscordRadarr(t *testing.T, imported, grabbed *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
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
				{"path": "/downloads/Dune/Dune.2021.mkv", "size": 5000000000, "movieId": 10},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/command":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/command":
			_ = json.NewDecoder(r.Body).Decode(imported)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/release":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"guid":      "g-dune-1",
				"indexerId": 3,
				"indexer":   "Zilean",
				"title":     "Dune.2021.2160p",
				"size":      10000000000,
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/release":
			_ = json.NewDecoder(r.Body).Decode(grabbed)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDiscordButtons_ProposeImportAndFindGrab_Radarr(t *testing.T) {
	t.Parallel()
	var grabbed, imported map[string]any
	radarrSrv := newFakeDiscordRadarr(t, &imported, &grabbed)

	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	radarr := client.NewArr(radarrSrv.URL, "k")
	runner := &stuckqueue.Runner{
		Radarr: radarr, DB: database, Now: time.Now, Log: slog.New(slog.DiscardHandler),
	}
	sch := stuckqueue.NewScheduler(t.Context(), runner, database)
	svc := &babysit.Service{DB: database, Radarr: radarr, State: sch.State, Now: time.Now}
	sch.SetDiscordHelper(babysit.NewDiscordHelper(svc, sch))

	d := stuckqueue.Download{
		App: stuckqueue.AppRadarr, DownloadID: "DL-DUNE", Title: "Dune.2021.1080p",
		Records: []client.QueueEntry{{ID: 1, MovieID: 10, DownloadID: "DL-DUNE"}},
	}
	fp := d.TargetsFP()
	_ = runner.Run(t.Context(), stuckqueue.Settings{Enabled: true})

	h := sch.CardHandler()
	prep, err := h(context.Background(), card.Action{
		Kind: "sq", Verb: "propose", Args: []string{"r", "DL-DUNE", fp},
	})
	if err != nil || !strings.Contains(prep.Line, "Dune.2021.mkv") || len(prep.Confirm) != 1 {
		t.Fatalf("propose = %+v (err=%v), want summary + 1 confirm button", prep, err)
	}
	confirmAct, err := card.Decode(prep.Confirm[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	impRes, err := h(context.Background(), confirmAct)
	if err != nil || !strings.Contains(impRes.Line, "Import started") || imported["name"] != "ManualImport" {
		t.Fatalf("confirm import = %+v (err=%v), imported=%+v", impRes, err, imported)
	}

	grabPrep, err := h(context.Background(), card.Action{
		Kind: "sq", Verb: "findgrab", Args: []string{"r", "DL-DUNE", fp},
	})
	if err != nil || !strings.Contains(grabPrep.Line, "Dune.2021.2160p") || len(grabPrep.Confirm) != 1 {
		t.Fatalf("findgrab = %+v (err=%v), want release summary + 1 confirm button", grabPrep, err)
	}
	grabAct, err := card.Decode(grabPrep.Confirm[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	grabRes, err := h(context.Background(), grabAct)
	if err != nil || !strings.Contains(grabRes.Line, "Grabbed.") || grabbed["guid"] != "g-dune-1" {
		t.Fatalf("confirm grab = %+v (err=%v), grabbed=%+v", grabRes, err, grabbed)
	}
}
