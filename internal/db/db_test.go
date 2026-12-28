package db_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
)

func t20() time.Time { return time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC) }

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func openDB(t *testing.T, path string) *db.DB {
	t.Helper()
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func rawOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	raw, err := sql.Open(
		"sqlite",
		path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_time_format=sqlite&_timezone=UTC",
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	return raw
}

func mustExec(t *testing.T, raw execer, q string, args ...any) {
	t.Helper()
	if _, err := raw.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "test-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	d, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestCreateAndGetIncident(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{
		Status:     db.StatusOpen,
		Source:     "discord",
		ReportedBy: "alice",
		What:       "cant_play",
		Title:      "Breaking Bad",
		Details:    "won't load",
	}
	lifecycletest.Incident(t, d, inc)
	if inc.ID == "" {
		t.Fatal("expected ID to be set")
	}

	got, err := d.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Title != inc.Title {
		t.Errorf("title: got %q want %q", got.Title, inc.Title)
	}
	if got.Status != db.StatusOpen {
		t.Errorf("status: got %q want %q", got.Status, db.StatusOpen)
	}
}

func TestFindOpenByTitle_Dedup(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{
		Status:     db.StatusOpen,
		Source:     "seerr",
		ReportedBy: "bob",
		What:       "cant_play",
		Title:      "The Wire",
	}
	lifecycletest.Incident(t, d, inc)

	found, err := d.FindOpenByTitle(ctx, "The Wire")
	if err != nil {
		t.Fatal(err)
	}
	if found.ID != inc.ID {
		t.Errorf("got %q want %q", found.ID, inc.ID)
	}

	// Resolved incidents should not match.
	lifecycletest.MoveTo(t, d, inc.ID, db.StatusResolved)
	_, err = d.FindOpenByTitle(ctx, "The Wire")
	if !errors.Is(err, db.ErrNotFound) {
		t.Errorf("expected ErrNotFound for resolved incident, got %v", err)
	}
}

const testIncidentCount = 3

func TestCountOpenIncidents(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	for i := range testIncidentCount {
		lifecycletest.Incident(t, d, &db.Incident{
			Status:     db.StatusOpen,
			Source:     "discord",
			ReportedBy: "user",
			What:       "cant_play",
			Title:      string(rune('A' + i)),
		})
	}

	n, err := d.CountOpenIncidents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != testIncidentCount {
		t.Errorf("count: got %d want %d", n, testIncidentCount)
	}
}

func TestLogAndListActions(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord",
		ReportedBy: "x", What: "cant_play", Title: "T",
	}
	lifecycletest.Incident(t, d, inc)

	a := &db.ActionLog{
		IncidentID:  inc.ID,
		Action:      "refresh_links",
		Params:      map[string]any{"torrent": "foo"},
		TriggeredBy: "agent",
		Status:      db.ActionApplied,
	}
	if err := d.LogAction(ctx, a); err != nil {
		t.Fatal(err)
	}
	if a.ID == "" {
		t.Fatal("expected ID")
	}

	now := time.Now()
	actions, err := d.ListActions(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 1 {
		t.Fatalf("got %d actions want 1", len(actions))
	}
	got := actions[0]
	if got.Action != "refresh_links" {
		t.Errorf("action: %q", got.Action)
	}
	if got.AppliedAt == nil || got.AppliedAt.Before(now.Add(-time.Second)) {
		t.Error("applied_at not set correctly")
	}
}

const testReporterCount = 2

func TestReporters(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord",
		ReportedBy: "a", What: "cant_play", Title: "T",
	}
	lifecycletest.Incident(t, d, inc)

	base, err := d.ListReporters(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"alice", "bob", "alice"} { // alice twice → dedup
		if err = d.AddReporter(ctx, inc.ID, r, "discord", ""); err != nil {
			t.Fatal(err)
		}
	}

	reporters, err := d.ListReporters(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reporters) != len(base)+testReporterCount {
		t.Errorf("reporters: got %d want %d more than %d", len(reporters), testReporterCount, len(base))
	}
}

