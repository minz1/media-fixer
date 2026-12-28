package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/livecheck"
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
		`data-row-id="`+inc.ID+`"`, `data-what="audio"`, `data-show="The Boys"`, ">AUDIO<")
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
