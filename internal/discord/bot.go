package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident"
)

const (
	connectRetryFirst = 5 * time.Second
	connectRetryCap   = 5 * time.Minute
	connectLogEvery   = time.Hour
	connErrUnknown    = "open failed"

	whatLoginFailed = "login_failed"
	whatOther       = "other"
	msgNeedsTitle   = "Please add the movie or show title and send /report again."
)

type ConnState string

const (
	ConnIdle         ConnState = "idle"
	ConnConnecting   ConnState = "connecting"
	ConnBackoff      ConnState = "backoff"
	ConnConnected    ConnState = "connected"
	ConnReconnecting ConnState = "reconnecting"
	ConnClosed       ConnState = "closed"
)

type Conn struct {
	State     ConnState
	Attempt   int
	Since     time.Time
	DownSince time.Time
	RetryAt   time.Time
	Err       string
}

// Bot wraps discordgo and registers the /report slash command.
type Bot struct {
	session   *discordgo.Session
	api       sender
	guildID   string
	ownerID   string
	publicURL string
	svc       *incident.Service
	log       *slog.Logger

	connect    func() error
	retryFirst time.Duration
	retryCap   time.Duration
	cancel     context.CancelFunc

	mu        sync.Mutex
	cards     cardState
	wake      chan struct{}
	renderers map[string]card.Renderer
	handlers  map[string]card.Handler
	procCtx   context.Context
	inFlight  map[string]bool
	closed    bool
	closing   bool
	active    int
	drained   chan struct{}
	now       func() time.Time
	stopCards context.CancelFunc
	cardsDone chan struct{}
	closeConn func() error

	cardRetryFirst time.Duration
	cardRetryCap   time.Duration
	cardPaceGap    time.Duration
	cardEditGap    time.Duration
	confirmFor     time.Duration
	onPass         func()
	onTimer        func()
	onConnected    func(context.Context)
	dropped        func() bool
	resyncEvery    time.Duration
	conn           Conn
}

// New creates a Bot from a Discord bot token.
func New(token, guildID, ownerID, publicURL string, log *slog.Logger) (*Bot, error) {
	sess, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, fmt.Errorf("discordgo: %w", err)
	}
	b := &Bot{
		session:    sess,
		api:        sess,
		guildID:    guildID,
		ownerID:    ownerID,
		publicURL:  publicURL,
		log:        log,
		retryFirst: connectRetryFirst,
		retryCap:   connectRetryCap,
		cards: cardState{
			pending: map[string]bool{}, pressed: map[string]bool{}, overlays: map[string]overlay{},
			warned: map[string]bool{},
		},
		wake:      make(chan struct{}, 1),
		inFlight:  map[string]bool{},
		now:       time.Now,
		cardsDone: make(chan struct{}),

		cardRetryFirst: cardRetryFirstDefault,
		cardRetryCap:   cardRetryCapDefault,
		cardPaceGap:    channelPaceGap,
		cardEditGap:    channelEditGap,
		confirmFor:     confirmWindow,
		resyncEvery:    resyncEvery,
		conn:           Conn{State: ConnIdle},
	}
	b.connect = b.openAndRegister
	b.closeConn = sess.Close
	sess.AddHandler(b.onInteraction)
	sess.AddHandler(b.onConnect)
	sess.AddHandler(b.onDisconnect)
	return b, nil
}

func (b *Bot) Conn() Conn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn
}

func (b *Bot) IsConnected() bool {
	return b.Conn().State == ConnConnected
}

func (b *Bot) SetOnConnected(fn func(context.Context)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onConnected = fn
}

func (b *Bot) onConnect(_ *discordgo.Session, _ *discordgo.Connect) {
	b.updateConn(context.Background(), func(c *Conn, now time.Time) bool {
		if c.State != ConnReconnecting {
			return false
		}
		*c = Conn{State: ConnConnected, Since: now}
		return true
	})
}

func (b *Bot) onDisconnect(_ *discordgo.Session, _ *discordgo.Disconnect) {
	b.updateConn(context.Background(), func(c *Conn, now time.Time) bool {
		if c.State != ConnConnected {
			return false
		}
		c.State, c.Since, c.DownSince = ConnReconnecting, now, now
		return true
	})
}

