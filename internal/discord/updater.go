package discord

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/journal"
)

const (
	cardKeep              = 14 * 24 * time.Hour
	pruneEvery            = 24 * time.Hour
	resyncEvery           = 10 * time.Second
	cardRetryFirstDefault = 10 * time.Second
	cardRetryCapDefault   = 30 * time.Minute
	channelPaceWindow     = 2 * time.Minute
	channelPaceGap        = 1500 * time.Millisecond
	channelPaceMaxGap     = 15 * time.Second
	channelPaceSlack      = 250 * time.Millisecond
	channelPaceSlackRatio = 4
	channelEditGap        = 1100 * time.Millisecond
	prefixSuffix          = ":"

	kindReporterFeedback journal.Kind = "reporter_feedback"

	detailsTooLong = "Details too long for Discord; review them on the dashboard"
)

type channelRateState struct {
	until     time.Time
	paceUntil time.Time
	paceGap   time.Duration
}

type cardTrigger uint8

const (
	triggerMark cardTrigger = iota + 1
	triggerRetryDue
	triggerPress
)

type refreshOutcome uint8

const (
	refreshShown refreshOutcome = iota
	refreshHeld
	refreshMissing
	refreshUndecodable
	refreshAllGone
	refreshFailed
	refreshRateDeferred
)

type cardRetryState struct {
	failures  int
	nextRetry time.Time
	rateUntil time.Time
	queued    time.Time
}

func (e cardRetryState) shouldDefer(trig cardTrigger, now time.Time) bool {
	switch trig {
	case triggerMark:
		return true
	case triggerPress:
		return now.Before(e.rateUntil)
	case triggerRetryDue:
		return now.Before(e.nextRetry)
	}
	return false
}

func cardBackoff(n int, first, ceiling time.Duration) time.Duration {
	if first <= 0 {
		first = cardRetryFirstDefault
	}
	if ceiling <= 0 {
		ceiling = cardRetryCapDefault
	}
	d := first
	for i := 1; i < n && d < ceiling; i++ {
		d += d
	}
	return min(d, ceiling)
}

type cardState struct {
	pending  map[string]bool
	pressed  map[string]bool
	overlays map[string]overlay
	store    *db.DB
	warned   map[string]bool
}

// Refresh queues a re-render of every message tracking subjectOrPrefix (a prefix ends in ":").
func (b *Bot) Refresh(subjectOrPrefix string) {
	b.mu.Lock()
	b.cards.pending[subjectOrPrefix] = true
	b.mu.Unlock()
	b.wakeCards()
}

func (b *Bot) setOverlay(messageID string, ov overlay) {
	if len(ov.Confirm) > 0 {
		ov.ExpiresAt = b.now().Add(b.confirmFor)
	}
	b.mu.Lock()
	if ov.Line == "" && len(ov.Confirm) == 0 {
		delete(b.cards.overlays, messageID)
	} else {
		b.cards.overlays[messageID] = ov
	}
	b.cards.pressed[messageID] = true
	b.mu.Unlock()
	b.wakeCards()
}

func (b *Bot) OnDropped(f func() bool) { b.dropped = f }

func (b *Bot) wakeCards() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// StartCards starts the updater that keeps tracked owner cards current.
func (b *Bot) StartCards(
	ctx context.Context, d *db.DB, events <-chan *db.Event,
	handlers map[string]card.Handler, renderers map[string]card.Renderer,
) {
	b.mu.Lock()
	b.cards.store = d
	b.handlers, b.procCtx = handlers, ctx
	b.mu.Unlock()
	b.renderers = renderers
	ctx, b.stopCards = context.WithCancel(ctx)
	go b.cardLoop(ctx, d, events)
}

func (b *Bot) cardStore() *db.DB {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cards.store
}

