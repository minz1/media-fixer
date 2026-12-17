package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/minz1/mediafixer/internal/incident/lifecycle"
)

const (
	siblingLimit      = 10
	episodeMinDigits  = 1
	episodeMaxSeason  = 2
	episodeMaxNumber  = 3
	seerrTVMarker     = "[media_type:tv]"
	familyPlayback    = "playback"
	familySubtitles   = "subtitles"
	familyStuckRead   = "stuck_read"
	familyInfra       = "infra"
	kindReporterAdded = "reporter_added"
	findByItemIDQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents
		WHERE jellyfin_item_id IS NOT NULL AND jellyfin_item_id != ''
		  AND LOWER(jellyfin_item_id) = LOWER(?)
		  AND status IN (SELECT value FROM json_each(?))
		ORDER BY CASE WHEN status = 'manual_test_needed' THEN 1 ELSE 0 END, created_at DESC`
	findActiveByTitleAllQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents
		WHERE (LOWER(title) = LOWER(?) OR LOWER(title) LIKE LOWER(?) || ' (%)' ESCAPE '\')
		  AND status IN (SELECT value FROM json_each(?))
		ORDER BY created_at DESC`
	findSiblingsQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents
		WHERE id != ?
		  AND status != 'resolved'
		  AND (
		    (? != '' AND jellyfin_item_id IS NOT NULL AND jellyfin_item_id != '' AND LOWER(jellyfin_item_id) = LOWER(?))
		    OR LOWER(title) = LOWER(?)
		    OR LOWER(title) LIKE LOWER(?) || ' (%)' ESCAPE '\'
		  )
		ORDER BY created_at DESC LIMIT ?`
)

type FoldedReport struct {
	Reporter       string    `json:"reporter"`
	Source         string    `json:"source"`
	DiscordUserID  string    `json:"discord_user_id,omitempty"`
	What           string    `json:"what,omitempty"`
	Title          string    `json:"title,omitempty"`
	Details        string    `json:"details,omitempty"`
	JellyfinItemID string    `json:"jellyfin_item_id,omitempty"`
	At             time.Time `json:"at,omitzero"`
}

func whatFamily(what string) string {
	switch strings.ToLower(strings.TrimSpace(what)) {
	case familySubtitles:
		return familySubtitles
	case familyStuckRead:
		return familyStuckRead
	case "login_failed", "other":
		return familyInfra
	default:
		return familyPlayback
	}
}

func EpisodeKey(title, details string) string {
	s, e, ok := ParseEpisodeRef(title, details)
	if !ok {
		return ""
	}
	return formatEpisodeKey(s, e)
}

func ParseEpisodeRef(title, details string) (int, int, bool) {
	for _, s := range []string{title, details} {
		if sn, en, ok := parseEpisodeRef(s); ok {
			return sn, en, true
		}
	}
	return 0, 0, false
}

func parseEpisodeRef(s string) (int, int, bool) {
	low := strings.ToLower(s)
	if sn, en, ok := parseSEPattern(low); ok {
		return sn, en, true
	}
	if sn, en, ok := parseXPattern(low); ok {
		return sn, en, true
	}
	return parseSeasonWordPattern(low)
}

func parseSEPattern(low string) (int, int, bool) {
	for i := range len(low) {
		if low[i] != 's' || (i > 0 && isAlphaNum(low[i-1])) {
			continue
		}
		sn, next := readDigits(low, i+1, episodeMaxSeason)
		if sn < 0 {
			continue
		}
		j := skipSpaces(low, next)
		if j >= len(low) || low[j] != 'e' {
			continue
		}
		en, end := readDigits(low, j+1, episodeMaxNumber)
		if en < 0 || (end < len(low) && isAlphaNum(low[end])) {
			continue
		}
		return sn, en, true
	}
	return 0, 0, false
}

func parseXPattern(low string) (int, int, bool) {
	for i := range len(low) {
		if low[i] != 'x' || i == 0 {
			continue
		}
		start := i
		for start > 0 && low[start-1] >= '0' && low[start-1] <= '9' {
			start--
		}
		digits := i - start
		if digits < episodeMinDigits || digits > episodeMaxSeason || (start > 0 && isAlphaNum(low[start-1])) {
			continue
		}
		sn, err := strconv.Atoi(low[start:i])
		if err != nil {
			continue
		}
		en, end := readDigits(low, i+1, episodeMaxNumber)
		if en < 0 || (end < len(low) && isAlphaNum(low[end])) {
			continue
		}
		return sn, en, true
	}
	return 0, 0, false
}

func parseSeasonWordPattern(low string) (int, int, bool) {
	const seasonWord = "season"
	const epWord = "episode"
	idx := 0
	for {
		pos := strings.Index(low[idx:], seasonWord)
		if pos < 0 {
			return 0, 0, false
		}
		pos += idx
		idx = pos + len(seasonWord)
		if pos > 0 && isAlphaNum(low[pos-1]) {
			continue
		}
		j := skipSpaces(low, idx)
		sn, next := readDigits(low, j, episodeMaxSeason)
		if sn < 0 {
			continue
		}
		k := skipSpaces(low, next)
		if !strings.HasPrefix(low[k:], epWord) {
			continue
		}
		m := skipSpaces(low, k+len(epWord))
		en, end := readDigits(low, m, episodeMaxNumber)
		if en < 0 || (end < len(low) && isAlphaNum(low[end])) {
			continue
		}
		return sn, en, true
	}
}

func readDigits(s string, pos, maxLen int) (int, int) {
	end := pos
	for end < len(s) && s[end] >= '0' && s[end] <= '9' && end-pos < maxLen {
		end++
	}
	if end == pos || (end < len(s) && s[end] >= '0' && s[end] <= '9') {
		return -1, pos
	}
	n, err := strconv.Atoi(s[pos:end])
	if err != nil {
		return -1, pos
	}
	return n, end
}

func skipSpaces(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '-' || s[pos] == '_') {
		pos++
	}
	return pos
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func formatEpisodeKey(season, episode int) string {
	return "s" + strconv.Itoa(season) + "e" + strconv.Itoa(episode)
}

func sameTarget(existing *Incident, incoming *NewIncident) bool {
	if whatFamily(existing.What) != whatFamily(incoming.What) {
		return false
	}
	epA := EpisodeKey(existing.Title, existing.Details)
	epB := EpisodeKey(incoming.Title, incoming.Details)
	if epA != "" && epB != "" && epA != epB {
		return false
	}
	sameItem := existing.JellyfinItemID != "" && incoming.JellyfinItemID != "" &&
		strings.EqualFold(existing.JellyfinItemID, incoming.JellyfinItemID)
	if sameItem {
		isSeriesTV := strings.Contains(existing.Details, seerrTVMarker) ||
			strings.Contains(incoming.Details, seerrTVMarker)
		if isSeriesTV && (epA == "") != (epB == "") {
			return false
		}
		return true
	}
	if (epA != "" || epB != "") && epA != epB {
		return false
	}
	return true
}

func (d *DB) findMergeCandidate(ctx context.Context, tx *sql.Tx, r *NewIncident) (*Incident, error) {
	if strings.TrimSpace(r.JellyfinItemID) != "" {
		inc, err := d.matchByItemID(ctx, tx, r)
		if err != nil || inc != nil {
			return inc, err
		}
	}
	return d.matchActiveByTitle(ctx, tx, r)
}

func (d *DB) matchByItemID(ctx context.Context, tx *sql.Tx, r *NewIncident) (*Incident, error) {
	statuses := append(lifecycle.StatesWhere(func(m lifecycle.StateMeta) bool { return m.Active }),
		lifecycle.ManualTestNeeded)
	raw, err := json.Marshal(statuses)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, findByItemIDQuery, strings.TrimSpace(r.JellyfinItemID), string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pickMatchingIncident(rows, r)
}

func (d *DB) matchActiveByTitle(ctx context.Context, tx *sql.Tx, r *NewIncident) (*Incident, error) {
	norm := d.normalizeTitle(r.Title)
	active, err := json.Marshal(lifecycle.StatesWhere(func(m lifecycle.StateMeta) bool { return m.Active }))
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, findActiveByTitleAllQuery, norm, likeEscape(norm), string(active))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pickMatchingIncident(rows, r)
}

func pickMatchingIncident(rows *sql.Rows, r *NewIncident) (*Incident, error) {
	for rows.Next() {
		inc, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		if sameTarget(inc, r) {
			return inc, nil
		}
	}
	return nil, rows.Err()
}

func (d *DB) ListFoldedReports(ctx context.Context, incidentID string) ([]FoldedReport, error) {
	events, err := d.EventsByKinds(ctx, incidentID, kindReporterAdded)
	if err != nil {
		return nil, err
	}
	if len(events) <= 1 {
		return nil, nil
	}
	out := make([]FoldedReport, 0, len(events)-1)
	for _, ev := range events[1:] {
		var rep FoldedReport
		if json.Unmarshal(ev.Payload, &rep) != nil {
			continue
		}
		if rep.At.IsZero() {
			rep.At = ev.At
		}
		out = append(out, rep)
	}
	return out, nil
}

func (d *DB) FindSiblingIncidents(ctx context.Context, inc *Incident) ([]*Incident, error) {
	if inc == nil {
		return nil, nil
	}
	itemID := strings.TrimSpace(inc.JellyfinItemID)
	norm := d.normalizeTitle(inc.Title)
	rows, err := d.read.QueryContext(
		ctx, findSiblingsQuery, inc.ID, itemID, itemID, norm, likeEscape(norm), siblingLimit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Incident
	for rows.Next() {
		sib, scanErr := scanIncident(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, sib)
	}
	return out, rows.Err()
}