func (b *Bot) connStart(ctx context.Context) {
	b.updateConn(ctx, func(c *Conn, now time.Time) bool {
		if c.State != ConnIdle {
			return false
		}
		c.State, c.Since, c.Attempt, c.DownSince = ConnConnecting, now, 1, now
		return true
	})
}

func (b *Bot) connOpenOK(ctx context.Context) {
	b.updateConn(ctx, func(c *Conn, now time.Time) bool {
		if c.State != ConnConnecting {
			return false
		}
		*c = Conn{State: ConnConnected, Since: now}
		return true
	})
}

func (b *Bot) connOpenFailed(ctx context.Context, errMsg string, wait time.Duration) {
	b.updateConn(ctx, func(c *Conn, now time.Time) bool {
		if c.State != ConnConnecting {
			return false
		}
		if errMsg == "" {
			errMsg = connErrUnknown
		}
		c.State, c.Since, c.RetryAt, c.Err = ConnBackoff, now, now.Add(wait), errMsg
		return true
	})
}

func (b *Bot) connRetryDue(ctx context.Context) {
	b.updateConn(ctx, func(c *Conn, now time.Time) bool {
		if c.State != ConnBackoff {
			return false
		}
		c.State, c.Since, c.Attempt, c.RetryAt = ConnConnecting, now, c.Attempt+1, time.Time{}
		return true
	})
}

func (b *Bot) connStop(ctx context.Context) {
	b.updateConn(ctx, func(c *Conn, now time.Time) bool {
		if c.State == ConnClosed {
			return false
		}
		*c = Conn{State: ConnClosed, Since: now, Err: c.Err}
		return true
	})
}

func (b *Bot) updateConn(ctx context.Context, apply func(c *Conn, now time.Time) bool) {
	now := b.now()
	b.mu.Lock()
	prev := b.conn
	next := prev
	changed := apply(&next, now)
	var onConn func(context.Context)
	if changed {
		b.conn = next
		if next.State == ConnConnected && prev.State != ConnConnected {
			onConn = b.onConnected
		}
	}
	b.mu.Unlock()
	if !changed {
		return
	}
	if (next.State == ConnConnecting || next.State == ConnBackoff) && next.Attempt > 1 {
		b.log.DebugContext(ctx, "discord gateway", "state", string(next.State), "attempt", next.Attempt)
	} else {
		b.log.InfoContext(ctx, "discord gateway", "state", string(next.State), "attempt", next.Attempt)
	}
	if onConn != nil {
		onConn(ctx)
	}
}

// SetService wires the incident service after construction (breaks the
// mutual dependency cycle between Bot and Service).
func (b *Bot) SetService(svc *incident.Service) {
	b.svc = svc
}

// Start connects to the Discord gateway and registers the /report command in
// the background, retrying with backoff until it succeeds or ctx ends.
func (b *Bot) Start(ctx context.Context) {
	ctx, b.cancel = context.WithCancel(ctx)
	go b.connectLoop(ctx)
}

func (b *Bot) connectLoop(ctx context.Context) {
	b.connStart(ctx)
	wait := b.retryFirst
	var firstFail time.Time
	lastLogged := make(map[string]time.Time)
	for attempt := 1; ; attempt++ {
		err := b.connect()
		if err == nil {
			if ctx.Err() != nil {
				_ = b.session.Close()
				b.connStop(ctx)
				return
			}
			b.connOpenOK(ctx)
			b.logConnectStarted(ctx, attempt, firstFail)
			return
		}
		firstFail = b.logConnectFailure(ctx, attempt, firstFail, lastLogged, err)
		b.connOpenFailed(ctx, err.Error(), wait)
		select {
		case <-ctx.Done():
			b.connStop(ctx)
			return
		case <-time.After(wait):
		}
		b.connRetryDue(ctx)
		wait = min(wait+wait, b.retryCap)
	}
}

func (b *Bot) logConnectStarted(ctx context.Context, attempt int, firstFail time.Time) {
	if attempt > 1 && !firstFail.IsZero() {
		b.log.InfoContext(ctx, "discord bot started",
			"attempts", attempt, "downtime", b.now().Sub(firstFail).Round(time.Second))
		return
	}
	b.log.InfoContext(ctx, "discord bot started")
}