func (b *Bot) cardLoop(ctx context.Context, d *db.DB, events <-chan *db.Event) {
	defer close(b.cardsDone)
	msgs := map[string]cardRetryState{}
	chRate := map[string]channelRateState{}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	b.cardPass(ctx, d, msgs, chRate, b.startupTriggers(ctx, d), timer)
	prune := time.NewTicker(pruneEvery)
	defer prune.Stop()
	resync := time.NewTicker(b.resyncEvery)
	defer resync.Stop()
	var last int64
	for {
		trig := map[string]cardTrigger{}
		select {
		case <-resync.C:
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			last = b.onEvent(ev, last)
		case <-b.wake:
		case <-timer.C:
			if b.onTimer != nil {
				b.onTimer()
			}
		case <-prune.C:
			for _, id := range b.prune(ctx, d) {
				delete(msgs, id)
			}
		}
		if ctx.Err() != nil {
			return
		}
		if b.dropped != nil && b.dropped() {
			b.Refresh(card.IncidentSubject(""))
		}
		b.collect(ctx, d, trig)
		b.cardPass(ctx, d, msgs, chRate, trig, timer)
	}
}

func (b *Bot) startupTriggers(ctx context.Context, d *db.DB) map[string]cardTrigger {
	b.prune(ctx, d)
	trig := map[string]cardTrigger{}
	b.collect(ctx, d, trig)
	rows, err := d.ListDiscordCards(ctx, "")
	if err != nil {
		b.log.WarnContext(ctx, "discord cards: startup refresh", "error", err)
		return trig
	}
	for _, id := range messageIDs(rows) {
		addTrigger(trig, id, triggerMark)
	}
	return trig
}

func addTrigger(trig map[string]cardTrigger, id string, t cardTrigger) {
	if t > trig[id] {
		trig[id] = t
	}
}

func (b *Bot) collect(ctx context.Context, d *db.DB, trig map[string]cardTrigger) {
	marks, pressed := b.takePending(ctx, d)
	for _, id := range marks {
		addTrigger(trig, id, triggerMark)
	}
	for _, id := range pressed {
		addTrigger(trig, id, triggerPress)
	}
}

func (b *Bot) cardPass(
	ctx context.Context, d *db.DB, msgs map[string]cardRetryState, chRate map[string]channelRateState,
	trig map[string]cardTrigger, timer *time.Timer,
) {
	now := b.now()
	for ch, st := range chRate {
		if !st.until.After(now) && !st.paceUntil.After(now) {
			delete(chRate, ch)
		}
	}
	for id, entry := range msgs {
		if !entry.nextRetry.After(now) {
			addTrigger(trig, id, triggerRetryDue)
		}
	}
	for _, id := range b.expireConfirms(now) {
		addTrigger(trig, id, triggerMark)
	}
	for _, id := range longestWaitingFirst(trig, msgs) {
		if ctx.Err() != nil {
			break
		}
		b.cardStep(ctx, d, msgs, chRate, id, trig[id])
	}
	b.armTimer(msgs, timer)
	if b.onPass != nil {
		b.onPass()
	}
}

func longestWaitingFirst(trig map[string]cardTrigger, msgs map[string]cardRetryState) []string {
	ids := slices.Sorted(maps.Keys(trig))
	slices.SortStableFunc(ids, func(a, b string) int {
		qa, qb := msgs[a].queued, msgs[b].queued
		switch {
		case qa.IsZero() == qb.IsZero():
			return qa.Compare(qb)
		case qa.IsZero():
			return 1
		}
		return -1
	})
	return ids
}

func (b *Bot) armTimer(msgs map[string]cardRetryState, timer *time.Timer) {
	timer.Stop()
	next := b.nextConfirmExpiry()
	for _, entry := range msgs {
		if next.IsZero() || entry.nextRetry.Before(next) {
			next = entry.nextRetry
		}
	}
	if !next.IsZero() {
		timer.Reset(max(next.Sub(b.now()), 0))
	}
}

