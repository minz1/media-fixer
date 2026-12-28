package server

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/discord"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/livecheck"
	"github.com/minz1/mendarr/internal/sweep"
)

//go:embed templates/dashboard.html static/*
var templateFS embed.FS

const (
	dashboardPageSize = 50
	assetVersionLen   = 12
)

// tplKeyBaseURL is the template data key every page passes s.baseURL under.
const (
	tplKeyBaseURL  = "BaseURL"
	tplKeyNotice   = "Notice"
	tplKeyFailure  = "Failure"
	tplKeyPaused   = "Paused"
	msgSaved       = "Saved."
	msgWholeNumber = "must be a whole number"
	doneRestarting = "restarting"
	doneStale      = "stale"
	doneRefused    = "refused-"
	doneNote       = "note-"
	refusedPrefix  = "Refused: "
	staleNotice    = refusedPrefix + "this changed, look again."
)

type refusalNoticeRow struct {
	key  string
	err  error
	text string
}

func refusalNotices() []refusalNoticeRow {
	return []refusalNoticeRow{
		{"plan-running", lifecycle.ErrPlanRunning, ""},
		{"already-resolved", lifecycle.ErrAlreadyResolved, ""},
		{"not-locked", lifecycle.ErrNotLocked, ""},
		{"resolved", lifecycle.ErrResolved, ""},
		{"no-keep-searching", lifecycle.ErrNoKeepSearching, ""},
		{"plan-half-run", lifecycle.ErrPlanHalfRun, ""},
		{"not-escalatable", lifecycle.ErrNotEscalatable, ""},
		{"not-awaiting-decision", lifecycle.ErrNotAwaitingDecision, ""},
		{"no-plan", lifecycle.ErrNoPlan, ""},
		{"plan-expired", lifecycle.ErrPlanExpired, "this plan " + lifecycle.ErrPlanExpired.Error()},
		{"plan-changed", lifecycle.ErrPlanChanged, ""},
		{"not-resumable", lifecycle.ErrNotResumable, ""},
		{"op-running", lifecycle.ErrOpRunning, ""},
	}
}

func refusalDone(err error) string {
	for _, n := range refusalNotices() {
		if errors.Is(err, n.err) {
			return doneRefused + n.key
		}
	}
	if note := incident.RefusalNote(err); note != "" {
		return doneNote + url.QueryEscape(note)
	}
	return doneStale
}

func refusalNotice(key string) string {
	for _, n := range refusalNotices() {
		if n.key != key {
			continue
		}
		if n.text != "" {
			return refusedPrefix + n.text + "."
		}
		return refusedPrefix + n.err.Error() + "."
	}
	return ""
}

const (
	toneGray   = "gray"
	toneRed    = "red"
	toneYellow = "yellow"
	toneGreen  = "green"
	toneBlue   = "blue"
	toneOrange = "orange"
)

// dashboardTemplates holds the parsed template set.
type dashboardTemplates struct {
	t *template.Template
}

const discordHeaderAfter = 2 * time.Minute

type connView struct {
	Word   string
	Tone   string
	Info   string
	Header bool
}

func newConnView(c discord.Conn, now time.Time) connView {
	var v connView
	down := false
	switch c.State {
	case discord.ConnConnected:
		v = connView{Word: "Discord connected", Tone: toneGreen}
	case discord.ConnConnecting, discord.ConnReconnecting:
		v = connView{Word: "Discord connecting", Tone: toneYellow}
		down = true
	case discord.ConnBackoff:
		v = connView{Word: "Discord offline", Tone: toneRed, Info: retryInfo(c)}
		down = true
	case discord.ConnIdle, discord.ConnClosed:
		v = connView{Word: "Discord stopped", Tone: toneGray}
	}
	v.Header = down && now.Sub(c.DownSince) > discordHeaderAfter
	return v
}

func retryInfo(c discord.Conn) string {
	info := "Retrying at " + c.RetryAt.UTC().Format("15:04:05 MST")
	if c.Err != "" {
		info += ": " + c.Err
	}
	return info
}