// TestReporters_DedupeSameDiscordUserDifferentDisplayName reproduces the
// duplicate-DM bug: the same Discord user reports under two different display
// names (a nickname change between calls, or a retried /report interaction).
// The partial unique index on (incident_id, discord_user_id) must reject the
// second row at write time, so a single person is stored — and therefore
// notified — exactly once, regardless of which reader is used.
func TestReporters_DedupeSameDiscordUserDifferentDisplayName(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord",
		ReportedBy: "fixture", What: "cant_play", Title: "T",
	}
	lifecycletest.Incident(t, d, inc)

	if err := d.AddReporter(ctx, inc.ID, "alice", "discord", "discord-user-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.AddReporter(ctx, inc.ID, "alice-new-nick", "discord", "discord-user-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.AddReporter(ctx, inc.ID, "bob", "discord", "discord-user-2"); err != nil {
		t.Fatal(err)
	}

	// Structural guarantee: the second nick for discord-user-1 never became a row.
	reporters, err := d.ListReporters(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reporters) != 3 {
		t.Errorf("reporter rows: got %d want 3 (fixture + alice + bob) — %v", len(reporters), reporters)
	}

	ids, err := d.ListDiscordReporterIDs(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("ids: got %d want 2 (one per unique discord user) — %v", len(ids), ids)
	}
}

func TestSettings(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	paused, err := d.IsAutonomousPaused(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if paused {
		t.Error("should not be paused by default")
	}

	if setErr := d.SetSetting(ctx, "autonomous_paused", "true"); setErr != nil {
		t.Fatal(setErr)
	}
	paused, err = d.IsAutonomousPaused(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !paused {
		t.Error("should be paused after setting")
	}
}

// TestPendingOutcome_SetGetClear covers the basic CRUD lifecycle: not found
// before anything is set, round-trips through JSON correctly.
func TestPendingOutcome_SetGetClear(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{
		Status:     db.StatusVerifying,
		Source:     "discord",
		ReportedBy: "x",
		What:       "cant_play",
		Title:      "Rick and Morty",
	}
	lifecycletest.Incident(t, d, inc)

	if _, err := d.GetPendingOutcome(ctx, inc.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected ErrNotFound before anything is set, got %v", err)
	}

	po := &db.PendingOutcome{
		MediaType: "tv", Title: "Rick and Morty", Season: 9, Episode: 9,
		StartedAt: time.Now(), LastStage: "searching",
	}
	lifecycletest.Track(t, d, inc.ID, po, time.Now().Add(5*time.Minute))
	got, err := d.GetPendingOutcome(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Rick and Morty" || got.Season != 9 || got.Episode != 9 || got.LastStage != "searching" {
		t.Fatalf("got %+v", got)
	}

	lifecycletest.MoveTo(t, d, inc.ID, db.StatusResolved)
	if _, getErr := d.GetPendingOutcome(ctx, inc.ID); !errors.Is(getErr, db.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after clearing, got %v", getErr)
	}
}

// last_disruption (RecordDisruption/LastDisruption) no longer exists as a
// dedicated table/method pair — LastDisruption is now a query journal.Journal
// answers over incident_events. See internal/journal/journal_test.go for its
// equivalent coverage (no rows before anything is recorded, and the most
// recent disruptive action_applied event always wins).

func TestOpen_EnablesWALAndForeignKeys(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	mode, err := d.JournalModeForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode: got %q, want %q (Open's DSN previously used mattn/go-sqlite3 "+
			"syntax that modernc.org/sqlite silently ignores)", mode, "wal")
	}

	fkOn, err := d.ForeignKeysEnabledForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !fkOn {
		t.Error("foreign_keys: got disabled, want enabled")
	}
}

func TestOpen_ForeignKeyCascadeDeletesChildren(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "alice", What: "cant_play", Title: "X"}
	lifecycletest.Incident(t, d, inc)
	if err := d.AddReporter(ctx, inc.ID, "alice", "discord", "123"); err != nil {
		t.Fatal(err)
	}
	action := &db.ActionLog{
		IncidentID: inc.ID, Action: "clear_jellyfin_cache", TriggeredBy: "agent", Status: db.ActionApplied,
	}
	if err := d.LogAction(ctx, action); err != nil {
		t.Fatal(err)
	}
	const insertEvent = `INSERT INTO incident_events (incident_id, at, kind, payload, source)
		VALUES (?, ?, 'llm_round', '{}', 'live')`
	if err := d.ExecForTest(ctx, insertEvent, inc.ID, time.Now()); err != nil {
		t.Fatal(err)
	}

	// No exported DeleteIncident exists (the app never deletes incidents), so
	// exercise the cascade directly against the write pool.
	if err := d.ExecForTest(ctx, `DELETE FROM incidents WHERE id = ?`, inc.ID); err != nil {
		t.Fatalf("delete incident: %v", err)
	}

	if actions, err := d.ListActions(ctx, inc.ID); err != nil || len(actions) != 0 {
		t.Errorf("actions_log: got %d rows, err %v; want cascade-deleted", len(actions), err)
	}
	if reporters, err := d.ListReporters(ctx, inc.ID); err != nil || len(reporters) != 0 {
		t.Errorf("incident_reporters: got %d rows, err %v; want cascade-deleted", len(reporters), err)
	}
	if events, err := d.EventsSince(ctx, inc.ID, 0); err != nil || len(events) != 0 {
		t.Errorf("incident_events: got %d rows, err %v; want cascade-deleted", len(events), err)
	}
}