func (b *Bot) expireConfirms(now time.Time) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for id, ov := range b.cards.overlays {
		if b.dropExpiredLocked(id, ov, now) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (b *Bot) dropExpiredLocked(id string, ov overlay, now time.Time) bool {
	if len(ov.Confirm) == 0 || now.Before(ov.ExpiresAt) {
		return false
	}
	ov.Confirm, ov.ExpiresAt = nil, time.Time{}
	if ov.Line == "" {
		delete(b.cards.overlays, id)
	} else {
		b.cards.overlays[id] = ov
	}
	return true
}

func (b *Bot) nextConfirmExpiry() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	var next time.Time
	for _, ov := range b.cards.overlays {
		if len(ov.Confirm) > 0 && (next.IsZero() || ov.ExpiresAt.Before(next)) {
			next = ov.ExpiresAt
		}
	}
	return next
}

func (b *Bot) cardStep(
	ctx context.Context, d *db.DB, msgs map[string]cardRetryState, chRate map[string]channelRateState,
	id string, trig cardTrigger,
) {
	entry, failing := msgs[id]
	if failing && entry.shouldDefer(trig, b.now()) {
		return
	}
	res := b.refreshMessage(ctx, d, id, chRate)
	if res.outcome == refreshFailed && ctx.Err() != nil {
		return
	}
	b.recordCardResult(ctx, d, msgs, chRate, id, entry, res)
}

func (b *Bot) recordCardResult(
	ctx context.Context, d *db.DB, msgs map[string]cardRetryState, chRate map[string]channelRateState,
	id string, prev cardRetryState, res attemptResult,
) {
	prevFailures, queued := prev.failures, prev.queued
	if queued.IsZero() {
		queued = b.now()
	}
	switch res.outcome {
	case refreshShown, refreshHeld:
		delete(msgs, id)
		if prevFailures > 0 {
			b.log.InfoContext(ctx, "discord card edit recovered", "message", id, "failures", prevFailures)
		}
	case refreshMissing, refreshAllGone:
		delete(msgs, id)
		b.forget(id)
	case refreshUndecodable:
		if err := d.DeleteDiscordMessage(ctx, id); err != nil {
			b.log.WarnContext(ctx, "discord cards: drop undecodable message", "message", id, "error", err)
		}
		b.log.WarnContext(ctx, "discord card undecodable, dropped", "message", id, "error", res.err)
		delete(msgs, id)
		b.forget(id)
	case refreshRateDeferred:
		msgs[id] = cardRetryState{
			failures: prevFailures, nextRetry: res.retryAt, rateUntil: res.retryAt, queued: queued,
		}
	case refreshFailed:
		now := b.now()
		failures := prevFailures + 1
		retryAfter := rateLimitRetryAfter(res.err)
		wait := max(cardBackoff(failures, b.cardRetryFirst, b.cardRetryCap), retryAfter)
		next := cardRetryState{failures: failures, nextRetry: now.Add(wait), queued: queued}
		if retryAfter > 0 {
			next.rateUntil = now.Add(retryAfter)
			b.recordChannelRateLimit(chRate, res.channelID, now, retryAfter)
		}
		msgs[id] = next
		if failures == 1 {
			b.log.WarnContext(ctx, "discord card edit failed", "message", id, "error", res.err)
		} else {
			b.log.InfoContext(ctx, "discord card edit failed", "message", id, "failures", failures, "error", res.err)
		}
	}
}

func (b *Bot) recordChannelRateLimit(
	chRate map[string]channelRateState, channelID string, now time.Time, retryAfter time.Duration,
) {
	if channelID == "" {
		return
	}
	until := now.Add(retryAfter)
	st := chRate[channelID]
	if until.After(st.until) {
		st.until = until
	}
	st.paceUntil = now.Add(channelPaceWindow)
	slack := min(channelPaceSlack, retryAfter/channelPaceSlackRatio)
	gap := min(max(b.cardPaceGap, retryAfter+slack), channelPaceMaxGap)
	if gap > st.paceGap {
		st.paceGap = gap
	}
	chRate[channelID] = st
}

