package server_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
	"github.com/minz1/mendarr/internal/livecheck"
	"github.com/minz1/mendarr/internal/stuckqueue"
)

type mixedHealth struct{ stubHealth }

func (*mixedHealth) Snapshot() livecheck.HealthSnapshot {
	services := []livecheck.ServiceHealth{
		{Name: "sonarr", Label: "Sonarr", Status: livecheck.ServiceOK},
		{Name: "bazarr", Label: "Bazarr", Status: livecheck.ServiceOffline},
		{Name: "loki", Label: "Loki", Status: livecheck.ServiceUnconfigured},
	}
	snap := (&stubHealth{}).Snapshot()
	snap.Services = services
	snap.Degraded = []livecheck.DegradedService{
		{Name: "bazarr", Label: "Bazarr", Status: livecheck.ServiceOffline, Detail: "connection refused"},
	}
	return snap
}

func TestIndex_HealthCardCountsConfiguredServices(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t)
	srv.SetHealthMonitor(&mixedHealth{})
	mustContain(t, getBody(srv, "/media/"),
		`id="health-card"`, `href="/media/health"`, "1/2 healthy", "Bazarr offline")
}

func TestIndex_WorkbenchControlsAndAudioRow(t *testing.T) {
	t.Parallel()
	srv, database := newTestServer(t)
	inc := newManualTestNeededIncidentWhat(t, database, agent.WhatAudio)
	body := getBody(srv, "/media/")
	mustContain(t, body,
		`data-group="flat"`, `data-group="show"`, `id="incident-sort"`, `data-filter-what="audio"`,
		`data-row-id="`+inc.ID+`"`, `data-what="audio"`, `data-show="The Boys"`,
		`data-show-key="the boys"`, ">AUDIO<")
}

func TestIndex_KeepsOpenIncidentOlderThanSettledPage(t *testing.T) {
	t.Parallel()
	srv, database := newTestServer(t)
	openInc := newManualTestNeededIncidentWhat(t, database, agent.WhatAudio)
	for i := range 55 {
		inc := &db.Incident{
			Status: db.StatusResolved, Source: "discord", What: agent.WhatCantPlay,
			Title: fmt.Sprintf("Settled Show S01E%02d", i+1),
		}
		lifecycletest.Incident(t, database, inc)
	}
	body := getBody(srv, "/media/")
	mustContain(t, body, `data-row-id="`+openInc.ID+`"`, `data-what="audio"`)
}

func TestIncident_ShowsServicesDegradedAtReport(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		degraded string
		shown    bool
	}{
		"offline service": {
			`[{"name":"bazarr","label":"Bazarr","status":"offline","detail":"connection <refused>"}]`, true,
		},
		"all healthy": {`[]`, false},
		"wrong shape": {`{"bazarr":1}`, false},
		"null entry":  {`[null]`, false},
		"ok entry":    {`[{"name":"bazarr","label":"Bazarr","status":"ok"}]`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, database := newTestServer(t)
			inc := newManualTestNeededIncident(t, database)
			h := db.IncidentHealth{IncidentID: inc.ID, Degraded: []byte(tc.degraded)}
			if err := database.SetIncidentHealth(t.Context(), h); err != nil {
				t.Fatal(err)
			}
			body := getBody(srv, "/media/incidents/"+inc.ID)
			mustContain(t, body, "The Boys", "</html>")
			if got := strings.Contains(body, `id="incident-health"`); got != tc.shown {
				t.Fatalf("strip shown = %v, want %v:\n%s", got, tc.shown, body)
			}
			if tc.shown {
				mustContain(t, body, "Bazarr offline", "connection &lt;refused&gt;", "status-red")
			}
		})
	}
}

func TestIncident_WithoutHealthRecordHasNoStrip(t *testing.T) {
	t.Parallel()
	srv, database := newTestServer(t)
	inc := newManualTestNeededIncident(t, database)
	if strings.Contains(getBody(srv, "/media/incidents/"+inc.ID), `id="incident-health"`) {
		t.Error("strip shown for an incident with no health record")
	}
}

func TestMaintenance_OverviewHasNoNumberBoxes(t *testing.T) {
	t.Parallel()
	env := newMaintenanceTestServer(t)
	body := do(t, env.srv, http.MethodGet, "/media/maintenance", nil).Body.String()
	mustContain(t, body, `id="maint"`, `data-view="overview"`)
	cards := strings.Split(body, `class="view-overview"`)[1:]
	if len(cards) == 0 {
		t.Fatal("no overview on the maintenance page")
	}
	for _, card := range cards {
		overview, settings, ok := strings.Cut(card, `class="view-settings"`)
		if !ok {
			t.Fatalf("overview without settings:\n%s", card)
		}
		if strings.Contains(overview, `type="number"`) {
			t.Errorf("number box in the overview:\n%s", overview)
		}
		if !strings.Contains(settings, `type="number"`) {
			t.Errorf("settings without a number box:\n%s", settings)
		}
	}
}

func TestMaintenance_AtomicStuckTogglePreservesConcurrentDryRun(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	sq := closedStuckQueue(database)
	t.Cleanup(sq.Wait)
	srv.SetStuckQueue(sq)

	// Another tab enables DryRun while Enabled is still false.
	set := stuckqueue.DefaultSettings()
	set.Enabled = false
	set.DryRun = true
	if err := stuckqueue.SaveSettings(t.Context(), database, set); err != nil {
		t.Fatal(err)
	}

	// Overview switch submits only toggle_field=enabled&toggle_value=1.
	rec := do(t, srv, http.MethodPost, "/media/maintenance/stuck-queue/settings", url.Values{
		"toggle_field": {"enabled"},
		"toggle_value": {"1"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	got, err := stuckqueue.LoadSettings(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || !got.DryRun {
		t.Fatalf("after atomic enabled toggle: Enabled=%v DryRun=%v, want both true", got.Enabled, got.DryRun)
	}

	// Stale full-form Settings save with mismatched settings_fp is refused.
	conflict := do(t, srv, http.MethodPost, "/media/maintenance/stuck-queue/settings", url.Values{
		"settings_fp":            {"stale-fp"},
		"interval_minutes":       {"15"},
		"min_age_hours":          {"2"},
		"import_timeout_minutes": {"30"},
	})
	mustContain(t, conflict.Body.String(), "Settings changed in another tab")
	after, err := stuckqueue.LoadSettings(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	if !after.DryRun || !after.Enabled {
		t.Fatalf("stale save overwrote settings: %+v", after)
	}
}

func TestTimersSettings_ValidationErrorMarksUnsavedAndConflictRejected(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)

	bad := do(t, srv, http.MethodPost, "/media/maintenance/incident-timers/settings", url.Values{
		"stall_minutes": {"not-a-number"},
	})
	if bad.Code != http.StatusOK {
		t.Fatalf("status = %d", bad.Code)
	}
	mustContain(t, bad.Body.String(), `data-unsaved="1"`)

	t0 := incident.DefaultTimers()
	t0.StallMinutes = 75
	if err := incident.SaveTimers(t.Context(), database, t0); err != nil {
		t.Fatal(err)
	}
	conflict := do(t, srv, http.MethodPost, "/media/maintenance/incident-timers/settings", url.Values{
		"settings_fp":   {"stale-fp"},
		"stall_minutes": {"60"},
	})
	body := conflict.Body.String()
	mustContain(t, body, "Settings changed in another tab", "data-save-bar")
	got, err := incident.LoadTimers(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	if got.StallMinutes != 75 {
		t.Fatalf("StallMinutes = %d, want 75", got.StallMinutes)
	}
}