func (b *Bot) logConnectFailure(
	ctx context.Context, attempt int, firstFail time.Time, lastLogged map[string]time.Time, err error,
) time.Time {
	now := b.now()
	if firstFail.IsZero() {
		firstFail = now
	}
	errKey := err.Error()
	if prev, seen := lastLogged[errKey]; !seen || now.Sub(prev) >= connectLogEvery {
		lastLogged[errKey] = now
		if attempt == 1 {
			b.log.ErrorContext(ctx, "discord connect failed", "attempt", attempt, "error", err)
		} else {
			b.log.ErrorContext(ctx, "discord connect failed",
				"attempt", attempt, "failing_for", now.Sub(firstFail).Round(time.Second), "error", err)
		}
	}
	return firstFail
}

func reportCommand() *discordgo.ApplicationCommand {
	return &discordgo.ApplicationCommand{
		Name:        "report",
		Description: "Report a media playback problem",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "what",
				Description: "What is the problem?",
				Required:    true,
				Choices: []*discordgo.ApplicationCommandOptionChoice{
					{Name: "Can't play", Value: "cant_play"},
					{Name: "It plays but buffers / low quality", Value: "buffering"},
					{Name: "Subtitles", Value: "subtitles"},
					{Name: "Audio", Value: "audio"},
					{Name: "Login failed", Value: whatLoginFailed},
					{Name: "Missing media", Value: "missing_media"},
					{Name: "Other", Value: whatOther},
				},
			},
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "details",
				Description: "Describe what you're seeing",
				Required:    true,
			},
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "title",
				Description: "Show or movie title",
			},
		},
	}
}

func titleOptional(what string) bool {
	return what == whatLoginFailed || what == whatOther
}

func (b *Bot) openAndRegister() error {
	cmd := reportCommand()
	if err := b.session.Open(); err != nil {
		return fmt.Errorf("discord open: %w", err)
	}

	_, err := b.session.ApplicationCommandCreate(b.session.State.User.ID, b.guildID, cmd)
	if err != nil {
		_ = b.session.Close()
		return fmt.Errorf("register /report command: %w", err)
	}
	return nil
}

// Close stops any pending connect retry, closes the Discord gateway connection, waits for running button
// handlers, then stops the card updater.
func (b *Bot) Close() error {
	b.StopIntake()
	b.connStop(context.Background())
	err := b.session.Close()
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	_ = b.WaitHandlers(context.Background())
	if b.stopCards != nil {
		b.stopCards()
		<-b.cardsDone
	}
	return err
}

func (b *Bot) StopIntake() {
	b.mu.Lock()
	b.closing = true
	b.mu.Unlock()
	if b.cancel != nil {
		b.cancel()
	}
}

func (b *Bot) WaitHandlers(ctx context.Context) error {
	b.mu.Lock()
	if b.active == 0 {
		b.mu.Unlock()
		return nil
	}
	if b.drained == nil {
		b.drained = make(chan struct{})
	}
	drained := b.drained
	b.mu.Unlock()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Bot) Disconnect(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	err := b.WaitHandlers(ctx)
	if b.stopCards != nil {
		b.stopCards()
		select {
		case <-b.cardsDone:
		case <-ctx.Done():
			err = errors.Join(err, ctx.Err())
		}
	}
	b.connStop(ctx)
	connClosed := make(chan error, 1)
	go func() { connClosed <- b.closeConn() }()
	select {
	case cerr := <-connClosed:
		return errors.Join(err, cerr)
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}

func (b *Bot) track() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.active++
	return true
}

func (b *Bot) untrack() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active--
	if b.active == 0 && b.drained != nil {
		close(b.drained)
		b.drained = nil
	}
}

// NotifyOwner sends a DM to the configured owner user ID and tracks a card with subjects for live updates.
func (b *Bot) NotifyOwner(ctx context.Context, c card.Card) error {
	m, plain, err := b.send(ctx, b.ownerID, c)
	if err != nil {
		return err
	}
	subjects := cardSubjects(c)
	if len(subjects) == 0 {
		return nil
	}
	d := b.cardStore()
	if plain || d == nil {
		return card.ErrUntracked
	}
	if err = b.record(ctx, d, m, c, subjects); err != nil {
		b.log.ErrorContext(ctx, "discord card sent but not recorded", "err", err)
		return card.ErrUntracked
	}
	return nil
}