const rateLimitUnknownFallback = 5 * time.Second

func rateLimitRetryAfter(err error) time.Duration {
	if limited, ok := errors.AsType[*discordgo.RateLimitError](err); ok &&
		limited.RateLimit != nil && limited.TooManyRequests != nil {
		return cmp.Or(max(limited.RetryAfter, 0), rateLimitUnknownFallback)
	}
	if rest, ok := errors.AsType[*discordgo.RESTError](err); ok &&
		rest.Response != nil && rest.Response.StatusCode == http.StatusTooManyRequests {
		return cmp.Or(parseRetryAfterREST(rest), time.Second)
	}
	return 0
}

func parseRetryAfterREST(rest *discordgo.RESTError) time.Duration {
	var body struct {
		RetryAfter float64 `json:"retry_after"`
	}
	if json.Unmarshal(rest.ResponseBody, &body) != nil {
		body.RetryAfter = 0
	}
	longest := body.RetryAfter
	for _, name := range []string{"Retry-After", "X-RateLimit-Reset-After"} {
		if secs, err := strconv.ParseFloat(strings.TrimSpace(rest.Response.Header.Get(name)), 64); err == nil {
			longest = max(longest, secs)
		}
	}
	return max(time.Duration(longest*float64(time.Second)), 0)
}

func (b *Bot) onEvent(ev *db.Event, last int64) int64 {
	if last > 0 && ev.Seq > last+1 {
		b.Refresh(card.IncidentSubject(""))
	}
	if slices.Contains(
		[]journal.Kind{
			journal.KindStatusChanged, journal.KindDiagnosisCompleted, journal.KindRunFinished, kindReporterFeedback,
		},
		journal.Kind(ev.Kind),
	) {
		b.Refresh(card.IncidentSubject(ev.IncidentID))
	}
	return max(last, ev.Seq)
}

func (b *Bot) takePending(ctx context.Context, d *db.DB) ([]string, []string) {
	b.mu.Lock()
	subjects, pressed := b.cards.pending, slices.Collect(maps.Keys(b.cards.pressed))
	b.cards.pending, b.cards.pressed = map[string]bool{}, map[string]bool{}
	b.mu.Unlock()
	var ids []string
	for s := range subjects {
		var (
			rows []db.DiscordCard
			err  error
		)
		if strings.HasSuffix(s, prefixSuffix) {
			rows, err = d.ListDiscordCards(ctx, s)
		} else {
			rows, err = d.ListDiscordSubject(ctx, s)
		}
		if err != nil {
			b.log.WarnContext(ctx, "discord cards: list", "subject", s, "error", err)
			continue
		}
		ids = append(ids, messageIDs(rows)...)
	}
	return ids, pressed
}

func messageIDs(rows []db.DiscordCard) []string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.MessageID)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

type attemptResult struct {
	outcome   refreshOutcome
	err       error
	channelID string
	retryAt   time.Time
}

type subjectPlan struct {
	row   db.DiscordCard
	gone  bool
	held  bool
	shown *card.Update
	store json.RawMessage
}

func (b *Bot) refreshMessage(
	ctx context.Context, d *db.DB, id string, chRate map[string]channelRateState,
) attemptResult {
	rows, c, res, ok := b.loadMessage(ctx, d, id)
	if !ok {
		return res
	}
	plans := b.classify(ctx, d, c, rows)
	if allGone(plans) {
		if err := d.DeleteDiscordMessage(ctx, id); err != nil {
			b.log.WarnContext(ctx, "discord cards: drop gone message", "message", id, "error", err)
		}
		b.forget(id)
		return attemptResult{outcome: refreshAllGone}
	}
	if slices.ContainsFunc(plans, func(p subjectPlan) bool { return p.held }) {
		return attemptResult{outcome: refreshHeld}
	}
	comps, hash, err := b.renderPlans(id, c, plans)
	if err != nil {
		return attemptResult{outcome: refreshFailed, err: err}
	}
	return b.sendAndStore(ctx, d, rows[0], hash, comps, storedUpdates(plans), chRate)
}

