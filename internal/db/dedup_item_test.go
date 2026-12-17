package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident/lifecycle"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
)

func openDecide(cur lifecycle.Snapshot) (db.Decision, error) {
	cur.In.Limits = lifecycle.Limits{MaxActions: 3, SystemicThreshold: 5, Minute: time.Minute}
	d, err := lifecycle.Next(cur, lifecycle.Event{Kind: lifecycle.Reported}, time.Now())
	return db.Decision{Decision: d}, err
}

func TestCreateFromReport_DedupByItemIDAndPreservesFoldedDetails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openTestDB(t)

	first := lifecycletest.SeedReport(t, d, &db.NewIncident{
		Source:         "seerr",
		ReportedBy:     "alice",
		What:           "cant_play",
		Title:          "SpongeBob S02E01",
		JellyfinItemID: "44aced72ed54fc12b8b31656e182a203",
		Details:        "won't start",
	}, lifecycletest.Spec{State: lifecycle.ManualTestNeeded, Reason: lifecycle.ReasonNeedsOwner})

	applied, err := d.CreateFromReport(ctx, &db.NewIncident{
		Source:         "seerr",
		ReportedBy:     "alice",
		What:           "cant_play",
		Title:          "SpongeBob SquarePants",
		JellyfinItemID: "44aced72ed54fc12b8b31656e182a203",
		Details:        "still broken on retry",
	}, openDecide)
	if err != nil {
		t.Fatal(err)
	}
	if !applied.Merged || applied.Snap.ID != first.ID {
		t.Fatalf("merged=%v id=%s, want merged into %s", applied.Merged, applied.Snap.ID, first.ID)
	}

	folded, err := d.ListFoldedReports(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(folded) != 1 || folded[0].Details != "still broken on retry" || folded[0].Reporter != "alice" {
		t.Fatalf("folded reports = %+v, want 1 entry with retry details", folded)
	}
}

func TestCreateFromReport_KeepsDifferentEpisodesAndProblemFamiliesSeparate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openTestDB(t)

	base, err := d.CreateFromReport(ctx, &db.NewIncident{
		Source:         "seerr",
		ReportedBy:     "alice",
		What:           "cant_play",
		Title:          "SpongeBob",
		JellyfinItemID: "series-123",
		Details:        "[media_type:tv] S01E03 won't play",
	}, openDecide)
	if err != nil {
		t.Fatal(err)
	}

	diffEp, err := d.CreateFromReport(ctx, &db.NewIncident{
		Source:         "seerr",
		ReportedBy:     "bob",
		What:           "cant_play",
		Title:          "SpongeBob",
		JellyfinItemID: "series-123",
		Details:        "[media_type:tv] S02E05 buffers constantly",
	}, openDecide)
	if err != nil {
		t.Fatal(err)
	}
	if diffEp.Merged || diffEp.Snap.ID == base.Snap.ID {
		t.Fatalf("different episodes collapsed: merged=%v id=%s base=%s", diffEp.Merged, diffEp.Snap.ID, base.Snap.ID)
	}

	diffWhat, err := d.CreateFromReport(ctx, &db.NewIncident{
		Source:         "seerr",
		ReportedBy:     "carol",
		What:           "subtitles",
		Title:          "SpongeBob",
		JellyfinItemID: "series-123",
		Details:        "[media_type:tv] S01E03 subtitles missing",
	}, openDecide)
	if err != nil {
		t.Fatal(err)
	}
	if diffWhat.Merged || diffWhat.Snap.ID == base.Snap.ID {
		t.Fatalf("subtitles collapsed into cant_play: merged=%v", diffWhat.Merged)
	}

	baseInc, err := d.GetIncident(ctx, base.Snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	sibs, err := d.FindSiblingIncidents(ctx, baseInc)
	if err != nil {
		t.Fatal(err)
	}
	if len(sibs) != 2 {
		t.Fatalf("siblings = %d, want 2 (S02E05 and subtitles)", len(sibs))
	}
}

func TestEpisodeKey(t *testing.T) {
	t.Parallel()
	cases := []struct {
		title, details, want string
	}{
		{"SpongeBob S02E05", "", "s2e5"},
		{"SpongeBob", "Season 1 Episode 12 broken", "s1e12"},
		{"Show", "2x09 freezes", "s2e9"},
		{"Movie (2024)", "no episode here", ""},
	}
	for _, tc := range cases {
		if got := db.EpisodeKey(tc.title, tc.details); got != tc.want {
			t.Errorf("EpisodeKey(%q, %q) = %q, want %q", tc.title, tc.details, got, tc.want)
		}
	}
}
