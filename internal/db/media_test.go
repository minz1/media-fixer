package db_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
)

func mediaIncident(t *testing.T, d *db.DB, title string) *db.Incident {
	t.Helper()
	return lifecycletest.Incident(t, d, &db.Incident{Source: "seerr", ReportedBy: "a", What: "cant_play", Title: title})
}

func TestIncidentMedia_Checks(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	inc := mediaIncident(t, d, "Show")

	bad := map[string]db.MediaInfo{
		"media_type":                     {MediaType: "music"},
		"tmdb_id":                        {MediaType: db.MediaMovie, TmdbID: -1},
		"season":                         {MediaType: db.MediaTV, Season: new(-1)},
		"episode":                        {MediaType: db.MediaTV, Season: new(1), Episode: new(-1)},
		"incident_media_tv_ep":           {MediaType: db.MediaMovie, Season: new(1)},
		"incident_media_ep_needs_season": {MediaType: db.MediaTV, Episode: new(1)},
	}
	for name, m := range bad {
		if err := d.SetIncidentMedia(ctx, inc.ID, m); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want a CHECK naming it", name, err)
		}
	}
	err := d.SetIncidentHealth(ctx, db.IncidentHealth{IncidentID: inc.ID, Degraded: []byte("not json")})
	if err == nil || !strings.Contains(err.Error(), "json_valid") {
		t.Errorf("degraded_json: err = %v, want json_valid CHECK", err)
	}
	if err = d.SetIncidentMedia(ctx, "missing", db.MediaInfo{MediaType: db.MediaMovie}); err == nil {
		t.Error("media for a missing incident was accepted")
	}
}

func TestIncidentMediaAndHealth_RoundTripAndCascade(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	inc := mediaIncident(t, d, "Show")

	if _, err := d.GetIncidentMedia(ctx, inc.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("media before set: %v", err)
	}
	if _, err := d.GetIncidentHealth(ctx, inc.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("health before set: %v", err)
	}
	if err := d.SetIncidentMedia(ctx, inc.ID, db.MediaInfo{MediaType: db.MediaTV}); err != nil {
		t.Fatal(err)
	}
	want := db.MediaInfo{MediaType: db.MediaTV, TmdbID: 1396, Season: new(4), Episode: new(2)}
	if err := d.SetIncidentMedia(ctx, inc.ID, want); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetIncident(ctx, inc.ID)
	if err != nil || got.Media == nil || got.Media.TmdbID != 1396 || *got.Media.Season != 4 || *got.Media.Episode != 2 {
		t.Fatalf("incident media = %+v (err %v)", got.Media, err)
	}
	all, err := d.ListIncidentMedia(ctx)
	if err != nil || len(all) != 1 || all[inc.ID].TmdbID != 1396 {
		t.Fatalf("ListIncidentMedia = %+v (err %v)", all, err)
	}

	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, degraded := range []string{`["sonarr"]`, `["radarr"]`} {
		if err = d.SetIncidentHealth(ctx, db.IncidentHealth{
			IncidentID: inc.ID, CapturedAt: at, Degraded: []byte(degraded),
		}); err != nil {
			t.Fatal(err)
		}
	}
	health, err := d.GetIncidentHealth(ctx, inc.ID)
	if err != nil || string(health.Degraded) != `["radarr"]` || !health.CapturedAt.Equal(at) {
		t.Fatalf("health = %+v (err %v)", health, err)
	}
	listed, err := d.ListIncidentHealth(ctx)
	if err != nil || len(listed) != 1 || listed[0].IncidentID != inc.ID {
		t.Fatalf("ListIncidentHealth = %+v (err %v)", listed, err)
	}

	if err = d.ExecForTest(ctx, `DELETE FROM incidents WHERE id = ?`, inc.ID); err != nil {
		t.Fatal(err)
	}
	left, err := d.QueryIntForTest(ctx,
		`SELECT (SELECT COUNT(*) FROM incident_media) + (SELECT COUNT(*) FROM incident_health)`)
	if err != nil || left != 0 {
		t.Fatalf("satellite rows after delete = %d (err %v)", left, err)
	}
}

func TestCreateFromReport_MediaIsAtomic(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()

	_, err := d.CreateFromReport(ctx, &db.NewIncident{
		Source: "seerr", ReportedBy: "a", What: "cant_play", Title: "Bad",
		Media: &db.MediaInfo{MediaType: db.MediaMovie, Season: new(1)},
	}, openDecide)
	if err == nil {
		t.Fatal("a report with illegal media was stored")
	}
	n, err := d.QueryIntForTest(ctx, `SELECT COUNT(*) FROM incidents`)
	if err != nil || n != 0 {
		t.Fatalf("incidents after rollback = %d (err %v)", n, err)
	}
}