func (b *Bot) loadMessage(
	ctx context.Context, d *db.DB, id string,
) ([]db.DiscordCard, card.Card, attemptResult, bool) {
	var c card.Card
	rows, err := d.ListDiscordMessage(ctx, id)
	if err != nil {
		if ctx.Err() == nil {
			b.log.WarnContext(ctx, "discord cards: load message", "message", id, "error", err)
		}
		return nil, c, attemptResult{outcome: refreshFailed, err: err}, false
	}
	if len(rows) == 0 {
		b.forget(id)
		return nil, c, attemptResult{outcome: refreshMissing}, false
	}
	if err = json.Unmarshal(rows[0].Card, &c); err != nil {
		return nil, c, attemptResult{outcome: refreshUndecodable, err: err}, false
	}
	return rows, c, attemptResult{}, true
}

func (b *Bot) classify(ctx context.Context, d *db.DB, c card.Card, rows []db.DiscordCard) []subjectPlan {
	asSent, _ := renderHash(render(c, nil, overlay{}, b.publicURL))
	plans := make([]subjectPlan, 0, len(rows))
	for _, r := range rows {
		plans = append(plans, b.planSubject(ctx, d, c, r, asSent))
	}
	return plans
}

func (b *Bot) planSubject(ctx context.Context, d *db.DB, c card.Card, r db.DiscordCard, asSent string) subjectPlan {
	last, known := b.decodeLast(ctx, r)
	p := subjectPlan{row: r, shown: sentVerbs(c, r.Subject, last)}
	if r.State == db.CardGone {
		p.gone = true
		return p
	}
	res := b.renderSubject(ctx, r.Subject)
	switch res.Outcome {
	case card.Render:
		kept := keepSentVerbs(c, r.Subject, res.Update)
		p.shown = &kept
		if j, err := json.Marshal(res.Update); err == nil && string(j) != string(r.LastUpdate) {
			p.store = j
		}
	case card.Gone:
		p.gone = true
		if err := d.MarkDiscordSubjectsGone(ctx, r.MessageID, []string{r.Subject}); err != nil && ctx.Err() == nil {
			b.log.WarnContext(ctx, "discord cards: mark gone", "subject", r.Subject, "error", err)
		}
	case card.NotYet:
		switch {
		case known:
		case r.Hash == asSent:
			p.store = json.RawMessage("null")
		default:
			p.held = true
		}
	}
	return p
}

func (b *Bot) decodeLast(ctx context.Context, r db.DiscordCard) (*card.Update, bool) {
	if !r.LastKnown {
		return nil, false
	}
	if bytes.Equal(bytes.TrimSpace(r.LastUpdate), []byte("null")) {
		return nil, true
	}
	var u card.Update
	if err := json.Unmarshal(r.LastUpdate, &u); err != nil {
		if !b.cards.warned[r.MessageID] {
			b.cards.warned[r.MessageID] = true
			b.log.WarnContext(ctx, "discord cards: last_update undecodable", "message", r.MessageID,
				"subject", r.Subject, "error", err)
		}
		return nil, false
	}
	return &u, true
}

func sentVerbs(c card.Card, subject string, last *card.Update) *card.Update {
	if last == nil {
		return nil
	}
	kept := keepSentVerbs(c, subject, *last)
	return &kept
}

func allGone(plans []subjectPlan) bool {
	return !slices.ContainsFunc(plans, func(p subjectPlan) bool { return !p.gone })
}

func storedUpdates(plans []subjectPlan) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, p := range plans {
		if p.store != nil {
			out[p.row.Subject] = p.store
		}
	}
	return out
}

