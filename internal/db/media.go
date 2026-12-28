package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const (
	MediaMovie = "movie"
	MediaTV    = "tv"
)

type MediaInfo struct {
	MediaType string `json:"media_type"`
	TmdbID    int    `json:"tmdb_id,omitempty"`
	Season    *int   `json:"season,omitempty"`
	Episode   *int   `json:"episode,omitempty"`
}

type IncidentHealth struct {
	IncidentID string          `json:"incident_id"`
	CapturedAt time.Time       `json:"captured_at"`
	Degraded   json.RawMessage `json:"degraded"`
}

const (
	insertMediaQuery = `INSERT INTO incident_media (incident_id, media_type, tmdb_id, season, episode)
		VALUES (?, ?, ?, ?, ?)`
	mergeMediaQuery = insertMediaQuery + ` ON CONFLICT(incident_id) DO UPDATE SET
		tmdb_id = CASE
			WHEN incident_media.tmdb_id = 0 AND excluded.tmdb_id > 0 AND incident_media.media_type = excluded.media_type
			THEN excluded.tmdb_id
			ELSE incident_media.tmdb_id
		END,
		season = CASE
			WHEN incident_media.season IS NULL AND excluded.season IS NOT NULL
				AND incident_media.media_type = 'tv' AND excluded.media_type = 'tv'
			THEN excluded.season
			ELSE incident_media.season
		END,
		episode = CASE
			WHEN incident_media.season IS NULL AND excluded.season IS NOT NULL
				AND incident_media.media_type = 'tv' AND excluded.media_type = 'tv'
			THEN excluded.episode
			ELSE incident_media.episode
		END`
	upsertMediaQuery = insertMediaQuery + ` ON CONFLICT(incident_id) DO UPDATE SET
		media_type = excluded.media_type, tmdb_id = excluded.tmdb_id,
		season = excluded.season, episode = excluded.episode`
	mediaColumns  = `SELECT incident_id, media_type, tmdb_id, season, episode FROM incident_media`
	healthColumns = `SELECT incident_id, captured_at, degraded_json FROM incident_health`
)

func mediaArgs(incidentID string, m MediaInfo) []any {
	return []any{incidentID, m.MediaType, m.TmdbID, m.Season, m.Episode}
}

func (d *DB) SetIncidentMedia(ctx context.Context, incidentID string, m MediaInfo) error {
	_, err := d.write.ExecContext(ctx, upsertMediaQuery, mediaArgs(incidentID, m)...)
	return err
}

func (d *DB) GetIncidentMedia(ctx context.Context, incidentID string) (*MediaInfo, error) {
	all, err := queryMedia(ctx, d.read, mediaColumns+` WHERE incident_id = ?`, incidentID)
	if err != nil {
		return nil, err
	}
	m, ok := all[incidentID]
	if !ok {
		return nil, ErrNotFound
	}
	return &m, nil
}

func (d *DB) ListIncidentMedia(ctx context.Context) (map[string]MediaInfo, error) {
	return queryMedia(ctx, d.read, mediaColumns)
}

func queryMedia(ctx context.Context, q rowsQuerier, query string, args ...any) (map[string]MediaInfo, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]MediaInfo{}
	for rows.Next() {
		var (
			id string
			m  MediaInfo
		)
		if err = rows.Scan(&id, &m.MediaType, &m.TmdbID, &m.Season, &m.Episode); err != nil {
			return nil, err
		}
		out[id] = m
	}
	return out, rows.Err()
}

func attachMedia(ctx context.Context, q rowsQuerier, incs ...*Incident) error {
	if len(incs) == 0 {
		return nil
	}
	ids := make([]string, len(incs))
	for i, inc := range incs {
		ids[i] = inc.ID
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	media, err := queryMedia(ctx, q, mediaColumns+` WHERE incident_id IN (SELECT value FROM json_each(?))`, string(raw))
	if err != nil {
		return err
	}
	for _, inc := range incs {
		if m, ok := media[inc.ID]; ok {
			inc.Media = &m
		}
	}
	return nil
}

func (d *DB) SetIncidentHealth(ctx context.Context, h IncidentHealth) error {
	if h.CapturedAt.IsZero() {
		h.CapturedAt = time.Now()
	}
	_, err := d.write.ExecContext(ctx,
		`INSERT INTO incident_health (incident_id, captured_at, degraded_json) VALUES (?, ?, ?)
		 ON CONFLICT(incident_id) DO UPDATE SET
		 captured_at = excluded.captured_at, degraded_json = excluded.degraded_json`,
		h.IncidentID, h.CapturedAt, string(h.Degraded))
	return err
}

func (d *DB) GetIncidentHealth(ctx context.Context, incidentID string) (*IncidentHealth, error) {
	h, err := scanHealth(d.read.QueryRowContext(ctx, healthColumns+` WHERE incident_id = ?`, incidentID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func (d *DB) ListIncidentHealth(ctx context.Context) ([]IncidentHealth, error) {
	rows, err := d.read.QueryContext(ctx, healthColumns+` ORDER BY captured_at DESC, incident_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IncidentHealth
	for rows.Next() {
		h, scanErr := scanHealth(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func scanHealth(s scanner) (IncidentHealth, error) {
	var (
		h        IncidentHealth
		degraded string
	)
	if err := s.Scan(&h.IncidentID, &h.CapturedAt, &degraded); err != nil {
		return IncidentHealth{}, err
	}
	h.Degraded = json.RawMessage(degraded)
	return h, nil
}
