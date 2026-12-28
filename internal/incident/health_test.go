package incident_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/livecheck"
)

type fakeHealth struct {
	mu        sync.Mutex
	snap      livecheck.HealthSnapshot
	fresh     *livecheck.HealthSnapshot
	refreshes int
}

func (f *fakeHealth) Snapshot() livecheck.HealthSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap
}

func (f *fakeHealth) Refresh(context.Context) (livecheck.HealthSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshes++
	if f.fresh != nil {
		f.snap = *f.fresh
	}
	return f.snap, nil
}

func (f *fakeHealth) set(s livecheck.HealthSnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap = s
}

type statuses = map[string]livecheck.ServiceStatus

func healthOf(overrides statuses) livecheck.HealthSnapshot {
	snap := livecheck.HealthSnapshot{CheckedAt: time.Now()}
	for name, label := range map[string]string{
		livecheck.ServiceJellyfin: "Jellyfin", livecheck.ServiceSonarr: "Sonarr", livecheck.ServiceRadarr: "Radarr",
		livecheck.ServiceBazarr: "Bazarr", livecheck.ServiceDecypharr: "Decypharr",
	} {
		status := livecheck.ServiceOK
		if s, ok := overrides[name]; ok {
			status = s
		}
		snap.Services = append(snap.Services, livecheck.ServiceHealth{Name: name, Label: label, Status: status})
		if status == livecheck.ServiceOffline || status == livecheck.ServiceDegraded {
			snap.Degraded = append(snap.Degraded, livecheck.DegradedService{
				Name: name, Label: label, Status: status, Detail: name + " refused",
			})
		}
	}
	return snap
}

type countingAgent struct {
	*escalationAgent

	runs atomic.Int32
}

func (a *countingAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	a.runs.Add(1)
	return gatedExit(ctx, gate, confident(), nil, nil)
}

type healthEnv struct {
	*lcEnv

	ag     *countingAgent
	health *fakeHealth
}

func newHealthEnv(t *testing.T, snap livecheck.HealthSnapshot) *healthEnv {
	t.Helper()
	ag := &countingAgent{escalationAgent: newEscalationAgent()}
	env := &healthEnv{lcEnv: newLifecycleEnv(t, ag), ag: ag, health: &fakeHealth{snap: snap}}
	env.svc.SetHealthProvider(env.health)
	return env
}

func (e *healthEnv) handle(t *testing.T, what, title string, media *db.MediaInfo) *db.Incident {
	t.Helper()
	inc, err := e.svc.Handle(t.Context(), &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "u-alice", What: what, Title: title, Media: media,
	})
	if err != nil {
		t.Fatal(err)
	}
	return inc
}

func (e *healthEnv) settle(t *testing.T, id string) lifecycle.Snapshot {
	t.Helper()
	var got lifecycle.Snapshot
	eventually(t, "the run to settle", func() bool {
		got = e.snap(t, id)
		return (got.Status == lifecycle.ManualTestNeeded || got.Status == lifecycle.AgentFixed) &&
			!e.svc.RunningForTest(id)
	})
	return got
}

