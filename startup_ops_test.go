package main

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/operation"
)

func runningOps(t *testing.T, ids ...string) *db.DB {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	for _, id := range ids {
		spec := operation.Spec{
			Subject: operation.Subject{Kind: operation.SubjectIncident, ID: id}, Kind: operation.KindReplace,
			Title: "Show S01", Source: []byte(`{}`),
			Steps: []operation.Step{
				{Kind: operation.StepDeleteFile, App: "sonarr", FileID: 3, Path: "/tv/e1.mkv", Size: 10, MediaID: 5},
				{Kind: operation.StepSearch, App: "sonarr", Command: "SeasonSearch", MediaID: 5, Season: 1},
			},
		}
		_, err = database.ApplyOperation(context.Background(), 0, func(operation.Op) (operation.Op, error) {
			return operation.Next(operation.Op{}, operation.Event{Kind: operation.Created, At: time.Now(), Spec: &spec})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return database
}

func TestStartup_InterruptLogsEachOpID(t *testing.T) {
	t.Parallel()
	database := runningOps(t, "inc-a", "inc-b")
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	if err := interruptOperations(context.Background(), database, log); err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	for _, want := range []string{
		"level=WARN msg=\"operations: interrupted 2 at startup\"",
		"operations: interrupted op=1 subject=incident:inc-a step=0",
		"operations: interrupted op=2 subject=incident:inc-b step=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log is missing %q:\n%s", want, out)
		}
	}
}

func TestStartup_InterruptNothingLogsInfo(t *testing.T) {
	t.Parallel()
	database := runningOps(t)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	if err := interruptOperations(context.Background(), database, log); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(buf.String(), "level=INFO msg=\"operations: interrupted 0 at startup\"") {
		t.Errorf("log = %s, want an INFO line for zero ops", buf.String())
	}
}

func TestServe_InterruptFailureAbortsStartup(t *testing.T) {
	t.Parallel()
	database, err := db.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = database.Close(); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	a := &app{database: database, log: slog.New(slog.NewTextHandler(&buf, nil))}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	if err = a.serve(ctx, stop); err == nil {
		t.Fatal("serve succeeded with closed database, want interrupt error")
	}
	if ctx.Err() == nil {
		t.Error("serve did not cancel context on interrupt failure")
	}
	if strings.Contains(buf.String(), "media-fixer started") {
		t.Errorf("serve continued startup after interrupt failure:\n%s", buf.String())
	}
}
