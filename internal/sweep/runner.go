package sweep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/sweep/sweepstate"
)

const (
	keepRuns       = 50
	seasonAttempts = 4
	animeAttempts  = 3
	animeBatch     = 10
	grabGap        = 60 * time.Second
	grabPoll       = 30 * time.Second
	grabWait       = 7 * time.Minute
	postCheckDelay = 30 * time.Second
	historySkew    = 5 * time.Minute
	getRetryFirst  = 20 * time.Second
	getRetryCap    = 2 * time.Minute
	getRetryFor    = 10 * time.Minute
	searchGap      = 60 * time.Second
	commandPoll    = 15 * time.Second
	commandWait    = 15 * time.Minute
	finishTries    = 3
	finishGap      = time.Second
	liveRefresh    = 10 * time.Second

	seriesAnime = "anime"
)

var (
	ErrPaused     = errors.New("paused")
	errRedownload = errors.New("autoRedownloadFailedFromInteractiveSearch is on")
	errCapReached = errors.New("cap reached")
)

type Runner struct {
	Sonarr  *client.ArrClient
	DB      *db.DB
	Notify  func(context.Context, card.Card) error
	Refresh func(string)
	Now     func() time.Time
	Sleep   func(context.Context, time.Duration) error
	Log     *slog.Logger

	mu       sync.Mutex
	progress *Progress
	wake     atomic.Pointer[chan struct{}]
}

func (r *Runner) WakeDownload() {
	if ch := r.wake.Load(); ch != nil {
		select {
		case *ch <- struct{}{}:
		default:
		}
	}
}

type Progress struct {
	RunID          int64
	Phase, Current string
	Dry            bool
	Started        time.Time
	Counts         db.SweepCounts
}

func (r *Runner) Progress() (Progress, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.progress == nil {
		return Progress{}, false
	}
	return *r.progress, true
}

type run struct {
	*Runner

	id         int64
	dry        bool
	s          Settings
	sc         scope
	c          db.SweepCounts
	refused    map[string]bool
	queued     map[int]bool
	start      time.Time
	targets    map[string]db.SweepTarget
	burst      map[string]bool
	attempted  map[string]bool
	looked     map[string]bool
	seasonMiss map[int]map[int]int
	episodes   map[int][]client.Episode
	tried      map[string]bool
	handled    map[int]bool
	imported   []string
	lastGrab   time.Time
	lastSearch time.Time
	refreshed  time.Time
	wake       chan struct{}
}

type Pass string

const (
	PassPacks   Pass = "packs"
	PassSingles Pass = "singles"
)

type scope struct {
	series *client.Series
	pass   Pass
}

type seasonTarget struct {
	series client.Series
	season int
	eps    []client.Episode
}

type searchBatch struct {
	item   db.SweepItem
	series client.Series
	eps    []client.Episode
	anime  bool
}

func outcome(err, ctxErr error) (sweepstate.Outcome, string) {
	switch {
	case err == nil:
		return sweepstate.OutcomeOK, ""
	case errors.Is(err, ErrPaused):
		return sweepstate.OutcomePaused, ""
	case errors.Is(err, errRedownload):
		return sweepstate.OutcomeRedownload, errRedownload.Error()
	case ctxErr != nil:
		return sweepstate.OutcomeCancelled, cmp.Or(ctxErr.Error(), "cancelled")
	default:
		return sweepstate.OutcomeError, cmp.Or(err.Error(), "error")
	}
}