func buildDashboardTemplate(discordConn, jellyfinConn func() connView) (*dashboardTemplates, error) {
	ver := computeAssetVersion()
	t, err := template.New("dashboard.html").Funcs(template.FuncMap{
		"json": func(v any) string {
			b, _ := json.MarshalIndent(v, "", "  ")
			return string(b)
		},
		// dict builds a map[string]any from alternating key/value pairs, for
		// passing extra data (e.g. a page Title) into {{template "head" ...}}
		// without every page's own top-level data needing a Title field.
		"dict":           dictFunc,
		"size":           humanSize,
		"trigger":        sweep.TriggerLabel,
		"utc":            utcStamp,
		"statusMeta":     statusMeta,
		"statusBucket":   statusBucket,
		"whatLabel":      whatLabel,
		"whatTone":       whatTone,
		"shortID":        shortID,
		"incidentCounts": countIncidents,
		"checkTone":      checkTone,
		"healthTone":     healthTone,
		"showName":       showName,
		"sweepMeta":      sweepMeta,
		"season":         seasonLabel,
		"ms":             lookupDuration,
		"confidenceTone": confidenceTone,
		"actionTone":     actionTone,
		"restarting":     func(s string) bool { return s == card.RestartingNotice || strings.HasPrefix(s, refusedPrefix) },
		"discordConn":    discordConn,
		"jellyfinConn":   jellyfinConn,
		"restartingText": func() string { return card.RestartingNotice },
		"assetVer":       func() string { return ver },
	}).ParseFS(templateFS, "templates/dashboard.html")
	if err != nil {
		return nil, err
	}
	return &dashboardTemplates{t: t}, nil
}