func (e *healthEnv) finding(t *testing.T, id string) string {
	t.Helper()
	inc, err := e.db.GetIncident(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	result, ok := agent.ParseDiagnosticResult(inc.Finding)
	if !ok {
		return ""
	}
	return result.RootCause
}

func TestHealth_OfflineArrHoldsMissingMediaWithoutTheAgent(t *testing.T) {
	t.Parallel()
	tv := &db.MediaInfo{MediaType: db.MediaTV}
	env := newHealthEnv(t, healthOf(statuses{livecheck.ServiceSonarr: livecheck.ServiceOffline}))
	inc := env.handle(t, agent.WhatMissingMedia, "No Episodes", tv)

	snap := env.settle(t, inc.ID)
	if snap.Status != lifecycle.ManualTestNeeded || snap.Reason != lifecycle.ReasonNeedsOwner {
		t.Errorf("status = %s/%s", snap.Status, snap.Reason)
	}
	if n := env.ag.runs.Load(); n != 0 {
		t.Errorf("the agent ran %d times", n)
	}
	want := "Sonarr is currently offline — the missing media search cannot run until Sonarr recovers."
	if got := env.finding(t, inc.ID); got != want {
		t.Errorf("finding = %q", got)
	}
	env.svc.FlushOutboxForTest(t.Context(), time.Now())
	eventually(t, "the owner card", func() bool {
		env.notif.mu.Lock()
		defer env.notif.mu.Unlock()
		for _, c := range env.notif.owner {
			if strings.Contains(c.Plain(), want) {
				return true
			}
		}
		return false
	})
}

func TestHealth_RerunAfterRecoveryRunsTheAgentAndClearsStaleHealth(t *testing.T) {
	t.Parallel()
	tv := &db.MediaInfo{MediaType: db.MediaTV}
	env := newHealthEnv(t, healthOf(statuses{livecheck.ServiceSonarr: livecheck.ServiceOffline}))
	inc := env.handle(t, agent.WhatMissingMedia, "Recovered", tv)
	held := env.settle(t, inc.ID)

	recoveredAt := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	fresh := healthOf(nil)
	fresh.CheckedAt = recoveredAt
	env.health.set(fresh)
	ev := lifecycle.Event{Kind: lifecycle.OwnerRerun, Version: held.Version, HasVersion: true}
	if _, err := env.svc.ApplyForTest(t.Context(), inc.ID, ev); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the rerun", func() bool {
		return env.ag.runs.Load() == 1 && env.snap(t, inc.ID).Status == lifecycle.AgentFixed
	})
	row, err := env.db.GetIncidentHealth(t.Context(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(row.Degraded) != "[]" || !row.CapturedAt.Equal(recoveredAt) {
		t.Errorf("health after recovery = %s at %v, want [] at %v", row.Degraded, row.CapturedAt, recoveredAt)
	}
}

func TestHealth_StaleOfflineReadingIsConfirmedBeforeHolding(t *testing.T) {
	t.Parallel()
	tv := &db.MediaInfo{MediaType: db.MediaTV}
	env := newHealthEnv(t, healthOf(statuses{livecheck.ServiceSonarr: livecheck.ServiceOffline}))
	fresh := healthOf(nil)
	env.health.fresh = &fresh
	inc := env.handle(t, agent.WhatMissingMedia, "Blip", tv)

	if got := env.settle(t, inc.ID); got.Status != lifecycle.AgentFixed || env.ag.runs.Load() != 1 {
		t.Errorf("status = %s, runs = %d", got.Status, env.ag.runs.Load())
	}
}

func TestHealth_DependencyRules(t *testing.T) {
	t.Parallel()
	const (
		off  = livecheck.ServiceOffline
		none = livecheck.ServiceUnconfigured
	)
	sonarr, radarr, bazarr := livecheck.ServiceSonarr, livecheck.ServiceRadarr, livecheck.ServiceBazarr
	jellyfin, decypharr := livecheck.ServiceJellyfin, livecheck.ServiceDecypharr
	tv := &db.MediaInfo{MediaType: db.MediaTV}
	movie := &db.MediaInfo{MediaType: db.MediaMovie}
	for name, tc := range map[string]struct {
		what  string
		media *db.MediaInfo
		down  statuses
		held  string
	}{
		"offline jellyfin never blocks":  {agent.WhatSubtitles, nil, statuses{jellyfin: off}, ""},
		"offline decypharr never blocks": {agent.WhatAudio, tv, statuses{decypharr: off}, ""},
		"offline jellyfin, cant play":    {agent.WhatCantPlay, nil, statuses{jellyfin: off, decypharr: off}, ""},
		"offline bazarr still allows refresh": {
			agent.WhatSubtitles, nil, statuses{bazarr: off}, "",
		},
		"offline arr still allows audio inspection": {
			agent.WhatAudio, movie, statuses{radarr: off}, "",
		},
		"tv missing media needs sonarr": {agent.WhatMissingMedia, tv, statuses{sonarr: off}, "Sonarr is"},
		"tv ignores radarr":             {agent.WhatMissingMedia, tv, statuses{radarr: off}, ""},
		"movie missing media needs radarr": {
			agent.WhatMissingMedia, movie, statuses{radarr: off}, "Radarr is",
		},
		"unknown media, one arr left": {agent.WhatMissingMedia, nil, statuses{sonarr: off}, ""},
		"unknown media, both down": {
			agent.WhatMissingMedia, nil, statuses{sonarr: off, radarr: off}, "Sonarr and Radarr are",
		},
		"only configured arr down": {
			agent.WhatMissingMedia, nil, statuses{sonarr: off, radarr: none}, "Sonarr is",
		},
		"no arr configured": {agent.WhatMissingMedia, nil, statuses{sonarr: none, radarr: none}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newHealthEnv(t, healthOf(tc.down))
			inc := env.handle(t, tc.what, "Rule "+name, tc.media)
			env.settle(t, inc.ID)

			wantRuns := int32(1)
			if tc.held != "" {
				wantRuns = 0
			}
			if got := env.ag.runs.Load(); got != wantRuns {
				t.Errorf("agent runs = %d, want %d", got, wantRuns)
			}
			if tc.held != "" && !strings.HasPrefix(env.finding(t, inc.ID), tc.held) {
				t.Errorf("finding = %q, want prefix %q", env.finding(t, inc.ID), tc.held)
			}
		})
	}
}

