package stuckqueue_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/outbox"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

const (
	sample    = "Unable to determine if file is a sample"
	cfUpgrade = "Not a Custom Format upgrade for existing episode file(s). New: [v2]"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type runEnv struct {
	sonarr, radarr *fakeArr
	db             *db.DB
	dbPath         string
	clock          *fakeClock
	logs           *syncBuffer
	runner         *stuckqueue.Runner
	mu             sync.Mutex
	dms            []string
	cards          []card.Card
	notifyErr      error
	disp           *outbox.Dispatcher
	notify         func(context.Context, card.Card) error
}

type envSender struct{ e *runEnv }

func (s envSender) NotifyOwner(ctx context.Context, c card.Card) error { return s.e.notify(ctx, c) }

func (envSender) NotifyUser(context.Context, string, card.Card) error {
	return errors.New("no users here")
}

func (envSender) SeerrComment(context.Context, string, string) error {
	return errors.New("no seerr here")
}

func (envSender) SeerrResolve(context.Context, string) error { return errors.New("no seerr here") }

func newRunEnv(t *testing.T) *runEnv {
	t.Helper()
	e := &runEnv{
		sonarr: newFakeArr(t), radarr: newFakeArr(t), logs: &syncBuffer{},
		clock:  &fakeClock{now: time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)},
		dbPath: filepath.Join(t.TempDir(), "stuck.db"),
	}
	d, err := db.Open(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	e.db = d
	log := slog.New(slog.NewTextHandler(e.logs, nil))
	e.notify = func(_ context.Context, msg card.Card) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.notifyErr != nil {
			return e.notifyErr
		}
		e.dms = append(e.dms, msg.Plain())
		e.cards = append(e.cards, msg)
		return nil
	}
	e.disp = outbox.New(d, envSender{e}, log)
	e.runner = &stuckqueue.Runner{
		Sonarr: e.sonarr.client(), Radarr: e.radarr.client(), DB: d, Now: e.clock.Now, Log: log,
		Wake: func() { e.disp.Flush(context.Background(), e.clock.Now()) },
	}
	e.disp.OnGiveUp(e.runner.GaveUp)
	return e
}

func (e *runEnv) dmsCopy() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.dms...)
}

func liveSettings() stuckqueue.Settings {
	return stuckqueue.Settings{Enabled: true, DryRun: false, IntervalMinutes: 60, MinAgeHours: 6}
}

func (e *runEnv) agedRun(set stuckqueue.Settings) stuckqueue.Result {
	e.runner.Run(context.Background(), set)
	e.clock.Add(6 * time.Hour)
	return e.runner.Run(context.Background(), set)
}

func deletes(ws []write) []write {
	return slices.DeleteFunc(ws, func(w write) bool { return w.Method != http.MethodDelete })
}

func app(res stuckqueue.Result, a stuckqueue.App) stuckqueue.AppResult {
	for _, ar := range res.Apps {
		if ar.App == a {
			return ar
		}
	}
	return stuckqueue.AppResult{}
}

func TestRun_WaitsMinAge(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	first := e.runner.Run(context.Background(), liveSettings())
	if n := len(deletes(e.sonarr.writesCopy())); n != 0 {
		t.Fatalf("deleted %d on first sight", n)
	}
	w := app(first, stuckqueue.AppSonarr).Waiting
	if len(w) != 1 || !w[0].Due.Equal(e.clock.Now().Add(6*time.Hour)) ||
		!slices.Equal(w[0].Actions, []stuckqueue.Action{stuckqueue.ActionRemove}) {
		t.Fatalf("waiting = %+v, want the young download listed with its due time and Remove", w)
	}
	e.clock.Add(6 * time.Hour)
	res := e.runner.Run(context.Background(), liveSettings())
	if n := len(deletes(e.sonarr.writesCopy())); n != 1 || app(res, stuckqueue.AppSonarr).Cleared != 1 {
		t.Fatalf("deletes = %d, result = %+v", n, res)
	}
	if w = app(res, stuckqueue.AppSonarr).Waiting; len(w) != 0 || res.MinAgeHours != liveSettings().MinAgeHours {
		t.Fatalf("waiting = %+v, min age = %d after the wait", w, res.MinAgeHours)
	}
}

