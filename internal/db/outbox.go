package db

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/minz1/mendarr/internal/incident/lifecycle"
)

type OutboxRow struct {
	ID                                  int64
	Key, IncidentID, Target, Kind, Body string
	CreatedAt, NextAt                   time.Time
	Attempts                            int
}

func enqueueOutbox(ctx context.Context, tx *sql.Tx, r OutboxRow) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO notify_outbox
		(key, incident_id, target, kind, body, created_at, next_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.Key, nullString(r.IncidentID), r.Target, r.Kind, r.Body, r.CreatedAt, r.NextAt)
	return err
}

func (d *DB) EnqueueOutbox(ctx context.Context, r OutboxRow) error {
	return runTx(ctx, d.write, func(ctx context.Context, tx *sql.Tx) error { return enqueueOutbox(ctx, tx, r) })
}

func (d *DB) DueOutbox(ctx context.Context, now time.Time, limit int) ([]OutboxRow, error) {
	rows, err := d.read.QueryContext(ctx, `SELECT id, key, COALESCE(incident_id, ''), target, kind, body,
		created_at, next_at, attempts FROM notify_outbox o
		WHERE sent_at IS NULL AND gave_up_at IS NULL AND next_at <= :now
		  AND NOT EXISTS (SELECT 1 FROM notify_outbox p WHERE p.target = o.target AND p.id < o.id
		    AND p.sent_at IS NULL AND p.gave_up_at IS NULL AND p.next_at > :now)
		ORDER BY id LIMIT :limit`, sql.Named("now", now), sql.Named("limit", limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		if err = rows.Scan(&r.ID, &r.Key, &r.IncidentID, &r.Target, &r.Kind, &r.Body,
			&r.CreatedAt, &r.NextAt, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) MarkOutboxSent(ctx context.Context, id int64, at time.Time) error {
	return d.execOutbox(ctx, `UPDATE notify_outbox SET sent_at = ?, attempts = attempts + 1 WHERE id = ?`, at, id)
}

func (d *DB) MarkOutboxFailed(ctx context.Context, id int64, next time.Time, errText string) error {
	return d.execOutbox(ctx,
		`UPDATE notify_outbox SET next_at = ?, attempts = attempts + 1, last_error = ? WHERE id = ?`, next, errText, id)
}

func (d *DB) GiveUpOutbox(ctx context.Context, id int64, at time.Time) error {
	return d.execOutbox(ctx, `UPDATE notify_outbox SET gave_up_at = ? WHERE id = ?`, at, id)
}

func (d *DB) StuckOutboxCount(ctx context.Context, now time.Time) (int, error) {
	var n int
	err := d.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM notify_outbox WHERE gave_up_at >= ?`,
		now.Add(-7*24*time.Hour)).Scan(&n)
	return n, err
}

func (d *DB) PruneOutbox(ctx context.Context, now time.Time) (int64, error) {
	res, err := d.write.ExecContext(ctx, `DELETE FROM notify_outbox WHERE COALESCE(sent_at, gave_up_at) < ?`,
		now.Add(-30*24*time.Hour))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const ownerDigestCursorKey = "outbox_owner_digest_id"

func (d *DB) ResetPendingDiscordOutbox(ctx context.Context, now time.Time) (int64, error) {
	res, err := d.write.ExecContext(ctx, `UPDATE notify_outbox SET next_at = ?
		WHERE sent_at IS NULL AND gave_up_at IS NULL AND next_at > ?
		  AND (target = 'owner' OR target LIKE 'discord:%')`, now, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (d *DB) CancelPendingSeerrResolve(ctx context.Context, issueID string) error {
	if issueID == "" {
		return nil
	}
	return d.execOutbox(
		ctx,
		`DELETE FROM notify_outbox WHERE target = ? AND kind = 'seerr_resolve' AND sent_at IS NULL AND gave_up_at IS NULL`,
		"seerr:"+issueID,
	)
}

func (d *DB) GivenUpOwnerOutboxAfter(ctx context.Context, afterID int64, limit int) ([]OutboxRow, error) {
	rows, err := d.read.QueryContext(ctx, `SELECT id, key, COALESCE(incident_id, ''), target, kind, body,
		created_at, next_at, attempts FROM notify_outbox
		WHERE target = 'owner' AND gave_up_at IS NOT NULL AND id > ?
		ORDER BY id LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		if err = rows.Scan(&r.ID, &r.Key, &r.IncidentID, &r.Target, &r.Kind, &r.Body,
			&r.CreatedAt, &r.NextAt, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) OwnerDigestCursor(ctx context.Context) (int64, error) {
	raw, err := d.GetSetting(ctx, ownerDigestCursorKey)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(raw, 10, 64)
}

func (d *DB) SetOwnerDigestCursor(ctx context.Context, id int64) error {
	return d.SetSetting(ctx, ownerDigestCursorKey, strconv.FormatInt(id, 10))
}

func (d *DB) execOutbox(ctx context.Context, q string, args ...any) error {
	_, err := d.write.ExecContext(ctx, q, args...)
	return err
}

type Note struct {
	Key     string
	Seerr   bool
	To      string
	MinGap  time.Duration
	Body    string
	Resolve bool
}

type Outgoing struct {
	Rows  []OutboxRow
	Notes []Note
}

type Render func(inc *Incident, snap lifecycle.Snapshot, effects []lifecycle.Effect) Outgoing

func (d *DB) QueueOutgoing(ctx context.Context, id string, claimAt time.Time, o Outgoing) error {
	return runTx(
		ctx,
		d.write,
		func(ctx context.Context, tx *sql.Tx) error { return queueOutgoing(ctx, tx, id, claimAt, o) },
	)
}

func renderInTx(
	ctx context.Context,
	tx *sql.Tx,
	snap lifecycle.Snapshot,
	render Render,
	effects []lifecycle.Effect,
) error {
	if render == nil || len(effects) == 0 {
		return nil
	}
	inc, err := scanIncident(tx.QueryRowContext(ctx, incidentQuery, snap.ID))
	if err != nil {
		return err
	}
	return queueOutgoing(ctx, tx, snap.ID, time.Now(), render(inc, snap, effects))
}

func queueOutgoing(ctx context.Context, tx *sql.Tx, id string, claimAt time.Time, o Outgoing) error {
	now := time.Now()
	for _, r := range o.Rows {
		r.IncidentID, r.CreatedAt, r.NextAt = id, now, now
		if err := enqueueOutbox(ctx, tx, r); err != nil {
			return err
		}
	}
	for _, n := range o.Notes {
		if err := queueNote(ctx, tx, id, claimAt, now, n); err != nil {
			return err
		}
	}
	return nil
}

func queueNote(ctx context.Context, tx *sql.Tx, id string, claimAt, now time.Time, n Note) error {
	col, scheme, kind, list := "last_reporter_note_at", "discord:", "card", discordReportersQuery
	if n.Seerr {
		col, scheme, kind, list = "last_seerr_note_at", "seerr:", "seerr_comment", seerrIssuesQuery
	}
	to := []string{n.To}
	if n.To == "" {
		var err error
		if to, err = listStrings(ctx, tx, list, id); err != nil {
			return err
		}
		if len(to) == 0 {
			return nil
		}
	}
	if n.Resolve {
		kind = "seerr_resolve"
	} else if n.To == "" {
		claimed, err := rowChanged(tx.ExecContext(ctx, `UPDATE incidents SET `+col+` = ?
			WHERE id = ? AND (`+col+` IS NULL OR `+col+` <= ?)`, claimAt, id, claimAt.Add(-n.MinGap)))
		if err != nil || !claimed {
			return err
		}
	}
	for _, t := range to {
		r := OutboxRow{Key: n.Key + ":" + scheme + t, IncidentID: id, Target: scheme + t, Kind: kind, Body: n.Body,
			CreatedAt: now, NextAt: now}
		if err := enqueueOutbox(ctx, tx, r); err != nil {
			return err
		}
	}
	return nil
}

func listStrings(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err = rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *DB) LastSeerrNoteAt(ctx context.Context, id string) (time.Time, error) {
	var t sql.NullTime
	err := d.read.QueryRowContext(ctx, `SELECT last_seerr_note_at FROM incidents WHERE id = ?`, id).Scan(&t)
	return t.Time, err
}
