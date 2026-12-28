package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minz1/mendarr/internal/incident/lifecycle"
)

const (
	siblingLimit                  = 10
	episodeMinDigits              = 1
	episodeMaxSeason              = 2
	episodeMaxNumber              = 3
	seerrTVMarker                 = "[media_type:tv]"
	familyPlayback                = "playback"
	familySubtitles               = "subtitles"
	familyStuckRead               = "stuck_read"
	familyInfra                   = "infra"
	familyAudio                   = "audio"
	whatOther                     = "other"
	kindReporterAdded             = "reporter_added"
	findBySeerrIssueForDedupQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents
		WHERE id IN (SELECT incident_id FROM incident_seerr_issues WHERE issue_id = ?)
		  AND status IN (SELECT value FROM json_each(?))
		ORDER BY CASE WHEN status = 'manual_test_needed' THEN 1 ELSE 0 END, created_at DESC`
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
	findByMediaQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents
		WHERE id IN (SELECT incident_id FROM incident_media WHERE media_type = ? AND tmdb_id = ?)
		  AND status IN (SELECT value FROM json_each(?))
		ORDER BY CASE WHEN status = 'manual_test_needed' THEN 1 ELSE 0 END, created_at DESC`
	findByTitleForDedupQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents
		WHERE (LOWER(title) = LOWER(?) OR LOWER(title) LIKE LOWER(?) || ' (%)' ESCAPE '\')
		  AND status IN (SELECT value FROM json_each(?))
		ORDER BY CASE WHEN status = 'manual_test_needed' THEN 1 ELSE 0 END, created_at DESC`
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
	case familyAudio:
		return familyAudio
	case "login_failed":
		return "login"
	case whatOther:
		return familyInfra
	default:
		return familyPlayback
	}
}

func dedupFamily(what, itemID, title string, media *MediaInfo) string {
	mediaBound := itemID != "" || strings.TrimSpace(title) != "" || media != nil
	if mediaBound && strings.EqualFold(strings.TrimSpace(what), whatOther) {
		return familyPlayback
	}
	return whatFamily(what)
}

func targetEpisodeKey(title, details string, media *MediaInfo) string {
	switch {
	case media == nil || media.Season == nil:
		return EpisodeKey(title, details)
	case media.Episode == nil:
		return "s" + strconv.Itoa(*media.Season)
	}
	return formatEpisodeKey(*media.Season, *media.Episode)
}

func mediaConflict(a, b *MediaInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return a.MediaType != b.MediaType || (a.TmdbID > 0 && b.TmdbID > 0 && a.TmdbID != b.TmdbID)
}

func isSeriesReport(details string, media *MediaInfo) bool {
	return strings.Contains(details, seerrTVMarker) || (media != nil && media.MediaType == MediaTV)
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
		k := skipSeasonEpSeparators(low, next)
		epEnd, ok := skipEpisodePrefix(low, k)
		if !ok {
			continue
		}
		m := skipSpaces(low, epEnd)
		en, end := readDigits(low, m, episodeMaxNumber)
		if en < 0 || (end < len(low) && isAlphaNum(low[end])) {
			continue
		}
		return sn, en, true
	}
}

func skipSeasonEpSeparators(s string, pos int) int {
	for pos < len(s) && (s[pos] == ',' || s[pos] == '-' || s[pos] == ':' || s[pos] == ' ') {
		pos++
	}
	return pos
}

func skipEpisodePrefix(low string, k int) (int, bool) {
	const (
		epWord  = "episode"
		epShort = "ep"
	)
	if strings.HasPrefix(low[k:], epWord) {
		return k + len(epWord), true
	}
	if strings.HasPrefix(low[k:], epShort) {
		end := k + len(epShort)
		if end < len(low) && isAlphaNum(low[end]) {
			return 0, false
		}
		if end < len(low) && low[end] == '.' {
			end++
		}
		return end, true
	}
	return 0, false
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
	if dedupFamily(existing.What, existing.JellyfinItemID, existing.Title, existing.Media) !=
		dedupFamily(incoming.What, incoming.JellyfinItemID, incoming.Title, incoming.Media) ||
		mediaConflict(existing.Media, incoming.Media) {
		return false
	}
	epA := targetEpisodeKey(existing.Title, existing.Details, existing.Media)
	epB := targetEpisodeKey(incoming.Title, incoming.Details, incoming.Media)
	if epA != "" && epB != "" && epA != epB {
		return false
	}
	sameItem := existing.JellyfinItemID != "" && incoming.JellyfinItemID != "" &&
		strings.EqualFold(existing.JellyfinItemID, incoming.JellyfinItemID)
	if !sameItem {
		return epA == epB
	}
	isSeriesTV := isSeriesReport(existing.Details, existing.Media) ||
		isSeriesReport(incoming.Details, incoming.Media)
	return !isSeriesTV || (epA == "") == (epB == "")
}

func (d *DB) findMergeCandidate(ctx context.Context, tx *sql.Tx, r *NewIncident) (*Incident, error) {
	statuses, err := dedupStatusesJSON()
	if err != nil {
		return nil, err
	}
	if issueID := strings.TrimSpace(r.SeerrIssueID); issueID != "" {
		candidates, qerr := queryIncidents(ctx, tx, findBySeerrIssueForDedupQuery, issueID, statuses)
		if qerr != nil {
			return nil, qerr
		}
		if len(candidates) > 0 {
			if aerr := attachMedia(ctx, tx, candidates[0]); aerr != nil {
				return nil, aerr
			}
			return candidates[0], nil
		}
	}
	if itemID := strings.TrimSpace(r.JellyfinItemID); itemID != "" {
		inc, ferr := pickMatchingIncident(ctx, tx, r, findByItemIDQuery, itemID, statuses)
		if ferr != nil || inc != nil {
			return inc, ferr
		}
	}
	if r.Media != nil && r.Media.TmdbID > 0 {
		inc, ferr := pickMatchingIncident(ctx, tx, r, findByMediaQuery, r.Media.MediaType, r.Media.TmdbID, statuses)
		if ferr != nil || inc != nil {
			return inc, ferr
		}
	}
	norm := d.normalizeTitle(r.Title)
	if norm == "" && whatFamily(r.What) != "login" {
		var none *Incident
		return none, nil
	}
	return pickMatchingIncident(ctx, tx, r, findByTitleForDedupQuery, norm, likeEscape(norm), statuses)
}

func dedupStatusesJSON() (string, error) {
	statuses := append(lifecycle.StatesWhere(func(m lifecycle.StateMeta) bool { return m.Active }),
		lifecycle.ManualTestNeeded)
	raw, err := json.Marshal(statuses)
	return string(raw), err
}

func pickMatchingIncident(
	ctx context.Context, tx *sql.Tx, r *NewIncident, query string, args ...any,
) (*Incident, error) {
	candidates, err := queryIncidents(ctx, tx, query, args...)
	if err != nil {
		return nil, err
	}
	if err = attachMedia(ctx, tx, candidates...); err != nil {
		return nil, err
	}
	var match *Incident
	if i := slices.IndexFunc(candidates, func(inc *Incident) bool { return sameTarget(inc, r) }); i >= 0 {
		match = candidates[i]
	}
	return match, nil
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
	return queryIncidents(ctx, d.read, findSiblingsQuery,
		inc.ID, itemID, itemID, norm, likeEscape(norm), siblingLimit)
}