func TestRun_WaitingGapOffersOnlyRemove(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	w := app(e.runner.Run(context.Background(), liveSettings()), stuckqueue.AppSonarr).Waiting
	if len(w) != 1 || !slices.Equal(w[0].Actions, []stuckqueue.Action{stuckqueue.ActionRemove}) {
		t.Fatalf("waiting = %+v, want the young gap download with Remove only", w)
	}
}

func TestRun_DryRun(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	set := liveSettings()
	set.DryRun = true
	res := e.agedRun(set)
	if n := len(deletes(e.sonarr.writesCopy())); n != 0 || app(res, stuckqueue.AppSonarr).WouldClear != 1 {
		t.Fatalf("deletes = %d, result = %+v", n, res)
	}
	if !res.DryRun {
		t.Fatal("result must say dry run")
	}
}

func TestRun_PausedBlocksClearsNotDM(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	if err := e.db.SetSetting(context.Background(), "autonomous_paused", "true"); err != nil {
		t.Fatal(err)
	}
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade), rawRec(2, "D2", "NOVA", 1, false, sample))
	res := e.agedRun(liveSettings())
	if n := len(deletes(e.sonarr.writesCopy())); n != 0 || app(res, stuckqueue.AppSonarr).WouldClear != 1 {
		t.Fatalf("deletes = %d, result = %+v", n, res)
	}
	if dms := e.dmsCopy(); len(dms) != 1 || !strings.Contains(dms[0], "NOVA") {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_PauseErrorIsPaused(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	raw, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.ExecContext(
		context.Background(),
		`DELETE FROM settings WHERE key = 'autonomous_paused'`,
	); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	e.agedRun(liveSettings())
	if n := len(deletes(e.sonarr.writesCopy())); n != 0 {
		t.Fatalf("deleted %d while the pause state was unknown", n)
	}
}

func TestRun_RemovalFlags(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(1, "D1", "Pack", 1, true, notUpgrade), rawRec(2, "D1", "Pack", 2, true, notUpgrade))
	e.agedRun(liveSettings())
	ds := deletes(e.sonarr.writesCopy())
	if len(ds) != 1 || (ds[0].Path != "/api/v3/queue/1" && ds[0].Path != "/api/v3/queue/2") {
		t.Fatalf("deletes = %+v", ds)
	}
	q := ds[0].Query
	if q.Get("removeFromClient") != "false" || q.Get("blocklist") != "false" || q.Get("skipRedownload") != "true" {
		t.Fatalf("query = %v", q)
	}
}

