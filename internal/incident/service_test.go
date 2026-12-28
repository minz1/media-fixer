package incident_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"
	_ "modernc.org/sqlite" // register SQLite driver for the raw-backdate test helper

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/operation"
)

type captureNotifier struct {
	msgs       []string
	cards      []card.Card
	users      []card.Card
	ownerFails int
	userErr    error
}

func (c *captureNotifier) NotifyOwner(_ context.Context, msg card.Card) error {
	if c.ownerFails > 0 {
		c.ownerFails--
		return errors.New("discord down")
	}
	c.msgs = append(c.msgs, msg.Plain())
	c.cards = append(c.cards, msg)
	return nil
}

func (c *captureNotifier) NotifyUser(_ context.Context, _ string, msg card.Card) error {
	if c.userErr != nil {
		return c.userErr
	}
	c.msgs = append(c.msgs, msg.Plain())
	c.users = append(c.users, msg)
	return nil
}

func newTestService(t *testing.T) (*incident.Service, *db.DB, *captureNotifier) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	notif := &captureNotifier{}
	// agent is nil — tests must not trigger the agent goroutine, so all
	// incidents are created with a nil agent and the goroutine exits early.
	svc := incident.NewService(context.Background(), database, nil, nil, nil, nil, notif, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })
	return svc, database, notif
}

func TestHandle_CreatesIncident(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	rep := &incident.Report{
		Source: "seerr", ReportedBy: "alice",
		What: "cant_play", Title: "Breaking Bad",
	}
	inc, err := svc.Handle(ctx, rep)
	if err != nil {
		t.Fatal(err)
	}
	if inc.ID == "" {
		t.Fatal("expected ID")
	}

	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Source != "seerr" {
		t.Errorf("source: %q", got.Source)
	}
	if got.Status != db.StatusOpen {
		t.Errorf("status: %q", got.Status)
	}
}

func TestHandle_DeduplicatesByTitle(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	rep := &incident.Report{Source: "seerr", ReportedBy: "alice", What: "cant_play", Title: "Sopranos"}

	inc1, err := svc.Handle(ctx, rep)
	if err != nil {
		t.Fatal(err)
	}

	rep.ReportedBy = "bob"
	inc2, err := svc.Handle(ctx, rep)
	if err != nil {
		t.Fatal(err)
	}

	if inc1.ID != inc2.ID {
		t.Errorf("expected dedup: got %q and %q", inc1.ID, inc2.ID)
	}

	reporters, err := database.ListReporters(ctx, inc1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reporters) != 2 {
		t.Errorf("reporters: got %d want 2", len(reporters))
	}
}

const systemicThresholdTitles = 5

