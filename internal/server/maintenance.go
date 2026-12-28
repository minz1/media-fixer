package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/minz1/mendarr/internal/sweep"
	"github.com/minz1/mendarr/internal/sweep/sweepstate"
)

const (
	sweepRunsShown          = 10
	sweepUnavailable        = "sweep unavailable (Sonarr not configured)"
	sweepSettingsUnreadable = "Stored sweep settings couldn't be read; saving replaces them."
	msgSettingsConflict     = "Settings changed in another tab; showing the latest values."
	triggerManual           = "manual"
	lookupRounding          = 100 * time.Millisecond
	settingsFPBytes         = 8
)

func settingsFP(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:settingsFPBytes])
}

func sweepSettingsFP(set sweep.Settings) string {
	set.ExcludedSeries = nil
	return settingsFP(set)
}

type sweepStatus struct {
	BaseURL  string
	Active   bool
	Progress sweep.Progress
	Next     *time.Time
	Due      bool
	Unknown  bool
}

func (s *Server) SetSweep(sch *sweep.Scheduler) {
	s.sweep = sch
}

func (s *Server) maintenanceIndex(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{tplKeyBaseURL: s.baseURL, tplKeyPaused: s.isPaused(r.Context())}
	if s.sweep != nil {
		set, unreadable, err := s.loadSweepSettings(r.Context())
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		card := s.sweepCard(r.Context(), set, nil, "", "", false)
		card["Unreadable"] = unreadable
		data["Card"] = card
	}
	data["Stuck"] = s.stuckCardFor(r.Context(), "", "")
	data["Timers"] = s.timersCardFor(r.Context())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "maintenance", data)
}

func (s *Server) sweepSettingsSave(w http.ResponseWriter, r *http.Request) {
	if !s.sweepConfigured(w) {
		return
	}
	if field := r.FormValue("toggle_field"); field != "" {
		s.sweepToggleField(w, r, field)
		return
	}
	if wantFP := r.FormValue("settings_fp"); wantFP != "" {
		cur, unreadable, err := s.loadSweepSettings(r.Context())
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if unreadable == "" && sweepSettingsFP(cur) != wantFP {
			s.renderSweepCard(r.Context(), w, cur, nil, "", msgSettingsConflict, false)
			return
		}
	}
	set, errs := parseSweepSettings(r)
	notice := ""
	if len(errs) == 0 {
		if err := s.sweep.Save(r.Context(), set, time.Now()); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		notice = msgSaved
	}
	s.renderSweepCard(r.Context(), w, set, errs, notice, "", false)
}