func TestRun_Cap(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	var recs []map[string]any
	for i := range 21 {
		recs = append(recs, rawRec(i+1, fmt.Sprintf("D%d", i), fmt.Sprintf("Show %d", i), i+1, true, notUpgrade))
	}
	e.sonarr.set(recs...)
	res := e.agedRun(liveSettings())
	if n := len(deletes(e.sonarr.writesCopy())); n != 20 || !res.CapHit {
		t.Fatalf("deletes = %d, capHit = %v", n, res.CapHit)
	}
	if dms := e.dmsCopy(); len(dms) != 1 || dms[0] != "Stuck-queue sweep: Stopped after clearing 20 this run." {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_CapWithItems(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	recs := []map[string]any{rawRec(100, "GAP", "NOVA", 1, false, sample)}
	for i := range 21 {
		recs = append(recs, rawRec(i+1, fmt.Sprintf("D%d", i), fmt.Sprintf("Show %d", i), i+2, true, notUpgrade))
	}
	e.sonarr.set(recs...)
	e.agedRun(liveSettings())
	if dms := e.dmsCopy(); len(dms) != 1 || !strings.HasSuffix(dms[0], "\nStopped after clearing 20 this run.") {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_OneDMPerDownload(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.agedRun(liveSettings())
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	if dms := e.dmsCopy(); len(dms) != 1 {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_FirstRunOneDM(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(
		rawRec(1, "A", "NOVA A", 1, false, sample),
		rawRec(2, "B", "NOVA B", 2, false, sample),
		map[string]any{
			"id": float64(3), "downloadId": "C", "title": "One Piece", "status": "completed",
			"trackedDownloadState": "importBlocked",
		},
	)
	e.agedRun(liveSettings())
	dms := e.dmsCopy()
	if len(dms) != 1 || strings.Count(dms[0], "\n• ") != 3 {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_DMLengthLimit(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	var recs []map[string]any
	for i := range 60 {
		recs = append(recs, rawRec(i+1, fmt.Sprintf("D%d", i), strings.Repeat("Long title ", 4)+strconv.Itoa(i), i+1,
			false, sample))
	}
	e.sonarr.set(recs...)
	e.agedRun(liveSettings())
	dms := e.dmsCopy()
	if len(dms) != 1 || len(dms[0]) > 2000 {
		t.Fatalf("dm count %d, len %d", len(dms), len(dms[0]))
	}
	if !strings.Contains(dms[0], "…and ") || !strings.HasSuffix(dms[0], " more") {
		t.Fatalf("dm tail = %q", dms[0][len(dms[0])-40:])
	}
}

func TestRun_Prune(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.runner.Run(context.Background(), liveSettings())
	e.sonarr.set()
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.clock.Add(5 * time.Hour)
	res := e.runner.Run(context.Background(), liveSettings())
	if n := len(app(res, stuckqueue.AppSonarr).Items); n != 0 {
		t.Fatalf("a pruned download came back with its old first-seen time: %d items", n)
	}
}

func TestRun_NilArrSkipped(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.runner.Radarr = nil
	res := e.runner.Run(context.Background(), liveSettings())
	if ar := app(res, stuckqueue.AppRadarr); ar.Configured {
		t.Fatalf("radarr = %+v", ar)
	}
	if strings.Contains(e.logs.String(), "level=WARN") {
		t.Fatalf("logs = %s", e.logs.String())
	}
}

func TestRun_UnreachableArr(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.failQueue = true
	e.radarr.set(rawMovie(1, "M1", "Movie", 5, false, sample))
	res := e.agedRun(liveSettings())
	s, r := app(res, stuckqueue.AppSonarr), app(res, stuckqueue.AppRadarr)
	if !s.Unreachable || s.Err == "" || len(r.Items) != 1 {
		t.Fatalf("sonarr = %+v, radarr = %+v", s, r)
	}
}

func TestRun_Actions(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	unknown := rawRec(3, "UNKNOWN", "Unknown", 3, false, sample)
	delete(unknown, "episodeHasFile")
	e.sonarr.set(
		rawRec(1, "OK", "Importable", 1, false, sample),
		rawRec(2, "HASFILE", "Has file", 2, true, sample),
		unknown,
		map[string]any{"id": float64(4), "downloadId": "UNMAPPED", "title": "Unmapped", "status": "completed",
			"trackedDownloadState": "importBlocked"},
		rawRec(5, "BADGUARD", "Bad guard", 5, false, sample),
	)
	e.sonarr.setCandidates("OK", candidateJSON("OK", 1, false))
	e.sonarr.setCandidates("BADGUARD", candidateJSON("BADGUARD", 5, true))
	res := e.agedRun(liveSettings())
	got := map[string]stuckqueue.Item{}
	for _, it := range app(res, stuckqueue.AppSonarr).Items {
		got[it.DownloadID] = it
	}
	want := map[string][]stuckqueue.Action{
		"OK":       {stuckqueue.ActionImport, stuckqueue.ActionRegrab, stuckqueue.ActionRemove},
		"HASFILE":  {stuckqueue.ActionRemove},
		"UNKNOWN":  {stuckqueue.ActionRemove},
		"UNMAPPED": {stuckqueue.ActionRemove},
		"BADGUARD": {stuckqueue.ActionRegrab, stuckqueue.ActionRemove},
	}
	for dl, acts := range want {
		if !slices.Equal(got[dl].Actions, acts) {
			t.Errorf("%s actions = %v, want %v", dl, got[dl].Actions, acts)
		}
	}
	if got["BADGUARD"].ImportRefusal == "" || got["OK"].ImportRefusal != "" {
		t.Errorf("refusals: ok=%q bad=%q", got["OK"].ImportRefusal, got["BADGUARD"].ImportRefusal)
	}
	if !slices.Contains(got["OK"].Rejections, sample) {
		t.Errorf("rejections = %v", got["OK"].Rejections)
	}
}

func candidateJSON(dl string, ep int, hasFile bool) string {
	return fmt.Sprintf(`[{"path":"/data/downloads/sonarr/%[1]s/f.mkv","series":{"id":1},"seasonNumber":1,
"episodes":[{"id":%[2]d,"seasonNumber":1,"episodeNumber":%[2]d,"hasFile":%[3]t}],"downloadId":%[1]q,
"rejections":[{"reason":%[4]q}]}]`, dl, ep, hasFile, sample)
}

func TestRun_DMFailureRetries(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.notifyErr = errors.New("discord down")
	e.agedRun(liveSettings())
	e.mu.Lock()
	e.notifyErr = nil
	e.mu.Unlock()
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	e.disp.Flush(context.Background(), e.clock.Now())
	if dms := e.dmsCopy(); len(dms) != 1 || !strings.Contains(dms[0], "NOVA") {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_UntrackedDMCountsDelivered(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	sends := 0
	e.notify = func(context.Context, card.Card) error {
		sends++
		return fmt.Errorf("discord: %w", card.ErrUntracked)
	}
	e.agedRun(liveSettings())
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	if sends != 1 {
		t.Fatalf("sends = %d, want 1 (an untracked card was delivered)", sends)
	}
	if strings.Contains(e.logs.String(), "owner DM failed") {
		t.Fatalf("logged a failure for an untracked card:\n%s", e.logs.String())
	}
}

func TestRun_ClearNeverInDM(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	set := liveSettings()
	set.DryRun = true
	res := e.agedRun(set)
	if n := len(app(res, stuckqueue.AppSonarr).Items); n != 1 {
		t.Fatalf("items = %d, want the dry-run Clear listed", n)
	}
	if dms := e.dmsCopy(); len(dms) != 0 {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_YoungDownloadNotListed(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	res := e.runner.Run(context.Background(), liveSettings())
	if n := len(app(res, stuckqueue.AppSonarr).Items); n != 0 || len(e.dmsCopy()) != 0 {
		t.Fatalf("items = %d, dms = %q", n, e.dmsCopy())
	}
}

func TestRun_DMText(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	unknown := rawRec(4, "U", "Unknown Show", 4, false, sample)
	delete(unknown, "episodeHasFile")
	e.sonarr.set(
		rawRec(1, "NOVA", "NOVA S09E01", 1, false, sample),
		rawRec(2, "PACK", "Pack", 1, true, notUpgrade), rawRec(3, "PACK", "Pack", 2, false, sample),
		unknown,
		rawRec(5, "AHS", "AHS S13E12", 12, true, sample),
		map[string]any{"id": float64(6), "downloadId": "OP", "title": "One Piece", "status": "completed",
			"trackedDownloadState": "importBlocked"},
	)
	e.radarr.set(
		rawMovie(1, "M1", "Missing Movie", 5, false, sample),
		rawMovie(2, "M2", "Has Movie", 6, true, sample),
		map[string]any{"id": float64(3), "downloadId": "M3", "title": "Skin Like Sun.mp4", "status": "completed",
			"trackedDownloadState": "importBlocked"},
	)
	e.agedRun(liveSettings())
	dms := e.dmsCopy()
	if len(dms) != 1 {
		t.Fatalf("dms = %q", dms)
	}
	want := strings.Join([]string{
		"Stuck downloads need you",
		"• Sonarr — NOVA S09E01 — episode missing (S01E01) — blocked by: " + sample,
		"• Sonarr — Pack — episode missing (S01E02) — blocked by: " + sample,
		"• Sonarr — Unknown Show — can't tell if it has a file — blocked by: " + sample,
		"• Sonarr — AHS S13E12 — Sonarr has a file for S01E12 but didn't compare it",
		"• Sonarr — One Piece — not matched to any episode",
		"• Radarr — Missing Movie — movie missing — blocked by: " + sample,
		"• Radarr — Has Movie — Radarr has a file for this movie but didn't compare it",
		"…and 1 more",
	}, "\n")
	if dms[0] != want {
		t.Fatalf("dm =\n%s\nwant\n%s", dms[0], want)
	}
}

func TestQ1_8_OverflowItemsWaitForNextCard(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	var recs []map[string]any
	for i := range 60 {
		recs = append(recs, rawRec(i+1, fmt.Sprintf("D%d", i), strings.Repeat("Long title ", 4)+strconv.Itoa(i), i+1,
			false, sample))
	}
	e.sonarr.set(recs...)
	e.agedRun(liveSettings())
	for range 10 {
		e.runner.Run(context.Background(), liveSettings())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.cards) < 2 || len(e.cards[0].Items) >= 60 {
		t.Fatalf("cards = %d, first card items = %d; want the overflow on later cards", len(e.cards),
			len(e.cards[0].Items))
	}
	seen := map[string]int{}
	for _, c := range e.cards {
		for _, it := range c.Items {
			seen[it.Subject]++
		}
	}
	for i := range 60 {
		if n := seen[card.StuckSubject("s", fmt.Sprintf("D%d", i))]; n != 1 {
			t.Errorf("D%d shown on %d cards, want 1", i, n)
		}
	}
}

func TestQ3_10_PausedRunSaysPaused(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	if err := e.db.SetSetting(context.Background(), "autonomous_paused", "true"); err != nil {
		t.Fatal(err)
	}
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	res := e.agedRun(liveSettings())
	if !res.Paused || res.DryRun || app(res, stuckqueue.AppSonarr).WouldClear != 1 {
		t.Fatalf("result = %+v; want a paused hold", res)
	}
	dry := liveSettings()
	dry.DryRun = true
	if res = e.runner.Run(context.Background(), dry); res.Paused || !res.DryRun {
		t.Fatalf("dry-run result = %+v; want dry run, not paused", res)
	}
}

func TestQ1_8_OversizedSingleItemNotifiedOnce(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(1, "D1", strings.Repeat("Very long title ", 200), 1, false, sample))
	e.agedRun(liveSettings())
	for range 5 {
		e.runner.Run(context.Background(), liveSettings())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.cards) != 1 || len(e.cards[0].Items) != 1 {
		t.Fatalf("cards = %d; want one card carrying the oversized download once", len(e.cards))
	}
	if n := len(e.cards[0].Plain()); n > card.MaxPlain {
		t.Fatalf("card plain length = %d, want at most %d", n, card.MaxPlain)
	}
}

func (e *runEnv) rawExec(t *testing.T, query string) {
	t.Helper()
	raw, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err = raw.ExecContext(context.Background(), query); err != nil {
		t.Fatal(err)
	}
}

func (e *runEnv) rowOf(t *testing.T, id string) (db.StuckRow, bool) {
	t.Helper()
	row, ok, err := e.db.GetStuck(context.Background(), "sonarr", id)
	if err != nil {
		t.Fatal(err)
	}
	return row, ok
}

func (e *runEnv) sendCounter() *int {
	n := new(int)
	e.notify = func(context.Context, card.Card) error {
		*n++
		return nil
	}
	return n
}

func (e *runEnv) failingSends(sends *int, err error) {
	e.notify = func(context.Context, card.Card) error {
		*sends++
		return err
	}
}

const failClaims = `CREATE TRIGGER refuse_claim BEFORE UPDATE ON stuck_downloads WHEN NEW.state = 'notified'
	BEGIN SELECT RAISE(ABORT, 'refused'); END`

func TestQ1_10_ClaimWriteFailureSendsNothing(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.runner.Run(context.Background(), liveSettings())
	e.rawExec(t, failClaims)
	e.clock.Add(6 * time.Hour)
	res := e.runner.Run(context.Background(), liveSettings())
	if dms := e.dmsCopy(); len(dms) != 0 {
		t.Fatalf("dms = %q, want none when the claim could not be written", dms)
	}
	if row, _ := e.rowOf(t, "D2"); row.State != "due" {
		t.Fatalf("row state = %q, want due", row.State)
	}
	if n := len(app(res, stuckqueue.AppSonarr).Items); n != 1 {
		t.Fatalf("items = %d, want the download still listed", n)
	}
	e.rawExec(t, `DROP TRIGGER refuse_claim`)
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	if dms := e.dmsCopy(); len(dms) != 1 {
		t.Fatalf("dms = %q, want one once the claim works", dms)
	}
}

func TestQ1_10_UntrackedSendKeepsClaim(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	sends := 0
	e.failingSends(&sends, fmt.Errorf("discord: %w", card.ErrUntracked))
	e.agedRun(liveSettings())
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	row, _ := e.rowOf(t, "D2")
	if sends != 1 || row.State != "notified" || row.NotifiedAt.IsZero() {
		t.Fatalf("sends = %d, row = %+v; want the claim kept", sends, row)
	}
}

func TestQ1_11_TransientNonStuckKeepsWaitAndNoSecondDM(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	rec := rawRec(2, "D2", "NOVA", 1, false, sample)
	e.sonarr.set(rec)
	e.runner.Run(context.Background(), liveSettings())
	first, _ := e.rowOf(t, "D2")
	e.sonarr.set()
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	e.sonarr.set(rec)
	e.clock.Add(5 * time.Hour)
	res := e.runner.Run(context.Background(), liveSettings())
	if n := len(app(res, stuckqueue.AppSonarr).Items); n != 1 {
		t.Fatalf("items = %d, want the download past its original wait", n)
	}
	row, _ := e.rowOf(t, "D2")
	if !row.FirstSeen.Equal(first.FirstSeen) || row.Misses != 0 {
		t.Fatalf("row = %+v, first seen was %v", row, first.FirstSeen)
	}
	e.sonarr.set()
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	e.sonarr.set(rec)
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	if dms := e.dmsCopy(); len(dms) != 1 {
		t.Fatalf("dms = %q, want one", dms)
	}
}

func TestQ1_11_TwoMissesPrune(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	rec := rawRec(2, "D2", "NOVA", 1, false, sample)
	e.sonarr.set(rec)
	e.runner.Run(context.Background(), liveSettings())
	e.sonarr.set()
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	if row, ok := e.rowOf(t, "D2"); !ok || row.Misses != 1 {
		t.Fatalf("after one miss: row = %+v, ok = %v", row, ok)
	}
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	if _, ok := e.rowOf(t, "D2"); ok {
		t.Fatal("two misses left the row")
	}
	e.sonarr.set(rec)
	e.clock.Add(time.Hour)
	res := e.runner.Run(context.Background(), liveSettings())
	w := app(res, stuckqueue.AppSonarr).Waiting
	if len(w) != 1 || !w[0].Due.Equal(e.clock.Now().Add(6*time.Hour)) {
		t.Fatalf("waiting = %+v, want a fresh wait", w)
	}
}

func TestQ2_7_FailedRowWriteKeepsListingAndCard(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.runner.Run(context.Background(), liveSettings())
	before, _ := e.rowOf(t, "D2")
	e.rawExec(t, `CREATE TRIGGER refuse_all BEFORE UPDATE ON stuck_downloads
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	e.clock.Add(6 * time.Hour)
	res := e.runner.Run(context.Background(), liveSettings())
	items := app(res, stuckqueue.AppSonarr).Items
	if len(items) != 1 || items[0].State != stuckqueue.StateDue ||
		!slices.Equal(items[0].Actions, []stuckqueue.Action{stuckqueue.ActionRegrab, stuckqueue.ActionRemove}) {
		t.Fatalf("items = %+v, want the download listed from the computed snapshot", items)
	}
	after, _ := e.rowOf(t, "D2")
	if after != before {
		t.Fatalf("row changed:\n got %+v\nwant %+v", after, before)
	}
	if dms := e.dmsCopy(); len(dms) != 0 {
		t.Fatalf("dms = %q", dms)
	}
}

func TestRun_ClearHonoursHoldAndCap(t *testing.T) {
	t.Parallel()
	hold := newRunEnv(t)
	hold.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	dry := liveSettings()
	dry.DryRun = true
	res := hold.agedRun(dry)
	items := app(res, stuckqueue.AppSonarr).Items
	row, _ := hold.rowOf(t, "D1")
	if row.State != "held" || len(items) != 1 || items[0].State != stuckqueue.StateHeld ||
		len(deletes(hold.sonarr.writesCopy())) != 0 {
		t.Fatalf("dry run: row = %+v, items = %+v", row, items)
	}
	capped := newRunEnv(t)
	var recs []map[string]any
	for i := range 21 {
		recs = append(recs, rawRec(i+1, fmt.Sprintf("D%02d", i), fmt.Sprintf("Show %d", i), i+1, true, notUpgrade))
	}
	capped.sonarr.set(recs...)
	res = capped.agedRun(liveSettings())
	ar := app(res, stuckqueue.AppSonarr)
	if ar.Cleared != 20 || ar.WouldClear != 1 || !res.CapHit || len(ar.Items) != 1 ||
		ar.Items[0].State != stuckqueue.StateHeld {
		t.Fatalf("capped: result = %+v", ar)
	}
	rows, err := capped.db.ListStuckInState(context.Background(), "cleared")
	if err != nil || len(rows) != 20 {
		t.Fatalf("cleared rows = %d, err = %v", len(rows), err)
	}
}

func TestRun_ClearNotFoundCountsAsDone(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	e.sonarr.failDelete(http.StatusNotFound, false)
	res := e.agedRun(liveSettings())
	row, _ := e.rowOf(t, "D1")
	if row.State != "cleared" || app(res, stuckqueue.AppSonarr).Cleared != 1 {
		t.Fatalf("row = %+v, result = %+v", row, app(res, stuckqueue.AppSonarr))
	}
	if strings.Contains(e.logs.String(), "clear failed") {
		t.Fatalf("logs = %s", e.logs.String())
	}
}

func TestRun_ImportInflightNotCleared(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(1, "D1", "Flash", 19, true, notUpgrade))
	now := e.clock.Now()
	imp := &stuckqueue.ImportCmd{CommandID: 42, StartedAt: now.Add(-time.Minute), Files: stuckqueue.Files{N: 1, M: 1}}
	seedRows(t, e.db, stuckqueue.ToRowForTest(stuckqueue.Snapshot{
		Key: sonarrKey("D1"), State: stuckqueue.StateImportInflight, FirstSeen: now.Add(-7 * time.Hour),
		NotifiedAt: now.Add(-time.Hour), Import: imp,
	}))
	res := e.runner.Run(context.Background(), liveSettings())
	items := app(res, stuckqueue.AppSonarr).Items
	if n := len(deletes(e.sonarr.writesCopy())); n != 0 {
		t.Fatalf("deleted %d while an import ran", n)
	}
	if len(items) != 1 || items[0].State != stuckqueue.StateImportInflight || len(items[0].Actions) != 0 {
		t.Fatalf("items = %+v", items)
	}
	if row, _ := e.rowOf(t, "D1"); row.State != "import_inflight" {
		t.Fatalf("row = %+v", row)
	}
}

func TestDeadColumns_OldTableNeverWritten(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.agedRun(liveSettings())
	e.sonarr.set()
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	raw, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	row := raw.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'stuck_queue_downloads'`)
	if err = row.Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("legacy stuck_queue_downloads table still exists")
	}
}

func TestF10_SendFailureKeepsClaimAndOutboxRetries(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.runner.Run(context.Background(), liveSettings())
	sends := 0
	e.failingSends(&sends, errors.New("discord down"))
	e.clock.Add(6 * time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	row, _ := e.rowOf(t, "D2")
	if sends != 1 || row.State != "notified" {
		t.Fatalf("sends = %d, row = %+v; want one failed send and the claim kept", sends, row)
	}
	ok := e.sendCounter()
	for range 3 {
		e.clock.Add(time.Hour)
		e.runner.Run(context.Background(), liveSettings())
		e.disp.Flush(context.Background(), e.clock.Now())
	}
	if *ok != 1 {
		t.Fatalf("retries = %d, want exactly one", *ok)
	}
}

func TestF10_GiveUpReleasesClaim(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	sends := 0
	e.failingSends(&sends, errors.New("discord down"))
	e.agedRun(liveSettings())
	e.clock.Add(25 * time.Hour)
	e.disp.Flush(context.Background(), e.clock.Now())
	if row, _ := e.rowOf(t, "D2"); row.State != "due" {
		t.Fatalf("row = %+v, want the claim released after the outbox gave up", row)
	}
	ok := e.sendCounter()
	e.clock.Add(time.Hour)
	e.runner.Run(context.Background(), liveSettings())
	if *ok != 1 {
		t.Fatalf("sends after release = %d, want 1", *ok)
	}
}

func TestF10_ClaimedRowIsSentAfterCrash(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.sonarr.set(rawRec(2, "D2", "NOVA", 1, false, sample))
	e.runner.Wake = func() {}
	e.agedRun(liveSettings())
	if row, _ := e.rowOf(t, "D2"); row.State != "notified" || len(e.dmsCopy()) != 0 {
		t.Fatalf("row = %+v, dms %q; want claimed and nothing sent", row, e.dmsCopy())
	}
	outbox.New(e.db, envSender{e}, slog.New(slog.DiscardHandler)).Flush(context.Background(), e.clock.Now())
	if dms := e.dmsCopy(); len(dms) != 1 || !strings.Contains(dms[0], "NOVA") {
		t.Fatalf("dms = %q, want one owner DM listing the claimed download", dms)
	}
}
