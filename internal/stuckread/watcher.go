package stuckread

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

const (
	pollInterval           = time.Minute
	clearPolls             = 2
	staleAfter             = 3 * pollInterval
	mountCollapseThreshold = 3
)

type Source interface {
	StuckReads(ctx context.Context) (*mediaagentapi.StuckReadsResult, error)
}

type taskKey struct {
	pid, tid int
	start    uint64
}

type Watcher struct {
	src Source
	svc *incident.Service
	db  *db.DB
	log *slog.Logger
	now func() time.Time
	wg  sync.WaitGroup

	prev       map[taskKey]mediaagentapi.StuckReader
	firstStuck map[taskKey]time.Time
	warned     map[string]bool

	mu        sync.Mutex
	failing   bool
	lastGood  time.Time
	okPolls   int
	lastStuck map[string]int
}

func New(src Source, svc *incident.Service, database *db.DB, log *slog.Logger) *Watcher {
	return &Watcher{
		src: src, svc: svc, db: database, log: log, now: time.Now,
		prev:       map[taskKey]mediaagentapi.StuckReader{},
		firstStuck: map[taskKey]time.Time{},
		warned:     map[string]bool{},
		lastStuck:  map[string]int{},
	}
}

func (w *Watcher) Start(ctx context.Context) {
	w.wg.Go(func() {
		tick := time.NewTicker(pollInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				w.Poll(ctx)
			}
		}
	})
}

func (w *Watcher) Wait() { w.wg.Wait() }

func (w *Watcher) Clear(title string) incident.ReadState {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failing || w.okPolls < clearPolls || w.now().Sub(w.lastGood) > staleAfter {
		return incident.ReadUnknown
	}
	last := w.lastStuck[title]
	if !strings.HasSuffix(title, "]") {
		prefix := title + " ["
		for k, poll := range w.lastStuck {
			if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, "]") && poll > last {
				last = poll
			}
		}
	}
	if w.okPolls-last >= clearPolls {
		return incident.ReadClear
	}
	return incident.ReadStuck
}

func (w *Watcher) Poll(ctx context.Context) {
	res, err := w.src.StuckReads(ctx)
	if err != nil {
		w.mu.Lock()
		wasFailing := w.failing
		w.failing = true
		w.mu.Unlock()
		if !wasFailing {
			w.log.WarnContext(ctx, "stuck-read poll failing", "error", err)
		}
		return
	}
	now := w.now()
	stuck := w.track(res.Readers, now)
	stuckMounts := groupStuckMounts(stuck)
	w.recordClear(ctx, stuck, stuckMounts, now)

	timers, _ := incident.LoadTimers(ctx, w.db)
	limit := time.Duration(timers.StuckReadMinutes) * time.Minute
	warned := map[string]bool{}
	var pending []readyTitle
	for _, title := range slices.Sorted(maps.Keys(stuck)) {
		rs := stuck[title]
		if len(rs) >= timers.StuckReadTasks || w.oldest(rs, now) >= limit {
			if w.handleExistingOrDefer(ctx, title, warned) {
				pending = append(pending, readyTitle{title: title, readers: rs})
			}
		}
	}
	w.openPending(ctx, pending, now, warned)
	w.warned = warned
}

type readyTitle struct {
	title   string
	readers []mediaagentapi.StuckReader
}

func groupStuckMounts(stuck map[string][]mediaagentapi.StuckReader) map[string][]mediaagentapi.StuckReader {
	mounts := map[string][]mediaagentapi.StuckReader{}
	for _, rs := range stuck {
		for _, r := range rs {
			if m := Mount(r.Path); m != "" {
				mt := MountTitle(m)
				mounts[mt] = append(mounts[mt], r)
			}
		}
	}
	return mounts
}

func (w *Watcher) track(readers []mediaagentapi.StuckReader, now time.Time) map[string][]mediaagentapi.StuckReader {
	cur := make(map[taskKey]mediaagentapi.StuckReader, len(readers))
	stuck := map[string][]mediaagentapi.StuckReader{}
	for _, r := range readers {
		k := taskKey{r.PID, r.TID, r.Start}
		cur[k] = r
		if p, ok := w.prev[k]; ok && p.Switches == r.Switches {
			if _, seen := w.firstStuck[k]; !seen {
				w.firstStuck[k] = now
			}
			title := Title(r.Path)
			stuck[title] = append(stuck[title], r)
		} else {
			delete(w.firstStuck, k)
		}
	}
	for k := range w.firstStuck {
		if _, ok := cur[k]; !ok {
			delete(w.firstStuck, k)
		}
	}
	w.prev = cur
	return stuck
}

func (w *Watcher) recordClear(
	ctx context.Context,
	stuck map[string][]mediaagentapi.StuckReader,
	stuckMounts map[string][]mediaagentapi.StuckReader,
	now time.Time,
) {
	w.mu.Lock()
	if w.failing {
		w.failing = false
		w.log.InfoContext(ctx, "stuck-read poll recovered")
	}
	w.lastGood = now
	w.okPolls++
	var cleared []string
	for title, last := range w.lastStuck {
		_, stillTitle := stuck[title]
		_, stillMount := stuckMounts[title]
		still := stillTitle || stillMount
		if !still && last == w.okPolls-1 {
			w.log.InfoContext(ctx, "stuck read cleared", "title", title)
		}
		if w.okPolls-last >= clearPolls {
			delete(w.lastStuck, title)
			if !still {
				cleared = append(cleared, title)
			}
		}
	}
	for title := range stuck {
		w.lastStuck[title] = w.okPolls
	}
	for mt := range stuckMounts {
		w.lastStuck[mt] = w.okPolls
	}
	w.mu.Unlock()
	for _, title := range cleared {
		if err := w.svc.ArmStuckReadClear(ctx, title); err != nil {
			w.log.WarnContext(ctx, "arm stuck-read clear", "title", title, "error", err)
		}
	}
}