func computeAssetVersion() string {
	h := sha256.New()
	for _, name := range []string{"static/app.css", "static/app.js"} {
		if b, err := templateFS.ReadFile(name); err == nil {
			_, _ = h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:assetVersionLen]
}

func securityHeaders(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self' https://cdn.jsdelivr.net; " +
		"style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
		"object-src 'none'; base-uri 'self'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func staticCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

type incidentCounts struct {
	Active      int
	NeedsAction int
	Settled     int
	Total       int
}

func statusBucket(s db.IncidentStatus) string {
	if s == db.StatusManualTestNeeded || s == db.StatusBlocked {
		return "needs_action"
	}
	if lifecycle.Meta(s).Active {
		return "active"
	}
	return "settled"
}

func countIncidents(incidents []*db.Incident) incidentCounts {
	c := incidentCounts{Total: len(incidents)}
	for _, inc := range incidents {
		switch statusBucket(inc.Status) {
		case "active":
			c.Active++
		case "needs_action":
			c.NeedsAction++
		default:
			c.Settled++
		}
	}
	return c
}

func whatLabel(what string) string {
	switch what {
	case agent.WhatCantPlay:
		return "CANT PLAY"
	case agent.WhatBuffering:
		return "BUFFERING"
	case agent.WhatSubtitles:
		return "SUBTITLES"
	case agent.WhatAudio:
		return "AUDIO"
	case agent.WhatMissingMedia:
		return "MISSING"
	case agent.WhatStuckRead:
		return "STUCK READ"
	case agent.WhatLoginFailed:
		return "LOGIN"
	case agent.WhatOther:
		return "OTHER"
	default:
		return strings.ToUpper(strings.ReplaceAll(what, "_", " "))
	}
}

func whatTone(what string) string {
	switch what {
	case agent.WhatStuckRead:
		return toneRed
	case agent.WhatCantPlay, agent.WhatBuffering:
		return toneOrange
	case agent.WhatSubtitles, agent.WhatAudio:
		return toneBlue
	case agent.WhatMissingMedia:
		return toneYellow
	default:
		return toneGray
	}
}

// dictPairSize is how many args make up one dict entry (a key and a value).
const dictPairSize = 2

// dictFunc implements the "dict" template func: alternating key/value pairs
// into a map[string]any. Go's html/template has no builtin equivalent (unlike
// Sprig, which most projects pull this from) — small enough to write inline
// rather than take on a dependency for one helper.
func dictFunc(pairs ...any) (map[string]any, error) {
	if len(pairs)%dictPairSize != 0 {
		return nil, fmt.Errorf("dict: odd number of arguments: %d", len(pairs))
	}
	m := make(map[string]any, len(pairs)/dictPairSize)
	for i := 0; i < len(pairs); i += dictPairSize {
		key, ok := pairs[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: key %d is %T, not string", i, pairs[i])
		}
		m[key] = pairs[i+1]
	}
	return m, nil
}

// incidentIDParam extracts the "id" URL param for the GET routes that render
// an incident (the page, its transcript, its export, and the SSE stream) —
// looser than parseUUIDParam's 400-on-malformed-UUID, matching this
// long-standing handler's original behavior: any lookup miss (malformed or
// simply nonexistent) ends up as the same "not found" from GetIncident.
func incidentIDParam(r *http.Request) string {
	return chi.URLParam(r, "id")
}

// buildIncidentPageData assembles everything an incident's pages/fragments
// render from: the incident row, its action log, any pending async-fix
// outcome, the typed diagnosis (nil if there is none yet or it doesn't
// parse), and the reconstructed conversation grouped into turns. Shared by
// dashboardIncident (the full page), incidentTranscript (the full
// thought-process page), and incidentEvents (the SSE handler re-rendering
// live) so all three ever build this data one way. full controls how much
// of the transcript the template shows — see transcriptTurn's doc comment.
func (s *Server) buildIncidentPageData(ctx context.Context, id string, full bool) (map[string]any, error) {
	inc, snap, err := s.db.IncidentCardView(ctx, id)
	if err != nil {
		return nil, err
	}
	actions, _ := s.db.ListActions(ctx, id)

	var p *agent.Pseudonymizer
	if rows, mapErr := s.db.ListIncidentPseudonyms(ctx, id); mapErr == nil && len(rows) > 0 {
		p = agent.LoadPseudonymizer(rows)
	}

	var turns []transcriptTurn
	var run int64
	if s.journal != nil {
		if conv, seq, convErr := s.journal.ConversationRun(ctx, id); convErr == nil {
			if p != nil {
				conv = p.DetokenizeMessages(conv)
			}
			turns, run = buildTranscriptTurns(conv, incidentLive(inc.Status)), seq
		}
	}

	nextStep := 1
	if len(turns) > 0 {
		nextStep = turns[len(turns)-1].Round + 1
	}
	shown, hidden := condenseTurns(turns, full)
	shown = s.withReporterFeedback(ctx, id, shown)
	paused := s.isPaused(ctx)

	timers, _ := incident.LoadTimers(ctx, s.db)
	availableActions := s.svc.Actions(ctx, snap)
	siblings, _ := s.db.FindSiblingIncidents(ctx, inc)
	foldedReports, _ := s.db.ListFoldedReports(ctx, id)
	finding := diagnosticResultOrNil(inc.Finding)
	if p != nil {
		p.DetokenizeFinding(finding)
	}

	return map[string]any{
		"Owner":             s.ownerView(ctx, snap, availableActions),
		"DiagnoseOnly":      s.journal != nil && s.journal.LatestRunIsDiagnosisOnly(ctx, id),
		"StoredPreview":     s.storedPreview(snap, availableActions),
		"KeepSearchingSpan": "up to " + incident.KeepSearchingSpan(timers.KeepSearchingDays),
		"Incident":          inc,
		"Actions":           actions,
		"Siblings":          siblings,
		"FoldedReports":     foldedReports,
		"PendingOutcome":    snap.Download,
		"Finding":           finding,
		"Transcript":        shown,
		"EarlierSteps":      hidden,
		"Turns":             len(turns),
		"Run":               run,
		"NextStep":          nextStep,
		"Live":              incidentLive(inc.Status) && !paused,
		"Full":              full,
		tplKeyPaused:        paused,
		tplKeyBaseURL:       s.baseURL,
	}, nil
}

func (s *Server) isPaused(ctx context.Context) bool {
	paused, _ := s.db.IsAutonomousPaused(ctx)
	return paused
}

func incidentDoneNotice(key string) string {
	switch key {
	case "resolve":
		return "Marked resolved."
	case "rerun":
		return "Rerun started."
	case "keep":
		return "Keep searching started."
	case "unlock":
		return "Unlocked."
	case "approve":
		return "Escalation approved; running it now."
	case "resume":
		return "Resumed; running the remaining steps."
	case doneRestarting:
		return card.RestartingNotice
	case doneStale:
		return staleNotice
	}
	if k, ok := strings.CutPrefix(key, doneRefused); ok {
		return refusalNotice(k)
	}
	if note, ok := strings.CutPrefix(key, doneNote); ok {
		return refusedPrefix + note + "."
	}
	return ""
}

func restartingNotice(notice string, err error) (string, string) {
	switch {
	case errors.Is(err, card.ErrRestarting):
		return card.RestartingNotice, ""
	case err != nil:
		return "", err.Error()
	}
	return notice, ""
}

func (s *Server) finishIncidentAction(w http.ResponseWriter, r *http.Request, id, done string, err error) {
	switch {
	case errors.Is(err, card.ErrRestarting):
		s.redirectIncident(w, r, id, doneRestarting)
	case errors.Is(err, lifecycle.ErrChanged):
		s.redirectIncident(w, r, id, doneStale)
	case incident.IsRefusal(err):
		s.redirectIncident(w, r, id, refusalDone(err))
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		s.redirectIncident(w, r, id, done)
	}
}

func (s *Server) redirectIncident(w http.ResponseWriter, r *http.Request, id, done string) {
	target, _ := url.JoinPath(s.baseURL, "incidents", id)
	http.Redirect(w, r, target+"?done="+done, http.StatusSeeOther)
}

func (s *Server) dashboardIndex(w http.ResponseWriter, r *http.Request) {
	incidents, err := s.db.ListIncidents(r.Context(), "", dashboardPageSize, 0)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := map[string]any{
		"Incidents":   incidents,
		tplKeyPaused:  s.isPaused(r.Context()),
		tplKeyBaseURL: s.baseURL,
		"Health":      s.healthSummary(),
	}
	if r.URL.Query().Get("done") == doneRestarting {
		data["Done"] = card.RestartingNotice
	}
	if n, nerr := s.db.StuckOutboxCount(r.Context(), time.Now()); nerr == nil {
		data["Undelivered"] = n
	}
	_ = s.tmpl.t.Execute(w, data)
}

func (s *Server) dashboardIncident(w http.ResponseWriter, r *http.Request) {
	id := incidentIDParam(r)
	data, err := s.buildIncidentPageData(r.Context(), id, false)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	data["Done"] = incidentDoneNotice(r.URL.Query().Get("done"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "incident", data)
}

func (s *Server) actionResolve(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r)
	if !ok {
		return
	}
	err := s.svc.Resolve(context.WithoutCancel(r.Context()), id, formVersion(r))
	if errors.Is(err, incident.ErrAlreadyResolved) {
		err = nil
	}
	s.finishIncidentAction(w, r, id, "resolve", err)
}

func boolRequestFlag(r *http.Request, name string) bool {
	v := strings.TrimSpace(r.URL.Query().Get(name))
	if v == "" {
		v = strings.TrimSpace(r.FormValue(name))
	}
	return v == "1" || strings.EqualFold(v, "true")
}

func (s *Server) actionRerun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r)
	if !ok {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	opts := incident.RerunOptions{
		Silent:       boolRequestFlag(r, "silent"),
		DiagnoseOnly: boolRequestFlag(r, "diagnose_only"),
	}
	err := s.svc.RerunWithOptions(ctx, id, formVersion(r), opts)
	s.finishIncidentAction(w, r, id, "rerun", err)
}

func (s *Server) actionResumeOperation(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r)
	if !ok {
		return
	}
	opID, idErr := strconv.ParseInt(r.FormValue("op"), 10, 64)
	opVersion, verErr := strconv.ParseInt(r.FormValue("opv"), 10, 64)
	if idErr != nil || verErr != nil {
		s.redirectIncident(w, r, id, doneStale)
		return
	}
	err := s.svc.ResumeOperation(context.WithoutCancel(r.Context()), id, formVersion(r), opID, opVersion)
	s.finishIncidentAction(w, r, id, "resume", err)
}

