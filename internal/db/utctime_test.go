package db_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite" // raw connection, for asserting stored text

	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
)

// modernc.org/sqlite stores a [time.Time] as RFC3339 text carrying the writing
// process's local offset, and SQLite compares DATETIME columns as strings — so
// two values with different offsets compare by their digits, not their
// instants. Every staleness sweep is such a comparison, which means a hung run
// or a due pending outcome can simply stop being found. These tests pin both
// halves of the fix: new writes are UTC, and existing rows were rewritten.

func tempDBPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "utc.db")
}

// rawQuery reads a single value. Note every timestamp query below CASTs to
// TEXT: the driver parses a DATETIME column into a [time.Time] and, scanning
// that into a string, re-renders it as RFC3339Nano — so without the cast a
// test sees the driver's rendering rather than the bytes actually stored.
func rawQuery(t *testing.T, path, query string) string {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var got string
	if err = raw.QueryRow(query).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

func rawExec(t *testing.T, path string, stmts ...string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, s := range stmts {
		if _, err = raw.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
}

// TestTimestampsAreStoredAsUTC pins the write side: every DATETIME this
// package binds must carry a Z, never a local offset, or it cannot be
// text-compared against the others.
func TestTimestampsAreStoredAsUTC(t *testing.T) {
	t.Parallel()
	path := tempDBPath(t)
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "tester",
		What: "cant_play", Title: "UTC Fixture",
	}
	lifecycletest.Incident(t, d, inc)
	if err = d.AddReporter(ctx, inc.ID, "alice", "discord", "d-alice"); err != nil {
		t.Fatal(err)
	}
	po := &db.PendingOutcome{MediaType: "tv", Title: "UTC Fixture", StartedAt: time.Now()}
	lifecycletest.Track(t, d, inc.ID, po, time.Now().Add(time.Minute))
	d.Close()

	for _, q := range []string{
		"SELECT CAST(created_at AS TEXT) FROM incidents LIMIT 1",
		"SELECT CAST(updated_at AS TEXT) FROM incidents LIMIT 1",
		"SELECT CAST(verify_next_check AS TEXT) FROM incidents LIMIT 1",
		"SELECT CAST(reported_at AS TEXT) FROM incident_reporters LIMIT 1",
	} {
		got := rawQuery(t, path, q)
		if !strings.HasSuffix(got, "+00:00") {
			t.Errorf("%s stored %q; want a UTC value (+00:00), or it cannot be "+
				"text-compared against timestamps written at another offset", q, got)
		}
		if strings.Contains(got, "EDT") || strings.Contains(got, "EST") {
			t.Errorf("%s stored %q in Go's time.String() layout; SQLite cannot parse "+
				"that and it carries a local offset", q, got)
		}
	}
}

func TestMain(m *testing.M) {
	// Run this package's tests in a non-UTC zone, so a regression that lets a
	// local offset reach the database is observable here rather than only on
	// the deployed host. Set before any test runs, via the environment rather
	// than by reassigning time.Local.
	if os.Getenv("TZ") == "" {
		os.Setenv("TZ", "America/New_York")
	}
	os.Exit(m.Run())
}
