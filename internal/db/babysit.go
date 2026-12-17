package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type BabysitExplanation struct {
	SeriesID    int
	Fingerprint string
	Text        string
	Model       string
	CreatedAt   time.Time
}

func (d *DB) GetBabysitExplanation(ctx context.Context, seriesID int) (BabysitExplanation, error) {
	e := BabysitExplanation{SeriesID: seriesID}
	err := d.read.QueryRowContext(ctx,
		`SELECT fingerprint, text, model, created_at FROM babysit_explanations WHERE series_id = ?`, seriesID).
		Scan(&e.Fingerprint, &e.Text, &e.Model, &e.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BabysitExplanation{}, ErrNotFound
	}
	e.CreatedAt = e.CreatedAt.UTC()
	return e, err
}

func (d *DB) PutBabysitExplanation(ctx context.Context, e BabysitExplanation) error {
	_, err := d.write.ExecContext(ctx,
		`INSERT OR REPLACE INTO babysit_explanations (series_id, fingerprint, text, model, created_at)
		 VALUES (?, ?, ?, ?, ?)`, e.SeriesID, e.Fingerprint, e.Text, e.Model, e.CreatedAt.UTC())
	return err
}