func (s *Server) actionPause(w http.ResponseWriter, r *http.Request) {
	s.setPaused(w, r, true, "Autonomous actions paused.")
}

func (s *Server) actionResume(w http.ResponseWriter, r *http.Request) {
	s.setPaused(w, r, false, "Autonomous actions resumed.")
}

func (s *Server) setPaused(w http.ResponseWriter, r *http.Request, paused bool, notice string) {
	err := s.svc.SetAutonomousPaused(r.Context(), paused)
	if errors.Is(err, card.ErrRestarting) {
		notice = card.RestartingNotice
	} else if err != nil {
		s.log.ErrorContext(r.Context(), "set autonomous paused", "paused", paused, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if r.Header.Get("Hx-Request") == "" {
		target := s.baseURL + "/"
		if errors.Is(err, card.ErrRestarting) {
			target += "?done=" + doneRestarting
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "pause_response", map[string]any{
		tplKeyBaseURL: s.baseURL, tplKeyPaused: s.isPaused(r.Context()), tplKeyNotice: notice,
	})
}

// actionKeepSearching re-arms a pending arr_search_missing outcome that was
// escalated because no release was found yet (see Service.KeepSearching).
func (s *Server) actionKeepSearching(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r)
	if !ok {
		return
	}
	s.finishIncidentAction(
		w,
		r,
		id,
		"keep",
		s.svc.KeepSearching(context.WithoutCancel(r.Context()), id, formVersion(r)),
	)
}

func (s *Server) actionUnlock(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r)
	if !ok {
		return
	}
	s.finishIncidentAction(w, r, id, "unlock", s.svc.Unlock(r.Context(), id, formVersion(r)))
}

// escalationPreview renders a read-only plan preview for the incident's
// recommended escalation, swapped into the incident page's preview slot. On
// error it renders the error inline at 200 instead of an HTTP error status —
// simpler than branching on swap-on-error behavior at all, and it means this
// handler's behavior didn't need to change for the htmx 2→4 migration (htmx 4
// swaps every non-204/304 response, unlike htmx 2; see selftestRunError for a
// handler that does return real error statuses and has to account for that).
func (s *Server) escalationPreview(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r)
	if !ok {
		return
	}
	plan, fp, err := s.svc.PreviewEscalation(r.Context(), id, formVersion(r))
	data := map[string]any{"BaseURL": s.baseURL, "IncidentID": id, "Version": s.svc.CurrentVersion(r.Context(), id).N}
	switch {
	case errors.Is(err, card.ErrRestarting):
		data["Error"] = card.RestartingNotice
	case err != nil:
		data["Error"] = err.Error()
	default:
		data["Plan"] = plan
		data["PlanFP"] = fp
		// Surfaced out of the plan rather than reached into from the template:
		// the preview renders several plan types and only one of them has a
		// readability probe, so a template field access would error on the
		// others.
		if rp, isReplace := plan.(*client.ReplacePlan); isReplace {
			s.readabilityFields(r.Context(), id, rp, data)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "escalation_preview", data)
}

func (s *Server) readabilityFields(ctx context.Context, id string, rp *client.ReplacePlan, data map[string]any) {
	if rp.Readability == nil {
		return
	}
	data["ReadableFile"] = rp.Readability.ReadableFile
	data["ReadabilityUnknown"] = !rp.Readability.Checked
	if inc, incErr := s.db.GetIncident(ctx, id); incErr == nil && inc.What == agent.WhatStuckRead {
		data["StuckRead"] = true
	}
	data["Reason"] = rp.Reason
}

func (s *Server) storedPreview(
	snap lifecycle.Snapshot,
	actions []lifecycle.Action,
) map[string]any {
	if snap.Plan == nil || !hasAction(actions, lifecycle.ActApprove) {
		return nil
	}
	data := map[string]any{
		"BaseURL": s.baseURL, "IncidentID": snap.ID, "Version": snap.Version,
		"Plan": json.RawMessage(snap.Plan.JSON), "PlanFP": snap.Plan.FP,
	}
	if snap.Finding.EscalateAction == agent.EscalateRemoveAndSearch {
		var rp client.ReplacePlan
		if json.Unmarshal(snap.Plan.JSON, &rp) == nil && rp.Readability != nil {
			data["ReadableFile"] = rp.Readability.ReadableFile
			data["ReadabilityUnknown"] = !rp.Readability.Checked
			if snap.What == agent.WhatStuckRead {
				data["StuckRead"] = true
			}
			data["Reason"] = rp.Reason
		}
	}
	return data
}

func hasAction(actions []lifecycle.Action, want lifecycle.ActionKind) bool {
	for _, action := range actions {
		if action.Kind == want {
			return true
		}
	}
	return false
}

// approveEscalation executes the incident's recommended escalation after
// owner approval.
func (s *Server) approveEscalation(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r)
	if !ok {
		return
	}
	err := s.svc.ApproveEscalation(context.WithoutCancel(r.Context()), id, r.FormValue("plan_fp"), formVersion(r))
	s.finishIncidentAction(w, r, id, "approve", err)
}

