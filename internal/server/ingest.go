package server

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
)

// seerrPayload is the JSON shape we expect from Seerr's outbound webhook.
// Configure Seerr's webhook JSON template to match this structure.
type seerrPayload struct {
	NotificationType string `json:"notification_type"` // e.g. "ISSUE_CREATED"
	Subject          string `json:"subject"`
	Message          string `json:"message"`
	IssueID          string `json:"issue_id"`
	IssueType        string `json:"issue_type"`   // VIDEO | AUDIO | SUBTITLES | OTHER
	IssueStatus      string `json:"issue_status"` // OPEN | RESOLVED
	MediaType        string `json:"media_type"`   // movie | tv
	MediaTmdbID      any    `json:"media_tmdbid"`
	MediaJellyfinID  string `json:"media_jellyfinMediaId"`
	ReportedBy       string `json:"reported_by"`
	Extra            any    `json:"extra"`
}

const (
	seerrAffectedSeason  = "Affected Season"
	seerrAffectedEpisode = "Affected Episode"
)

func seerrNumber(v any) (int, bool) {
	var n int
	var err error
	switch t := v.(type) {
	case float64:
		n = int(t)
		if float64(n) != t {
			return 0, false
		}
	case string:
		n, err = strconv.Atoi(strings.TrimSpace(t))
	default:
		return 0, false
	}
	return n, err == nil && n > 0
}

func seerrExtraNumber(extra any, name string) *int {
	items, _ := extra.([]any)
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok || entry["name"] != name {
			continue
		}
		if n, valid := seerrNumber(entry["value"]); valid {
			return &n
		}
	}
	return nil
}

func seerrMedia(p *seerrPayload) *db.MediaInfo {
	if p.MediaType != db.MediaMovie && p.MediaType != db.MediaTV {
		return nil
	}
	m := &db.MediaInfo{MediaType: p.MediaType}
	if id, ok := seerrNumber(p.MediaTmdbID); ok {
		m.TmdbID = id
	}
	if p.MediaType == db.MediaTV {
		m.Season = seerrExtraNumber(p.Extra, seerrAffectedSeason)
	}
	if m.Season != nil {
		m.Episode = seerrExtraNumber(p.Extra, seerrAffectedEpisode)
	}
	return m
}

func seerrDetails(p *seerrPayload, media *db.MediaInfo) string {
	var parts []string
	if p.MediaType != "" {
		parts = append(parts, "[media_type:"+p.MediaType+"]")
	}
	switch {
	case media == nil || media.Season == nil:
	case media.Episode == nil:
		parts = append(parts, fmt.Sprintf("Season %d", *media.Season))
	default:
		parts = append(parts, fmt.Sprintf("S%02dE%02d", *media.Season, *media.Episode))
	}
	return strings.Join(append(parts, p.Message), " ")
}

// maxSeerrBodyBytes bounds the webhook body. The endpoint is reachable by
// anything that can reach the port, and an unbounded [json.Decoder] will buffer
// whatever it is given.
const maxSeerrBodyBytes = 1 << 20 // 1 MiB

func (s *Server) handleSeerrWebhook(w http.ResponseWriter, r *http.Request) {
	if s.seerrWebhookSecret == "" {
		http.Error(w, "seerr webhook not configured", http.StatusServiceUnavailable)
		return
	}
	want := []byte("Bearer " + s.seerrWebhookSecret)
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var payload seerrPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSeerrBodyBytes)).Decode(&payload); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	// Only act on new issues; ignore comments/resolves (those come from us).
	if payload.NotificationType != "ISSUE_CREATED" && payload.NotificationType != "ISSUE_REOPENED" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	what := seerrIssueTypeToWhat(payload.IssueType)
	title := payload.Subject
	if title == "" {
		title = payload.Message
	}

	media := seerrMedia(&payload)

	issueID := payload.IssueID
	if _, err := strconv.ParseUint(issueID, 10, 64); err != nil {
		issueID = ""
	}

	rep := &incident.Report{
		Source:         "seerr",
		ReportedBy:     payload.ReportedBy,
		What:           what,
		Title:          title,
		JellyfinItemID: payload.MediaJellyfinID,
		Details:        seerrDetails(&payload, media),
		SeerrIssueID:   issueID,
		Media:          media,
	}

	handle := s.svc.Handle
	if payload.NotificationType == "ISSUE_REOPENED" {
		handle = s.svc.HandleSeerrReopen
	}
	inc, err := handle(r.Context(), rep)
	if err != nil && s.closing() {
		s.log.InfoContext(r.Context(), "seerr webhook: report not stored, shutting down", "error", err)
		http.Error(w, card.RestartingNotice, http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "seerr webhook: handle", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	s.log.InfoContext(r.Context(), "seerr issue ingested", "incident", inc.ID, "title", title)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if encErr := json.NewEncoder(w).Encode(map[string]string{"incident_id": inc.ID}); encErr != nil {
		s.log.ErrorContext(r.Context(), "encode response", "error", encErr)
	}
}

func seerrIssueTypeToWhat(issueType string) string {
	switch issueType {
	case "SUBTITLES":
		return "subtitles"
	case "AUDIO":
		return "audio"
	case "VIDEO":
		return "cant_play"
	default:
		return "other"
	}
}
