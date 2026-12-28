package server

import (
	"context"
	"net/http"
	"time"

	"github.com/minz1/mendarr/internal/livecheck"
)

// selftestIndex renders the health page, also served at /selftest: the cached
// health reading, the last cached report (if any) and the run form. Nothing is
// executed on a plain page load, so opening the page never itself hits the
// live services.
func (s *Server) selftestIndex(w http.ResponseWriter, r *http.Request) {
	s.reportMu.Lock()
	report := s.lastReport
	s.reportMu.Unlock()

	data := map[string]any{
		tplKeyBaseURL: s.baseURL,
		"Configured":  s.checker != nil,
		"Report":      report,
		"Running":     s.checkRunning.Load(),
		tplKeyPaused:  s.isPaused(r.Context()),
	}
	if m := s.healthMonitor(); m != nil {
		data["HealthSnapshot"] = m.Snapshot()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "selftest", data)
}

// selftestRun executes the live-check suite and returns the results table
// fragment for htmx to swap in. Disruptive checks are never reachable from
// the web — only the CLI can pass -disruptive. "Include safe writes" maps to
// AllowWrite.
//
// Single-flighted via s.checkRunning: two overlapping runs would each call
// write-tier decypharr actions independently and race into decypharr's own
// single-flight repair lock, producing a 409 there that looks like a
// livecheck bug rather than the self-inflicted double-fire it actually is.
//
// Error responses render the styled "selftest_error" fragment rather than
// plain [http.Error] text: htmx 2 didn't swap non-2xx responses by default, so
// the old plain-text body was invisible; htmx 4 swaps everything but
// 204/304, so an unstyled plain-text error would otherwise land directly in
// #selftest-results.
func (s *Server) selftestRun(w http.ResponseWriter, r *http.Request) {
	if s.checker == nil {
		s.selftestRunError(w, http.StatusServiceUnavailable, "live checks not configured")
		return
	}
	if !s.checkRunning.CompareAndSwap(false, true) {
		s.selftestRunError(w, http.StatusConflict, "a check run is already in progress")
		return
	}
	opts := livecheck.Options{AllowWrite: r.FormValue("write") == "on"}
	report, ok := s.runSelftest(r.Context(), opts)
	if !ok {
		s.selftestRunError(w, http.StatusGatewayTimeout, "check run timed out")
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "selftest_table", report)
}

// selftestRunError writes the styled error fragment at the given status code.
func (s *Server) selftestRunError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = s.tmpl.t.ExecuteTemplate(w, "selftest_error", msg)
}

const selftestRunTimeout = 10 * time.Minute

func (s *Server) selftestBound() time.Duration {
	if s.selftestTimeout > 0 {
		return s.selftestTimeout
	}
	return selftestRunTimeout
}

func (s *Server) runSelftest(parent context.Context, opts livecheck.Options) (*livecheck.Report, bool) {
	defer s.checkRunning.Store(false)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), s.selftestBound())
	defer cancel()
	report := livecheck.New(s.checker, opts).Run(ctx)
	if ctx.Err() != nil {
		return nil, false
	}
	s.reportMu.Lock()
	s.lastReport = report
	s.reportMu.Unlock()
	return report, true
}