// parseUUIDParam extracts the "id" URL param and validates it as a UUID.
func parseUUIDParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := chi.URLParam(r, "id")
	parsed, err := uuid.Parse(raw)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return "", false
	}
	return parsed.String(), true
}

func statusMeta(s db.IncidentStatus) lifecycle.StateMeta {
	m := lifecycle.Meta(s)
	if m.Label == "" {
		m.Label, m.Tone = string(s), toneGray
	}
	return m
}

func checkTone(s livecheck.Status) string {
	switch s {
	case livecheck.StatusOK:
		return toneGreen
	case livecheck.StatusDegraded:
		return toneYellow
	case livecheck.StatusFail, livecheck.StatusMissing:
		return toneRed
	case livecheck.StatusUnconfigured:
		return toneOrange
	case livecheck.StatusSkipped:
		return toneGray
	default:
		return toneGray
	}
}

func actionTone(s db.ActionStatus) string {
	switch s {
	case db.ActionFailed:
		return toneRed
	case db.ActionApplied, db.ActionRefused:
		return toneGray
	}
	return toneGray
}

func confidenceTone(confidence string) string {
	switch strings.ToLower(confidence) {
	case "high":
		return toneGreen
	case "medium":
		return toneYellow
	case "low":
		return toneRed
	default:
		return toneGray
	}
}

