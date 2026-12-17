package db_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/db"
)

func cardT0() time.Time { return time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC) }

func insertCards(t *testing.T, d *db.DB, messageID string, at time.Time, subjects ...string) {
	t.Helper()
	rows := make([]db.DiscordCard, 0, len(subjects))
	for _, s := range subjects {
		rows = append(rows, db.DiscordCard{
			Subject: s, ChannelID: "C", MessageID: messageID, Card: []byte(`{"title":"T"}`), Hash: "h0", SentAt: at,
		})
	}
	if err := d.InsertDiscordCards(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
}

func subjects(rows []db.DiscordCard) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Subject)
	}
	return out
}

func TestDiscordCards_ListByPrefix(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	insertCards(t, d, "M1", cardT0(), "sq:s:a", "sq:r:b")
	insertCards(t, d, "M2", cardT0().Add(time.Minute), "inc:x")
	got, err := d.ListDiscordCards(context.Background(), "sq:")
	if err != nil {
		t.Fatal(err)
	}
	if s := subjects(got); len(s) != 2 || !slices.Contains(s, "sq:s:a") || !slices.Contains(s, "sq:r:b") {
		t.Fatalf("sq: rows = %v", s)
	}
	all, err := d.ListDiscordCards(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Subject != "inc:x" {
		t.Fatalf("all rows = %v, want 3 newest first", subjects(all))
	}
	r := all[0]
	if r.ID == 0 || r.ChannelID != "C" || r.MessageID != "M2" || string(r.Card) != `{"title":"T"}` ||
		r.Hash != "h0" || !r.SentAt.Equal(cardT0().Add(time.Minute)) {
		t.Fatalf("row = %+v", r)
	}
}

func TestDiscordCards_ExactSubject(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	insertCards(t, d, "M1", cardT0(), "sq:s:aXb")
	got, err := d.ListDiscordSubject(context.Background(), "sq:s:a_b")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("sq:s:a_b matched %v", subjects(got))
	}
	insertCards(t, d, "M2", cardT0(), "sq:s:a_b")
	if got, err = d.ListDiscordSubject(context.Background(), "sq:s:a_b"); err != nil || len(got) != 1 {
		t.Fatalf("rows = %v, err = %v", subjects(got), err)
	}
}

func TestDiscordCards_MessageHashAndDelete(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	insertCards(t, d, "M1", cardT0(), "sq:s:a", "sq:s:b")
	insertCards(t, d, "M2", cardT0(), "inc:x")
	if err := d.SetDiscordMessageRendered(ctx, "M1", "h1", nil); err != nil {
		t.Fatal(err)
	}
	m1, err := d.ListDiscordMessage(ctx, "M1")
	if err != nil {
		t.Fatal(err)
	}
	if len(m1) != 2 || m1[0].Hash != "h1" || m1[1].Hash != "h1" {
		t.Fatalf("M1 rows = %+v", m1)
	}
	if m2, _ := d.ListDiscordMessage(ctx, "M2"); len(m2) != 1 || m2[0].Hash != "h0" {
		t.Fatalf("M2 rows = %+v", m2)
	}
	if err = d.DeleteDiscordMessage(ctx, "M1"); err != nil {
		t.Fatal(err)
	}
	if m1, _ = d.ListDiscordMessage(ctx, "M1"); len(m1) != 0 {
		t.Fatalf("M1 rows after delete = %+v", m1)
	}
	if m2, _ := d.ListDiscordMessage(ctx, "M2"); len(m2) != 1 {
		t.Fatalf("M2 rows after deleting M1 = %+v", m2)
	}
}