// NotifyUser sends a DM to an arbitrary Discord user ID.
func (b *Bot) NotifyUser(ctx context.Context, userID string, c card.Card) error {
	_, _, err := b.send(ctx, userID, c)
	return err
}

func plainText(c card.Card) string {
	s := c.Plain()
	if len(s) <= card.MaxPlain {
		return s
	}
	cut := card.MaxPlain
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (b *Bot) onInteraction(_ *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type == discordgo.InteractionMessageComponent {
		b.onComponent(i)
		return
	}
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	if i.ApplicationCommandData().Name != "report" {
		return
	}
	if !b.track() {
		b.ephemeral(context.Background(), i, card.RestartingNotice)
		return
	}
	defer b.untrack()
	b.onReport(context.Background(), i)
}

func (b *Bot) onReport(ctx context.Context, i *discordgo.InteractionCreate) {
	opts := optionMap(i.ApplicationCommandData().Options)
	what := optStr(opts, "what")
	title := strings.TrimSpace(optStr(opts, "title"))
	details := optStr(opts, "details")

	if title == "" && !titleOptional(what) {
		b.ephemeral(ctx, i, msgNeedsTitle)
		return
	}

	_ = b.api.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	})

	reporter := i.Member.User.Username
	if i.Member.Nick != "" {
		reporter = i.Member.Nick
	}

	inc, merged, err := b.svc.HandleReport(ctx, &incident.Report{
		Source:            "discord",
		ReportedBy:        reporter,
		ReporterDiscordID: i.Member.User.ID,
		What:              what,
		Title:             title,
		Details:           details,
	})

	if err != nil && b.isClosing() {
		b.log.InfoContext(ctx, "report not stored, shutting down", "error", err)
		_ = b.api.InteractionResponseDelete(i.Interaction)
		b.followup(ctx, i, card.RestartingNotice)
		return
	}

	var content string
	if err != nil {
		b.log.ErrorContext(ctx, "handle report", "error", err)
		content = "❌ Failed to create incident. Please try again."
	} else {
		content = reportReply(inc, merged, b.svc.AutonomousPaused(), title)
	}

	_, _ = b.api.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content: &content,
	})
}

func reportReply(inc *db.Incident, merged, paused bool, title string) string {
	ref := "**#" + inc.ShortID() + "**"
	if title != "" {
		ref += " for **" + title + "**"
	}
	switch {
	case merged && (inc.Status == db.StatusManualTestNeeded || inc.Status == db.StatusBlocked):
		return fmt.Sprintf("✅ Added to %s. Waiting on the owner.", ref)
	case merged && (paused || inc.Parked):
		return fmt.Sprintf("✅ Added to %s. Automatic fixes are paused; it's queued.", ref)
	case merged:
		return fmt.Sprintf("✅ Added to %s, already being worked on.", ref)
	case inc.Status == db.StatusBlocked:
		return fmt.Sprintf("✅ Logged as %s. The owner will pick it up.", ref)
	case inc.Parked:
		return fmt.Sprintf("✅ Logged as %s. Automatic fixes are paused; the owner will pick it up.", ref)
	}
	return fmt.Sprintf("✅ Logged as %s. Looking into it now.", ref)
}

func (b *Bot) isClosing() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closing || b.closed
}

func (b *Bot) followup(ctx context.Context, i *discordgo.InteractionCreate, msg string) {
	if _, err := b.api.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
		Content: msg, Flags: discordgo.MessageFlagsEphemeral,
	}); err != nil {
		b.log.WarnContext(ctx, "discord follow-up failed", "error", err)
	}
}

func optionMap(
	opts []*discordgo.ApplicationCommandInteractionDataOption,
) map[string]*discordgo.ApplicationCommandInteractionDataOption {
	m := make(map[string]*discordgo.ApplicationCommandInteractionDataOption, len(opts))
	for _, o := range opts {
		m[o.Name] = o
	}
	return m
}

func optStr(m map[string]*discordgo.ApplicationCommandInteractionDataOption, key string) string {
	if o, ok := m[key]; ok {
		return o.StringValue()
	}
	return ""
}
