package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/babysit"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/clientset"
	"github.com/minz1/mendarr/internal/config"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/discord"
	"github.com/minz1/mendarr/internal/incident"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/livecheck"
	"github.com/minz1/mendarr/internal/opexec"
	"github.com/minz1/mendarr/internal/outbox"
	"github.com/minz1/mendarr/internal/server"
	"github.com/minz1/mendarr/internal/stuckqueue"
	"github.com/minz1/mendarr/internal/stuckread"
	"github.com/minz1/mendarr/internal/sweep"
)

func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}

type agentBundle struct {
	ag      *agent.Agent
	summary *agent.Summarizer
	ctrl    *agent.ControlReviewer
	clients *clientset.Set
}

func buildAgentComponents(
	cfg *config.Config, database *db.DB, jrnl *journal.Journal, log *slog.Logger,
) (*agentBundle, error) {
	clients, err := clientset.Build(cfg, log)
	if err != nil {
		return nil, err
	}
	disp := clients.Dispatcher()
	disp.Attempts = jrnl
	disp.ResyncMaxBytes = cfg.Bazarr.ResyncMaxBytes()

	llmCfg := openai.DefaultConfig(cfg.LLM.APIKey)
	if cfg.LLM.BaseURL != "" {
		llmCfg.BaseURL = cfg.LLM.BaseURL
	}
	llmCfg.HTTPClient = &http.Client{Transport: agent.NewReasoningTransport(nil)}
	llmClient := openai.NewClientWithConfig(llmCfg)

	b := &agentBundle{
		ag:      agent.New(llmClient, cfg.LLM.Model, disp, database, jrnl, log),
		summary: agent.NewSummarizer(llmClient, cfg.LLM.Model),
		clients: clients,
	}

	if cfg.ControlLLM != nil {
		controlCfg := openai.DefaultConfig(cfg.ControlLLM.APIKey)
		if cfg.ControlLLM.BaseURL != "" {
			controlCfg.BaseURL = cfg.ControlLLM.BaseURL
		}
		b.ctrl = agent.NewControlReviewer(openai.NewClientWithConfig(controlCfg), cfg.ControlLLM.Model, log)
	}

	return b, nil
}

func startSweep(
	ctx context.Context, sonarr *client.ArrClient, database *db.DB, bot *discord.Bot,
	srv *server.Server, log *slog.Logger, renderers map[string]card.Renderer,
) *sweep.Scheduler {
	if !sonarr.Configured() {
		log.WarnContext(ctx, "sonarr not configured — pack sweep unavailable")
		return nil
	}
	r := &sweep.Runner{
		Sonarr: sonarr, DB: database, Notify: bot.NotifyOwner, Refresh: bot.Refresh,
		Now: time.Now, Sleep: sweep.Sleep, Log: log,
	}
	renderers["sweep"] = r.CardRenderer()
	sch := sweep.NewScheduler(ctx, r, database)
	srv.SetSweep(sch)
	sch.Start()
	return sch
}

func startStuckQueue(
	ctx context.Context, clients *clientset.Set, database *db.DB, bot *discord.Bot,
	srv *server.Server, log *slog.Logger, handlers map[string]card.Handler, renderers map[string]card.Renderer,
	ob *outbox.Dispatcher,
) *stuckqueue.Scheduler {
	r := &stuckqueue.Runner{DB: database, Wake: ob.Wake, Now: time.Now, Log: log}
	ob.OnGiveUp(r.GaveUp)
	if clients.Sonarr.Configured() {
		r.Sonarr = clients.Sonarr
	}
	if clients.Radarr.Configured() {
		r.Radarr = clients.Radarr
	}
	if r.Sonarr == nil && r.Radarr == nil {
		log.WarnContext(ctx, "sonarr and radarr not configured — stuck-queue sweep unavailable")
		return nil
	}
	sch := stuckqueue.NewScheduler(ctx, r, database)
	sch.Refresh = bot.Refresh
	if err := sch.Adopt(ctx); err != nil {
		log.ErrorContext(ctx, "adopt stuck-queue re-grab ops", "error", err)
	}
	handlers["sq"], renderers["sq"] = sch.CardHandler(), sch.CardRenderer()
	srv.SetStuckQueue(sch)
	sch.Start()
	return sch
}