func TestHealth_IntakeRecordsOnlyDegradedServices(t *testing.T) {
	t.Parallel()
	env := newHealthEnv(t, healthOf(nil))
	healthy := env.handle(t, agent.WhatCantPlay, "Healthy", nil)
	if _, err := env.db.GetIncidentHealth(t.Context(), healthy.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("healthy intake wrote a health row: %v", err)
	}
	env.settle(t, healthy.ID)

	env.health.set(healthOf(statuses{livecheck.ServiceJellyfin: livecheck.ServiceOffline}))
	sick := env.handle(t, agent.WhatCantPlay, "Sick", nil)
	row, err := env.db.GetIncidentHealth(t.Context(), sick.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"name":"jellyfin","label":"Jellyfin","status":"offline","detail":"jellyfin refused"}]`
	if string(row.Degraded) != want || row.CapturedAt.IsZero() {
		t.Errorf("row = %s at %v", row.Degraded, row.CapturedAt)
	}
}

func TestHealth_DuplicateReportKeepsTheIntakeReading(t *testing.T) {
	t.Parallel()
	tv := &db.MediaInfo{MediaType: db.MediaTV}
	env := newHealthEnv(t, healthOf(statuses{livecheck.ServiceSonarr: livecheck.ServiceOffline}))
	first := env.handle(t, agent.WhatMissingMedia, "Twice", tv)
	env.settle(t, first.ID)

	env.health.set(healthOf(statuses{livecheck.ServiceRadarr: livecheck.ServiceOffline}))
	second := env.handle(t, agent.WhatMissingMedia, "Twice", tv)
	if second.ID != first.ID {
		t.Fatalf("reports did not collapse: %s %s", first.ID, second.ID)
	}
	row, err := env.db.GetIncidentHealth(t.Context(), first.ID)
	if err != nil || !strings.Contains(string(row.Degraded), "sonarr") {
		t.Errorf("row = %+v, %v", row, err)
	}
}

type promptLog struct {
	mu     sync.Mutex
	bodies []string
}

func (p *promptLog) first() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.bodies) == 0 {
		return ""
	}
	return p.bodies[0]
}

func newPromptEnv(t *testing.T, health *fakeHealth) (*incident.Service, *agent.Agent, *db.DB, *promptLog) {
	t.Helper()
	log := &promptLog{}
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		log.mu.Lock()
		log.bodies = append(log.bodies, string(body))
		log.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(diagOnlyTurn2JSON))
	}))
	t.Cleanup(llm.Close)
	database, err := db.Open(filepath.Join(t.TempDir(), "prompt.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	cfg := openai.DefaultConfig("k")
	cfg.BaseURL = llm.URL
	jrnl := journal.New(database)
	discard := slog.New(slog.DiscardHandler)
	ag := agent.New(openai.NewClientWithConfig(cfg), "m", &agent.Dispatcher{}, database, jrnl, discard)
	svc := incident.NewService(t.Context(), database, jrnl, ag, nil, nil, &captureNotifier{}, discard)
	t.Cleanup(func() { stopService(t, svc) })
	svc.SetHealthProvider(health)
	return svc, ag, database, log
}

func TestHealth_PromptCarriesTheIntakeReading(t *testing.T) {
	t.Parallel()
	health := &fakeHealth{snap: healthOf(statuses{livecheck.ServiceJellyfin: livecheck.ServiceOffline})}
	svc, ag, database, log := newPromptEnv(t, health)

	inc, err := svc.Handle(t.Context(), &incident.Report{
		Source: "discord", ReportedBy: "alice", What: agent.WhatCantPlay, Title: "Down",
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the first model call", func() bool { return log.first() != "" })
	eventually(t, "the run to end", func() bool { return !svc.RunningForTest(inc.ID) })
	for _, want := range []string{
		"[Service Health at Intake]", "jellyfin: offline (jellyfin refused)", "restart_jellyfin",
	} {
		if !strings.Contains(log.first(), want) {
			t.Errorf("first prompt lacks %q", want)
		}
	}
	fresh, err := database.GetIncident(t.Context(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	seed := ag.BuildSummarySeed(t.Context(), fresh, "earlier findings")
	if !strings.Contains(seed[len(seed)-1].Content, "[Service Health at Intake]") {
		t.Errorf("a resumed run lacks the health note: %s", seed[len(seed)-1].Content)
	}
}

func TestHealth_PromptSaysNothingWhenAllWasHealthy(t *testing.T) {
	t.Parallel()
	svc, _, _, log := newPromptEnv(t, &fakeHealth{snap: healthOf(nil)})

	inc, err := svc.Handle(t.Context(), &incident.Report{
		Source: "discord", ReportedBy: "alice", What: agent.WhatCantPlay, Title: "Fine",
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the first model call", func() bool { return log.first() != "" })
	eventually(t, "the run to end", func() bool { return !svc.RunningForTest(inc.ID) })
	if strings.Contains(log.first(), "Service Health") {
		t.Errorf("healthy intake put a health note in the prompt")
	}
}
