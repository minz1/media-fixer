package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/db"
)

const (
	digestBatchLimit    = 100
	maxDigestLines      = 15
	maxDigestSummaryLen = 100
	shortIncidentIDLen  = 8
)

func (d *Dispatcher) flushOwnerDigest(ctx context.Context) {
	if d.connected == nil || !d.connected() || ctx.Err() != nil {
		return
	}
	cursor, err := d.db.OwnerDigestCursor(ctx)
	if err != nil {
		d.log.WarnContext(ctx, "outbox owner digest cursor read", "error", err)
		return
	}
	rows, err := d.db.GivenUpOwnerOutboxAfter(ctx, cursor, digestBatchLimit)
	if err != nil {
		d.log.WarnContext(ctx, "outbox owner digest query", "error", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	digestCard := buildOwnerDigestCard(rows, d.publicURL)
	if serr := d.s.NotifyOwner(ctx, digestCard); serr != nil && !errors.Is(serr, card.ErrUntracked) {
		d.log.WarnContext(ctx, "outbox owner digest send failed", "count", len(rows), "error", serr)
		return
	}
	lastID := rows[len(rows)-1].ID
	if cerr := d.db.SetOwnerDigestCursor(context.WithoutCancel(ctx), lastID); cerr != nil {
		d.log.WarnContext(ctx, "outbox owner digest cursor save", "through_id", lastID, "error", cerr)
		return
	}
	d.log.InfoContext(ctx, "outbox owner digest sent", "count", len(rows), "through_id", lastID)
}

func buildOwnerDigestCard(rows []db.OutboxRow, publicURL string) card.Card {
	title := fmt.Sprintf("Missed %d owner notifications during delivery outage", len(rows))
	if len(rows) == 1 {
		title = "Missed 1 owner notification during delivery outage"
	}
	shown := min(len(rows), maxDigestLines)
	lines := make([]string, 0, shown+1)
	for _, r := range rows[:shown] {
		lines = append(lines, formatDigestLine(r, publicURL))
	}
	if extra := len(rows) - shown; extra > 0 {
		lines = append(lines, fmt.Sprintf("…and %d more (see the dashboard).", extra))
	}
	path := "/"
	if len(rows) == 1 && rows[0].IncidentID != "" {
		path = "/incidents/" + rows[0].IncidentID
	}
	return card.Card{
		Tone:  card.Warn,
		Title: title,
		Body:  strings.Join(lines, "\n"),
		Path:  path,
	}
}

func formatDigestLine(r db.OutboxRow, publicURL string) string {
	summary := digestSummary(r)
	line := fmt.Sprintf("- #%d (%s): %s", r.ID, r.Kind, summary)
	if r.IncidentID != "" {
		if publicURL != "" {
			line += " — " + publicURL + "/incidents/" + r.IncidentID
		} else {
			short := r.IncidentID
			if len(short) > shortIncidentIDLen {
				short = short[:shortIncidentIDLen]
			}
			line += " (incident #" + short + ")"
		}
	}
	return line
}

func digestSummary(r db.OutboxRow) string {
	if r.Kind != "card" {
		return truncateSummary(r.Key)
	}
	var c card.Card
	if err := json.Unmarshal([]byte(r.Body), &c); err != nil {
		return truncateSummary(r.Key)
	}
	text := strings.TrimSpace(c.Title)
	if text == "" {
		text = strings.TrimSpace(c.Body)
	}
	if text == "" {
		return truncateSummary(r.Key)
	}
	return truncateSummary(strings.Join(strings.Fields(text), " "))
}

func truncateSummary(s string) string {
	r := []rune(s)
	if len(r) <= maxDigestSummaryLen {
		return s
	}
	return string(r[:maxDigestSummaryLen-1]) + "…"
}
