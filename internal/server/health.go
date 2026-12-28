package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/discord"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/livecheck"
)

const healthRefreshName = "health_refresh"

type healthSummary struct {
	Healthy   int
	Total     int
	Degraded  []livecheck.DegradedService
	CheckedAt time.Time
}

type degradedView struct {
	At       time.Time
	Services []livecheck.DegradedService
}

func (s *Server) SetHealthMonitor(m incident.HealthProvider) {
	s.health.Store(&m)
}

func (s *Server) healthMonitor() incident.HealthProvider {
	if m := s.health.Load(); m != nil {
		return *m
	}
	return nil
}

func (s *Server) healthSummary() *healthSummary {
	m := s.healthMonitor()
	if m == nil {
		return nil
	}
	snap := m.Snapshot()
	sum := &healthSummary{Degraded: snap.Degraded, CheckedAt: snap.CheckedAt}
	for _, svc := range snap.Services {
		if svc.Status == livecheck.ServiceUnconfigured {
			continue
		}
		sum.Total++
		if svc.Status == livecheck.ServiceOK {
			sum.Healthy++
		}
	}
	return sum
}

func (s *Server) incidentDegraded(ctx context.Context, id string) *degradedView {
	h, err := s.db.GetIncidentHealth(ctx, id)
	if err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			s.log.WarnContext(ctx, "read incident health", "incident", id, "error", err)
		}
		return nil
	}
	view := &degradedView{At: h.CapturedAt}
	var raw []livecheck.DegradedService
	if err = json.Unmarshal(h.Degraded, &raw); err != nil {
		s.log.WarnContext(ctx, "decode incident health", "incident", id, "error", err)
		return nil
	}
	for _, svc := range raw {
		if svc.Name == "" {
			continue
		}
		if svc.Status != livecheck.ServiceDegraded && svc.Status != livecheck.ServiceOffline {
			continue
		}
		if svc.Label == "" {
			svc.Label = svc.Name
		}
		view.Services = append(view.Services, svc)
	}
	if len(view.Services) == 0 {
		return nil
	}
	return view
}

func healthTone(s livecheck.ServiceStatus) string {
	switch s {
	case livecheck.ServiceOK:
		return toneGreen
	case livecheck.ServiceDegraded:
		return toneYellow
	case livecheck.ServiceOffline:
		return toneRed
	case livecheck.ServiceUnconfigured:
	}
	return toneGray
}

func DiscordProbe(conn func() discord.Conn) livecheck.StatusProbe {
	return func(context.Context) (livecheck.ServiceStatus, string) {
		c := conn()
		switch c.State {
		case discord.ConnConnected:
			return livecheck.ServiceOK, ""
		case discord.ConnIdle, discord.ConnConnecting, discord.ConnReconnecting:
			return livecheck.ServiceDegraded, "gateway connecting"
		case discord.ConnBackoff:
			return livecheck.ServiceOffline, c.Err
		case discord.ConnClosed:
		}
		return livecheck.ServiceOffline, "gateway closed"
	}
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func (s *Server) healthIndex(w http.ResponseWriter, r *http.Request) {
	if !wantsJSON(r) {
		s.healthPage(w, r)
		return
	}
	m := s.healthMonitor()
	if m == nil {
		s.healthError(w, r, "health monitor not configured")
		return
	}
	writeHealthJSON(w, http.StatusOK, m.Snapshot())
}

func (s *Server) healthRefresh(w http.ResponseWriter, r *http.Request) {
	m := s.healthMonitor()
	if m == nil {
		s.healthError(w, r, "health monitor not configured")
		return
	}
	snap, err := m.Refresh(r.Context())
	if err != nil {
		s.healthError(w, r, "health check did not finish")
		return
	}
	if wantsJSON(r) {
		writeHealthJSON(w, http.StatusOK, snap)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, healthRefreshName, snap)
}

func (s *Server) healthError(w http.ResponseWriter, r *http.Request, msg string) {
	if wantsJSON(r) {
		writeHealthJSON(w, http.StatusServiceUnavailable, map[string]string{"error": msg})
		return
	}
	s.selftestRunError(w, http.StatusServiceUnavailable, msg)
}

func writeHealthJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