func (r *Runner) runScoped(ctx context.Context, trigger string, dry bool, s Settings, sc scope) (int64, error) {
	if err := r.DB.PruneSweepRuns(ctx, keepRuns, r.Now().AddDate(0, 0, -8)); err != nil {
		return 0, err
	}
	if err := r.DB.PruneSweepRefused(ctx, r.Now()); err != nil {
		return 0, err
	}
	start := r.Now()
	id, err := r.DB.CreateSweepRun(ctx, trigger, dry, start)
	if err != nil {
		return 0, err
	}
	x := &run{
		Runner: r, id: id, dry: dry, s: s, sc: sc, tried: map[string]bool{}, handled: map[int]bool{}, start: start,
		burst: map[string]bool{}, attempted: map[string]bool{}, looked: map[string]bool{},
		seasonMiss: map[int]map[int]int{}, episodes: map[int][]client.Episode{},
		refreshed: start, wake: make(chan struct{}, 1),
		c: db.SweepCounts{MaxGrabs: s.MaxGrabs, MaxLookups: s.MaxLookups, MaxSearches: s.MaxSearches},
	}
	r.wake.Store(&x.wake)
	defer r.wake.CompareAndSwap(&x.wake, nil)
	x.report("preflight", "")
	tracked := r.notifyStart(ctx, startCard(id, trigger, dry, s))
	err = x.sweep(ctx)
	r.mu.Lock()
	r.progress = nil
	r.mu.Unlock()

	fctx := context.WithoutCancel(ctx)
	end := r.Now()
	out, reason := outcome(err, context.Cause(ctx))
	next, nerr := sweepstate.NextRun(
		sweepstate.RunSnap{Status: sweepstate.Running},
		sweepstate.RunEvent{Kind: sweepstate.EvFinished, Outcome: out, Reason: reason},
	)
	if nerr != nil {
		return id, errors.Join(err, nerr)
	}
	if ferr := r.finish(fctx, id, next.Status, next.Reason, x.c, end); ferr != nil {
		return id, errors.Join(err, ferr)
	}
	sr := db.SweepRun{
		ID: id, Trigger: trigger, Dry: dry, StartedAt: start, FinishedAt: &end,
		Status: next.Status, Reason: next.Reason, Counts: x.c,
	}
	r.announce(fctx, sr, tracked)
	if out == sweepstate.OutcomeCancelled || out == sweepstate.OutcomeError {
		return id, err
	}
	return id, nil
}

func (r *Runner) announce(ctx context.Context, sr db.SweepRun, tracked bool) {
	switch {
	case tracked:
		if r.Refresh != nil {
			r.Refresh(card.SweepSubject(sr.ID))
		}
	case r.Notify != nil:
		if nerr := r.Notify(ctx, summaryCard(sr)); nerr != nil {
			r.logger().WarnContext(ctx, "sweep summary DM failed", "run", sr.ID, "err", nerr)
		}
	}
}

func (r *Runner) finish(
	ctx context.Context, id int64, status sweepstate.RunStatus, reason string, c db.SweepCounts, at time.Time,
) error {
	var err error
	for try := range finishTries {
		if try > 0 {
			if serr := r.Sleep(ctx, finishGap*time.Duration(try)); serr != nil {
				err = errors.Join(err, serr)
				break
			}
		}
		err = r.DB.FinishSweepRun(ctx, id, status, reason, c, at)
		if errors.Is(err, db.ErrSweepRunSettled) && r.settledAs(ctx, id, status) {
			return nil
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, db.ErrSweepFinishInvalid) || errors.Is(err, db.ErrSweepRunSettled) {
			break
		}
	}
	r.logger().ErrorContext(ctx, "sweep finish failed", "run", id, "err", err)
	return err
}

func (r *Runner) settledAs(ctx context.Context, id int64, status sweepstate.RunStatus) bool {
	got, err := r.DB.GetSweepRun(ctx, id)
	return err == nil && got.Status == status
}

func (x *run) sweep(ctx context.Context) error {
	if err := x.guard(ctx); err != nil {
		return err
	}
	now := x.Now()
	rows, err := x.DB.ListSweepRefused(ctx, now.Add(-sweepstate.MaxRefusalMemory()))
	if err != nil {
		return err
	}
	x.refused = map[string]bool{}
	for _, r := range Blocking(rows, now) {
		x.refused[r.TitleKey] = true
	}
	if x.targets, err = x.DB.ListSweepTargets(ctx); err != nil {
		return err
	}
	if err = x.loadBursts(ctx, now); err != nil {
		return err
	}
	queue, err := retry(ctx, x, false, func() ([]client.QueueDetail, error) { return x.Sonarr.QueueDetails(ctx) })
	if err != nil {
		return err
	}
	x.updateQueued(queue)
	var active []client.Series
	if x.sc.series != nil {
		active = []client.Series{*x.sc.series}
	} else {
		series, lerr := retry(ctx, x, false, func() ([]client.Series, error) { return x.Sonarr.ListSeries(ctx) })
		if lerr != nil {
			return lerr
		}
		for _, s := range series {
			if s.Monitored && !slices.Contains(x.s.ExcludedSeries, s.ID) && (s.SeriesType != seriesAnime || x.s.Anime) {
				active = append(active, s)
			}
		}
	}
	slices.SortFunc(active, func(a, b client.Series) int { return cmp.Or(b.Added.Compare(a.Added), a.ID-b.ID) })
	if err = x.packPasses(ctx, active); err != nil && !errors.Is(err, errCapReached) {
		return err
	}
	if err = x.episodePass(ctx, active); err != nil {
		return err
	}
	return errors.Join(x.cleanup(ctx), x.dropResolved(ctx, active))
}

