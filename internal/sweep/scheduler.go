package sweep

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/db"
)

const (
	triggerSchedule = "schedule"
	maxRetries      = 2
)

var (
	ErrRunActive  = errors.New("a run is already active")
	ErrDisabled   = errors.New("the sweep is disabled; only a Dry run can start")
	errNotStarted = errors.New("the sweep scheduler is not started")

	ErrExcluded    = errors.New("this show is excluded from the sweep; include it first")
	ErrUnmonitored = errors.New("this show is not monitored in Sonarr")
	ErrAnimeOff    = errors.New("this show is anime and the sweep's anime setting is off")
	ErrNoBudget    = errors.New("nothing is left of today's budget for this search")
)

type SlotView struct {
	Active  bool
	Trigger string
	Dry     bool
	Since   time.Time
}

type startReq struct {
	trigger string
	dry     bool
	set     Settings
	sc      scope
	at      time.Time
}

type Scheduler struct {
	r    *Runner
	d    *db.DB
	base context.Context

	mu           sync.Mutex
	active       bool
	trigger      string
	dry          bool
	since        time.Time
	cancel       context.CancelCauseFunc
	stopped      bool
	digestActive bool
	tickWarn     string
	digestWarn   string
	badDigest    string

	loopWG  sync.WaitGroup
	jobs    sync.WaitGroup
	started atomic.Bool
}

func NewScheduler(base context.Context, r *Runner, d *db.DB) *Scheduler {
	return &Scheduler{r: r, d: d, base: base}
}

func (s *Scheduler) Runner() *Runner { return s.r }

func (s *Scheduler) Wait() {
	s.loopWG.Wait()
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.jobs.Wait()
}

func (s *Scheduler) Start() {
	ticker := time.NewTicker(time.Minute)
	s.started.Store(true)
	s.loopWG.Go(func() {
		defer ticker.Stop()
		s.tickLoop(ticker.C)
	})
}

func (s *Scheduler) tickLoop(ticks <-chan time.Time) {
	for {
		select {
		case <-s.base.Done():
			return
		case now := <-ticks:
			_ = s.Tick(s.base, now)
		}
	}
}

func (s *Scheduler) ready(ctx context.Context) error {
	if s.base.Err() != nil {
		return card.ErrRestarting
	}
	if !s.started.Load() {
		return errNotStarted
	}
	return ctx.Err()
}

func (s *Scheduler) isActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *Scheduler) Tick(ctx context.Context, now time.Time) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	set, serr := LoadSettings(s.base, s.d)
	rerr := s.reconcile()
	var err error
	if serr == nil && set.Enabled {
		s.startDigest(set, now)
		err = s.runDue(set, now)
		if errors.Is(err, ErrRunActive) || errors.Is(err, ErrPaused) {
			err = nil
		}
	}
	err = dropQuiet(errors.Join(rerr, serr, err))
	s.latch(&s.tickWarn, err)
	return err
}

func (s *Scheduler) RunNow(ctx context.Context, trigger string, dry bool) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	set, err := LoadSettings(s.base, s.d)
	if err != nil {
		return err
	}
	if !dry && !set.Enabled {
		return ErrDisabled
	}
	now := s.r.Now()
	if !dry {
		u, uerr := s.Used(now)
		if uerr != nil {
			return uerr
		}
		set = Remaining(set, u)
	}
	return s.startRun(startReq{trigger: trigger, dry: dry, set: set, at: now})
}