func (s *Server) sweepToggleField(w http.ResponseWriter, r *http.Request, field string) {
	if field != fieldEnabled {
		http.Error(w, "invalid toggle field", http.StatusBadRequest)
		return
	}
	cur, unreadable, err := s.loadSweepSettings(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if unreadable != "" {
		card := s.sweepCard(r.Context(), cur, nil, "", unreadable, false)
		card["Unreadable"] = unreadable
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = s.tmpl.t.ExecuteTemplate(w, "sweep_card", card)
		return
	}
	cur.Enabled = r.FormValue("toggle_value") == "1"
	if err = s.sweep.Save(r.Context(), cur, time.Now()); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.renderSweepCard(r.Context(), w, cur, nil, msgSaved, "", false)
}

func (s *Server) sweepRun(w http.ResponseWriter, r *http.Request) {
	if !s.sweepConfigured(w) {
		return
	}
	dry := r.FormValue("dry") == "1"
	notice, failure := "Run started.", ""
	if dry {
		notice = "Dry run started."
	}
	if err := s.sweep.RunNow(r.Context(), triggerManual, dry); err != nil {
		notice, failure = "", err.Error()
	}
	set, unreadable, err := s.loadSweepSettings(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if unreadable != "" {
		notice, failure = "", unreadable
	}
	s.renderSweepCard(r.Context(), w, set, nil, notice, failure, failure == "")
}

func (s *Server) sweepStatusFragment(w http.ResponseWriter, r *http.Request) {
	if !s.sweepConfigured(w) {
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "sweep_status", s.sweepStatus(r.Context(), false))
}

func (s *Server) sweepForget(w http.ResponseWriter, r *http.Request) {
	if !s.sweepConfigured(w) {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	if err = s.db.DeleteSweepRefused(r.Context(), id); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	set, unreadable, err := s.loadSweepSettings(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.renderSweepCard(r.Context(), w, set, nil, "", unreadable, false)
}

func (s *Server) loadSweepSettings(ctx context.Context) (sweep.Settings, string, error) {
	set, err := sweep.LoadSettings(ctx, s.db)
	if errors.Is(err, sweep.ErrCorruptSettings) {
		return set, sweepSettingsUnreadable, nil
	}
	return set, "", err
}

func (s *Server) sweepConfigured(w http.ResponseWriter) bool {
	if s.sweep == nil {
		http.Error(w, sweepUnavailable, http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (s *Server) renderSweepCard(
	ctx context.Context, w http.ResponseWriter, set sweep.Settings, errs map[string]string,
	notice, failure string, started bool,
) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.t.ExecuteTemplate(w, "sweep_card", s.sweepCard(ctx, set, errs, notice, failure, started))
}

func (s *Server) sweepCard(
	ctx context.Context, set sweep.Settings, errs map[string]string, notice, failure string, started bool,
) map[string]any {
	card := map[string]any{
		tplKeyBaseURL:    s.baseURL,
		"Settings":       set,
		tplKeySettingsFP: sweepSettingsFP(set),
		"Defaults":       sweep.DefaultSettings(),
		tplKeyErrors:     errs,
		tplKeyNotice:     notice,
		tplKeyFailure:    failure,
		"Status":         s.sweepStatus(ctx, started),
	}
	sonarr := s.sweep.Runner().Sonarr
	stored, _ := sweep.LoadSettings(ctx, s.db)
	card["ExcludedCount"] = len(stored.ExcludedSeries)
	flags, flagsErr := sonarr.DownloadClientConfig(ctx)
	card["BothRedownload"] = flagsErr == nil && flags.AutoRedownloadFailed &&
		flags.AutoRedownloadFailedFromInteractiveSearch
	if flagsErr != nil {
		card["FlagsError"] = flagsErr.Error()
	}
	if runs, err := s.db.ListSweepRuns(ctx, sweepRunsShown); err != nil {
		card["RunsError"] = err.Error()
	} else {
		card["Runs"] = runs
	}
	now := time.Now()
	if usage, err := s.sweep.Used(now); err != nil {
		card["UsageError"] = err.Error()
	} else {
		card["Usage"] = usage
		card["Left"] = sweep.Remaining(set, usage)
	}
	if targets, err := s.db.ListSweepTargets(ctx); err != nil {
		card["StuckSeasonsError"] = err.Error()
	} else {
		card["StuckSeasons"] = sweep.StuckTargets(targets, set.StuckAfter)
	}
	if refused, err := s.db.ListSweepRefused(ctx, now.Add(-sweepstate.MaxRefusalMemory())); err != nil {
		card["RefusedError"] = err.Error()
	} else {
		card["Refused"] = sweep.Blocking(refused, now)
	}
	return card
}

func (s *Server) sweepStatus(ctx context.Context, started bool) sweepStatus {
	st := sweepStatus{BaseURL: s.baseURL}
	var progressActive bool
	st.Progress, progressActive = s.sweep.Runner().Progress()
	if view, err := s.sweep.Status(ctx); err == nil {
		st.Active = view.Active
	} else {
		st.Active = progressActive
	}
	st.Active = st.Active || started
	if _, err := sweep.LoadSettings(ctx, s.db); err != nil {
		st.Unknown = true
		return st
	}
	now := time.Now()
	if st.Next = s.sweep.NextRun(now); st.Next != nil {
		st.Due = !st.Next.After(now)
	}
	return st
}

func parseSweepSettings(r *http.Request) (sweep.Settings, map[string]string) {
	set := sweep.Settings{
		Enabled: r.FormValue("enabled") == "on",
		Anime:   r.FormValue("anime") == "on",
	}
	errs := map[string]string{}
	for _, f := range []struct {
		name string
		dst  *int
	}{
		{"interval_hours", &set.IntervalHours},
		{"min_missing", &set.MinMissing},
		{"max_grabs", &set.MaxGrabs},
		{"max_lookups", &set.MaxLookups},
		{"max_searches", &set.MaxSearches},
		{"backoff_base_hours", &set.BackoffBaseHours},
		{"backoff_max_days", &set.BackoffMaxDays},
		{"burst_failures", &set.BurstFailures},
		{"stuck_after", &set.StuckAfter},
		{"digest_hour_utc", &set.DigestHourUTC},
	} {
		n, err := strconv.Atoi(r.FormValue(f.name))
		if err != nil {
			errs[f.name] = msgWholeNumber
			continue
		}
		*f.dst = n
	}
	for k, v := range set.Validate() {
		if _, seen := errs[k]; !seen {
			errs[k] = v
		}
	}
	return set, errs
}

func sweepMeta(s sweepstate.RunStatus) sweepstate.RunMeta {
	m := sweepstate.Meta(s)
	if m.Tone == "" {
		m.Tone, m.Label = toneGray, string(s)
	}
	return m
}

func seasonLabel(n *int) string {
	if n == nil {
		return ""
	}
	return fmt.Sprintf("S%02d", *n)
}

func lookupDuration(ms *int) string {
	if ms == nil {
		return ""
	}
	return (time.Duration(*ms) * time.Millisecond).Round(lookupRounding).String()
}
