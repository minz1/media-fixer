package db

import (
	"context"
	"database/sql"
	"time"
)

type PseudonymEntry struct {
	Kind      string
	Token     string
	RealValue string
	NormValue string
}

func (d *DB) ListIncidentPseudonyms(ctx context.Context, incidentID string) ([]PseudonymEntry, error) {
	if incidentID == "" {
		return nil, nil
	}
	rows, err := d.read.QueryContext(ctx,
		`SELECT kind, token, real_value, norm_value
		 FROM incident_pseudonyms
		 WHERE incident_id = ?
		 ORDER BY created_at, rowid`,
		incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PseudonymEntry
	for rows.Next() {
		var e PseudonymEntry
		if scanErr := rows.Scan(&e.Kind, &e.Token, &e.RealValue, &e.NormValue); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (d *DB) SaveIncidentPseudonyms(ctx context.Context, incidentID string, entries []PseudonymEntry) error {
	if incidentID == "" || len(entries) == 0 {
		return nil
	}
	now := time.Now().UTC()
	return runTx(ctx, d.write, func(ctx context.Context, tx *sql.Tx) error {
		for _, e := range entries {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO incident_pseudonyms
				 (incident_id, kind, token, real_value, norm_value, created_at)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				incidentID, e.Kind, e.Token, e.RealValue, e.NormValue, now); err != nil {
				return err
			}
		}
		return nil
	})
}
