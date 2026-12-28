package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

type StuckRow struct {
	App             string
	DownloadID      string
	State           string
	FirstSeen       time.Time
	NotifiedAt      time.Time
	Misses          int
	TargetsFP       string
	Offered         string
	ActedAction     string
	ActedAt         time.Time
	ActedResult     string
	ActedOpID       int64
	ImportCommandID int
	ImportStartedAt time.Time
	ImportFiles     int
	ImportTotal     int
}

func StuckStates() []string {
	return []string{"waiting", "due", "held", "notified", "import_inflight", "acted", "cleared"}
}

const stuckColumns = `app, download_id, state, first_seen, notified_at, misses, targets_fp, offered,
	acted_action, acted_at, acted_result, acted_op_id, import_command_id, import_started_at, import_files, import_total`

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func timeOf(n sql.NullTime) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return n.Time.UTC()
}

func scanStuck(rows *sql.Rows) (StuckRow, error) {
	var r StuckRow
	var notified, actedAt, importAt sql.NullTime
	var action, result sql.NullString
	var op, cmd, files, total sql.NullInt64
	err := rows.Scan(&r.App, &r.DownloadID, &r.State, &r.FirstSeen, &notified, &r.Misses, &r.TargetsFP, &r.Offered,
		&action, &actedAt, &result, &op, &cmd, &importAt, &files, &total)
	if err != nil {
		return StuckRow{}, err
	}
	r.FirstSeen = r.FirstSeen.UTC()
	r.NotifiedAt = timeOf(notified)
	r.ActedAction = action.String
	r.ActedAt = timeOf(actedAt)
	r.ActedResult = result.String
	r.ActedOpID = op.Int64
	r.ImportCommandID = int(cmd.Int64)
	r.ImportStartedAt = timeOf(importAt)
	r.ImportFiles = int(files.Int64)
	r.ImportTotal = int(total.Int64)
	return r, nil
}

func queryStuck(ctx context.Context, q rowsQuerier, where string, args ...any) ([]StuckRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+stuckColumns+` FROM stuck_downloads WHERE `+where+
		` ORDER BY app, download_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StuckRow
	for rows.Next() {
		r, scanErr := scanStuck(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) ListStuck(ctx context.Context, app string) ([]StuckRow, error) {
	return queryStuck(ctx, d.read, `app = ?`, app)
}

func (d *DB) GetStuck(ctx context.Context, app, downloadID string) (StuckRow, bool, error) {
	rows, err := queryStuck(ctx, d.read, `app = ? AND download_id = ? COLLATE NOCASE`, app, downloadID)
	if err != nil || len(rows) == 0 {
		return StuckRow{}, false, err
	}
	return rows[0], true, nil
}

func (d *DB) ListStuckInState(ctx context.Context, state string) ([]StuckRow, error) {
	return queryStuck(ctx, d.read, `state = ?`, state)
}

func (d *DB) ListActedBefore(ctx context.Context, t time.Time) ([]StuckRow, error) {
	return queryStuck(ctx, d.read, `state = 'acted' AND acted_at < ?`, t.UTC())
}

type StuckStep struct {
	App    string
	Keys   []string
	Decide func(cur map[string]*StuckRow) ([]StuckRow, []string, error)
}

func (d *DB) ApplyStuck(
	ctx context.Context,
	app string,
	keys []string,
	decide func(cur map[string]*StuckRow) ([]StuckRow, []string, error),
) error {
	return d.ApplyStuckBatch(ctx, []StuckStep{{App: app, Keys: keys, Decide: decide}}, nil)
}

func (d *DB) ApplyStuckBatch(ctx context.Context, steps []StuckStep, outbox func() []OutboxRow) error {
	return runTx(ctx, d.write, func(ctx context.Context, tx *sql.Tx) error {
		for _, s := range steps {
			if err := applyStuckStep(ctx, tx, s); err != nil {
				return err
			}
		}
		if outbox == nil {
			return nil
		}
		for _, r := range outbox() {
			if err := enqueueOutbox(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	})
}

func applyStuckStep(ctx context.Context, tx *sql.Tx, s StuckStep) error {
	rows, err := loadStuck(ctx, tx, s.App, s.Keys)
	if err != nil {
		return err
	}
	cur := make(map[string]*StuckRow, len(rows))
	for i := range rows {
		cur[rows[i].DownloadID] = &rows[i]
	}
	put, del, err := s.Decide(cur)
	if err != nil {
		return err
	}
	for _, id := range del {
		if err = deleteStuck(ctx, tx, s.App, id); err != nil {
			return err
		}
	}
	for _, r := range put {
		if err = upsertStuck(ctx, tx, r); err != nil {
			return err
		}
	}
	return nil
}

func loadStuck(ctx context.Context, tx *sql.Tx, app string, keys []string) ([]StuckRow, error) {
	if keys == nil {
		return queryStuck(ctx, tx, `app = ?`, app)
	}
	ids, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	return queryStuck(ctx, tx, `app = ? AND download_id IN (SELECT value FROM json_each(?))`, app, string(ids))
}

func deleteStuck(ctx context.Context, tx *sql.Tx, app, downloadID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM stuck_downloads WHERE app = ? AND download_id = ?`, app, downloadID)
	return err
}

func upsertStuck(ctx context.Context, tx *sql.Tx, r StuckRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO stuck_downloads (`+stuckColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(app, download_id) DO UPDATE SET state = excluded.state, first_seen = excluded.first_seen,
			notified_at = excluded.notified_at, misses = excluded.misses, targets_fp = excluded.targets_fp,
			offered = excluded.offered, acted_action = excluded.acted_action, acted_at = excluded.acted_at,
			acted_result = excluded.acted_result, acted_op_id = excluded.acted_op_id,
			import_command_id = excluded.import_command_id, import_started_at = excluded.import_started_at,
			import_files = excluded.import_files, import_total = excluded.import_total`,
		r.App, r.DownloadID, r.State, r.FirstSeen.UTC(), nullTime(r.NotifiedAt), r.Misses, r.TargetsFP, r.Offered,
		nullString(r.ActedAction), nullTime(r.ActedAt), nullString(r.ActedResult), nullInt(r.ActedOpID),
		nullInt(int64(r.ImportCommandID)), nullTime(r.ImportStartedAt), nullInt(int64(r.ImportFiles)),
		nullInt(int64(r.ImportTotal)))
	return err
}