func (w *Watcher) oldest(rs []mediaagentapi.StuckReader, now time.Time) time.Duration {
	var age time.Duration
	for _, r := range rs {
		age = max(age, now.Sub(w.firstStuck[taskKey{r.PID, r.TID, r.Start}]))
	}
	return age
}

func (w *Watcher) handleExistingOrDefer(ctx context.Context, title string, warned map[string]bool) bool {
	inc, err := w.db.FindUnresolvedByTitle(ctx, title)
	switch {
	case errors.Is(err, db.ErrNotFound):
		return true
	case err != nil:
		w.log.WarnContext(ctx, "look up stuck-read incident", "title", title, "error", err)
		return false
	case inc.What != agent.WhatStuckRead:
		return !lifecycle.Meta(inc.Status).Active
	case inc.Status == db.StatusAgentFixed:
		w.retryFixed(ctx, inc, warned)
		return false
	default:
		return false
	}
}

func (w *Watcher) openPending(ctx context.Context, pending []readyTitle, now time.Time, warned map[string]bool) {
	byMount := map[string][]readyTitle{}
	var unmounted []readyTitle
	for _, item := range pending {
		m := ""
		if len(item.readers) > 0 {
			m = Mount(item.readers[0].Path)
		}
		if m == "" {
			unmounted = append(unmounted, item)
			continue
		}
		byMount[m] = append(byMount[m], item)
	}
	for _, item := range unmounted {
		w.open(ctx, item.title, item.readers, now)
	}
	for _, m := range slices.Sorted(maps.Keys(byMount)) {
		w.openMountGroup(ctx, m, byMount[m], now, warned)
	}
}

func (w *Watcher) openMountGroup(
	ctx context.Context, mount string, items []readyTitle, now time.Time, warned map[string]bool,
) {
	mt := MountTitle(mount)
	inc, err := w.db.FindUnresolvedByTitle(ctx, mt)
	switch {
	case err == nil && inc.What == agent.WhatStuckRead:
		if inc.Status == db.StatusAgentFixed {
			w.retryFixed(ctx, inc, warned)
		}
		return
	case err != nil && !errors.Is(err, db.ErrNotFound):
		w.log.WarnContext(ctx, "look up mount stuck-read incident", "title", mt, "error", err)
		return
	}
	if len(items) < mountCollapseThreshold {
		for _, item := range items {
			w.open(ctx, item.title, item.readers, now)
		}
		return
	}
	var titles []string
	var allReaders []mediaagentapi.StuckReader
	for _, item := range items {
		titles = append(titles, item.title)
		allReaders = append(allReaders, item.readers...)
	}
	details := fmt.Sprintf("Mount-wide stuck reads across %d titles (%s):\n%s",
		len(titles), strings.Join(titles, ", "), w.details(allReaders, now))
	w.openWithDetails(ctx, mt, details)
}

func (w *Watcher) open(ctx context.Context, title string, rs []mediaagentapi.StuckReader, now time.Time) {
	w.openWithDetails(ctx, title, w.details(rs, now))
}

func (w *Watcher) openWithDetails(ctx context.Context, title, details string) {
	_, err := w.svc.Handle(ctx, &incident.Report{
		Source: "mendarr-agent", ReportedBy: "mendarr-agent", What: agent.WhatStuckRead,
		Title: title, Details: details,
	})
	if err != nil {
		w.log.WarnContext(ctx, "open stuck-read incident", "title", title, "error", err)
	}
}

func (w *Watcher) retryFixed(ctx context.Context, inc *db.Incident, warned map[string]bool) {
	if inc.StuckReadReran {
		warned[inc.ID] = true
		if !w.warned[inc.ID] {
			w.log.WarnContext(ctx, "stuck read again after a rerun", "incident", inc.ID, "title", inc.Title)
		}
		return
	}
	open, err := w.db.CountOpenIncidents(ctx)
	if err != nil {
		w.log.WarnContext(ctx, "count open incidents", "error", err)
		return
	}
	if open >= incident.SystematicIncidentThreshold {
		return
	}
	if err = w.svc.SystemRerun(ctx, inc.ID, inc.Generation); errors.Is(err, card.ErrRestarting) {
		w.log.InfoContext(ctx, "rerun stuck-read incident refused, shutting down", "incident", inc.ID, "error", err)
		return
	}
	if err != nil {
		w.log.WarnContext(ctx, "rerun stuck-read incident", "incident", inc.ID, "error", err)
		return
	}
}

func (w *Watcher) details(rs []mediaagentapi.StuckReader, now time.Time) string {
	var b strings.Builder
	for _, r := range rs {
		age := now.Sub(w.firstStuck[taskKey{r.PID, r.TID, r.Start}]).Round(time.Second)
		fmt.Fprintf(&b, "%s: %s pid=%d tid=%d stuck %s via %s\n", r.Path, r.Comm, r.PID, r.TID, age, r.Via)
	}
	return b.String()
}