func TestOpen_Idempotent(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/reopen.db"

	first, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	firstVersions, err := first.SchemaVersionsForTest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := first.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	second, err := db.Open(path)
	if err != nil {
		t.Fatalf("reopening an already-migrated database should not error: %v", err)
	}
	t.Cleanup(func() { second.Close() })

	secondVersions, err := second.SchemaVersionsForTest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(firstVersions) != len(secondVersions) {
		t.Fatalf("schema_version grew on reopen: first %v, second %v", firstVersions, secondVersions)
	}

	// And the database still works normally afterward.
	inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "bob", What: "cant_play", Title: "Y"}
	lifecycletest.Incident(t, second, inc)
}

func TestOpen_FreshInitializesSchema29(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	versions, err := d.SchemaVersionsForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(versions, []int{29}) {
		t.Fatalf("schema_version = %v, want [29]", versions)
	}
	n, err := d.QueryIntForTest(ctx, `SELECT COUNT(*) FROM sqlite_master
		WHERE name IN ('incident_media', 'idx_incident_media_lookup', 'incident_health')`)
	if err != nil || n != 3 {
		t.Fatalf("v29 objects = %d (err %v), want 3", n, err)
	}
}

func TestOpen_ExistingSchema29Succeeds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "prod-v29.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "carol", What: "cant_play", Title: "Z"}
	lifecycletest.Incident(t, d, inc)
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}

	raw := rawOpen(t, path)
	for v := 1; v < 29; v++ {
		mustExec(t, raw, `INSERT INTO schema_version (version, name) VALUES (?, ?)`, v, "historical")
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := db.Open(path)
	if err != nil {
		t.Fatalf("opening existing v29 database failed: %v", err)
	}
	t.Cleanup(func() { reopened.Close() })

	versions, err := reopened.SchemaVersionsForTest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 29 || versions[len(versions)-1] != 29 {
		t.Fatalf("schema_version mutated on open: %v", versions)
	}
	got, err := reopened.GetIncident(context.Background(), inc.ID)
	if err != nil || got.Title != "Z" {
		t.Fatalf("existing incident = %+v, err = %v", got, err)
	}
}

func TestOpen_MigratesPopulatedV28ToV29(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prod-v28-migrate.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "carol",
		What: "cant_play", Title: "Z", JellyfinItemID: "item-z", Details: "[media_type:tv] S01E02 broken",
	}
	lifecycletest.Incident(t, d, inc)
	if _, err = d.AddSeerrIssue(ctx, inc.ID, "7"); err != nil {
		t.Fatal(err)
	}
	if err = d.SaveIncidentPseudonyms(ctx, inc.ID, []db.PseudonymEntry{
		{Kind: "user", Token: "user-1", RealValue: "Carol", NormValue: "carol"},
	}); err != nil {
		t.Fatal(err)
	}
	before, err := d.QueryIntForTest(ctx, `SELECT COUNT(*) FROM incident_events`)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}

	raw := rawOpen(t, path)
	mustExec(t, raw, `DROP TABLE incident_media`)
	mustExec(t, raw, `DROP TABLE incident_health`)
	mustExec(t, raw, `UPDATE schema_version SET version = 28, name = 'schema_v28' WHERE version = 29`)
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}

	migrated, err := db.Open(path)
	if err != nil {
		t.Fatalf("migrating v28 to v29 failed: %v", err)
	}
	assertMigratedV29(t, migrated, inc, before)
	if err = migrated.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openDB(t, path)
	versions, err := reopened.SchemaVersionsForTest(ctx)
	if err != nil || !slices.Equal(versions, []int{28, 29}) {
		t.Fatalf("schema_version after reopen = %v (err %v), want [28 29]", versions, err)
	}
}