func TestDiscordCards_Prune(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	insertCards(t, d, "OLD", cardT0().Add(-15*24*time.Hour), "sq:s:a", "sq:s:b")
	insertCards(t, d, "NEW", cardT0(), "inc:x")
	pruned, err := d.PruneDiscordCards(ctx, cardT0().Add(-14*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 1 || pruned[0] != "OLD" {
		t.Fatalf("pruned = %v, want [OLD]", pruned)
	}
	all, err := d.ListDiscordCards(ctx, "")
	if err != nil || len(all) != 1 || all[0].MessageID != "NEW" {
		t.Fatalf("left = %+v, err = %v", all, err)
	}
}

func TestDiscordCards_ChecksRejectBadValues(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cards.db")
	openDB(t, path).Close()
	raw := rawOpen(t, path)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO discord_cards (subject, channel_id, message_id, card, sent_at, state)
		 VALUES ('inc:a', 'C', 'M', '{}', CURRENT_TIMESTAMP, 'x')`,
		`INSERT INTO discord_cards (subject, channel_id, message_id, card, sent_at, last_update)
		 VALUES ('inc:a', 'C', 'M', '{}', CURRENT_TIMESTAMP, '{')`,
	} {
		if _, err := raw.ExecContext(ctx, q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
}

func TestInsertDiscordCards_WritesJSONNullLast(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	insertCards(t, d, "M1", cardT0(), "inc:a")
	got, err := d.ListDiscordMessage(context.Background(), "M1")
	if err != nil || len(got) != 1 {
		t.Fatalf("rows %v err %v", got, err)
	}
	if !got[0].LastKnown || string(got[0].LastUpdate) != "null" || got[0].State != db.CardTracked {
		t.Errorf("row = %+v, want tracked with JSON null", got[0])
	}
}

func TestSetDiscordMessageRendered_HashAndUpdatesInOneTx(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	insertCards(t, d, "M1", cardT0(), "inc:a", "sq:s:b")
	if err := d.SetDiscordMessageRendered(ctx, "M1", "h1", map[string]json.RawMessage{
		"inc:a": json.RawMessage(`{"status":"x"}`),
	}); err != nil {
		t.Fatal(err)
	}
	got := byMessageSubject(t, d, "M1")
	if got["inc:a"].Hash != "h1" || got["sq:s:b"].Hash != "h1" || string(got["inc:a"].LastUpdate) != `{"status":"x"}` ||
		string(got["sq:s:b"].LastUpdate) != "null" {
		t.Fatalf("rows after store = %+v", got)
	}
	if err := d.SetDiscordMessageRendered(ctx, "M1", "h2", map[string]json.RawMessage{
		"inc:a":  json.RawMessage(`{"status":"y"}`),
		"sq:s:b": json.RawMessage(`{`),
	}); err == nil {
		t.Fatal("an invalid update was stored")
	}
	got = byMessageSubject(t, d, "M1")
	if got["inc:a"].Hash != "h1" || string(got["inc:a"].LastUpdate) != `{"status":"x"}` {
		t.Errorf("a failed store changed the rows: %+v", got)
	}
}

func TestMarkDiscordSubjectsGone(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	insertCards(t, d, "M1", cardT0(), "inc:a", "inc:b")
	insertCards(t, d, "M2", cardT0(), "inc:a")
	if err := d.MarkDiscordSubjectsGone(ctx, "M1", []string{"inc:a"}); err != nil {
		t.Fatal(err)
	}
	got := byMessageSubject(t, d, "M1")
	if got["inc:a"].State != db.CardGone || got["inc:b"].State != db.CardTracked {
		t.Errorf("M1 rows = %+v", got)
	}
	if other := byMessageSubject(t, d, "M2"); other["inc:a"].State != db.CardTracked {
		t.Errorf("M2 row = %+v, want tracked", other["inc:a"])
	}
}

func TestListDiscordSubject_SkipsGone(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	insertCards(t, d, "M1", cardT0(), "inc:a")
	insertCards(t, d, "M2", cardT0(), "inc:a")
	if err := d.MarkDiscordSubjectsGone(ctx, "M1", []string{"inc:a"}); err != nil {
		t.Fatal(err)
	}
	got, err := d.ListDiscordSubject(ctx, "inc:a")
	if err != nil || len(got) != 1 || got[0].MessageID != "M2" {
		t.Errorf("rows %+v err %v, want only M2", got, err)
	}
}

func TestListDiscordCardsPrefix_SkipsGone(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := context.Background()
	insertCards(t, d, "M1", cardT0(), "sweep:1", "sweep:2")
	if err := d.MarkDiscordSubjectsGone(ctx, "M1", []string{"sweep:1"}); err != nil {
		t.Fatal(err)
	}
	got, err := d.ListDiscordCards(ctx, "sweep:")
	if err != nil || len(got) != 1 || got[0].Subject != "sweep:2" {
		t.Errorf("rows %+v err %v, want only sweep:2", got, err)
	}
}

func TestListDiscordMessage_ReturnsStateAndLastUpdate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cards-msg.db")
	d := openDB(t, path)
	insertCards(t, d, "M1", cardT0(), "inc:a", "inc:b")
	if err := d.MarkDiscordSubjectsGone(context.Background(), "M1", []string{"inc:b"}); err != nil {
		t.Fatal(err)
	}
	if err := d.ExecForTest(
		context.Background(),
		`INSERT INTO discord_cards (subject, channel_id, message_id, card, hash, sent_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"inc:c", "C", "M1", `{"title":"T"}`, "h0", cardT0(),
	); err != nil {
		t.Fatal(err)
	}
	got := byMessageSubject(t, d, "M1")
	if len(got) != 3 {
		t.Fatalf("rows = %+v, want 3 including the gone one", got)
	}
	if a := got["inc:a"]; a.State != db.CardTracked || !a.LastKnown || string(a.LastUpdate) != "null" {
		t.Errorf("inc:a = %+v, want tracked with JSON null", a)
	}
	if b := got["inc:b"]; b.State != db.CardGone || !b.LastKnown {
		t.Errorf("inc:b = %+v, want gone", b)
	}
	if c := got["inc:c"]; c.State != db.CardTracked || c.LastKnown || c.LastUpdate != nil {
		t.Errorf("inc:c = %+v, want tracked with SQL NULL", c)
	}
}

func byMessageSubject(t *testing.T, d *db.DB, messageID string) map[string]db.DiscordCard {
	t.Helper()
	rows, err := d.ListDiscordMessage(context.Background(), messageID)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]db.DiscordCard, len(rows))
	for _, r := range rows {
		out[r.Subject] = r
	}
	return out
}