func newStuckRead(clients *clientset.Set, svc *incident.Service, database *db.DB, log *slog.Logger) *stuckread.Watcher {
	if !clients.MediaAgent.Configured() {
		return nil
	}
	sr := stuckread.New(clients.MediaAgent, svc, database, log)
	svc.SetStuckRead(sr)
	return sr
}

func startMaintenance(
	ctx context.Context, cfg *config.Config, bundle *agentBundle, database *db.DB,
	bot *discord.Bot, srv *server.Server, log *slog.Logger,
	handlers map[string]card.Handler, renderers map[string]card.Renderer, sr *stuckread.Watcher, ob *outbox.Dispatcher,
	srvLLMHealth *agent.LLMHealth,
) []step {
	clients := bundle.clients
	sweepSch := startSweep(ctx, clients.Sonarr, database, bot, srv, log, renderers)
	stuckSch := startStuckQueue(ctx, clients, database, bot, srv, log, handlers, renderers, ob)
	if sweepSch != nil && stuckSch != nil {
		bs := &babysit.Service{
			DB: database, Sonarr: clients.Sonarr, Radarr: clients.Radarr, State: stuckSch.State, LLM: bundle.summary,
			Model: cfg.LLM.Model, Now: time.Now, Log: log,
		}
		srv.SetBabysit(bs)
		stuckSch.SetDiscordHelper(babysit.NewDiscordHelper(bs, stuckSch))
	}
	var waits []step
	if sr != nil {
		sr.Start(ctx)
		waits = append(waits, step{name: "stuckread", run: within(sr.Wait)})
	}
	if sweepSch != nil {
		waits = append(waits, step{name: "sweep", run: within(sweepSch.Wait)})
	}
	if stuckSch != nil {
		waits = append(waits, step{name: "stuckqueue", run: within(stuckSch.Wait)})
	}
	if probe := startLLMProbe(ctx, cfg, srvLLMHealth, log); probe != nil {
		waits = append(waits, step{name: "llmprobe", run: within(probe.Wait)})
	}
	return waits
}

func startLLMProbe(
	ctx context.Context, cfg *config.Config, health *agent.LLMHealth, log *slog.Logger,
) *agent.ModelProbe {
	targets := []agent.ModelTarget{{
		Role:    agent.LLMRoleAgent,
		BaseURL: cfg.LLM.BaseURL,
		APIKey:  cfg.LLM.APIKey,
		Model:   cfg.LLM.Model,
	}}
	if cfg.ControlLLM != nil && cfg.ControlLLM.Model != "" {
		targets = append(targets, agent.ModelTarget{
			Role:    agent.LLMRoleControl,
			BaseURL: cfg.ControlLLM.BaseURL,
			APIKey:  cfg.ControlLLM.APIKey,
			Model:   cfg.ControlLLM.Model,
		})
	}
	p := &agent.ModelProbe{Targets: targets, Health: health, Log: log}
	p.Start(ctx)
	return p
}

func startCards(
	ctx context.Context, bot *discord.Bot, database *db.DB, jrnl *journal.Journal,
	handlers map[string]card.Handler, renderers map[string]card.Renderer,
) func() {
	ch, unsub := jrnl.SubscribeAll()
	bot.OnDropped(func() bool { return jrnl.Dropped(ch) })
	bot.StartCards(ctx, database, ch, handlers, renderers)
	return unsub
}

type app struct {
	cfg      *config.Config
	log      *slog.Logger
	database *db.DB
	jrnl     *journal.Journal
	bundle   *agentBundle
	bot      *discord.Bot
	svc      *incident.Service
	srv      *server.Server
	sr       *stuckread.Watcher
	jws      *client.JellyfinWS
	outbox   *outbox.Dispatcher
	health   *livecheck.HealthMonitor
}

func run() error {
	cfgPath := flag.String("config", "/etc/mendarr/config.toml", "path to TOML config file")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("load config", "error", err)
		return err
	}

	database, err := db.Open(cfg.DB.Path)
	if errors.Is(err, db.ErrLocked) {
		log.Error(err.Error())
		return err
	}
	if err != nil {
		log.Error("open database", "error", err)
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := build(ctx, cfg, database, log)
	if err != nil {
		_ = database.Close()
		return err
	}
	return a.serve(ctx, stop)
}