func (s *Scheduler) RunSeries(ctx context.Context, series client.Series, pass Pass) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	set, err := LoadSettings(s.base, s.d)
	if err != nil {
		return err
	}
	switch {
	case !set.Enabled:
		return ErrDisabled
	case slices.Contains(set.ExcludedSeries, series.ID):
		return ErrExcluded
	case !series.Monitored:
		return ErrUnmonitored
	case series.SeriesType == seriesAnime && !set.Anime:
		return ErrAnimeOff
	}
	now := s.r.Now()
	u, err := s.Used(now)
	if err != nil {
		return err
	}
	set = Remaining(set, u)
	if pass == PassPacks {
		set.MaxSearches = 0
		if set.MaxLookups == 0 || set.MaxGrabs == 0 {
			return ErrNoBudget
		}
	} else {
		set.MaxGrabs, set.MaxLookups = 0, 0
		if set.MaxSearches == 0 {
			return ErrNoBudget
		}
	}
	return s.startRun(startReq{
		trigger: db.BabysitTrigger + " " + series.Title, set: set,
		sc: scope{series: &series, pass: pass}, at: now,
	})
}

func (s *Scheduler) cancelLiveLocked() context.CancelCauseFunc {
	if s.active && !s.dry {
		return s.cancel
	}
	return nil
}

func (s *Scheduler) CancelLive(ctx context.Context, cause error) (bool, error) {
	if err := s.ready(ctx); err != nil {
		return false, err
	}
	s.mu.Lock()
	cancel := s.cancelLiveLocked()
	s.mu.Unlock()
	if cancel == nil {
		return false, nil
	}
	cancel(cause)
	return true, nil
}

func (s *Scheduler) Status(ctx context.Context) (SlotView, error) {
	if err := s.ready(ctx); err != nil {
		return SlotView{}, err
	}
	s.mu.Lock()
	v := SlotView{Active: s.active, Trigger: s.trigger, Dry: s.dry, Since: s.since}
	s.mu.Unlock()
	return v, nil
}

func (s *Scheduler) Save(ctx context.Context, set Settings, now time.Time) error {
	s.mu.Lock()
	err := SaveSettings(ctx, s.d, set, now)
	var cancel context.CancelCauseFunc
	if err == nil && !set.Enabled {
		if rerr := s.ready(context.WithoutCancel(ctx)); rerr == nil {
			cancel = s.cancelLiveLocked()
		} else if !errors.Is(rerr, card.ErrRestarting) {
			err = rerr
		}
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel(ErrDisabled)
	}
	return err
}

func (s *Scheduler) reconcile() error {
	if s.isActive() {
		return nil
	}
	ids, err := s.d.RunningSweepIDs(s.base)
	if err != nil || len(ids) == 0 {
		return err
	}
	s.mu.Lock()
	if s.active || s.stopped {
		s.mu.Unlock()
		return nil
	}
	select {
	case <-s.base.Done():
		s.mu.Unlock()
		return nil
	default:
	}
	crashed, err := s.d.CrashRunningSweeps(s.base)
	s.mu.Unlock()
	if s.r.Refresh != nil {
		for _, id := range crashed {
			s.r.Refresh(card.SweepSubject(id))
		}
	}
	return err
}

func (s *Scheduler) startDigest(set Settings, now time.Time) {
	s.mu.Lock()
	if s.digestActive || s.stopped || s.base.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.digestActive = true
	bad := s.badDigest
	s.jobs.Go(func() {
		err := s.digest(set, now, &bad)
		s.mu.Lock()
		s.digestActive = false
		s.badDigest = bad
		s.mu.Unlock()
		s.latch(&s.digestWarn, dropQuiet(err))
	})
	s.mu.Unlock()
}

func (s *Scheduler) runDue(set Settings, now time.Time) error {
	next, err := s.next(set, now)
	if err != nil || now.Before(next) {
		return err
	}
	u, err := s.Used(now)
	if err != nil {
		return err
	}
	return s.startRun(startReq{trigger: triggerSchedule, set: Remaining(set, u), at: now})
}