func (x *run) loadBursts(ctx context.Context, now time.Time) error {
	if x.sc.pass == PassSingles {
		return nil
	}
	failed, err := retry(ctx, x, false, func() ([]client.HistoryRecord, error) {
		return x.Sonarr.FailuresSince(ctx, now.Add(-burstWindow))
	})
	switch {
	case err == nil:
		x.burst = Bursts(failed, x.targets, now, x.s.BurstFailures)
	case ctx.Err() != nil:
		return err
	default:
		x.logger().WarnContext(ctx, "sweep failure history unavailable", "err", err)
	}
	return nil
}

func (x *run) packPasses(ctx context.Context, series []client.Series) error {
	if len(x.burst) > 0 {
		withBurst := slices.DeleteFunc(slices.Clone(series), func(s client.Series) bool { return !x.hasBurst(s.ID) })
		if err := x.packRound(ctx, withBurst, true); err != nil {
			return err
		}
	}
	return x.packRound(ctx, series, false)
}

func (x *run) hasBurst(seriesID int) bool {
	prefix := "s:" + strconv.Itoa(seriesID) + ":"
	for key := range x.burst {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func (x *run) packRound(ctx context.Context, series []client.Series, burst bool) error {
	if err := x.seasonPass(ctx, series, burst); err != nil {
		return err
	}
	for _, s := range series {
		if s.SeriesType != seriesAnime {
			continue
		}
		if err := x.animeSeries(ctx, s, burst); err != nil {
			return err
		}
	}
	return nil
}

func (x *run) missing(ctx context.Context, s client.Series) ([]client.Episode, error) {
	eps, cached := x.episodes[s.ID]
	if !cached {
		var err error
		eps, err = retry(ctx, x, false, func() ([]client.Episode, error) {
			return x.Sonarr.GetEpisodes(ctx, s.ID, -1)
		})
		if err != nil {
			return nil, err
		}
		x.episodes[s.ID] = eps
	}
	if _, ok := x.seasonMiss[s.ID]; !ok {
		x.seasonMiss[s.ID] = seasonCounts(Missing(eps, nil, x.Now()))
	}
	missing := Missing(eps, x.queued, x.Now())
	return slices.DeleteFunc(missing, func(e client.Episode) bool { return x.handled[e.ID] }), nil
}

func (x *run) seasonPass(ctx context.Context, series []client.Series, burst bool) error {
	x.report("season pass", "")
	var targets []seasonTarget
	for _, s := range series {
		if s.SeriesType == seriesAnime {
			continue
		}
		missing, err := x.missing(ctx, s)
		if err != nil {
			return err
		}
		bySeason := map[int][]client.Episode{}
		for _, e := range missing {
			bySeason[e.SeasonNumber] = append(bySeason[e.SeasonNumber], e)
		}
		var group []seasonTarget
		for season, missing := range bySeason {
			key := seasonTargetKey(s.ID, season)
			if (burst || len(missing) >= x.s.MinMissing) && x.burst[key] == burst && x.eligibleKey(key) {
				group = append(group, seasonTarget{series: s, season: season, eps: missing})
			}
		}
		slices.SortFunc(group, func(a, b seasonTarget) int {
			return cmp.Or(len(a.eps)-len(b.eps), a.season-b.season)
		})
		targets = append(targets, group...)
	}
	for _, t := range targets {
		if err := x.season(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

func (x *run) season(ctx context.Context, t seasonTarget) error {
	season := t.season
	key := seasonTargetKey(t.series.ID, t.season)
	item := db.SweepItem{
		RunID: x.id, Target: key, SeriesID: t.series.ID,
		SeriesTitle: t.series.Title, Season: &season, Episodes: numbers(t.eps, false),
	}
	rels, ok, err := x.lookup(ctx, &item, "season pass", fmt.Sprintf("%s S%02d", t.series.Title, t.season),
		func() ([]client.Release, error) { return x.Sonarr.Releases(ctx, t.series.ID, t.season) })
	if !ok {
		return err
	}
	x.looked[key] = true
	if err = x.attempt(ctx, t.series, t.season); err != nil {
		return x.keepLookup(ctx, item, err)
	}
	cands := SeasonCandidates(rels, x.refused)
	Rank(cands)
	_, handled, err := x.attempts(ctx, item, cands, seasonAttempts)
	if handled {
		for _, e := range t.eps {
			x.handled[e.ID] = true
		}
	}
	return err
}

func (x *run) animeSeries(ctx context.Context, s client.Series, burst bool) error {
	missing, err := x.missing(ctx, s)
	if err != nil {
		return err
	}
	slices.SortFunc(missing, byAbsolute)
	uncovered := map[int]bool{}
	for _, e := range missing {
		uncovered[e.ID] = true
	}
	for _, e := range missing {
		key := seasonTargetKey(s.ID, e.SeasonNumber)
		if !uncovered[e.ID] || x.burst[key] != burst || !x.eligibleKey(key) {
			continue
		}
		item := db.SweepItem{
			RunID: x.id, Target: episodeTargetKey(e.ID), SeriesID: s.ID, SeriesTitle: s.Title,
			Episodes: strconv.Itoa(e.AbsoluteEpisodeNumber),
		}
		rels, ok, lerr := x.lookup(ctx, &item, "anime pass", s.Title+" "+item.Episodes,
			func() ([]client.Release, error) { return x.Sonarr.EpisodeReleases(ctx, e.ID) })
		if !ok {
			if lerr != nil {
				return lerr
			}
			continue
		}
		x.looked[key] = true
		if err = x.attempt(ctx, s, e.SeasonNumber); err != nil {
			return x.keepLookup(ctx, item, err)
		}
		cands := AnimeCandidates(rels, uncovered, x.refused)
		Rank(cands)
		rel, handled, aerr := x.attempts(ctx, item, cands, animeAttempts)
		if handled {
			for _, id := range Covers(rel, uncovered) {
				delete(uncovered, id)
				x.handled[id] = true
			}
		}
		if aerr != nil {
			return aerr
		}
	}
	return nil
}

func (x *run) lookup(
	ctx context.Context,
	item *db.SweepItem,
	phase, current string,
	f func() ([]client.Release, error),
) ([]client.Release, bool, error) {
	if x.c.Lookups >= x.s.MaxLookups || x.c.Grabs >= x.s.MaxGrabs {
		return nil, false, errCapReached
	}
	if err := x.guard(ctx); err != nil {
		return nil, false, err
	}
	x.c.Lookups++
	x.report(phase, current)
	began := x.Now()
	rels, err := retry(ctx, x, true, f)
	n, ms := len(rels), int(x.Now().Sub(began).Milliseconds())
	item.LookupResults, item.LookupMS = &n, &ms
	if err == nil {
		err = context.Cause(ctx)
	}
	if err == nil {
		return rels, true, nil
	}
	if ctx.Err() == nil {
		x.logger().WarnContext(ctx, "sweep lookup failed", "target", item.Target, "err", err)
		err = nil
	}
	return nil, false, x.keepLookup(ctx, *item, err)
}

// keepLookup stores a lookup that led to no grab so the 24 h lookup budget still counts it.
func (x *run) keepLookup(ctx context.Context, item db.SweepItem, err error) error {
	if item.LookupResults == nil {
		return err
	}
	item.ReleaseTitle, item.Indexer, item.Result = "", "", sweepstate.ItemFailed
	return errors.Join(err, x.addItem(context.WithoutCancel(ctx), &item))
}

func (x *run) updateQueued(queue []client.QueueDetail) {
	prev := x.queued
	next := QueuedEpisodes(queue)
	for seriesID, eps := range x.episodes {
		if slices.ContainsFunc(eps, func(e client.Episode) bool { return prev[e.ID] && !next[e.ID] }) {
			delete(x.episodes, seriesID)
			delete(x.seasonMiss, seriesID)
		}
	}
	x.queued = next
}

func (x *run) episodePass(ctx context.Context, series []client.Series) error {
	if x.s.MaxSearches == 0 {
		return nil
	}
	x.report("episode pass", "")
	queue, err := retry(ctx, x, false, func() ([]client.QueueDetail, error) { return x.Sonarr.QueueDetails(ctx) })
	if err != nil {
		return err
	}
	x.updateQueued(queue)
	var first, batches []searchBatch
	for _, s := range series {
		missing, merr := x.missing(ctx, s)
		if merr != nil {
			return merr
		}
		missing = slices.DeleteFunc(missing, func(e client.Episode) bool {
			key := seasonTargetKey(s.ID, e.SeasonNumber)
			return !x.eligibleKey(key) || x.burst[key] && !x.looked[key]
		})
		for _, b := range searchBatches(x.id, s, missing) {
			if slices.ContainsFunc(b.eps, func(e client.Episode) bool {
				return x.burst[seasonTargetKey(s.ID, e.SeasonNumber)]
			}) {
				first = append(first, b)
			} else {
				batches = append(batches, b)
			}
		}
	}
	batches = append(first, batches...)
	for _, b := range batches {
		if x.c.Searched >= x.s.MaxSearches {
			return nil
		}
		if err = x.search(ctx, b); err != nil {
			return err
		}
	}
	return nil
}

func searchBatches(runID int64, s client.Series, missing []client.Episode) []searchBatch {
	base := db.SweepItem{RunID: runID, SeriesID: s.ID, SeriesTitle: s.Title}
	var out []searchBatch
	if s.SeriesType == seriesAnime {
		slices.SortFunc(missing, byAbsolute)
		for chunk := range slices.Chunk(missing, animeBatch) {
			b := searchBatch{item: base, series: s, eps: chunk, anime: true}
			b.item.Target = episodeTargetKey(chunk[0].ID)
			out = append(out, b)
		}
		return out
	}
	slices.SortFunc(missing, func(a, b client.Episode) int {
		return cmp.Or(a.SeasonNumber-b.SeasonNumber, a.EpisodeNumber-b.EpisodeNumber)
	})
	for i := 0; i < len(missing); {
		j := i
		for j < len(missing) && missing[j].SeasonNumber == missing[i].SeasonNumber {
			j++
		}
		season := missing[i].SeasonNumber
		b := searchBatch{item: base, series: s, eps: missing[i:j]}
		b.item.Target, b.item.Season = seasonTargetKey(s.ID, season), &season
		out = append(out, b)
		i = j
	}
	slices.SortStableFunc(out, func(a, b searchBatch) int { return len(a.eps) - len(b.eps) })
	return out
}

func (x *run) search(ctx context.Context, b searchBatch) error {
	eps := b.eps[:min(len(b.eps), x.s.MaxSearches-x.c.Searched)]
	ids := make([]int, 0, len(eps))
	for _, e := range eps {
		ids = append(ids, e.ID)
	}
	item := b.item
	item.Episodes = numbers(eps, b.anime)
	x.report("episode pass", item.SeriesTitle+" "+item.Episodes)
	if x.dry {
		x.c.Searched += len(ids)
		item.Result = sweepstate.WouldSearch
		return x.addItem(ctx, &item)
	}
	if !x.lastSearch.IsZero() {
		if wait := searchGap - x.Now().Sub(x.lastSearch); wait > 0 {
			if err := x.Sleep(ctx, wait); err != nil {
				return err
			}
		}
	}
	if err := x.guard(ctx); err != nil {
		return err
	}
	for season := range seasonCounts(eps) {
		if err := x.attempt(ctx, b.series, season); err != nil {
			return err
		}
	}
	item.Result = sweepstate.Searched
	if err := x.addItem(ctx, &item); err != nil {
		return err
	}
	x.c.Searched += len(ids)
	cmdID, err := x.Sonarr.SearchEpisodes(ctx, ids)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		x.lastSearch = x.Now()
		x.logger().WarnContext(ctx, "sweep episode search failed", "target", item.Target, "err", err)
		return x.DB.UpdateSweepItem(ctx, item.ID, sweepstate.Searched, sweepstate.ItemFailed, "")
	}
	delete(x.episodes, b.series.ID)
	err = x.waitCommand(ctx, cmdID)
	x.lastSearch = x.Now()
	return err
}

func (x *run) waitCommand(ctx context.Context, id int) error {
	for range int(commandWait / commandPoll) {
		if err := x.Sleep(ctx, commandPoll); err != nil {
			return err
		}
		status, err := retry(ctx, x, false, func() (string, error) { return x.Sonarr.Command(ctx, id) })
		if err != nil {
			return err
		}
		if status != "queued" && status != "started" {
			return nil
		}
	}
	return nil
}

func (x *run) eligibleKey(key string) bool {
	t, ok := x.targets[key]
	return x.sc.series != nil || x.burst[key] || !ok || t.Eligible(x.start)
}

func (x *run) attempt(ctx context.Context, s client.Series, season int) error {
	key := seasonTargetKey(s.ID, season)
	if x.dry || x.attempted[key] {
		return nil
	}
	x.attempted[key] = true
	var prev *db.SweepTarget
	if t, ok := x.targets[key]; ok {
		prev = &t
	}
	return x.DB.UpsertSweepTarget(ctx, attemptTarget(prev, key, s, season, x.seasonMiss[s.ID][season], x.start, x.s))
}

func (x *run) dropResolved(ctx context.Context, series []client.Series) error {
	if x.dry {
		return nil
	}
	rows := map[int]bool{}
	for _, t := range x.targets {
		rows[t.SeriesID] = true
	}
	live := map[int]bool{}
	for _, s := range series {
		live[s.ID] = true
		if _, seen := x.seasonMiss[s.ID]; rows[s.ID] && !seen {
			if _, err := x.missing(ctx, s); err != nil {
				return err
			}
		}
	}
	var drop []string
	for key, t := range x.targets {
		if x.sc.series != nil && t.SeriesID != x.sc.series.ID {
			continue
		}
		counts, seen := x.seasonMiss[t.SeriesID]
		if !x.attempted[key] && (!live[t.SeriesID] || seen && counts[t.Season] == 0) {
			drop = append(drop, key)
		}
	}
	return x.DB.DeleteSweepTargets(ctx, drop)
}

func (x *run) cleanup(ctx context.Context) error {
	if len(x.imported) == 0 {
		return nil
	}
	x.report("leftover cleanup", "")
	queue, err := retry(ctx, x, false, func() ([]client.QueueDetail, error) { return x.Sonarr.QueueDetails(ctx) })
	if err != nil {
		return err
	}
	for _, dlID := range x.imported {
		var recs []client.QueueDetail
		for _, q := range queue {
			if strings.EqualFold(q.DownloadID, dlID) {
				recs = append(recs, q)
			}
		}
		if len(recs) == 0 || slices.ContainsFunc(recs, func(q client.QueueDetail) bool { return !IsLeftover(q) }) {
			continue
		}
		if err = x.guard(ctx); err != nil {
			return err
		}
		err = x.Sonarr.RemoveQueueItem(ctx, recs[0].ID, false, false, false)
		if err != nil && !errors.Is(err, client.ErrNotFound) {
			if ctx.Err() != nil {
				return err
			}
			x.logger().WarnContext(ctx, "sweep leftover cleanup failed", "download", dlID, "err", err)
		}
	}
	return nil
}

func (x *run) attempts(
	ctx context.Context,
	base db.SweepItem,
	cands []client.Release,
	maxTries int,
) (client.Release, bool, error) {
	tries := 0
	for _, rel := range cands {
		if tries == maxTries {
			break
		}
		key := NormTitle(rel.Title)
		if x.tried[key] || x.refused[key] {
			continue
		}
		x.tried[key] = true
		item := base
		if tries > 0 {
			item.LookupResults, item.LookupMS = nil, nil
		}
		tries++
		handled, err := x.grab(ctx, item, rel)
		if err != nil || handled {
			return rel, handled, err
		}
	}
	if tries > 0 {
		return client.Release{}, false, nil
	}
	base.Result = sweepstate.NoPack
	x.c.NoPack++
	return client.Release{}, false, x.addItem(context.WithoutCancel(ctx), &base)
}

func (x *run) grab(ctx context.Context, item db.SweepItem, rel client.Release) (bool, error) {
	if x.c.Grabs >= x.s.MaxGrabs {
		return false, errCapReached
	}
	item.ReleaseTitle, item.Indexer = rel.Title, rel.Indexer
	if x.dry {
		x.c.Grabs++
		item.Result = sweepstate.WouldGrab
		return true, x.addItem(ctx, &item)
	}
	if !x.lastGrab.IsZero() {
		if wait := grabGap - x.Now().Sub(x.lastGrab); wait > 0 {
			if err := x.Sleep(ctx, wait); err != nil {
				return false, x.keepLookup(ctx, item, err)
			}
		}
	}
	if err := x.guard(ctx); err != nil {
		return false, x.keepLookup(ctx, item, err)
	}
	item.Result = sweepstate.Grabbing
	if err := x.addItem(ctx, &item); err != nil {
		return false, x.keepLookup(ctx, item, err)
	}
	x.c.Grabs++
	x.lastGrab = x.Now()
	since := x.lastGrab.Add(-historySkew)
	dlID := ""
	if perr := x.Sonarr.GrabRelease(ctx, rel.GUID, rel.IndexerID); perr != nil {
		if err := x.Sleep(ctx, postCheckDelay); err != nil {
			return false, err
		}
		hist, err := retry(ctx, x, false, func() ([]client.HistoryRecord, error) {
			return x.Sonarr.HistorySince(ctx, since)
		})
		if err != nil {
			return false, err
		}
		if dlID = GrabbedDownloadID(hist, rel.Title); dlID == "" {
			return false, x.refuse(ctx, item.ID, rel, perr)
		}
	}
	delete(x.episodes, item.SeriesID)
	result, dlID, err := x.wait(ctx, rel.Title, dlID, since)
	if err != nil {
		return false, err
	}
	x.countGrab(result, dlID)
	return result == sweepstate.Imported || result == sweepstate.Downloading,
		x.DB.UpdateSweepItem(ctx, item.ID, sweepstate.Grabbing, result, dlID)
}

func (x *run) wait(ctx context.Context, title, dlID string, since time.Time) (sweepstate.ItemResult, string, error) {
	for deadline := x.Now().Add(grabWait); x.Now().Before(deadline); {
		if err := x.pause(ctx, grabPoll); err != nil {
			return sweepstate.ItemNone, dlID, err
		}
		hist, err := retry(ctx, x, false, func() ([]client.HistoryRecord, error) {
			return x.Sonarr.HistorySince(ctx, since)
		})
		if err != nil {
			return sweepstate.ItemNone, dlID, err
		}
		if dlID == "" {
			if dlID = GrabbedDownloadID(hist, title); dlID == "" {
				continue
			}
		}
		queue, err := retry(ctx, x, false, func() ([]client.QueueDetail, error) { return x.Sonarr.QueueDetails(ctx) })
		if err != nil {
			return sweepstate.ItemNone, dlID, err
		}
		outcome := Outcome(hist, dlID)
		for _, q := range queue {
			if strings.EqualFold(q.DownloadID, dlID) && IsArchive(q) {
				return sweepstate.Archive, dlID, x.dropArchive(ctx, q.ID, outcome == sweepstate.Imported)
			}
		}
		if outcome != sweepstate.ItemNone {
			return outcome, dlID, nil
		}
	}
	return sweepstate.Downloading, dlID, nil
}

func (x *run) dropArchive(ctx context.Context, queueID int, imported bool) error {
	if err := x.guard(ctx); err != nil {
		return err
	}
	err := x.Sonarr.RemoveQueueItem(ctx, queueID, !imported, true, true)
	if errors.Is(err, client.ErrNotFound) {
		return nil
	}
	return err
}

func refusalCodeOf(perr error) sweepstate.RefusalCode {
	if se, ok := errors.AsType[*client.HTTPStatusError](perr); ok {
		switch se.Code {
		case client.CodeTorrentBlocked:
			return sweepstate.TorrentBlocked
		case client.CodeProviderError:
			return sweepstate.ProviderError
		}
	}
	return sweepstate.OtherRefusal
}

func (x *run) refuse(ctx context.Context, itemID int64, rel client.Release, perr error) error {
	reason := perr.Error()
	if se, ok := errors.AsType[*client.HTTPStatusError](perr); ok {
		reason = fmt.Sprintf("%d %s", se.Status, se.Body)
		if se.Code != "" {
			reason += " code=" + se.Code
		}
	}
	key := NormTitle(rel.Title)
	x.refused[key] = true
	x.c.Refused++
	err := x.DB.AddSweepRefused(ctx, &db.SweepRefused{
		TitleKey:     key,
		ReleaseTitle: rel.Title,
		Indexer:      rel.Indexer,
		RefusedAt:    x.Now(),
		Reason:       reason,
		Code:         refusalCodeOf(perr),
	})
	if err != nil {
		return err
	}
	return x.DB.UpdateSweepItem(ctx, itemID, sweepstate.Grabbing, sweepstate.ItemRefused, "")
}

func (x *run) guard(ctx context.Context) error {
	paused, err := x.DB.IsAutonomousPaused(ctx)
	if err != nil {
		return err
	}
	if paused {
		return ErrPaused
	}
	cfg, err := retry(ctx, x, false, func() (client.DownloadClientConfig, error) {
		return x.Sonarr.DownloadClientConfig(ctx)
	})
	if err != nil {
		return err
	}
	if cfg.AutoRedownloadFailed && cfg.AutoRedownloadFailedFromInteractiveSearch {
		return errRedownload
	}
	return nil
}

func (x *run) addItem(ctx context.Context, it *db.SweepItem) error {
	ev := sweepstate.ItemEvent{
		Kind: sweepstate.EvInserted, To: it.Result, Dry: x.dry, ReleaseTitle: it.ReleaseTitle, Episodes: it.Episodes,
	}
	if _, err := sweepstate.NextItem(sweepstate.ItemSnap{}, ev); err != nil {
		return fmt.Errorf("sweep item %s: %w", it.Target, err)
	}
	it.At = x.Now()
	return x.DB.AddSweepItem(ctx, it)
}

func (x *run) report(phase, current string) {
	x.mu.Lock()
	x.progress = &Progress{RunID: x.id, Phase: phase, Current: current, Dry: x.dry, Started: x.start, Counts: x.c}
	x.mu.Unlock()
	if now := x.Now(); x.Refresh != nil && now.Sub(x.refreshed) >= liveRefresh {
		x.refreshed = now
		x.Refresh(card.SweepSubject(x.id))
	}
}

func (r *Runner) notifyStart(ctx context.Context, c card.Card) bool {
	if r.Notify == nil {
		return false
	}
	err := r.Notify(ctx, c)
	if err != nil && !errors.Is(err, card.ErrUntracked) {
		r.logger().WarnContext(ctx, "sweep start DM failed", "subject", c.Subject, "err", err)
	}
	return err == nil
}

func (r *Runner) logger() *slog.Logger {
	if r.Log == nil {
		return slog.Default()
	}
	return r.Log
}

func seasonTargetKey(seriesID, season int) string {
	return fmt.Sprintf("s:%d:%d", seriesID, season)
}

func episodeTargetKey(episodeID int) string {
	return fmt.Sprintf("e:%d", episodeID)
}

func seasonCounts(eps []client.Episode) map[int]int {
	out := map[int]int{}
	for _, e := range eps {
		out[e.SeasonNumber]++
	}
	return out
}

func byAbsolute(a, b client.Episode) int {
	return a.AbsoluteEpisodeNumber - b.AbsoluteEpisodeNumber
}

func numbers(eps []client.Episode, absolute bool) string {
	nums := make([]string, 0, len(eps))
	for _, e := range eps {
		n := e.EpisodeNumber
		if absolute {
			n = e.AbsoluteEpisodeNumber
		}
		nums = append(nums, strconv.Itoa(n))
	}
	return strings.Join(nums, ",")
}

func retry[T any](ctx context.Context, x *run, release bool, f func() (T, error)) (T, error) {
	deadline := x.Now().Add(getRetryFor)
	wait := getRetryFirst
	for {
		v, err := f()
		remaining := deadline.Sub(x.Now())
		if err == nil || ctx.Err() != nil || !retryable(err, release) || remaining <= 0 {
			return v, err
		}
		sleep := min(wait, remaining)
		x.logger().WarnContext(ctx, "sweep sonarr call failed, retrying", "wait", sleep, "err", err)
		if serr := x.Sleep(ctx, sleep); serr != nil {
			return v, err
		}
		wait = min(wait+wait, getRetryCap)
	}
}

func retryable(err error, release bool) bool {
	if se, ok := errors.AsType[*client.HTTPStatusError](err); ok {
		if release {
			return se.Status == http.StatusBadGateway || se.Status == http.StatusServiceUnavailable
		}
		return se.Status >= http.StatusInternalServerError
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var ne net.Error
	return !release && errors.As(err, &ne) && ne.Timeout()
}

func (x *run) countGrab(result sweepstate.ItemResult, dlID string) {
	if result == sweepstate.Imported {
		x.c.Imported++
		x.imported = append(x.imported, dlID)
	}
	if result == sweepstate.ItemFailed {
		x.c.Failed++
	}
	if result == sweepstate.Downloading {
		x.c.Downloading++
	}
}

func (x *run) pause(ctx context.Context, d time.Duration) error {
	if x.wake == nil {
		return x.Sleep(ctx, d)
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-x.wake:
			cancel()
		case <-sctx.Done():
		}
	}()
	if err := x.Sleep(sctx, d); err != nil && ctx.Err() != nil {
		return err
	}
	return nil
}