func build(ctx context.Context, cfg *config.Config, database *db.DB, log *slog.Logger) (*app, error) {
	a := &app{cfg: cfg, log: log, database: database, jrnl: journal.New(database)}
	bundle, err := buildAgentComponents(cfg, database, a.jrnl, log)
	if err != nil {
		log.ErrorContext(ctx, "build agent components", "error", err)
		return nil, err
	}
	a.bundle = bundle
	log.InfoContext(ctx, "features enabled", "features", enabledFeatures(bundle.clients))

	a.bot, err = discord.New(cfg.Discord.Token, cfg.Discord.GuildID, cfg.Discord.OwnerID, cfg.Server.PublicURL, log)
	if err != nil {
		log.ErrorContext(ctx, "init discord bot", "error", err)
		return nil, err
	}

	a.svc = incident.NewService(ctx, database, a.jrnl, bundle.ag, bundle.ctrl, bundle.summary, a.bot, log)
	a.outbox = a.svc.Outbox()
	a.outbox.EnableOwnerDigest(a.bot.IsConnected, cfg.Server.PublicURL)
	a.bot.SetOnConnected(a.outbox.OnDiscordConnected)
	llmHealth := a.svc.LLMHealth()
	bundle.ag.SetLLMHealth(llmHealth)
	bundle.summary.SetLLMHealth(llmHealth)
	if bundle.ctrl != nil {
		bundle.ctrl.SetLLMHealth(llmHealth)
	}
	if bundle.clients.Seerr.Configured() {
		a.svc.SetSeerr(bundle.clients.Seerr)
	} else {
		log.WarnContext(ctx, "seerr not configured — seerr reporters get no issue updates")
	}
	a.svc.SetOpPorts(opPorts(bundle.clients))
	a.sr = newStuckRead(bundle.clients, a.svc, database, log)
	a.bot.SetService(a.svc)

	a.srv, err = server.New(cfg.Server.Addr, cfg.Server.BaseURL, database, a.jrnl, a.svc, log)
	if err != nil {
		log.ErrorContext(ctx, "init server", "error", err)
		return nil, err
	}
	a.srv.SetChecker(bundle.clients.Dispatcher())
	a.srv.SetDiscord(a.bot.Conn)
	a.srv.SetSeerrWebhookSecret(cfg.Seerr.WebhookSecret)
	a.srv.SetSonarrWebhookSecret(cfg.Sonarr.WebhookSecret)
	a.srv.SetRadarrWebhookSecret(cfg.Radarr.WebhookSecret)
	a.srv.SetBazarrWebhook(cfg.Bazarr.WebhookSecret, bundle.clients.BazarrWaits)
	a.jws = newJellyfinEvents(cfg, a.svc, a.srv, log)
	a.health = newHealthMonitor(cfg, bundle.clients, a.bot)
	a.svc.SetHealthProvider(a.health)
	a.srv.SetHealthMonitor(a.health)

	if err = crashRunningSweeps(ctx, database, log); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *app) serve(ctx context.Context, stop context.CancelFunc) error {
	handlers := map[string]card.Handler{
		"inc":             a.svc.CardHandler(),
		card.KindReporter: a.svc.ReporterFeedbackHandler(),
	}
	renderers := map[string]card.Renderer{"inc": a.svc.CardRenderer()}
	outboxDone := make(chan struct{})
	signalled := make(chan time.Time, 1)
	context.AfterFunc(ctx, func() { signalled <- time.Now() })
	if err := interruptOperations(ctx, a.database, a.log); err != nil {
		stop()
		_ = a.database.Close()
		return err
	}
	maintenance := startMaintenance(
		ctx, a.cfg, a.bundle, a.database, a.bot, a.srv, a.log, handlers, renderers, a.sr, a.outbox,
		a.svc.LLMHealth())
	maintenance = append(maintenance, startJellyfinEvents(ctx, a.jws)...)
	unsub := startCards(ctx, a.bot, a.database, a.jrnl, handlers, renderers)
	a.bot.Start(ctx)
	a.health.Start(ctx)
	maintenance = append(maintenance, step{name: "health", run: within(a.health.Stop)})
	go func() { a.outbox.Run(ctx); close(outboxDone) }()
	context.AfterFunc(ctx, a.bot.StopIntake)
	a.svc.Start()
	a.svc.StartRecovery()

	a.log.InfoContext(ctx, "mendarr started")
	httpErr := a.srv.Start(ctx)
	if httpErr != nil && !errors.Is(httpErr, server.ErrDrainTimeout) {
		a.log.ErrorContext(ctx, "server stopped", "error", httpErr)
	}
	stop()
	sctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), (<-signalled).Add(shutdownBudget))
	defer cancel()
	shutdown(sctx, a.log, shutdownPlan{
		intake: a.bot.StopIntake,
		cancel: func() {
			stop()
			a.svc.Stop()
		},
		http: httpErr,
		waits: append([]step{
			{name: "discord", run: a.bot.WaitHandlers},
			{name: "incident", run: a.svc.Shutdown},
			{name: "outbox", run: within(func() { <-outboxDone })},
		}, maintenance...),
		subs: []step{
			{name: "discord session", run: a.bot.Disconnect},
			{name: "journal", run: plain(unsub)},
		},
		closeDB: a.database.Close,
	})
	if httpErr != nil && !errors.Is(httpErr, server.ErrDrainTimeout) {
		return httpErr
	}
	return nil
}