const (
	justNowSpan = 5 * time.Second
	day         = 24 * time.Hour
	dateSpan    = 30 * day
)

func relTime(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := t.Sub(now).Abs()
	var n string
	switch {
	case d < justNowSpan:
		return "just now"
	case d < time.Minute:
		n = fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		n = fmt.Sprintf("%dm", int(d/time.Minute))
	case d < day:
		n = fmt.Sprintf("%dh", int(d/time.Hour))
	case d < dateSpan:
		n = fmt.Sprintf("%dd", int(d/day))
	case t.UTC().Year() == now.UTC().Year():
		return t.UTC().Format("Jan 2")
	default:
		return t.UTC().Format("Jan 2, 2006")
	}
	if t.After(now) {
		return "in " + n
	}
	return n + " ago"
}

type stamp struct{ ISO, Exact, Rel string }

// utcStamp feeds the "ts" define; nil or zero renders "never".
func utcStamp(v any) *stamp {
	var t time.Time
	switch x := v.(type) {
	case time.Time:
		t = x
	case *time.Time:
		if x != nil {
			t = *x
		}
	}
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &stamp{
		ISO:   u.Format(time.RFC3339),
		Exact: u.Format("2006-01-02 15:04") + " UTC",
		Rel:   relTime(time.Now(), t),
	}
}

func formVersion(r *http.Request) incident.Version {
	return incident.ParseVersion(r.FormValue("v"))
}