func assertMigratedV29(t *testing.T, d *db.DB, inc *db.Incident, wantEvents int) {
	t.Helper()
	ctx := context.Background()
	versions, err := d.SchemaVersionsForTest(ctx)
	if err != nil || !slices.Equal(versions, []int{28, 29}) {
		t.Fatalf("schema_version = %v (err %v), want [28 29]", versions, err)
	}
	got, err := d.GetIncident(ctx, inc.ID)
	if err != nil || got.Title != "Z" || got.Details != inc.Details || got.JellyfinItemID != "item-z" ||
		got.Media != nil {
		t.Fatalf("migrated incident = %+v (err %v)", got, err)
	}
	events, err := d.QueryIntForTest(ctx, `SELECT COUNT(*) FROM incident_events`)
	if err != nil || events != wantEvents {
		t.Fatalf("events = %d (err %v), want %d", events, err, wantEvents)
	}
	reporters, err := d.ListReporters(ctx, inc.ID)
	if err != nil || !slices.Equal(reporters, []string{"carol"}) {
		t.Fatalf("reporters = %v (err %v)", reporters, err)
	}
	issues, err := d.ListSeerrIssueIDs(ctx, inc.ID)
	if err != nil || !slices.Equal(issues, []string{"7"}) {
		t.Fatalf("seerr issues = %v (err %v)", issues, err)
	}
	names, err := d.ListIncidentPseudonyms(ctx, inc.ID)
	if err != nil || len(names) != 1 {
		t.Fatalf("pseudonyms = %v (err %v)", names, err)
	}
	if err = d.SetIncidentMedia(ctx, inc.ID, db.MediaInfo{MediaType: db.MediaTV, TmdbID: 5}); err != nil {
		t.Fatalf("SetIncidentMedia after migration: %v", err)
	}
	if err = d.SetIncidentHealth(ctx, db.IncidentHealth{IncidentID: inc.ID, Degraded: []byte(`[]`)}); err != nil {
		t.Fatalf("SetIncidentHealth after migration: %v", err)
	}
}

func TestOpen_RejectsUnsupportedSchemaVersion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{
			name: "older than 28",
			setup: func(t *testing.T, path string) {
				t.Helper()
				openDB(t, path).Close()
				rawExec(t, path, `UPDATE schema_version SET version = 27 WHERE version = 29`)
			},
		},
		{
			name: "newer than 29",
			setup: func(t *testing.T, path string) {
				t.Helper()
				openDB(t, path).Close()
				rawExec(t, path, `INSERT INTO schema_version (version, name) VALUES (30, 'future')`)
			},
		},
		{
			name: "empty schema_version",
			setup: func(t *testing.T, path string) {
				t.Helper()
				openDB(t, path).Close()
				rawExec(t, path, `DELETE FROM schema_version`)
			},
		},
		{
			name: "legacy without schema_version",
			setup: func(t *testing.T, path string) {
				t.Helper()
				rawExec(t, path, `CREATE TABLE incidents (id TEXT PRIMARY KEY)`)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "bad.db")
			tc.setup(t, path)
			_, err := db.Open(path)
			if err == nil {
				t.Fatalf("expected Open to reject %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "29") {
				t.Errorf("error should mention schema version 29, got: %v", err)
			}
		})
	}
}

func TestOpen_ForeignKeysOnForEveryConnection(t *testing.T) {
	t.Parallel()
	d := openDB(t, filepath.Join(t.TempDir(), "fk.db"))
	fks, err := d.ForeignKeysPerConnForTest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fks, []int{1, 1, 1, 1, 1}) {
		t.Fatalf("foreign_keys per connection %v", fks)
	}
}