func (b *Bot) renderPlans(id string, c card.Card, plans []subjectPlan) ([]discordgo.MessageComponent, string, error) {
	ups := make(map[string]card.Update, len(plans))
	for _, p := range plans {
		if p.shown != nil {
			ups[p.row.Subject] = *p.shown
		}
	}
	ov := b.pinOverlay(id, ups)
	comps := render(c, ups, ov, b.publicURL)
	if textLen(comps) > card.MaxText {
		ups, ov = withinTextLimit(ups, ov)
		comps = render(c, ups, ov, b.publicURL)
	}
	hash, err := renderHash(comps)
	return comps, hash, err
}

func (b *Bot) sendAndStore(
	ctx context.Context, d *db.DB, first db.DiscordCard, hash string, comps []discordgo.MessageComponent,
	updates map[string]json.RawMessage, chRate map[string]channelRateState,
) attemptResult {
	id := first.MessageID
	if hash != first.Hash {
		if res, stop := b.editCardMessage(ctx, d, first, comps, chRate); stop {
			return res
		}
	} else if len(updates) == 0 {
		return attemptResult{outcome: refreshShown}
	}
	if err := d.SetDiscordMessageRendered(ctx, id, hash, updates); err != nil && ctx.Err() == nil {
		b.log.WarnContext(ctx, "discord cards: store render", "message", id, "error", err)
	}
	return attemptResult{outcome: refreshShown}
}

func (b *Bot) editCardMessage(
	ctx context.Context, d *db.DB, first db.DiscordCard, comps []discordgo.MessageComponent,
	chRate map[string]channelRateState,
) (attemptResult, bool) {
	id := first.MessageID
	now := b.now()
	if st, limited := chRate[first.ChannelID]; limited && now.Before(st.until) {
		return attemptResult{outcome: refreshRateDeferred, channelID: first.ChannelID, retryAt: st.until}, true
	}
	_, err := b.api.ChannelMessageEditComplex(
		&discordgo.MessageEdit{
			ID: id, Channel: first.ChannelID, Components: &comps, Flags: discordgo.MessageFlagsIsComponentsV2,
		},
		discordgo.WithContext(ctx), discordgo.WithRetryOnRatelimit(false),
	)
	b.paceChannel(chRate, first.ChannelID)
	var rest *discordgo.RESTError
	switch {
	case errors.As(err, &rest) && rest.Response != nil && rest.Response.StatusCode == http.StatusNotFound:
		if err = d.DeleteDiscordMessage(ctx, id); err != nil {
			b.log.WarnContext(ctx, "discord cards: drop deleted message", "message", id, "error", err)
		}
		b.forget(id)
		return attemptResult{outcome: refreshMissing}, true
	case err != nil:
		return attemptResult{outcome: refreshFailed, err: err, channelID: first.ChannelID}, true
	}
	return attemptResult{}, false
}

func (b *Bot) paceChannel(chRate map[string]channelRateState, channelID string) {
	now := b.now()
	st := chRate[channelID]
	gap := b.cardEditGap
	if now.Before(st.paceUntil) {
		gap = max(gap, st.paceGap)
	}
	if gap <= 0 {
		return
	}
	if until := now.Add(gap); until.After(st.until) {
		st.until = until
	}
	chRate[channelID] = st
}

func textLen(cs []discordgo.MessageComponent) int {
	n := 0
	for _, c := range cs {
		switch v := c.(type) {
		case discordgo.Container:
			n += textLen(v.Components)
		case discordgo.Section:
			n += textLen(v.Components)
		case discordgo.TextDisplay:
			n += utf8.RuneCountInString(v.Content)
		}
	}
	return n
}

func withinTextLimit(ups map[string]card.Update, ov overlay) (map[string]card.Update, overlay) {
	safe := func(bs []card.Button) []card.Button {
		return slices.DeleteFunc(slices.Clone(bs), func(bt card.Button) bool { return bt.Style == card.Danger })
	}
	out := make(map[string]card.Update, len(ups))
	for subject, up := range ups {
		if len(up.Sections) > 0 {
			up.Sections = []card.Field{{Name: "Details", Value: detailsTooLong}}
		}
		up.Buttons = safe(up.Buttons)
		out[subject] = up
	}
	ov.Confirm = safe(ov.Confirm)
	return out, ov
}

