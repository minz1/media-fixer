package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

type radarrKind string

const (
	radarrGrab         radarrKind = "grab"
	radarrImport       radarrKind = "import"
	radarrFileDelete   radarrKind = "file-delete"
	radarrManual       radarrKind = "manual-interaction"
	radarrImportFailed radarrKind = "import-failed"
	radarrTest         radarrKind = "test"
	radarrOther        radarrKind = "other"
)

type radarrEvent struct {
	kind       radarrKind
	title      string
	tmdbID     int
	downloadID string
}

type radarrPayload struct {
	EventType string `json:"eventType"`
	Movie     struct {
		Title  string `json:"title"`
		TmdbID int    `json:"tmdbId"`
	} `json:"movie"`
	DownloadID string `json:"downloadId"`
}

func parseRadarr(body []byte) (radarrEvent, error) {
	var p radarrPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return radarrEvent{}, err
	}
	ev := radarrEvent{
		kind: radarrOther, title: p.Movie.Title, tmdbID: p.Movie.TmdbID, downloadID: p.DownloadID,
	}
	switch p.EventType {
	case "Grab":
		ev.kind = radarrGrab
	case "Download":
		ev.kind = radarrImport
	case "MovieFileDelete":
		ev.kind = radarrFileDelete
	case "ManualInteractionRequired":
		ev.kind = radarrManual
	case "ImportFailed":
		ev.kind = radarrImportFailed
	case "Test":
		ev.kind = radarrTest
	}
	return ev, nil
}

func radarrConsumers(k radarrKind) []string {
	switch k {
	case radarrImport, radarrFileDelete:
		return []string{wakeDownload}
	case radarrManual, radarrImportFailed:
		return []string{wakeDownload, wakeStuck}
	case radarrGrab, radarrTest, radarrOther:
	}
	return nil
}

func (s *Server) SetRadarrWebhookSecret(secret string) {
	s.radarrWebhookSecret = secret
}

func (s *Server) radarrAuthorized(r *http.Request) bool {
	secret := []byte(s.radarrWebhookSecret)
	if _, pass, ok := r.BasicAuth(); ok {
		return subtle.ConstantTimeCompare([]byte(pass), secret) == 1
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(token), secret) == 1
}

func (s *Server) readRadarrEvent(w http.ResponseWriter, r *http.Request) (radarrEvent, bool) {
	if s.radarrWebhookSecret == "" {
		http.Error(w, "radarr webhook not configured", http.StatusServiceUnavailable)
		return radarrEvent{}, false
	}
	if !s.radarrAuthorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return radarrEvent{}, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSeerrBodyBytes))
	if err == nil {
		var ev radarrEvent
		if ev, err = parseRadarr(body); err == nil {
			return ev, true
		}
	}
	http.Error(w, "bad request", http.StatusBadRequest)
	return radarrEvent{}, false
}

func (s *Server) handleRadarrWebhook(w http.ResponseWriter, r *http.Request) {
	ev, ok := s.readRadarrEvent(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	for _, c := range radarrConsumers(ev.kind) {
		s.wakeRadarrConsumer(ctx, c, ev)
	}
	s.log.InfoContext(ctx, "radarr event", "kind", string(ev.kind), "title", ev.title, "download", ev.downloadID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) wakeRadarrConsumer(ctx context.Context, c string, ev radarrEvent) {
	switch c {
	case wakeDownload:
		if ev.title == "" && ev.tmdbID <= 0 {
			return
		}
		if err := s.svc.ArmRadarrDownloadWake(ctx, ev.title, ev.tmdbID); err != nil {
			s.log.WarnContext(ctx, "radarr webhook: download wake", "title", ev.title, "error", err)
		}
	case wakeStuck:
		if s.stuck == nil {
			return
		}
		if err := s.stuck.RunNowIfDue(); err != nil {
			s.log.InfoContext(ctx, "radarr webhook: stuck-queue wake refused", "error", err)
		}
	}
}
