package server_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/livecheck"
	"github.com/minz1/mendarr/internal/server"
	"github.com/minz1/mendarr/internal/sweep/sweepstate"
)

func TestStatusTone(t *testing.T) {
	t.Parallel()
	for in, want := range map[db.IncidentStatus]string{
		db.StatusOpen: "yellow", db.StatusInvestigating: "blue", db.StatusAgentFixed: "green",
		db.StatusManualTestNeeded: "orange", db.StatusResolved: "gray", db.StatusReopened: "red",
		db.StatusBlocked: "red", db.StatusVerifying: "purple", "unknown": "gray",
		lifecycle.AwaitingDownload: "purple", lifecycle.ExecutingPlan: "blue", lifecycle.None: "gray",
	} {
		if got := server.StatusTone(in); got != want {
			t.Errorf("StatusTone(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckTone(t *testing.T) {
	t.Parallel()
	for in, want := range map[livecheck.Status]string{
		livecheck.StatusOK: "green", livecheck.StatusDegraded: "yellow", livecheck.StatusFail: "red",
		livecheck.StatusMissing: "red", livecheck.StatusUnconfigured: "orange", livecheck.StatusSkipped: "gray",
		"other": "gray",
	} {
		if got := server.CheckTone(in); got != want {
			t.Errorf("CheckTone(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConfidenceTone(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"high": "green", "Medium": "yellow", "low": "red", "": "gray"} {
		if got := server.ConfidenceTone(in); got != want {
			t.Errorf("ConfidenceTone(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSweepMeta_Tones(t *testing.T) {
	t.Parallel()
	for in, want := range map[sweepstate.RunStatus]string{
		"done": "green", "running": "blue", "failed": "red", "refused": "red",
		"paused": "yellow", "interrupted": "yellow", "crashed": "yellow", "other": "gray",
	} {
		if got := server.SweepMeta(in).Tone; got != want {
			t.Errorf("SweepMeta(%q).Tone = %q, want %q", in, got, want)
		}
	}
}

var pillRe = regexp.MustCompile(`<span\b[^>]*\btext-xs font-medium\b`)

func TestBadges_OneStyle(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("templates/dashboard.html")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, def := range []string{`{{define "status_dot"}}`, `{{define "chip"}}`} {
		if !strings.Contains(src, def) {
			t.Fatalf("missing %s", def)
		}
	}
	if n := strings.Count(src, "rounded-full"); n != 0 {
		t.Errorf("%d rounded-full in dashboard.html", n)
	}
	if strings.Contains(src, `class="badge`) {
		t.Error("legacy pill .badge class still used in dashboard.html")
	}
	for _, m := range pillRe.FindAllString(src, -1) {
		t.Errorf("pill utilities on a span: %s", m)
	}
	css, err := os.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(css), "9999px"); n > 1 {
		t.Errorf("app.css has %d 9999px rules; only .tab-count may use pill radius", n)
	}
}