func (b *Bot) renderSubject(ctx context.Context, subject string) card.Rendering {
	r, ok := b.renderers[card.Kind(subject)]
	if !ok {
		return card.Rendering{}
	}
	res, err := r(ctx, subject)
	if err != nil {
		if ctx.Err() != nil {
			return card.Rendering{}
		}
		b.log.WarnContext(ctx, "discord cards: render", "subject", subject, "error", err)
		return card.Rendering{}
	}
	return res
}

func keepSentVerbs(c card.Card, subject string, up card.Update) card.Update {
	sent := c.Verbs
	if subject != c.Subject {
		sent = nil
		for _, it := range c.Items {
			if it.Subject == subject {
				sent = buttonVerbs(it.Buttons)
			}
		}
	}
	up.Buttons = slices.DeleteFunc(slices.Clone(up.Buttons), func(bt card.Button) bool {
		a, err := card.Decode(bt.ID)
		return err != nil || !slices.Contains(sent, a.Verb)
	})
	return up
}

func buttonVerbs(bs []card.Button) []string {
	var out []string
	for _, bt := range bs {
		if a, err := card.Decode(bt.ID); err == nil {
			out = append(out, a.Verb)
		}
	}
	return out
}

func (b *Bot) pinOverlay(id string, ups map[string]card.Update) overlay {
	h, err := json.Marshal(ups)
	if err != nil {
		return overlay{}
	}
	updateHash := card.Fingerprint(h)
	b.mu.Lock()
	defer b.mu.Unlock()
	if ov, ok := b.cards.overlays[id]; ok {
		b.dropExpiredLocked(id, ov, b.now())
	}
	ov, ok := b.cards.overlays[id]
	switch {
	case !ok:
		return overlay{}
	case ov.UpdateHash == "":
		ov.UpdateHash = updateHash
		b.cards.overlays[id] = ov
	case ov.UpdateHash != updateHash:
		delete(b.cards.overlays, id)
		return overlay{}
	}
	return ov
}

func (b *Bot) forget(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.cards.overlays, id)
}

func (b *Bot) prune(ctx context.Context, d *db.DB) []string {
	ids, err := d.PruneDiscordCards(ctx, time.Now().Add(-cardKeep))
	if err != nil {
		b.log.WarnContext(ctx, "discord cards: prune", "error", err)
		return nil
	}
	for _, id := range ids {
		b.forget(id)
	}
	return ids
}

func renderHash(comps []discordgo.MessageComponent) (string, error) {
	j, err := json.Marshal(comps)
	if err != nil {
		return "", fmt.Errorf("hash render: %w", err)
	}
	return card.Fingerprint(j), nil
}

func cardSubjects(c card.Card) []string {
	var out []string
	if c.Subject != "" {
		out = append(out, c.Subject)
	}
	for _, it := range c.Items {
		if it.Subject != "" {
			out = append(out, it.Subject)
		}
	}
	return out
}

func (b *Bot) record(ctx context.Context, d *db.DB, m *discordgo.Message, c card.Card, subjects []string) error {
	body, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode card: %w", err)
	}
	hash, err := renderHash(render(c, nil, overlay{}, b.publicURL))
	if err != nil {
		return err
	}
	now := time.Now()
	rows := make([]db.DiscordCard, 0, len(subjects))
	for _, s := range subjects {
		rows = append(rows, db.DiscordCard{
			Subject: s, ChannelID: m.ChannelID, MessageID: m.ID, Card: body, Hash: hash, SentAt: now,
		})
	}
	if err = d.InsertDiscordCards(ctx, rows); err != nil {
		return fmt.Errorf("record card: %w", err)
	}
	for _, s := range subjects {
		b.Refresh(s)
	}
	return nil
}