func dedupReport(title, what string, media *db.MediaInfo) *db.NewIncident {
	return &db.NewIncident{Source: "seerr", ReportedBy: "a", What: what, Title: title, Media: media}
}

func tvEpisode(episode int) *db.MediaInfo {
	return &db.MediaInfo{MediaType: db.MediaTV, TmdbID: 1, Season: new(4), Episode: new(episode)}
}

func TestCreateFromReport_DedupUsesMedia(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	movie := func(tmdb int) *db.MediaInfo { return &db.MediaInfo{MediaType: db.MediaMovie, TmdbID: tmdb} }
	cases := []struct {
		name          string
		first, second *db.NewIncident
		merged        bool
	}{
		{"same episode under another title", dedupReport("Show", "cant_play", tvEpisode(2)),
			dedupReport("Show: Subtitle", "cant_play", tvEpisode(2)), true},
		{"different episodes", dedupReport("Show", "cant_play", tvEpisode(2)),
			dedupReport("Show", "cant_play", tvEpisode(3)), false},
		{"episode and whole season", dedupReport("Show", "cant_play", tvEpisode(2)),
			dedupReport("Show", "cant_play", &db.MediaInfo{MediaType: db.MediaTV, TmdbID: 1, Season: new(4)}), false},
		{"same movie", dedupReport("Dune", "cant_play", movie(10)),
			dedupReport("Dune (2021)", "cant_play", movie(10)), true},
		{"remake with the same title", dedupReport("Dune", "cant_play", movie(10)),
			dedupReport("Dune", "cant_play", movie(11)), false},
		{"movie and show with the same title", dedupReport("Fargo", "cant_play", movie(10)),
			dedupReport("Fargo", "cant_play", &db.MediaInfo{MediaType: db.MediaTV, TmdbID: 10}), false},
		{"audio is not cant_play", dedupReport("Dune", "cant_play", movie(10)),
			dedupReport("Dune", "audio", movie(10)), false},
		{"audio is not subtitles", dedupReport("Dune", "subtitles", movie(10)),
			dedupReport("Dune", "audio", movie(10)), false},
		{"audio folds into audio", dedupReport("Dune", "audio", movie(10)),
			dedupReport("Dune", "audio", movie(10)), true},
		{"other about a title folds into playback", dedupReport("Dune", "cant_play", nil),
			dedupReport("Dune", "other", nil), true},
		{"login stays apart", dedupReport("Dune", "cant_play", nil),
			dedupReport("Dune", "login_failed", nil), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := openTestDB(t)
			first, err := d.CreateFromReport(ctx, tc.first, openDecide)
			if err != nil {
				t.Fatal(err)
			}
			second, err := d.CreateFromReport(ctx, tc.second, openDecide)
			if err != nil {
				t.Fatal(err)
			}
			if second.Merged != tc.merged || (second.Snap.ID == first.Snap.ID) != tc.merged {
				t.Fatalf("merged = %v, want %v", second.Merged, tc.merged)
			}
		})
	}
}

func TestCreateFromReport_TitleDedupIncludesWaitingButPrefersActive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openTestDB(t)

	waiting := lifecycletest.Seed(t, d, lifecycletest.Spec{Title: "Andor", State: lifecycle.ManualTestNeeded})
	folded, err := d.CreateFromReport(ctx, dedupReport("Andor (2022)", "cant_play", nil), openDecide)
	if err != nil || !folded.Merged || folded.Snap.ID != waiting.ID {
		t.Fatalf("merged=%v id=%s (err %v), want fold into %s", folded.Merged, folded.Snap.ID, err, waiting.ID)
	}

	active := lifecycletest.Seed(t, d, lifecycletest.Spec{Title: "Andor", What: "subtitles", State: lifecycle.Open})
	lifecycletest.Force(t, d, active.ID, func(s *lifecycle.Snapshot) { s.Status = lifecycle.Investigating })
	if err = d.ExecForTest(ctx, `UPDATE incidents SET what = 'cant_play' WHERE id = ?`, active.ID); err != nil {
		t.Fatal(err)
	}
	next, err := d.CreateFromReport(ctx, dedupReport("Andor", "cant_play", nil), openDecide)
	if err != nil || next.Snap.ID != active.ID {
		t.Fatalf("folded into %s (err %v), want the active incident %s", next.Snap.ID, err, active.ID)
	}
}

