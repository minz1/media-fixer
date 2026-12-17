package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/minz1/mediafixer/internal/babysit"
	"github.com/minz1/mediafixer/internal/client"
)

const tplMonitorMovieCard = "monitor_movie_card"

type monitorMovieView struct {
	BaseURL string
	ID      int
	Title   string
	Show    babysit.MovieShow
	Live    []liveStuckView
	Notice  string
	Failure string
	Paused  bool
}

type movieProposalView struct {
	BaseURL string
	ID      int
	Movie   string
	P       babysit.MovieProposal
	Err     string
}

type movieReleasesView struct {
	BaseURL string
	ID      int
	Movie   string
	F       babysit.MovieFound
	Err     string
}

func (s *Server) monitorMovieID(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, ok := parseSeriesID(chi.URLParam(r, "movieID"))
	if !ok {
		http.NotFound(w, r)
	}
	return id, ok
}

func (s *Server) monitorMovieReady(w http.ResponseWriter) bool {
	if s.babysit == nil || s.babysit.Radarr == nil || !s.babysit.Radarr.Configured() {
		http.Error(w, "Radarr monitoring unavailable (Radarr not configured)", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (s *Server) monitorMovieShow(w http.ResponseWriter, r *http.Request) {
	if !s.monitorMovieReady(w) {
		return
	}
	if id, ok := s.monitorMovieID(w, r); ok {
		s.renderMonitorMovie(w, r, id, "monitor_movie", "", "")
	}
}

func (s *Server) renderMonitorMovie(
	w http.ResponseWriter, r *http.Request, id int, name, notice, failure string,
) {
	ctx := r.Context()
	sh, err := s.babysit.ShowMovie(ctx, id)
	if errors.Is(err, client.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	title := fmt.Sprintf("Movie %d", id)
	if sh.Movie != nil && sh.Movie.Title != "" {
		title = sh.Movie.Title
	}
	v := monitorMovieView{
		BaseURL: s.baseURL, ID: id, Title: title, Show: sh,
		Notice: notice, Failure: failure, Paused: s.isPaused(ctx),
	}
	for _, l := range sh.Live {
		v.Live = append(v.Live, liveStuck(l))
	}
	s.renderMonitor(w, name, v)
}

func (s *Server) loadMonitorMovie(w http.ResponseWriter, r *http.Request) (int, client.Movie, bool) {
	if !s.monitorMovieReady(w) {
		return 0, client.Movie{}, false
	}
	id, ok := s.monitorMovieID(w, r)
	if !ok {
		return 0, client.Movie{}, false
	}
	movie, err := s.babysit.Radarr.GetMovie(r.Context(), id)
	if !s.handleMonitorLoadErr(w, r, "Radarr", "movie", id, err) {
		return 0, client.Movie{}, false
	}
	return id, movie, true
}

func (s *Server) handleMonitorLoadErr(
	w http.ResponseWriter, r *http.Request, appName, kind string, id int, err error,
) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, client.ErrNotFound) {
		http.NotFound(w, r)
		return false
	}
	s.log.WarnContext(r.Context(), "monitoring: "+kind+" read failed", kind, id, "err", err)
	http.Error(w, appName+" could not be read: "+err.Error(), http.StatusBadGateway)
	return false
}

func (s *Server) monitorMoviePropose(w http.ResponseWriter, r *http.Request) {
	id, movie, ok := s.loadMonitorMovie(w, r)
	if !ok {
		return
	}
	v := movieProposalView{BaseURL: s.baseURL, ID: id, Movie: movie.Title}
	p, err := s.babysit.ProposeMovieImport(r.Context(), id, r.FormValue("download_id"))
	if err != nil {
		v.Err = err.Error()
	} else {
		v.P = p
	}
	s.renderMonitor(w, "monitor_movie_proposal", v)
}

func (s *Server) monitorMovieImport(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.loadMonitorMovie(w, r)
	if !ok {
		return
	}
	var notice, failure string
	err := r.ParseForm()
	paths := r.Form["path"]
	switch {
	case err != nil:
		failure = err.Error()
	case s.stuck == nil:
		failure = "The stuck queue isn't running."
	default:
		notice, err = s.stuck.ImportMappedMovie(
			context.WithoutCancel(r.Context()), id, r.FormValue("download_id"), r.FormValue("targets_fp"), paths,
		)
		notice, failure = restartingNotice(notice, err)
	}
	s.renderMonitorMovie(w, r, id, tplMonitorMovieCard, notice, failure)
}

func (s *Server) monitorMovieReleases(w http.ResponseWriter, r *http.Request) {
	id, movie, ok := s.loadMonitorMovie(w, r)
	if !ok {
		return
	}
	v := movieReleasesView{BaseURL: s.baseURL, ID: id, Movie: movie.Title}
	f, err := s.babysit.FindMovieReleases(r.Context(), id)
	if err != nil {
		v.Err = err.Error()
	} else {
		v.F = f
	}
	s.renderMonitor(w, "monitor_movie_releases", v)
}

func (s *Server) monitorMovieGrab(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.loadMonitorMovie(w, r)
	if !ok {
		return
	}
	indexerID, err := strconv.Atoi(r.FormValue("indexer_id"))
	guid := r.FormValue("guid")
	if err != nil || indexerID <= 0 || guid == "" {
		s.renderMonitorMovie(w, r, id, tplMonitorMovieCard, "", "invalid release data")
		return
	}
	req := babysit.GrabRequest{
		GUID:      guid,
		Title:     r.FormValue("title"),
		IndexerID: indexerID,
		Override:  r.FormValue("override") == "1",
		Quality:   json.RawMessage(r.FormValue("quality")),
		Languages: json.RawMessage(r.FormValue("languages")),
	}
	notice, grabErr := s.babysit.GrabMovie(context.WithoutCancel(r.Context()), id, req)
	failure := ""
	if grabErr != nil {
		failure = grabErr.Error()
	}
	s.renderMonitorMovie(w, r, id, tplMonitorMovieCard, notice, failure)
}