func TestOpen_HoldsSharedLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shared.db")
	first := openDB(t, path)
	second := openDB(t, path)
	if _, err := db.LockExclusiveForTest(path); !errors.Is(err, db.ErrLocked) {
		t.Fatalf("exclusive lock while open: %v", err)
	}
	info, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("lock file mode %v", info.Mode().Perm())
	}
	first.Close()
	second.Close()
	release, err := db.LockExclusiveForTest(path)
	if err != nil {
		t.Fatalf("exclusive lock after close: %v", err)
	}
	release()
}

func TestOpen_FailsFastWhileExclusiveLockHeld(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "locked.db")
	openDB(t, path).Close()
	release, err := db.LockExclusiveForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err = db.Open(path); !errors.Is(err, db.ErrLocked) {
		t.Fatalf("Open while exclusive lock held: %v", err)
	}
}

func TestOpen_ReadPoolNotBlockedByWriteTransaction(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	txn, err := d.BeginWriteTxForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer txn.Rollback()
	// SQLite doesn't actually take the write lock until the first write
	// statement in the transaction runs.
	const touchSetting = `UPDATE settings SET value = value WHERE key = 'autonomous_paused'`
	if _, execErr := txn.ExecContext(ctx, touchSetting); execErr != nil {
		t.Fatal(execErr)
	}

	done := make(chan error, 1)
	go func() { done <- d.PingReadForTest(ctx) }()

	select {
	case readErr := <-done:
		if readErr != nil {
			t.Fatalf("read pool query failed while a write transaction was open "+
				"(WAL not actually enabled?): %v", readErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read pool query did not complete while a write transaction was open — " +
			"reads are blocking on writes, defeating the point of splitting the pools")
	}
}

func TestSeerrIssues(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{Status: db.StatusOpen, Source: "seerr", ReportedBy: "alice", What: "cant_play", Title: "Andor"}
	lifecycletest.Incident(t, d, inc)
	for _, id := range []string{"12", "13", "12"} {
		if _, err := d.AddSeerrIssue(ctx, inc.ID, id); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.ListSeerrIssueIDs(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "12,13" {
		t.Errorf("issue ids = %v, want [12 13]", got)
	}
}

func newClaimIncident(t *testing.T, d *db.DB) string {
	t.Helper()
	inc := &db.Incident{Status: db.StatusOpen, Source: "seerr", ReportedBy: "alice", What: "cant_play", Title: "Andor"}
	lifecycletest.Incident(t, d, inc)
	return inc.ID
}

func TestClaimReporterNote_Gap(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	id := newClaimIncident(t, d)
	t0 := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

	for _, c := range []struct {
		at   time.Time
		gap  time.Duration
		want bool
	}{
		{t0, 30 * time.Minute, true},
		{t0.Add(10 * time.Minute), 30 * time.Minute, false},
		{t0.Add(31 * time.Minute), 30 * time.Minute, true},
		{t0.Add(31 * time.Minute), 0, true},
	} {
		got, err := d.ClaimReporterNote(ctx, id, c.at, c.gap)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("claim at %s gap %s = %v, want %v", c.at.Sub(t0), c.gap, got, c.want)
		}
	}
}

func TestClaimReporterNote_Race(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	id := newClaimIncident(t, d)
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

	results := make(chan bool, 10)
	errs := make(chan error, 10)
	for range 10 {
		go func() {
			ok, err := d.ClaimReporterNote(ctx, id, now, 30*time.Minute)
			errs <- err
			results <- ok
		}()
	}
	wins := 0
	for range 10 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if <-results {
			wins++
		}
	}
	if wins != 1 {
		t.Errorf("claims won = %d, want 1", wins)
	}
}

func TestAddSeerrIssue_ReportsInsert(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	id := newClaimIncident(t, d)

	for i, want := range []bool{true, false} {
		got, err := d.AddSeerrIssue(ctx, id, "12")
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("call %d inserted = %v, want %v", i+1, got, want)
		}
	}
}