func (s *Scheduler) startRun(q startReq) error {
	if !q.dry && !q.set.Enabled {
		return ErrDisabled
	}
	if s.isActive() {
		return ErrRunActive
	}
	paused, err := s.d.IsAutonomousPaused(s.base)
	if err != nil {
		return err
	}
	if paused {
		return ErrPaused
	}
	s.mu.Lock()
	if s.stopped || s.base.Err() != nil {
		s.mu.Unlock()
		return card.ErrRestarting
	}
	if !q.dry {
		latest, lerr := LoadSettings(s.base, s.d)
		if lerr != nil {
			s.mu.Unlock()
			return lerr
		}
		if !latest.Enabled {
			s.mu.Unlock()
			return ErrDisabled
		}
	}
	if s.active {
		s.mu.Unlock()
		return ErrRunActive
	}
	ctx, cancel := context.WithCancelCause(s.base)
	s.active, s.trigger, s.dry, s.since, s.cancel = true, q.trigger, q.dry, q.at, cancel
	s.jobs.Go(func() {
		_, runErr := s.r.runScoped(ctx, q.trigger, q.dry, q.set, q.sc)
		cancel(nil)
		s.mu.Lock()
		s.active, s.trigger, s.dry, s.since, s.cancel = false, "", false, time.Time{}, nil
		s.mu.Unlock()
		if runErr != nil {
			s.r.logger().ErrorContext(s.base, "pack sweep run", "trigger", q.trigger, "err", runErr)
		}
	})
	s.mu.Unlock()
	return nil
}

func dropQuiet(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (s *Scheduler) latch(warned *string, err error) {
	s.mu.Lock()
	warn := err != nil && err.Error() != *warned
	cleared := err == nil && *warned != ""
	switch {
	case warn:
		*warned = err.Error()
	case cleared:
		*warned = ""
	}
	s.mu.Unlock()
	switch {
	case warn:
		s.r.logger().WarnContext(s.base, "pack sweep scheduler", "err", err)
	case cleared:
		s.r.logger().InfoContext(s.base, "pack sweep scheduler error cleared")
	}
}

type Usage struct {
	Grabs, Lookups, Searches int
	Crashed                  bool
}

func (s *Scheduler) Used(now time.Time) (Usage, error) {
	since := now.Add(-24 * time.Hour)
	var u Usage
	var err error
	if u.Grabs, err = s.d.LiveGrabsSince(s.base, since); err != nil {
		return u, err
	}
	if u.Lookups, err = s.d.LiveLookupsSince(s.base, since); err != nil {
		return u, err
	}
	u.Searches, u.Crashed, err = s.d.LiveSearchesSince(s.base, since)
	return u, err
}

func Remaining(set Settings, u Usage) Settings {
	set.MaxGrabs = max(0, set.MaxGrabs-u.Grabs)
	set.MaxLookups = max(0, set.MaxLookups-u.Lookups)
	set.MaxSearches = max(0, set.MaxSearches-u.Searches)
	if u.Crashed {
		set.MaxLookups, set.MaxSearches = 0, 0
	}
	return set
}

func (s *Scheduler) NextRun(now time.Time) *time.Time {
	set, err := LoadSettings(s.base, s.d)
	if err != nil || !set.Enabled {
		return nil
	}
	next, err := s.next(set, now)
	if err != nil {
		next = now.Add(set.Interval())
	}
	return &next
}

func (s *Scheduler) next(set Settings, now time.Time) (time.Time, error) {
	iv := set.Interval()
	var anchor time.Time
	last, err := s.d.LastSweepRunStart(s.base)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return time.Time{}, err
	}
	if last != nil {
		anchor = *last
	}
	if set.EnabledAt != nil && set.EnabledAt.After(anchor) {
		anchor = *set.EnabledAt
	}
	var at time.Time
	switch {
	case anchor.IsZero():
		at = now.Truncate(iv)
	case now.Before(anchor.Add(iv)):
		return anchor.Add(iv), nil
	default:
		at = anchor.Add(now.Sub(anchor).Truncate(iv))
	}
	following := at.Add(iv)
	n, latest, err := s.d.RetryableSweepRunsSince(s.base, at)
	if err != nil {
		return time.Time{}, err
	}
	if n > 0 {
		at = latest.Add(time.Hour)
	}
	if n > maxRetries || at.After(following) {
		return following, nil
	}
	return at, nil
}

func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Scheduler) WakeDownload() { s.r.WakeDownload() }