func opPorts(clients *clientset.Set) opexec.Ports {
	return opexec.Ports{
		Arr: func(app string) opexec.Arr {
			switch {
			case app == "sonarr" && clients.Sonarr != nil:
				return clients.Sonarr
			case app == "radarr" && clients.Radarr != nil:
				return clients.Radarr
			}
			return nil
		},
	}
}

func crashRunningSweeps(ctx context.Context, database *db.DB, log *slog.Logger) error {
	ids, err := database.CrashRunningSweeps(ctx)
	if err != nil {
		log.ErrorContext(ctx, "crash running sweeps", "error", err)
		return err
	}
	if len(ids) > 0 {
		log.InfoContext(ctx, "sweep runs marked crashed", "n", len(ids))
	}
	return nil
}

func interruptOperations(ctx context.Context, database *db.DB, log *slog.Logger) error {
	ops, err := database.InterruptRunningOperations(ctx, time.Now())
	if err != nil {
		log.ErrorContext(ctx, "interrupt running operations", "error", err)
		return err
	}
	msg := fmt.Sprintf("operations: interrupted %d at startup", len(ops))
	if len(ops) == 0 {
		log.InfoContext(ctx, msg)
		return nil
	}
	log.WarnContext(ctx, msg)
	for _, op := range ops {
		log.WarnContext(ctx, fmt.Sprintf("operations: interrupted op=%d subject=%s:%s step=%d",
			op.ID, op.Subject.Kind, op.Subject.ID, op.Index))
	}
	return nil
}

func enabledFeatures(clients *clientset.Set) []string {
	var features []string
	if clients.Sonarr.Configured() {
		features = append(features, "sweep", "stuck-queue:sonarr")
	}
	if clients.Radarr.Configured() {
		features = append(features, "stuck-queue:radarr")
	}
	if clients.MediaAgent.Configured() {
		features = append(features, "stuck-read")
	}
	if clients.Seerr.Configured() {
		features = append(features, "seerr")
	}
	if clients.Bazarr.Configured() {
		features = append(features, "bazarr")
	}
	return features
}

func newHealthMonitor(cfg *config.Config, clients *clientset.Set, bot *discord.Bot) *livecheck.HealthMonitor {
	probes := livecheck.HealthConfig{Seerr: livecheck.SeerrProbe(cfg.Seerr.URL, cfg.Seerr.APIKey)}
	if cfg.Discord.Token != "" {
		probes.Discord = server.DiscordProbe(bot.Conn)
	}
	return livecheck.NewHealthMonitor(clients.Dispatcher(), probes)
}

func newJellyfinEvents(
	cfg *config.Config, svc *incident.Service, srv *server.Server, log *slog.Logger,
) *client.JellyfinWS {
	jws := client.NewJellyfinWS(cfg.Jellyfin.URL, cfg.Jellyfin.APIKey)
	if !jws.Configured() {
		return nil
	}
	jws.OnScanFinished = func(ctx context.Context, ended time.Time) {
		if err := svc.ArmScanSettled(ctx, ended); err != nil && ctx.Err() == nil {
			log.ErrorContext(ctx, "jellyfin scan finished", "error", err)
		}
	}
	srv.SetJellyfinEvents(jws.State)
	return jws
}

func startJellyfinEvents(ctx context.Context, jws *client.JellyfinWS) []step {
	if jws == nil {
		return nil
	}
	jws.Start(ctx)
	return []step{{name: "jellyfin events", run: within(jws.Wait)}}
}