func TestListActions_DistinctAppliedAt(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	inc := &db.Incident{Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "T"}
	lifecycletest.Incident(t, d, inc)
	first := time.Now().Add(-time.Hour).UTC()
	for _, at := range []time.Time{first, time.Now().UTC()} {
		if err := d.LogAction(ctx, &db.ActionLog{
			IncidentID:  inc.ID,
			Action:      "restart_jellyfin",
			TriggeredBy: "agent",
			Status:      db.ActionApplied,
			AppliedAt:   &at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	actions, err := d.ListActions(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 2 || !actions[0].AppliedAt.Equal(first) {
		t.Errorf("first applied_at = %v, want %v", actions[0].AppliedAt, first)
	}
}

func TestFindUnresolvedByTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	create := func(d *db.DB, status db.IncidentStatus, title string) *db.Incident {
		t.Helper()
		inc := &db.Incident{
			Status: status, Source: "media-agent", ReportedBy: "media-agent", What: "stuck_read", Title: title,
		}
		lifecycletest.Incident(t, d, inc)
		return inc
	}

	for _, st := range []db.IncidentStatus{
		db.StatusOpen, db.StatusInvestigating, db.StatusVerifying, db.StatusReopened,
		db.StatusManualTestNeeded, db.StatusBlocked, db.StatusAgentFixed,
	} {
		t.Run(string(st), func(t *testing.T) {
			t.Parallel()
			d := openTestDB(t)
			inc := create(d, st, "The Wire (2002)")
			got, err := d.FindUnresolvedByTitle(ctx, "the wire")
			if err != nil || got.ID != inc.ID {
				t.Errorf("got %v, %v want %s", got, err, inc.ID)
			}
		})
	}

	t.Run("resolved", func(t *testing.T) {
		t.Parallel()
		d := openTestDB(t)
		create(d, db.StatusResolved, "The Wire")
		if _, err := d.FindUnresolvedByTitle(ctx, "The Wire"); !errors.Is(err, db.ErrNotFound) {
			t.Errorf("got %v", err)
		}
	})

	t.Run("resolved and unresolved", func(t *testing.T) {
		t.Parallel()
		d := openTestDB(t)
		create(d, db.StatusResolved, "The Wire")
		want := create(d, db.StatusAgentFixed, "The Wire")
		got, err := d.FindUnresolvedByTitle(ctx, "The Wire")
		if err != nil || got.ID != want.ID {
			t.Errorf("got %v, %v want %s", got, err, want.ID)
		}
	})

	t.Run("wildcards are literal", func(t *testing.T) {
		t.Parallel()
		d := openTestDB(t)
		create(d, db.StatusOpen, "Fifty Off")
		for _, q := range []string{"%", "Fifty_Off", "F%"} {
			if _, err := d.FindUnresolvedByTitle(ctx, q); !errors.Is(err, db.ErrNotFound) {
				t.Errorf("%q: got %v", q, err)
			}
		}
	})
}

func TestReporterNameByDiscordID(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "x", What: "cant_play", Title: "T",
	}
	lifecycletest.Incident(t, d, inc)
	if err := d.AddReporter(ctx, inc.ID, "Sam", "discord", "90210"); err != nil {
		t.Fatal(err)
	}

	got, err := d.ReporterNameByDiscordID(ctx, inc.ID, "90210")
	if err != nil || got != "Sam" {
		t.Errorf("name = %q (err %v), want Sam", got, err)
	}
	for name, args := range map[string][2]string{
		"unknown user":     {inc.ID, "1"},
		"unknown incident": {"nope", "90210"},
		"empty user":       {inc.ID, ""},
	} {
		if _, err = d.ReporterNameByDiscordID(ctx, args[0], args[1]); !errors.Is(err, db.ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
}

func TestParseEpisodeRef_Separators(t *testing.T) {
	t.Parallel()
	for _, details := range []string{
		"Season 2, Episode 5",
		"Season 2 - Episode 5",
		"Season 2: Episode 5",
		"season 2 ep 5",
	} {
		s, e, ok := db.ParseEpisodeRef("Some Show", details)
		if !ok || s != 2 || e != 5 {
			t.Errorf("ParseEpisodeRef(%q) = (%d, %d, %v), want (2, 5, true)", details, s, e, ok)
		}
	}
}