func TestHandle_SystemicLock(t *testing.T) {
	t.Parallel()
	svc, database, notif := newTestService(t)
	ctx := context.Background()

	// Create 5 open incidents to hit the threshold.
	titles := []string{"A", "B", "C", "D", "E"}
	if len(titles) != systemicThresholdTitles {
		t.Fatalf("test setup: expected %d titles", systemicThresholdTitles)
	}
	for _, title := range titles {
		if _, err := svc.Handle(ctx, &incident.Report{
			Source: "seerr", ReportedBy: "x",
			What: "cant_play", Title: title,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// The 6th should be locked.
	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "x",
		What: "cant_play", Title: "F",
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.AutonomousLocked {
		t.Error("expected autonomous_locked for 6th incident")
	}
	if got.Status != db.StatusBlocked {
		t.Errorf("expected status blocked for systemic-locked incident, got %q", got.Status)
	}
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 1 {
		t.Fatalf("owner cards = %d, want 1 systemic lock card", len(notif.cards))
	}
	c := notif.cards[0]
	if c.Tone != card.Alert || c.Path != "/incidents/"+inc.ID || !slices.Equal(c.Verbs, []string{"unlock", "resolve"}) {
		t.Errorf("systemic card tone %v path %q verbs %v", c.Tone, c.Path, c.Verbs)
	}
}

func TestHandle_SystemicLockAlertsOncePerEpisode(t *testing.T) {
	t.Parallel()
	svc, database, notif := newTestService(t)
	ctx := context.Background()
	report := func(title string) *db.Incident {
		t.Helper()
		inc, err := svc.Handle(ctx, &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}

	first := report("A")
	for _, title := range []string{"B", "C", "D", "E", "F", "G", "H"} {
		report(title)
	}
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 1 {
		t.Fatalf("owner cards after 8 titles = %d, want 1 lock alert", len(notif.cards))
	}

	lifecycletest.MoveTo(t, database, first.ID, db.StatusResolved)
	report("I")
	report("J")
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 2 {
		t.Fatalf("owner cards after the lock ended and started again = %d, want 2", len(notif.cards))
	}
}

func TestHandle_SystemicLockEndsWhenActiveCountDrops(t *testing.T) {
	t.Parallel()
	svc, database, notif := newTestService(t)
	ctx := context.Background()
	report := func(title string) *db.Incident {
		t.Helper()
		inc, err := svc.Handle(ctx, &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}
	a, b := report("A"), report("B")
	for _, title := range []string{"C", "D", "E", "F"} {
		report(title)
	}
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 1 {
		t.Fatalf("owner cards = %d, want 1 lock alert", len(notif.cards))
	}
	svc.EndLockEpisodeForTest(ctx)
	report("X")
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 1 {
		t.Fatalf("owner cards after a tick with 5 still active = %d, want 1", len(notif.cards))
	}
	for _, id := range []string{a.ID, b.ID} {
		lifecycletest.MoveTo(t, database, id, db.StatusResolved)
	}
	svc.EndLockEpisodeForTest(ctx)
	for _, id := range []string{a.ID, b.ID} {
		lifecycletest.MoveTo(t, database, id, db.StatusReopened)
	}
	report("G")
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 2 {
		t.Fatalf("owner cards after the count dropped under the lock and rose again = %d, want 2", len(notif.cards))
	}
}

func TestE5_LockAlertClearsOnLeavingActive(t *testing.T) {
	t.Parallel()
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	report := func(title string) *db.Incident {
		t.Helper()
		inc, err := svc.Handle(ctx, &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}
	first := report("A")
	for _, title := range []string{"B", "C", "D", "E", "F"} {
		report(title)
	}
	if svc.LockAlertAtForTest() == 0 {
		t.Fatal("the lock alert never fired for six open incidents")
	}
	if _, err := svc.ApplyForTest(ctx, first.ID, lifecycle.Event{Kind: lifecycle.OwnerResolve}); err != nil {
		t.Fatal(err)
	}
	if svc.LockAlertAtForTest() != 0 {
		t.Fatal("resolving an active incident did not clear the lock alert without a tick")
	}
}

func TestE5_ActiveToActiveDoesNotClear(t *testing.T) {
	t.Parallel()
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	report := func(title string) *db.Incident {
		t.Helper()
		inc, err := svc.Handle(ctx, &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}
	first := report("A")
	for _, title := range []string{"B", "C", "D", "E", "F"} {
		report(title)
	}
	if svc.LockAlertAtForTest() == 0 {
		t.Fatal("the lock alert never fired for six open incidents")
	}
	claim := lifecycle.Event{Kind: lifecycle.RunClaimed, Gen: first.Generation}
	if _, err := svc.ApplyForTest(ctx, first.ID, claim); err != nil {
		t.Fatal(err)
	}
	if svc.LockAlertAtForTest() == 0 {
		t.Fatal("an active-to-active transition cleared the lock alert")
	}
}

func TestHandle_SystemicLockRetriesFailedAlert(t *testing.T) {
	t.Parallel()
	svc, _, notif := newTestService(t)
	ctx := context.Background()
	notif.ownerFails = 1
	for _, title := range []string{"A", "B", "C", "D", "E", "F", "G"} {
		rep := &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: title}
		if _, err := svc.Handle(ctx, rep); err != nil {
			t.Fatal(err)
		}
	}
	svc.FlushOutboxForTest(ctx, time.Now())
	svc.FlushOutboxForTest(ctx, time.Now().Add(2*time.Minute))
	if len(notif.cards) != 1 {
		t.Fatalf("owner cards = %d, want 1 (the outbox retried the failed alert)", len(notif.cards))
	}
}

func TestF9_SystemicAlertClaimReleasedOnFailedCommit(t *testing.T) {
	t.Parallel()
	e := newLifecycleEnv(t, nil)
	ctx := context.Background()
	report := func(title string) error {
		_, err := e.svc.Handle(ctx, &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: title})
		return err
	}
	for _, title := range []string{"A", "B", "C", "D", "E"} {
		if err := report(title); err != nil {
			t.Fatal(err)
		}
	}
	e.exec(t, `CREATE TRIGGER refuse_alert BEFORE INSERT ON notify_outbox WHEN NEW.target = 'owner'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	if err := report("F"); err == nil {
		t.Fatal("the refused alert row did not fail the report")
	}
	e.exec(t, `DROP TRIGGER refuse_alert`)
	if err := report("G"); err != nil {
		t.Fatal(err)
	}
	e.svc.FlushOutboxForTest(ctx, time.Now())
	if n := len(e.notif.owner); n != 1 {
		t.Fatalf("owner cards = %d, want 1: the rolled-back alert still held the claim", n)
	}
}

func TestHandle_SystemicLockRealertsAfterConfiguredGap(t *testing.T) {
	t.Parallel()
	svc, database, notif := newTestService(t)
	saveTimers(t, database, func(tm *incident.Timers) { tm.LockAlertGapMinutes = 60 })
	ctx := context.Background()
	report := func(title string) {
		t.Helper()
		rep := &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: title}
		if _, err := svc.Handle(ctx, rep); err != nil {
			t.Fatal(err)
		}
	}
	for _, title := range []string{"A", "B", "C", "D", "E", "F", "G"} {
		report(title)
	}
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 1 {
		t.Fatalf("owner cards = %d, want 1", len(notif.cards))
	}
	if !strings.Contains(notif.msgs[0], "for the next hour") {
		t.Errorf("lock alert %q does not name the configured gap", notif.msgs[0])
	}
	svc.SetUnitForTest(time.Nanosecond)
	report("H")
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 2 {
		t.Fatalf("owner cards after the configured gap = %d, want 2", len(notif.cards))
	}
}

func TestUnlock(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "x", What: "cant_play", Title: "Locked Show",
	})
	if err != nil {
		t.Fatal(err)
	}
	lifecycletest.Lock(t, database, inc.ID, true)

	if unlockErr := svc.Unlock(ctx, inc.ID, incident.Version{}); unlockErr != nil {
		t.Fatal(unlockErr)
	}
	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AutonomousLocked {
		t.Error("expected incident to be unlocked")
	}
}

func TestRerunClearsLock(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "x", What: "cant_play", Title: "Blocked Show",
	})
	if err != nil {
		t.Fatal(err)
	}
	lifecycletest.Lock(t, database, inc.ID, true)

	// Rerun is a deliberate human override — it must clear the lock.
	if rerunErr := rerunCurrent(ctx, svc, inc.ID); rerunErr != nil {
		t.Fatal(rerunErr)
	}
	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AutonomousLocked {
		t.Error("rerun should clear the autonomous lock")
	}
	if got.Status != db.StatusReopened {
		t.Errorf("status after rerun: %q", got.Status)
	}
}

func TestResolveAndRerun(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice",
		What: "cant_play", Title: "Deadwood",
	})
	if err != nil {
		t.Fatal(err)
	}

	if resolveErr := svc.Resolve(ctx, inc.ID, incident.Version{}); resolveErr != nil {
		t.Fatal(resolveErr)
	}

	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.StatusResolved {
		t.Errorf("status after resolve: %q", got.Status)
	}

	// Rerun with nil agent just marks it reopened (agent goroutine exits immediately).
	if rerunErr := rerunCurrent(ctx, svc, inc.ID); rerunErr != nil {
		t.Fatal(rerunErr)
	}
	got, err = database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.StatusReopened {
		t.Errorf("status after rerun: %q", got.Status)
	}
}

// TestStatusTransitions_NotifyLiveSubscribers is the regression test for a
// gap found by manually driving the live dashboard end to end (not by any
// unit test): Resolve/Rerun/Unlock/escalateToOwner/markFixedAndNotify all
// mutate status one layer above Agent.Run, which is the only place that used
// to notify the event log's subscribers (via recordRunFinished) — so a
// status change made through any of these methods was durably written but
// never made an open SSE connection re-render, and an already-terminal
// incident's stream never closed. Confirmed live: resolving an incident
// while its dashboard page was open left the page showing "investigating"
// until manually reloaded. Each of Service's own status-mutating methods
// must append a status_changed event (see recordStatusChanged) so
// journal.Subscribe's channel actually fires.
func TestStatusTransitions_NotifyLiveSubscribers(t *testing.T) {
	t.Parallel()
	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	jrnl := journal.New(database)
	notif := &captureNotifier{}
	discard := slog.New(slog.DiscardHandler)
	svc := incident.NewService(context.Background(), database, jrnl, nil, nil, nil, notif, discard)
	t.Cleanup(func() { stopService(t, svc) })
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", What: "cant_play", Title: "Deadwood",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sequential, not subtests: each check drives the same incident through
	// its next state, and the point is exercising one shared subscriber
	// channel across all three calls, the same as one open SSE connection
	// would see them.
	ch, unsubscribe := jrnl.Subscribe(inc.ID)
	defer unsubscribe()

	if resolveErr := svc.Resolve(ctx, inc.ID, incident.Version{}); resolveErr != nil {
		t.Fatal(resolveErr)
	}
	waitForStatusChanged(t, ch, "Resolve")

	if rerunErr := rerunCurrent(ctx, svc, inc.ID); rerunErr != nil {
		t.Fatal(rerunErr)
	}
	waitForStatusChanged(t, ch, "Rerun")

	if unlockErr := svc.Unlock(ctx, inc.ID, incident.Version{}); !errors.Is(unlockErr, lifecycle.ErrNotLocked) {
		t.Fatalf("unlock of an unlocked incident: %v", unlockErr)
	}
}

// waitForStatusChanged fails the test if no status_changed event arrives on
// ch within notifyWaitTimeout.
func waitForStatusChanged(t *testing.T, ch <-chan *db.Event, after string) {
	t.Helper()
	for {
		select {
		case e := <-ch:
			if e.Kind == string(journal.KindOwnerRerun) {
				continue
			}
			if e.Kind != string(journal.KindStatusChanged) {
				t.Errorf("after %s: got event kind %q, want %q", after, e.Kind, journal.KindStatusChanged)
			}
			return
		case <-time.After(notifyWaitTimeout):
			t.Fatalf("after %s: timed out waiting for a status_changed event: the live page would never update", after)
		}
	}
}

// blockingAgent's Run blocks until its context is cancelled, then returns
// that cancellation as its error — for proving runManager actually cancels
// the context it hands to Agent.Run, through the real Service→runManager→
// Agent.Run path rather than by inspecting runManager's internals directly.
type blockingAgent struct {
	started chan struct{}
	done    chan error
}

func newBlockingAgent() *blockingAgent {
	return &blockingAgent{started: make(chan struct{}, 1), done: make(chan error, 1)}
}

func (a *blockingAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	a.started <- struct{}{}
	<-ctx.Done()
	select {
	case a.done <- ctx.Err():
	default:
	}
	return gatedExit(ctx, gate, nil, nil, ctx.Err())
}

func (a *blockingAgent) VerifyResolved(_ context.Context, _, _ string, _ *agent.FixSignature) bool {
	return false
}
func (a *blockingAgent) ScanRunning(_ context.Context) bool { return false }

func (a *blockingAgent) BuildSummarySeed(
	_ context.Context, _ *db.Incident, _ string,
) []openai.ChatCompletionMessage {
	return nil
}

func (a *blockingAgent) PlanEscalation(_ context.Context, _ *agent.DiagnosticResult, _ string) (any, error) {
	return map[string]any{}, nil
}

func (a *blockingAgent) CheckPendingOutcome(
	_ context.Context, _ *db.PendingOutcome,
) (*agent.PendingOutcomeObservation, error) {
	return &agent.PendingOutcomeObservation{}, nil
}

func TestShutdown_CancelsInFlightRun(t *testing.T) {
	t.Parallel()
	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	fakeAgent := newBlockingAgent()
	notif := newSyncNotifier()
	svc := incident.NewService(base, database, nil, fakeAgent, nil, nil, notif, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })

	if _, handleErr := svc.Handle(context.Background(), &incident.Report{
		Source: "discord", ReportedBy: "alice", What: "cant_play", Title: "Halt and Catch Fire",
	}); handleErr != nil {
		t.Fatal(handleErr)
	}

	select {
	case <-fakeAgent.started:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for the run to start")
	}

	cancelBase()

	select {
	case runErr := <-fakeAgent.done:
		if !errors.Is(runErr, context.Canceled) {
			t.Errorf("Run's context error = %v, want context.Canceled", runErr)
		}
	case <-time.After(notifyWaitTimeout):
		t.Fatal("run was not cancelled by shutting down the base context")
	}
}

func TestSetAutonomousPaused(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	paused, _ := database.IsAutonomousPaused(ctx)
	if paused {
		t.Error("should start unpaused")
	}

	if err := svc.SetAutonomousPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	paused, _ = database.IsAutonomousPaused(ctx)
	if !paused {
		t.Error("should be paused")
	}

	if err := svc.SetAutonomousPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	paused, _ = database.IsAutonomousPaused(ctx)
	if paused {
		t.Error("should be unpaused again")
	}
}

// sequencedAgent is a fake AgentRunner whose first Run call simulates a fix that
// needs verification (so the service enters runVerification and blocks there) and
// whose second+ call resolves immediately. It lets a test drive two overlapping
// background runs deterministically instead of relying on sleeps.
type sequencedAgent struct {
	calls               atomic.Int32
	verifyResolvedCalls atomic.Int32
	runCalls            chan int32
}

func newSequencedAgent() *sequencedAgent {
	return &sequencedAgent{runCalls: make(chan int32, 4)}
}

func (a *sequencedAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	n := a.calls.Add(1)
	a.runCalls <- n
	if n == 1 {
		// First run: defers to verification with a long delay. Only cancellation
		// (from a superseding run) should end this wait within the test's timeout.
		return gatedExit(ctx, gate, &agent.DiagnosticResult{
			RootCause: "test", Confidence: "high",
			PrimaryAction: "run-a", PrimaryReason: "test",
			VerifyAfterSeconds: 30,
		}, nil, nil)
	}
	// Second+ run: resolves immediately, no verification needed.
	return gatedExit(ctx, gate, &agent.DiagnosticResult{
		RootCause: "test", Confidence: "high",
		PrimaryAction: "run-b", PrimaryReason: "test",
	}, nil, nil)
}

func (a *sequencedAgent) VerifyResolved(_ context.Context, _, _ string, _ *agent.FixSignature) bool {
	a.verifyResolvedCalls.Add(1)
	return false
}

func (a *sequencedAgent) ScanRunning(_ context.Context) bool { return false }

func (a *sequencedAgent) BuildSummarySeed(
	_ context.Context, _ *db.Incident, _ string,
) []openai.ChatCompletionMessage {
	return nil
}

func (a *sequencedAgent) PlanEscalation(_ context.Context, _ *agent.DiagnosticResult, _ string) (any, error) {
	return map[string]any{}, nil
}

func (a *sequencedAgent) CheckPendingOutcome(
	_ context.Context, _ *db.PendingOutcome,
) (*agent.PendingOutcomeObservation, error) {
	return &agent.PendingOutcomeObservation{}, nil
}

// syncNotifier is a Notifier safe for concurrent use (captureNotifier is not),
// needed once a test drives genuinely overlapping goroutines. userMsgs additionally
// lets a test block until a reporter DM arrives instead of polling.
type syncNotifier struct {
	mu       sync.Mutex
	msgs     []string
	userMsgs chan string
}

func newSyncNotifier() *syncNotifier {
	return &syncNotifier{userMsgs: make(chan string, 8)}
}

func (n *syncNotifier) NotifyOwner(_ context.Context, msg card.Card) error {
	n.mu.Lock()
	n.msgs = append(n.msgs, msg.Plain())
	n.mu.Unlock()
	return nil
}

func (n *syncNotifier) NotifyUser(_ context.Context, _ string, msg card.Card) error {
	n.mu.Lock()
	n.msgs = append(n.msgs, msg.Plain())
	n.mu.Unlock()
	n.userMsgs <- msg.Plain()
	return nil
}

const notifyWaitTimeout = 2 * time.Second
const loadedWaitTimeout = 30 * time.Second

// TestRerun_SupersedesInFlightRun_NotifiesReporterExactlyOnce reproduces the
// reported bug directly: rerunning an incident while its first run is still in
// (simulated) verification must cancel that stale run rather than let it race a
// second run to completion. Before the runManager/TransitionStatus fix, both runs
// could independently conclude "fixed" and each DM the reporter once — the
// duplicate "fixed automatically" message. This asserts exactly one DM arrives and
// that the superseded run never got far enough to call VerifyResolved.
func TestRerun_SupersedesInFlightRun_NotifiesReporterExactlyOnce(t *testing.T) {
	t.Parallel()

	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	fakeAgent := newSequencedAgent()
	notif := newSyncNotifier()
	svc := incident.NewService(
		context.Background(), database, nil, fakeAgent, nil, nil, notif, slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() { stopService(t, svc) })
	startOutbox(t, svc)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "cant_play", Title: "Darker Than Black",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for run A to start (Handle launched it in the background).
	select {
	case n := <-fakeAgent.runCalls:
		if n != 1 {
			t.Fatalf("expected first run call, got call #%d", n)
		}
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for run A to start")
	}

	// Rerun must supersede (cancel) run A and launch run B.
	if rerunErr := rerunCurrent(ctx, svc, inc.ID); rerunErr != nil {
		t.Fatal(rerunErr)
	}

	select {
	case n := <-fakeAgent.runCalls:
		if n != 2 {
			t.Fatalf("expected second run call, got call #%d", n)
		}
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for run B to start")
	}

	select {
	case note := <-notif.userMsgs:
		if !strings.HasPrefix(note, "🔁 Taking another look") {
			t.Errorf("first DM = %q, want the rerun note", note)
		}
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for the rerun note")
	}

	// Exactly one "fixed" DM should reach the reporter, from run B.
	var dm string
	select {
	case dm = <-notif.userMsgs:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for the fixed-notification DM")
	}
	if !strings.Contains(dm, "fixed automatically") {
		t.Errorf("unexpected DM: %q", dm)
	}

	// No second DM should ever arrive — this is the exact bug reported.
	select {
	case second := <-notif.userMsgs:
		t.Fatalf("received a second reporter DM (duplicate notification): %q", second)
	case <-time.After(300 * time.Millisecond):
	}

	// Run A must have been cancelled before its verification loop ever checked
	// VerifyResolved — proves supersession, not a lucky race on the DB gate alone.
	if calls := fakeAgent.verifyResolvedCalls.Load(); calls != 0 {
		t.Errorf("VerifyResolved called %d times; run A should have exited via ctx.Done() first", calls)
	}

	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.StatusAgentFixed {
		t.Errorf("final status: got %q want %q", got.Status, db.StatusAgentFixed)
	}
}

// alwaysFixedAgent is a minimal fake AgentRunner whose Run call always resolves
// immediately (no approval, no verification needed).
type alwaysFixedAgent struct {
	runCalls chan struct{}
}

func newAlwaysFixedAgent() *alwaysFixedAgent {
	return &alwaysFixedAgent{runCalls: make(chan struct{}, 4)}
}

func (a *alwaysFixedAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	a.runCalls <- struct{}{}
	return gatedExit(ctx, gate, &agent.DiagnosticResult{
		RootCause: "test", Confidence: "high",
		PrimaryAction: "test-action", PrimaryReason: "test",
	}, nil, nil)
}

func (a *alwaysFixedAgent) VerifyResolved(_ context.Context, _, _ string, _ *agent.FixSignature) bool {
	return true
}
func (a *alwaysFixedAgent) ScanRunning(_ context.Context) bool { return false }

func (a *alwaysFixedAgent) BuildSummarySeed(
	_ context.Context, _ *db.Incident, _ string,
) []openai.ChatCompletionMessage {
	return nil
}

func (a *alwaysFixedAgent) PlanEscalation(_ context.Context, _ *agent.DiagnosticResult, _ string) (any, error) {
	return map[string]any{}, nil
}

func (a *alwaysFixedAgent) CheckPendingOutcome(
	_ context.Context, _ *db.PendingOutcome,
) (*agent.PendingOutcomeObservation, error) {
	return &agent.PendingOutcomeObservation{}, nil
}

func startOutbox(t *testing.T, svc *incident.Service) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Outbox().Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func waitForUserMsg(t *testing.T, n *syncNotifier) string {
	return waitForUserMsgWithin(t, n, notifyWaitTimeout)
}

func waitForUserMsgWithin(t *testing.T, n *syncNotifier, timeout time.Duration) string {
	t.Helper()
	select {
	case msg := <-n.userMsgs:
		return msg
	case <-time.After(timeout):
		t.Fatal("timed out waiting for reporter DM")
		return ""
	}
}

// TestRerun_OfTerminalIncident_ActuallyRunsAgain is the regression test for the
// "Re-investigate does nothing" bug: rerunning an incident that already reached
// a terminal status (agent_fixed) must still produce a second, visible run.
// Before the fix, neither Reopen nor Reinvestigate reset status to something
// Agent.Run's own transition gate would accept from a terminal state, so the
// second run executed but could never transition the incident — no status
// change, no second notification, nothing visible on the dashboard.
func TestRerun_OfTerminalIncident_ActuallyRunsAgain(t *testing.T) {
	t.Parallel()

	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	fakeAgent := newAlwaysFixedAgent()
	notif := newSyncNotifier()
	svc := incident.NewService(
		context.Background(), database, nil, fakeAgent, nil, nil, notif, slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() { stopService(t, svc) })
	startOutbox(t, svc)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "cant_play", Title: "House",
	})
	if err != nil {
		t.Fatal(err)
	}

	// First run resolves and fixes the incident.
	if dm := waitForUserMsgWithin(t, notif, loadedWaitTimeout); !strings.Contains(dm, "fixed automatically") {
		t.Fatalf("unexpected first DM: %q", dm)
	}
	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.StatusAgentFixed {
		t.Fatalf("status after first run: got %q want %q", got.Status, db.StatusAgentFixed)
	}

	// Re-run diagnosis on the now-terminal incident.
	if rerunErr := rerunCurrent(ctx, svc, inc.ID); rerunErr != nil {
		t.Fatal(rerunErr)
	}

	// The second run must actually execute and reach the same terminal status
	// again — proof the rerun was not silently swallowed.
	if dm := waitForUserMsgWithin(t, notif, loadedWaitTimeout); !strings.Contains(dm, "fixed automatically") {
		t.Fatalf("unexpected second DM: %q", dm)
	}
	got, err = database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.StatusAgentFixed {
		t.Fatalf("status after rerun: got %q want %q", got.Status, db.StatusAgentFixed)
	}
	// Both DMs were sent after their respective Run() calls returned, so by now
	// both sends into the buffered runCalls channel have already landed.
	if n := len(fakeAgent.runCalls); n != 2 {
		t.Fatalf("expected exactly 2 Run calls, channel holds %d", n)
	}
}

type concurrencyTrackingAgent struct {
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	entered     chan struct{}
	release     chan struct{}
	runCalls    chan struct{}
}

func newConcurrencyTrackingAgent() *concurrencyTrackingAgent {
	return &concurrencyTrackingAgent{
		entered:  make(chan struct{}, 8),
		release:  make(chan struct{}, 8),
		runCalls: make(chan struct{}, 8),
	}
}

func (a *concurrencyTrackingAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	n := a.inFlight.Add(1)
	for {
		cur := a.maxInFlight.Load()
		if n <= cur || a.maxInFlight.CompareAndSwap(cur, n) {
			break
		}
	}
	a.entered <- struct{}{}
	select {
	case <-a.release:
	case <-ctx.Done():
	}
	a.inFlight.Add(-1)
	a.runCalls <- struct{}{}
	return gatedExit(ctx, gate, &agent.DiagnosticResult{
		RootCause: "test", Confidence: "high",
		PrimaryAction: "test-action", PrimaryReason: "test",
	}, nil, nil)
}

func (a *concurrencyTrackingAgent) VerifyResolved(_ context.Context, _, _ string, _ *agent.FixSignature) bool {
	return true
}
func (a *concurrencyTrackingAgent) ScanRunning(_ context.Context) bool { return false }

func (a *concurrencyTrackingAgent) BuildSummarySeed(
	_ context.Context, _ *db.Incident, _ string,
) []openai.ChatCompletionMessage {
	return nil
}

func (a *concurrencyTrackingAgent) PlanEscalation(_ context.Context, _ *agent.DiagnosticResult, _ string) (any, error) {
	return map[string]any{}, nil
}

func (a *concurrencyTrackingAgent) CheckPendingOutcome(
	_ context.Context, _ *db.PendingOutcome,
) (*agent.PendingOutcomeObservation, error) {
	return &agent.PendingOutcomeObservation{}, nil
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(notifyWaitTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestConcurrentIncidents_DiagnosticRunsAreSerialized(t *testing.T) {
	t.Parallel()
	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	fakeAgent := newConcurrencyTrackingAgent()
	notif := newSyncNotifier()
	svc := incident.NewService(
		context.Background(), database, nil, fakeAgent, nil, nil, notif, slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() { stopService(t, svc) })
	ctx := context.Background()

	reportShow := func(i int) {
		t.Helper()
		if _, handleErr := svc.Handle(ctx, &incident.Report{
			Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
			What: "cant_play", Title: fmt.Sprintf("Show %d", i),
		}); handleErr != nil {
			t.Fatal(handleErr)
		}
	}

	const numIncidents = 3
	reportShow(0)
	waitSignal(t, fakeAgent.entered, "first Run to enter")
	for i := 1; i < numIncidents; i++ {
		reportShow(i)
	}
	select {
	case <-fakeAgent.entered:
		t.Fatal("second Run entered while first Run was held")
	case <-time.After(15 * time.Millisecond):
	}
	fakeAgent.release <- struct{}{}
	waitSignal(t, fakeAgent.runCalls, "first Run to finish")
	for range numIncidents - 1 {
		waitSignal(t, fakeAgent.entered, "next Run to enter")
		fakeAgent.release <- struct{}{}
		waitSignal(t, fakeAgent.runCalls, "next Run to finish")
	}

	if maxObserved := fakeAgent.maxInFlight.Load(); maxObserved != 1 {
		t.Errorf("expected at most 1 concurrent Run call, observed %d", maxObserved)
	}
}

func TestActionAlreadyTried(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "x", What: "cant_play", Title: "T",
	})
	if err != nil {
		t.Fatal(err)
	}

	if svc.ActionAlreadyTriedForTest(ctx, inc.ID, "clear_jellyfin_cache") {
		t.Error("expected no prior action on a fresh incident")
	}

	if logErr := database.LogAction(ctx, &db.ActionLog{
		IncidentID: inc.ID, Action: "clear_jellyfin_cache", TriggeredBy: "agent", Status: db.ActionApplied,
	}); logErr != nil {
		t.Fatal(logErr)
	}

	if !svc.ActionAlreadyTriedForTest(ctx, inc.ID, "clear_jellyfin_cache") {
		t.Error("expected the logged action to be detected as already tried")
	}
	if svc.ActionAlreadyTriedForTest(ctx, inc.ID, "restart_jellyfin") {
		t.Error("a different action should not be flagged as already tried")
	}
}

// TestReviewRiskReason is the unit-level regression test for the Phase 4
// trigger conditions: a diagnosis the model itself never flags
// requires_approval for must still be flagged for control review when its
// confidence is low, or when it repeats an action already applied on this
// incident — the two conditions that, before this, were never checked at
// all, leaving the control reviewer permanently unreachable in production.
func TestReviewRiskReason(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "x", What: "cant_play", Title: "T",
	})
	if err != nil {
		t.Fatal(err)
	}

	fresh := &agent.DiagnosticResult{Confidence: "high", PrimaryAction: "clear_jellyfin_cache"}
	if got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 1, fresh); got != "" {
		t.Errorf("expected no risk reason for a fresh, confident diagnosis; got %q", got)
	}

	low := &agent.DiagnosticResult{Confidence: "low", PrimaryAction: "clear_jellyfin_cache"}
	if got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 1, low); got == "" {
		t.Error("expected a risk reason for a low-confidence diagnosis")
	}

	if logErr := database.LogAction(ctx, &db.ActionLog{
		IncidentID: inc.ID, Action: "clear_jellyfin_cache", TriggeredBy: "agent", Status: db.ActionApplied,
	}); logErr != nil {
		t.Fatal(logErr)
	}
	repeat := &agent.DiagnosticResult{Confidence: "high", PrimaryAction: "clear_jellyfin_cache"}
	if got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 1, repeat); got == "" {
		t.Error("expected a risk reason for repeating an already-applied action")
	}
}

func TestF37_OwnerRerunSearchIsNotAlreadyTried(t *testing.T) {
	t.Parallel()
	_, database, _ := newTestService(t)
	ctx := context.Background()
	svc := incident.NewService(ctx, database, journal.New(database), nil, nil, nil, &captureNotifier{},
		slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })
	inc, err := svc.Handle(ctx, &incident.Report{Source: "seerr", ReportedBy: "x", What: "cant_play", Title: "T"})
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"media_type": "tv", "title": "T", "season": float64(1), "episode": float64(2)}
	if err = journal.New(database).LogActionGen(ctx, &db.ActionLog{
		IncidentID: inc.ID, Action: agent.ToolArrSearchMissing, Params: params, TriggeredBy: "agent",
		Status: db.ActionApplied,
	}, false, 3, ""); err != nil {
		t.Fatal(err)
	}
	rerun, err := journal.OwnerRerunEvent(inc.ID, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err = database.AppendEvents(ctx, rerun); err != nil {
		t.Fatal(err)
	}
	search := &agent.DiagnosticResult{Confidence: "high", PrimaryAction: agent.ToolArrSearchMissing}
	if got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 4, search); got != "" {
		t.Errorf("owner rerun run: risk reason %q, want none", got)
	}
	if got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 5, search); got == "" {
		t.Error("later run: want the already-applied risk reason")
	}
	restart := &agent.DiagnosticResult{Confidence: "high", PrimaryAction: "restart_jellyfin"}
	if err = database.LogAction(ctx, &db.ActionLog{
		IncidentID: inc.ID, Action: "restart_jellyfin", TriggeredBy: "agent", Status: db.ActionApplied,
	}); err != nil {
		t.Fatal(err)
	}
	if got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 4, restart); got == "" {
		t.Error("owner rerun run: a repeated restart still wants review")
	}
}

// TestReviewRiskReason_LadderClimbing is the regression test for the gap
// exact-repeat detection can't catch: each rung of a ladder-climb is a NEW
// action (clear cache, then scan, then restart), so actionAlreadyTried never
// fires even though the pattern is exactly what the systemPrompt says not to
// do. Two distinct already-applied actions must be enough to force review of
// a third, confident, never-before-tried action.
func TestReviewRiskReason_LadderClimbing(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "x", What: "cant_play", Title: "Doctor Who",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Only one distinct action applied so far: a fresh, confident, different
	// third action should NOT trigger review on the ladder-climbing rule yet.
	if logErr := database.LogAction(ctx, &db.ActionLog{
		IncidentID: inc.ID, Action: "clear_jellyfin_cache", TriggeredBy: "agent", Status: db.ActionApplied,
	}); logErr != nil {
		t.Fatal(logErr)
	}
	second := &agent.DiagnosticResult{Confidence: "high", PrimaryAction: "jellyfin_library_scan"}
	if got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 1, second); got != "" {
		t.Errorf("expected no risk reason with only 1 distinct prior action, got %q", got)
	}

	// Two distinct actions applied: a third, fresh, confident, never-tried
	// action must now trigger review even though it isn't itself a repeat.
	if logErr := database.LogAction(ctx, &db.ActionLog{
		IncidentID: inc.ID, Action: "jellyfin_library_scan", TriggeredBy: "agent", Status: db.ActionApplied,
	}); logErr != nil {
		t.Fatal(logErr)
	}
	third := &agent.DiagnosticResult{Confidence: "high", PrimaryAction: "restart_jellyfin"}
	got := svc.ReviewRiskReasonForTest(ctx, inc.ID, 1, third)
	if got == "" {
		t.Error("expected a risk reason once 2+ distinct actions have already been tried")
	}
	if !strings.Contains(got, "2 different actions") {
		t.Errorf("expected the reason to name the count, got %q", got)
	}

	if n := svc.DistinctAppliedActionCountForTest(ctx, inc.ID); n != 2 {
		t.Errorf("distinct applied action count: got %d want 2", n)
	}
}

func TestControlProposal(t *testing.T) {
	t.Parallel()

	approval := &agent.DiagnosticResult{
		RequiresApproval: true, EscalateAction: "manual_investigation",
		Outcome: agent.DiagnosisOutcome{Kind: agent.DiagnosisManual},
	}
	if got := incident.ControlProposalForTest(approval, "", ""); !strings.Contains(got, "escalate") {
		t.Errorf("expected an escalation-flavored proposal, got %q", got)
	}

	autonomous := &agent.DiagnosticResult{
		PrimaryAction: "clear_jellyfin_cache", RootCause: "stale metadata",
	}
	got := incident.ControlProposalForTest(
		autonomous, `"clear_jellyfin_cache" was already applied`,
		"\nActions already applied on this incident (none resolved it): jellyfin_library_scan",
	)
	if !strings.Contains(got, "clear_jellyfin_cache") || !strings.Contains(got, "already applied") {
		t.Errorf("expected the proposal to name the action and the risk reason, got %q", got)
	}
	if !strings.Contains(got, "jellyfin_library_scan") {
		t.Errorf("expected the proposal to include the action history, got %q", got)
	}
}

// fakeControlLLMServer serves the /chat/completions shape go-openai expects,
// with the review verdict baked into the message content.
func fakeControlLLMServer(t *testing.T, verdictJSON string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "test", "object": "chat.completion", "created": 0, "model": "test",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": verdictJSON},
				"finish_reason": "stop",
			}},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// lowConfidenceOnceAgent is a minimal fake AgentRunner whose Run call always
// returns a low-confidence, non-approval diagnosis — Phase 4's
// "review on low confidence" trigger.
type lowConfidenceOnceAgent struct {
	runCalls chan struct{}
}

func newLowConfidenceOnceAgent() *lowConfidenceOnceAgent {
	return &lowConfidenceOnceAgent{runCalls: make(chan struct{}, 4)}
}

func (a *lowConfidenceOnceAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	a.runCalls <- struct{}{}
	result := &agent.DiagnosticResult{
		RootCause: "test", Confidence: "low",
		PrimaryAction: "clear_jellyfin_cache", PrimaryReason: "test",
	}
	conversation := []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleUser, Content: "test conversation"},
	}
	return gatedExit(ctx, gate, result, conversation, nil)
}

func (a *lowConfidenceOnceAgent) VerifyResolved(_ context.Context, _, _ string, _ *agent.FixSignature) bool {
	return true
}
func (a *lowConfidenceOnceAgent) ScanRunning(_ context.Context) bool { return false }

func (a *lowConfidenceOnceAgent) BuildSummarySeed(
	_ context.Context, _ *db.Incident, _ string,
) []openai.ChatCompletionMessage {
	return nil
}

func (a *lowConfidenceOnceAgent) PlanEscalation(_ context.Context, _ *agent.DiagnosticResult, _ string) (any, error) {
	return map[string]any{}, nil
}

func (a *lowConfidenceOnceAgent) CheckPendingOutcome(
	_ context.Context, _ *db.PendingOutcome,
) (*agent.PendingOutcomeObservation, error) {
	return &agent.PendingOutcomeObservation{}, nil
}

// TestRunAgent_LowConfidence_TriggersControlReview_ApproveProceedsAutonomously
// is the end-to-end regression test for Phase 4: before this, control review
// only ever ran when the model itself set requires_approval — which it did
// zero times across a week of production traffic, so the reviewer never once
// executed. This confirms a low-confidence-but-autonomous diagnosis is
// routed through review, and that an "approve" verdict on it proceeds
// autonomously (a "fixed" DM) rather than being surfaced to the owner as if
// it were a genuine approval request.
func TestRunAgent_LowConfidence_TriggersControlReview_ApproveProceedsAutonomously(t *testing.T) {
	t.Parallel()

	srv := fakeControlLLMServer(t, `{"verdict":"approve","reason":"looks fine"}`)

	llmCfg := openai.DefaultConfig("test-key")
	llmCfg.BaseURL = srv.URL
	control := agent.NewControlReviewer(openai.NewClientWithConfig(llmCfg), "test-model", slog.New(slog.DiscardHandler))

	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	fakeAgent := newLowConfidenceOnceAgent()
	notif := newSyncNotifier()
	svc := incident.NewService(
		context.Background(), database, nil, fakeAgent, control, nil, notif, slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() { stopService(t, svc) })
	startOutbox(t, svc)
	ctx := context.Background()

	if _, err = svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "cant_play", Title: "Low Confidence Show",
	}); err != nil {
		t.Fatal(err)
	}

	dm := waitForUserMsg(t, notif)
	if !strings.Contains(dm, "fixed automatically") {
		t.Fatalf("expected an autonomous fix notification once control review approved, got: %q", dm)
	}
	if n := len(fakeAgent.runCalls); n != 1 {
		t.Fatalf("expected exactly 1 Run call, channel holds %d", n)
	}
}

// failingUserNotifier always fails NotifyUser (simulating a Discord "no
// mutual guilds" DM failure) but records NotifyOwner calls, to test the
// reporter-DM fallback path.
type failingUserNotifier struct{ ownerMsgs []string }

func (n *failingUserNotifier) NotifyOwner(_ context.Context, msg card.Card) error {
	n.ownerMsgs = append(n.ownerMsgs, msg.Plain())
	return nil
}

func (n *failingUserNotifier) NotifyUser(_ context.Context, _ string, _ card.Card) error {
	return errors.New("no mutual guilds")
}

// TestNotifyReporters_FailedDMFallsBackToOwner is the regression test for a
// reporter DM that fails silently: before this, a failed NotifyUser call was
// only ever ERROR-logged — the reporter was never told anything, and no one
// else was either.
func TestNotifyReporters_FailedDMFallsBackToOwner(t *testing.T) {
	t.Parallel()
	notif := &failingUserNotifier{}

	f, err := os.CreateTemp(t.TempDir(), "*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	svc := incident.NewService(context.Background(), database, nil, nil, nil, nil, notif, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { stopService(t, svc) })
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "cant_play", Title: "House",
	})
	if err != nil {
		t.Fatal(err)
	}

	svc.NotifyReportersForTest(ctx, inc, "✅ your report has been fixed")
	svc.FlushOutboxForTest(ctx, time.Now())

	if len(notif.ownerMsgs) != 1 {
		t.Fatalf("expected 1 owner fallback message, got %d: %v", len(notif.ownerMsgs), notif.ownerMsgs)
	}
	if !strings.Contains(notif.ownerMsgs[0], "discord-alice") || !strings.Contains(notif.ownerMsgs[0], "House") {
		t.Errorf("owner fallback message missing reporter/incident context: %q", notif.ownerMsgs[0])
	}
}

type fakeSeerr struct {
	mu       sync.Mutex
	comments map[string][]string
	resolved []string
	err      error
}

func (f *fakeSeerr) Comment(_ context.Context, issueID, msg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if f.comments == nil {
		f.comments = map[string][]string{}
	}
	f.comments[issueID] = append(f.comments[issueID], msg)
	return nil
}

func (f *fakeSeerr) Resolve(_ context.Context, issueID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, issueID)
	return nil
}

func TestResolve_UpdatesLinkedSeerrIssues(t *testing.T) {
	t.Parallel()
	svc, _, _ := newTestService(t)
	seerr := &fakeSeerr{}
	svc.SetSeerr(seerr)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "alice", What: "cant_play", Title: "Andor", SeerrIssueID: "42",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Handle(ctx, &incident.Report{
		Source: "seerr", ReportedBy: "alice", What: "cant_play", Title: "Andor", SeerrIssueID: "43",
	}); err != nil {
		t.Fatal(err)
	}
	if err = svc.Resolve(ctx, inc.ID, incident.Version{}); err != nil {
		t.Fatal(err)
	}
	svc.FlushOutboxForTest(ctx, time.Now())

	for _, id := range []string{"42", "43"} {
		if c := seerr.comments[id]; len(c) != 2 || !strings.HasPrefix(c[1], "✅") {
			t.Errorf("comments on %s = %v, want intake then resolved", id, c)
		}
	}
	if strings.Join(seerr.resolved, ",") != "42,43" {
		t.Errorf("resolved = %v, want [42 43]", seerr.resolved)
	}
}

type verifyingAgent struct {
	*sequencedAgent
}

func (a *verifyingAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	n := a.calls.Add(1)
	a.runCalls <- n
	if n == 1 {
		return gatedExit(ctx, gate, &agent.DiagnosticResult{
			RootCause: "test", Confidence: "high",
			PrimaryAction: "run-a", PrimaryReason: "test",
			VerifyAfterSeconds: 60,
		}, nil, nil)
	}
	<-ctx.Done()
	return gatedExit(ctx, gate, nil, nil, ctx.Err())
}

func (a *verifyingAgent) VerifyResolved(_ context.Context, _, _ string, _ *agent.FixSignature) bool {
	a.verifyResolvedCalls.Add(1)
	return true
}

type heldNoteNotifier struct {
	*syncNotifier

	held    chan struct{}
	release chan struct{}
}

func (n *heldNoteNotifier) NotifyUser(ctx context.Context, id string, msg card.Card) error {
	if strings.HasPrefix(msg.Plain(), "🔁") {
		select {
		case n.held <- struct{}{}:
		default:
		}
		select {
		case <-n.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return n.syncNotifier.NotifyUser(ctx, id, msg)
}

func TestRerun_HeldNoteDoesNotLetTheOldRunFinish(t *testing.T) {
	t.Parallel()
	database, err := db.Open(filepath.Join(t.TempDir(), "held.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	fakeAgent := &verifyingAgent{newSequencedAgent()}
	notif := &heldNoteNotifier{
		syncNotifier: newSyncNotifier(),
		held:         make(chan struct{}, 1),
		release:      make(chan struct{}),
	}
	svc := incident.NewService(
		context.Background(), database, nil, fakeAgent, nil, nil, notif, slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() { stopService(t, svc) })
	startOutbox(t, svc)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(notif.release) }) }
	t.Cleanup(release)

	ctx := context.Background()
	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "cant_play", Title: "Darker Than Black",
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-fakeAgent.runCalls:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for run A to start")
	}
	eventually(t, "run A verify armed", func() bool {
		_, armed := svc.ArmedAtForTest(inc.ID)
		return armed
	})

	rerunDone := make(chan error, 1)
	go func() { rerunDone <- rerunCurrent(ctx, svc, inc.ID) }()
	select {
	case <-notif.held:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for rerun note to reach NotifyUser")
	}
	if err = <-rerunDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-fakeAgent.runCalls:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("timed out waiting for run B to start while rerun note was held")
	}
	if at, armed := svc.ArmedAtForTest(inc.ID); armed {
		t.Errorf("verify check still armed for %v while rerun note was held, want disarmed", at)
	}
	svc.CheckNowForTest(ctx, inc.ID)

	if calls := fakeAgent.verifyResolvedCalls.Load(); calls != 0 {
		t.Errorf("run A verified %d times while the rerun note was held; it should have been cancelled first", calls)
	}
	release()
	if note := waitForUserMsg(t, notif.syncNotifier); !strings.HasPrefix(note, "🔁 Taking another look") {
		t.Errorf("delivered DM = %q, want the rerun note", note)
	}
	notif.mu.Lock()
	defer notif.mu.Unlock()
	for _, m := range notif.msgs {
		if strings.Contains(m, "fixed automatically") {
			t.Errorf("run A DMed %q while the rerun note was held", m)
		}
	}
}

func TestHandle_CreatesBufferingIncident(t *testing.T) {
	t.Parallel()
	svc, database, _ := newTestService(t)
	ctx := context.Background()

	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "buffering", Title: "Shogun",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := database.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.What != "buffering" {
		t.Errorf("what = %q, want buffering", got.What)
	}
}

func TestEscalateToOwner_Cards(t *testing.T) {
	t.Parallel()
	svc, _, notif := newTestService(t)
	ctx := context.Background()
	inc, err := svc.Handle(ctx, &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "cant_play", Title: "House",
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.EscalateToOwnerForTest(ctx, inc, "owner: look at House")
	svc.FlushOutboxForTest(ctx, time.Now())
	if len(notif.cards) != 1 || len(notif.users) != 1 {
		t.Fatalf("owner cards %d, reporter cards %d, want 1 each", len(notif.cards), len(notif.users))
	}
	owner := notif.cards[0]
	want := []string{"preview", "approve", "resume", "refresh", "rerun", "resolve", "keep", "unlock"}
	if owner.Plain() != "owner: look at House" || owner.Tone != card.Warn ||
		owner.Path != "/incidents/"+inc.ID || !slices.Equal(owner.Verbs, want) {
		t.Errorf("owner card = %+v", owner)
	}
	if rep := notif.users[0]; rep.Subject != "" || rep.Path != "" || len(rep.Verbs) != 0 || !onlyFeedbackButtons(rep) {
		t.Errorf("reporter card carries owner parts: %+v", rep)
	}
}

func (a *blockingAgent) OperationFor(
	_ operation.Subject, _ *agent.DiagnosticResult, _ []byte,
) (operation.Spec, error) {
	return operation.Spec{}, nil
}

func (a *sequencedAgent) OperationFor(
	_ operation.Subject, _ *agent.DiagnosticResult, _ []byte,
) (operation.Spec, error) {
	return operation.Spec{}, nil
}

func (a *alwaysFixedAgent) OperationFor(
	_ operation.Subject, _ *agent.DiagnosticResult, _ []byte,
) (operation.Spec, error) {
	return operation.Spec{}, nil
}

func (a *concurrencyTrackingAgent) OperationFor(
	_ operation.Subject, _ *agent.DiagnosticResult, _ []byte,
) (operation.Spec, error) {
	return operation.Spec{}, nil
}

func (a *lowConfidenceOnceAgent) OperationFor(
	_ operation.Subject, _ *agent.DiagnosticResult, _ []byte,
) (operation.Spec, error) {
	return operation.Spec{}, nil
}

func rerunCurrent(ctx context.Context, svc *incident.Service, id string) error {
	for {
		err := svc.Rerun(ctx, id, svc.CurrentVersion(ctx, id))
		if !errors.Is(err, lifecycle.ErrChanged) {
			return err
		}
	}
}

func TestF22_ConcurrentTogglesAgree(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, newObservingAgent())
	var wg sync.WaitGroup
	for range 100 {
		for _, p := range []bool{true, false} {
			wg.Go(func() {
				if err := env.svc.SetAutonomousPaused(t.Context(), p); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	stored, err := env.db.IsAutonomousPaused(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if stored != env.svc.PausedForTest() {
		t.Fatalf("stored paused=%v, gate paused=%v", stored, env.svc.PausedForTest())
	}
}

func TestF22_BootReadErrorHealsOnTick(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, newObservingAgent())
	if err := env.db.SetSetting(t.Context(), "autonomous_paused", "true"); err != nil {
		t.Fatal(err)
	}
	env.svc.ReconcileForTest(t.Context())
	if !env.svc.PausedForTest() {
		t.Fatal("the stored pause never reached the gate")
	}
}

func (a *blockingAgent) VerifySubtitle(context.Context, string, string) bool { return true }

func (a *sequencedAgent) VerifySubtitle(context.Context, string, string) bool { return true }

func (a *alwaysFixedAgent) VerifySubtitle(context.Context, string, string) bool { return true }

func (a *concurrencyTrackingAgent) VerifySubtitle(context.Context, string, string) bool { return true }

func (a *lowConfidenceOnceAgent) VerifySubtitle(context.Context, string, string) bool { return true }

func (a *verifyingAgent) VerifySubtitle(context.Context, string, string) bool { return true }

type verboseConvAgent struct {
	*lowConfidenceOnceAgent

	conv []openai.ChatCompletionMessage
}

func (a *verboseConvAgent) Run(
	ctx context.Context, _ *db.Incident, _ []openai.ChatCompletionMessage, gate agent.Gate,
) agent.RunExit {
	result := &agent.DiagnosticResult{
		RootCause:      "unreadable mount file",
		Confidence:     "low",
		PrimaryAction:  "clear_jellyfin_cache",
		PrimaryReason:  "dd_readability_test returned input/output error",
		EscalateParams: map[string]any{"media_type": "movie"},
	}
	return gatedExit(ctx, gate, result, a.conv, nil)
}

func TestRunAgent_ControlReviewReceivesCompactBundleWithoutSystemPrompt(t *testing.T) {
	t.Parallel()
	const (
		systemCanary            = "SERVICE_TEST_DIAGNOSTIC_SYSTEM_PROMPT_CANARY"
		promptRepeatCount       = 1200
		blobRepeatCount         = 2000
		expectedControlMessages = 2
		maxControlReqBytes      = 4096
		minCompactRatio         = 10
	)
	var reqBody []byte
	var req openai.ChatCompletionRequest
	reviewed := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, _ = io.ReadAll(r.Body)
		_ = json.Unmarshal(reqBody, &req)
		select {
		case reviewed <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "ctrl-test", "object": "chat.completion", "created": 0, "model": "test",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": `{"verdict":"approve","reason":"ok"}`,
				},
				"finish_reason": "stop",
			}},
		})
	}))
	t.Cleanup(srv.Close)

	llmCfg := openai.DefaultConfig("test-key")
	llmCfg.BaseURL = srv.URL
	control := agent.NewControlReviewer(
		openai.NewClientWithConfig(llmCfg), "test-model", slog.New(slog.DiscardHandler),
	)

	database, err := db.Open(filepath.Join(t.TempDir(), "control-bundle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	bigPrompt := systemCanary + "\n" + strings.Repeat("diagnostic prompt line\n", promptRepeatCount)
	bigToolJSON, _ := json.Marshal(map[string]any{
		"path":       "/mnt/zurg/movies/Arrival/Arrival.mkv",
		"error":      "input/output error",
		"bytes_read": 0,
		"raw_dump":   strings.Repeat("dump-block-", blobRepeatCount),
	})
	conv := []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: bigPrompt},
		{Role: openai.ChatMessageRoleUser, Content: "user report"},
		{
			Role: openai.ChatMessageRoleAssistant,
			ToolCalls: []openai.ToolCall{{
				ID:   "tc-dd",
				Type: openai.ToolTypeFunction,
				Function: openai.FunctionCall{
					Name:      "dd_readability_test",
					Arguments: `{"path":"/mnt/zurg/movies/Arrival/Arrival.mkv"}`,
				},
			}},
		},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "tc-dd", Content: string(bigToolJSON)},
	}
	rawConvBytes, _ := json.Marshal(conv)

	ag := &verboseConvAgent{lowConfidenceOnceAgent: newLowConfidenceOnceAgent(), conv: conv}
	notif := newSyncNotifier()
	jrnl := journal.New(database)
	svc := incident.NewService(
		t.Context(), database, jrnl, ag, control, nil, notif, slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() { stopService(t, svc) })
	startOutbox(t, svc)

	if _, err = svc.Handle(t.Context(), &incident.Report{
		Source: "discord", ReportedBy: "alice", ReporterDiscordID: "discord-alice",
		What: "cant_play", Title: "Arrival", JellyfinItemID: "jf-arrival-1",
		Details: "Freezes at 00:00",
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-reviewed:
	case <-time.After(notifyWaitTimeout):
		t.Fatal("control reviewer was never called")
	}

	if len(req.Messages) != expectedControlMessages {
		t.Fatalf("control review messages = %d, want %d", len(req.Messages), expectedControlMessages)
	}
	sent := string(reqBody)
	if strings.Contains(sent, systemCanary) {
		t.Fatal("control review payload leaked diagnostic systemPrompt")
	}
	userMsg := req.Messages[1].Content
	if len(userMsg) > maxControlReqBytes {
		t.Fatalf("control review bundle len = %d, want <= %d", len(userMsg), maxControlReqBytes)
	}
	if ratio := len(rawConvBytes) / len(userMsg); ratio < minCompactRatio {
		t.Fatalf("control bundle reduction ratio = %dx (raw=%d compact=%d), want >= %dx",
			ratio, len(rawConvBytes), len(userMsg), minCompactRatio)
	}
	for _, want := range []string{
		"Arrival",
		"cant_play",
		"jf-arrival-1",
		"Freezes at 00:00",
		"dd_readability_test",
		"/mnt/zurg/movies/Arrival/Arrival.mkv",
		"input/output error",
		"unreadable mount file",
	} {
		if !strings.Contains(userMsg, want) {
			t.Errorf("control review bundle missing %q:\n%s", want, userMsg)
		}
	}
}

func linkedReopenReport() *incident.Report {
	r := seerrReport("31")
	r.Details = "still broken"
	return r
}

func seedLinked(t *testing.T, env *lcEnv, state lifecycle.State) lifecycle.Snapshot {
	t.Helper()
	s := lifecycletest.SeedReport(t, env.db, lcReport("Breaking Bad"), lifecycletest.Spec{State: state})
	if _, err := env.db.AddSeerrIssue(t.Context(), s.ID, "31"); err != nil {
		t.Fatal(err)
	}
	return env.snap(t, s.ID)
}

func incidentCount(t *testing.T, d *db.DB) int {
	t.Helper()
	all, err := d.ListIncidents(t.Context(), "", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}

func TestHandleSeerrReopen_ResolvedIncidentRunsAgain(t *testing.T) {
	t.Parallel()
	ag := newGateAgent(blockOnCtx)
	env := newRoutingEnv(t, ag, nil, nil)
	s := seedLinked(t, env, lifecycle.Resolved)

	inc, err := env.svc.HandleSeerrReopen(t.Context(), linkedReopenReport())
	if err != nil {
		t.Fatal(err)
	}
	if inc.ID != s.ID || inc.Generation <= s.Generation {
		t.Fatalf("got %s gen %d, want %s past gen %d", inc.ID, inc.Generation, s.ID, s.Generation)
	}
	waitGateStart(t, ag)
	if got := env.snap(t, s.ID); got.Status != lifecycle.Investigating {
		t.Fatalf("status = %s, want investigating", got.Status)
	}
	folded, err := env.db.ListFoldedReports(t.Context(), s.ID)
	if err != nil || len(folded) != 1 || folded[0].Details != "still broken" {
		t.Fatalf("folded = %+v (err %v)", folded, err)
	}
	if n := incidentCount(t, env.db); n != 1 {
		t.Fatalf("incidents = %d, want 1", n)
	}
}

func TestHandleSeerrReopen_UnfinishedIncidentAbsorbsReport(t *testing.T) {
	t.Parallel()
	for _, state := range []lifecycle.State{lifecycle.ManualTestNeeded, lifecycle.Blocked, lifecycle.Open} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			env := newLifecycleEnv(t, nil)
			s := seedLinked(t, env, state)

			inc, err := env.svc.HandleSeerrReopen(t.Context(), linkedReopenReport())
			if err != nil {
				t.Fatal(err)
			}
			if inc.ID != s.ID || inc.Status != state || incidentCount(t, env.db) != 1 {
				t.Fatalf("got %s %s, want %s still %s", inc.ID, inc.Status, s.ID, state)
			}
		})
	}
}

func TestHandleSeerrReopen_PausedParksTheReopenedIncident(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, nil)
	s := seedLinked(t, env, lifecycle.Resolved)
	if err := env.svc.SetAutonomousPaused(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.HandleSeerrReopen(t.Context(), linkedReopenReport()); err != nil {
		t.Fatal(err)
	}
	if got := env.snap(t, s.ID); got.Status != lifecycle.Reopened || !got.Parked {
		t.Fatalf("status = %s parked = %v, want parked reopened", got.Status, got.Parked)
	}
}

func TestHandleSeerrReopen_SystemicFailureAsksOwnerInstead(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, nil)
	s := seedLinked(t, env, lifecycle.Resolved)
	for i := range incident.SystematicIncidentThreshold {
		env.seed(t, fmt.Sprintf("Busy %d", i))
	}
	if _, err := env.svc.HandleSeerrReopen(t.Context(), linkedReopenReport()); err != nil {
		t.Fatal(err)
	}
	if got := env.snap(t, s.ID); got.Status != lifecycle.Resolved {
		t.Fatalf("status = %s, want resolved while the systemic guard holds", got.Status)
	}
	env.svc.Outbox().Flush(t.Context(), time.Now())
	if len(env.notif.ownerCards()) != 1 {
		t.Fatalf("owner cards = %d, want 1", len(env.notif.ownerCards()))
	}
}

func TestHandleSeerrReopen_UnknownIssueOpensIncident(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, nil)
	inc, err := env.svc.HandleSeerrReopen(t.Context(), linkedReopenReport())
	if err != nil {
		t.Fatal(err)
	}
	ids, err := env.db.ListSeerrIssueIDs(t.Context(), inc.ID)
	if err != nil || len(ids) != 1 || ids[0] != "31" || incidentCount(t, env.db) != 1 {
		t.Fatalf("issues = %v (err %v)", ids, err)
	}
}

func TestHandleSeerrReopen_CancelsQueuedResolve(t *testing.T) {
	t.Parallel()
	env := newLifecycleEnv(t, nil)
	seerr := &fakeSeerr{}
	env.svc.SetSeerr(seerr)
	s := seedLinked(t, env, lifecycle.Resolved)
	now := time.Now()
	if err := env.db.EnqueueOutbox(t.Context(), db.OutboxRow{
		Key: "seerr-resolve:" + s.ID + ":31", IncidentID: s.ID, Target: "seerr:31", Kind: "seerr_resolve",
		CreatedAt: now, NextAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.HandleSeerrReopen(t.Context(), linkedReopenReport()); err != nil {
		t.Fatal(err)
	}
	env.svc.Outbox().Flush(t.Context(), now.Add(time.Minute))
	seerr.mu.Lock()
	resolved := len(seerr.resolved)
	seerr.mu.Unlock()
	if resolved != 0 {
		t.Fatalf("seerr resolved %d times after reopen, want 0", resolved)
	}
}
