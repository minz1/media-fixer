package server

import (
	"bytes"
	"context"
	"net/http"
	"time"

	"github.com/minz1/mendarr/internal/livecheck"
)

type selftestView struct {
	BaseURL    string
	Configured bool
	Running    bool
	Report     *livecheck.Report
	Error      string
}

func (s *Server) selftestStateLocked() selftestView {
	return selftestView{
		BaseURL:    s.baseURL,
		Configured: s.checker != nil,
		Running:    s.checkRunning.Load(),
		Report:     s.lastReport,
		Error:      s.lastReportErr,
	}
}

func (s *Server) selftestState() selftestView {
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	return s.selftestStateLocked()
}

// healthPage renders the health page, also served at /selftest: the cached
// health reading, the last cached report (if any) and the run form. Nothing is
// executed on a plain page load, so opening the page never itself hits the
// live services.
func (s *Server) healthPage(w http.ResponseWriter, r *http.Request) {
	st := s.selftestState()
	data := map[string]any{
		tplKeyBaseURL: st.BaseURL,
		"Configured":  st.Configured,
		"Report":      st.Report,
		"Running":     st.Running,
		"Error":       st.Error,
		tplKeyPaused:  s.isPaused(r.Context()),
	}
	if m := s.healthMonitor(); m != nil {
		data["HealthSnapshot"] = m.Snapshot()
	}
	s.renderHTML(w, r, http.StatusOK, "health", data)
}

// selftestRun starts the live-check suite in the background and immediately
// returns the polling panel fragment so long-running write checks never hit
// client or proxy POST timeouts. Disruptive checks are never reachable from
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
// the page.
func (s *Server) selftestRun(w http.ResponseWriter, r *http.Request) {
	if s.checker == nil {
		s.selftestRunError(w, r, http.StatusServiceUnavailable, "live checks not configured")
		return
	}
	opts := livecheck.Options{AllowWrite: r.FormValue("write") == "on"}

	s.reportMu.Lock()
	if !s.checkRunning.CompareAndSwap(false, true) {
		s.reportMu.Unlock()
		s.selftestRunError(w, r, http.StatusConflict, "a check run is already in progress")
		return
	}
	s.lastReportErr = ""
	view := s.selftestStateLocked()
	s.reportMu.Unlock()

	s.startSelftest(r.Context(), opts)
	s.renderHTML(w, r, http.StatusOK, "selftest_panel", view)
}

// selftestStatus returns the current deep-check panel fragment for htmx polling.
func (s *Server) selftestStatus(w http.ResponseWriter, r *http.Request) {
	if s.checker == nil {
		s.selftestRunError(w, r, http.StatusServiceUnavailable, "live checks not configured")
		return
	}
	s.renderHTML(w, r, http.StatusOK, "selftest_panel", s.selftestState())
}

// selftestRunError writes the styled error fragment at the given status code.
func (s *Server) selftestRunError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.renderHTML(w, r, status, "selftest_error", msg)
}

// renderHTML buffers template execution before writing headers so a template
// error is logged and returns 500 rather than truncating a 200 OK response.
func (s *Server) renderHTML(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl.t.ExecuteTemplate(&buf, name, data); err != nil {
		s.log.ErrorContext(r.Context(), "render template", "template", name, "error", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

const selftestRunTimeout = 10 * time.Minute

func (s *Server) selftestBound() time.Duration {
	if s.selftestTimeout > 0 {
		return s.selftestTimeout
	}
	return selftestRunTimeout
}

func (s *Server) startSelftest(parent context.Context, opts livecheck.Options) {
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), s.selftestBound())
	s.selftestWG.Go(func() {
		defer cancel()
		s.runSelftest(runCtx, cancel, opts)
	})
}

func (s *Server) runSelftest(ctx context.Context, cancel context.CancelFunc, opts livecheck.Options) {
	stopDone := make(chan struct{})
	runDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		select {
		case <-s.shutdown:
			cancel()
		case <-runDone:
		}
	}()
	report := livecheck.New(s.checker, opts).Run(ctx)
	close(runDone)
	<-stopDone

	s.reportMu.Lock()
	if ctx.Err() == nil {
		s.lastReport = report
		s.lastReportErr = ""
	} else if !s.closing() {
		s.lastReportErr = "check run timed out"
	}
	s.checkRunning.Store(false)
	s.reportMu.Unlock()
}