func TestFindIncidentIDBySeerrIssue_PrefersUnfinished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openTestDB(t)

	if _, err := d.FindIncidentIDBySeerrIssue(ctx, "5"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("unlinked issue: %v", err)
	}
	open := lifecycletest.Seed(t, d, lifecycletest.Spec{Title: "A", State: lifecycle.Open})
	done := lifecycletest.Seed(t, d, lifecycletest.Spec{Title: "B", State: lifecycle.Resolved})
	for _, id := range []string{open.ID, done.ID} {
		if _, err := d.AddSeerrIssue(ctx, id, "5"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.FindIncidentIDBySeerrIssue(ctx, "5")
	if err != nil || got != open.ID {
		t.Fatalf("linked = %s (err %v), want %s", got, err, open.ID)
	}
	linked, err := d.ListSeerrIssueIDs(ctx, done.ID)
	if err != nil || !slices.Equal(linked, []string{"5"}) {
		t.Fatalf("issues = %v (err %v)", linked, err)
	}
}

func TestCreateFromReport_FoldBackfillsTmdbIDAndBlocksRemake(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openTestDB(t)

	first, err := d.CreateFromReport(
		ctx,
		dedupReport("Dune", "cant_play", &db.MediaInfo{MediaType: db.MediaMovie}),
		openDecide,
	)
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.CreateFromReport(
		ctx,
		dedupReport("Dune", "cant_play", &db.MediaInfo{MediaType: db.MediaMovie, TmdbID: 841}),
		openDecide,
	)
	if err != nil || !second.Merged || second.Snap.ID != first.Snap.ID {
		t.Fatalf(
			"second merged=%v id=%s (err %v), want fold into %s",
			second.Merged,
			second.Snap.ID,
			err,
			first.Snap.ID,
		)
	}
	media, err := d.GetIncidentMedia(ctx, first.Snap.ID)
	if err != nil || media.TmdbID != 841 {
		t.Fatalf("media = %+v (err %v), want tmdb 841", media, err)
	}
	remake, err := d.CreateFromReport(
		ctx,
		dedupReport("Dune", "cant_play", &db.MediaInfo{MediaType: db.MediaMovie, TmdbID: 438631}),
		openDecide,
	)
	if err != nil || remake.Merged {
		t.Fatalf("remake merged=%v (err %v), want separate incident", remake.Merged, err)
	}
}

func TestCreateFromReport_SameSeerrIssueFoldsAcrossWhatChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openTestDB(t)

	firstReq := dedupReport("Dune", "cant_play", nil)
	firstReq.SeerrIssueID = "77"
	first, err := d.CreateFromReport(ctx, firstReq, openDecide)
	if err != nil {
		t.Fatal(err)
	}
	retryReq := dedupReport("Dune", "audio", nil)
	retryReq.SeerrIssueID = "77"
	retry, err := d.CreateFromReport(ctx, retryReq, openDecide)
	if err != nil || !retry.Merged || retry.Snap.ID != first.Snap.ID {
		t.Fatalf("retry merged=%v id=%s (err %v), want fold into %s", retry.Merged, retry.Snap.ID, err, first.Snap.ID)
	}
}

func TestCreateFromReport_UntitledLoginAndOtherStaySeparate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := openTestDB(t)

	login1, err := d.CreateFromReport(ctx, dedupReport("", "login_failed", nil), openDecide)
	if err != nil {
		t.Fatal(err)
	}
	other1, err := d.CreateFromReport(ctx, dedupReport("", "other", nil), openDecide)
	if err != nil || other1.Merged {
		t.Fatalf("other1 merged=%v (err %v), want separate from login_failed", other1.Merged, err)
	}
	other2, err := d.CreateFromReport(ctx, dedupReport("", "other", nil), openDecide)
	if err != nil || other2.Merged {
		t.Fatalf("other2 merged=%v (err %v), want separate from other1", other2.Merged, err)
	}
	login2, err := d.CreateFromReport(ctx, dedupReport("", "login_failed", nil), openDecide)
	if err != nil || !login2.Merged || login2.Snap.ID != login1.Snap.ID {
		t.Fatalf(
			"login2 merged=%v id=%s (err %v), want fold into %s",
			login2.Merged,
			login2.Snap.ID,
			err,
			login1.Snap.ID,
		)
	}
}
