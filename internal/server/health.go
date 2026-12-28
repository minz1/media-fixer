package server

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"

	"github.com/minz1/mendarr/internal/discord"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/livecheck"
)

const healthFragmentName = "health_status"

const healthFragment = `<div id="health-status" class="stack-sm">
  {{if .CheckedAt.IsZero}}{{template "empty" "Not checked yet."}}{{else}}
  <div class="kv mono"><span>{{template "ts" .CheckedAt}}</span></div>
  <ul class="sidebar-list">
    {{range .Services}}
    <li>
      <span class="muted">{{.Label}}</span>
      <span class="cluster-sm">
        {{template "health_dot" .Status}}{{with .Detail}}{{template "info" .}}{{end}}
      </span>
    </li>
    {{end}}
  </ul>
  <ul class="sidebar-list">
    {{range .Capabilities}}
    <li>
      <span class="muted">{{.Label}}</span>
      <span class="cluster-sm">
        {{template "health_dot" .Status}}{{if ne .Status "ok"}}{{template "info" .Summary}}{{end}}
      </span>
    </li>
    {{end}}
  </ul>
  {{end}}
</div>`

const healthDot = `{{$tone := "gray"}}
{{- if eq . "ok"}}{{$tone = "green"}}{{else if eq . "degraded"}}{{$tone = "yellow"}}
{{- else if eq . "offline"}}{{$tone = "red"}}{{end -}}
{{template "status_dot" (dict "Tone" $tone "Word" .)}}`

func addHealthTemplates(t *template.Template) error {
	for name, src := range map[string]string{healthFragmentName: healthFragment, "health_dot": healthDot} {
		if _, err := t.New(name).Parse(src); err != nil {
			return fmt.Errorf("parse %s template: %w", name, err)
		}
	}
	return nil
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
		s.selftestIndex(w, r)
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
	_ = s.tmpl.t.ExecuteTemplate(w, healthFragmentName, snap)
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
