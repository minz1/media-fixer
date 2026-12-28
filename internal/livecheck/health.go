package livecheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

type ServiceStatus string

const (
	ServiceOK           ServiceStatus = "ok"
	ServiceDegraded     ServiceStatus = "degraded"
	ServiceOffline      ServiceStatus = "offline"
	ServiceUnconfigured ServiceStatus = "unconfigured"
)

const (
	ServiceJellyfin   = "jellyfin"
	ServiceSonarr     = "sonarr"
	ServiceRadarr     = "radarr"
	ServiceBazarr     = "bazarr"
	ServiceDecypharr  = "decypharr"
	ServiceLoki       = "loki"
	ServiceSeerr      = "seerr"
	ServiceDiscord    = "discord"
	ServiceMediaAgent = "media_agent"
)

const (
	CapPlayback      = "playback"
	CapAudio         = "audio"
	CapSubtitles     = "subtitles"
	CapMissingMedia  = "missing_media"
	CapStuckQueue    = "stuck_queue"
	CapPackSweep     = "pack_sweep"
	CapNotifications = "notifications"
)

const (
	defaultHealthInterval = time.Minute
	defaultProbeTimeout   = 10 * time.Second
	maxHealthDetail       = 200
	lokiProbeWindow       = time.Minute
	capabilityReady       = "Ready"
)

var ErrHealthStopped = errors.New("health monitor stopped")

type StatusProbe func(ctx context.Context) (ServiceStatus, string)

type HealthConfig struct {
	Interval time.Duration
	Timeout  time.Duration
	Discord  StatusProbe
	Seerr    StatusProbe
}

type ServiceHealth struct {
	Name        string        `json:"name"`
	Label       string        `json:"label"`
	Status      ServiceStatus `json:"status"`
	Detail      string        `json:"detail,omitempty"`
	LatencyMS   int64         `json:"latency_ms"`
	CheckedAt   time.Time     `json:"checked_at"`
	Restartable bool          `json:"restartable"`
}

type CapabilityHealth struct {
	ID           string        `json:"id"`
	Label        string        `json:"label"`
	Status       ServiceStatus `json:"status"`
	Summary      string        `json:"summary"`
	Dependencies []string      `json:"dependencies"`
}

type DegradedService struct {
	Name   string        `json:"name"`
	Label  string        `json:"label"`
	Status ServiceStatus `json:"status"`
	Detail string        `json:"detail,omitempty"`
}

type HealthSnapshot struct {
	CheckedAt    time.Time          `json:"checked_at"`
	Services     []ServiceHealth    `json:"services"`
	Capabilities []CapabilityHealth `json:"capabilities"`
	Degraded     []DegradedService  `json:"degraded"`
}

func (s HealthSnapshot) DegradedCount() int { return len(s.Degraded) }

func (s HealthSnapshot) DegradedJSON() (json.RawMessage, error) {
	if len(s.Degraded) == 0 {
		return json.RawMessage("[]"), nil
	}
	return json.Marshal(s.Degraded)
}

func (s HealthSnapshot) Service(name string) (ServiceHealth, bool) {
	i := slices.IndexFunc(s.Services, func(h ServiceHealth) bool { return h.Name == name })
	if i < 0 {
		return ServiceHealth{}, false
	}
	return s.Services[i], true
}

func (s HealthSnapshot) clone() HealthSnapshot {
	s.Services = slices.Clone(s.Services)
	s.Degraded = slices.Clone(s.Degraded)
	s.Capabilities = slices.Clone(s.Capabilities)
	for i := range s.Capabilities {
		s.Capabilities[i].Dependencies = slices.Clone(s.Capabilities[i].Dependencies)
	}
	return s
}

type probeRound struct {
	done   chan struct{}
	cancel context.CancelFunc
	snap   HealthSnapshot
	err    error
}

type HealthMonitor struct {
	disp *agent.Dispatcher
	cfg  HealthConfig

	mu      sync.Mutex
	snap    HealthSnapshot
	flight  *probeRound
	base    context.Context
	cancel  context.CancelFunc
	stopped bool
	wg      sync.WaitGroup
}

func NewHealthMonitor(disp *agent.Dispatcher, cfg HealthConfig) *HealthMonitor {
	if disp == nil {
		disp = &agent.Dispatcher{}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = defaultHealthInterval
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultProbeTimeout
	}
	return &HealthMonitor{disp: disp, cfg: cfg}
}

func (m *HealthMonitor) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.base != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	m.base, m.cancel = loopCtx, cancel
	m.wg.Go(func() { m.loop(loopCtx) })
}

func (m *HealthMonitor) Stop() {
	m.mu.Lock()
	m.stopped = true
	if m.cancel != nil {
		m.cancel()
	}
	if m.flight != nil {
		m.flight.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *HealthMonitor) Snapshot() HealthSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snap.clone()
}

func (m *HealthMonitor) Refresh(ctx context.Context) (HealthSnapshot, error) {
	round, err := m.join(ctx)
	if err != nil {
		return m.Snapshot(), err
	}
	select {
	case <-round.done:
		return round.snap.clone(), round.err
	case <-ctx.Done():
		return m.Snapshot(), ctx.Err()
	}
}

func (m *HealthMonitor) join(ctx context.Context) (*probeRound, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return nil, ErrHealthStopped
	}
	if m.flight != nil {
		return m.flight, nil
	}
	base := m.base
	if base == nil {
		base = context.WithoutCancel(ctx)
	}
	roundCtx, cancel := context.WithCancel(base)
	round := &probeRound{done: make(chan struct{}), cancel: cancel}
	m.flight = round
	m.wg.Go(func() { m.run(roundCtx, round) })
	return round, nil
}

func (m *HealthMonitor) loop(ctx context.Context) {
	tick := time.NewTicker(m.cfg.Interval)
	defer tick.Stop()
	for {
		_, _ = m.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *HealthMonitor) run(ctx context.Context, round *probeRound) {
	defer round.cancel()
	snap := m.probe(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		round.snap, round.err = m.snap, ErrHealthStopped
	} else {
		m.snap, round.snap = snap, snap
	}
	m.flight = nil
	close(round.done)
}

type serviceProbe struct {
	name        string
	label       string
	restartable bool
	run         StatusProbe
}

func (m *HealthMonitor) probe(ctx context.Context) HealthSnapshot {
	diskCtx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()
	disk := sync.OnceValues(func() (*mediaagentapi.DiskResult, error) {
		return m.disp.MediaAgent.DiskUsage(diskCtx)
	})
	probes := m.probes(disk)
	services := make([]ServiceHealth, len(probes))
	var wg sync.WaitGroup
	for i, p := range probes {
		wg.Go(func() { services[i] = m.runProbe(ctx, p) })
	}
	wg.Wait()
	return newHealthSnapshot(time.Now(), services)
}

func (m *HealthMonitor) runProbe(ctx context.Context, p serviceProbe) ServiceHealth {
	h := ServiceHealth{Name: p.name, Label: p.label, Restartable: p.restartable, Status: ServiceUnconfigured}
	if p.run != nil {
		probeCtx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
		defer cancel()
		start := time.Now()
		status, detail := p.run(probeCtx)
		h.Status, h.Detail = status, terseDetail(detail)
		h.LatencyMS = time.Since(start).Milliseconds()
	}
	h.CheckedAt = time.Now()
	return h
}

type diskFunc func() (*mediaagentapi.DiskResult, error)

func (m *HealthMonitor) probes(disk diskFunc) []serviceProbe {
	d := m.disp
	probes := []serviceProbe{
		{name: ServiceJellyfin, label: "Jellyfin", restartable: true},
		{name: ServiceSonarr, label: "Sonarr", run: arrProbe(d.Sonarr)},
		{name: ServiceRadarr, label: "Radarr", run: arrProbe(d.Radarr)},
		{name: ServiceBazarr, label: "Bazarr"},
		{name: ServiceDecypharr, label: "Decypharr", restartable: true},
		{name: ServiceLoki, label: "Loki", run: lokiProbe(d.Loki)},
		{name: ServiceSeerr, label: "Seerr", run: m.cfg.Seerr},
		{name: ServiceDiscord, label: "Discord", run: m.cfg.Discord},
		{name: ServiceMediaAgent, label: "Media agent"},
	}
	for i := range probes {
		switch p := &probes[i]; {
		case p.name == ServiceJellyfin && d.Jellyfin.Configured():
			p.run = errProbe(d.Jellyfin.HealthCheck)
		case p.name == ServiceBazarr && d.Bazarr.Configured():
			p.run = bazarrProbe(d.Bazarr)
		case p.name == ServiceDecypharr && d.Decypharr.Configured():
			p.run = decypharrProbe(d, disk)
		case p.name == ServiceMediaAgent && d.MediaAgent.Configured():
			p.run = errProbe(func(context.Context) error {
				_, err := disk()
				return err
			})
		}
	}
	return probes
}

func errProbe(call func(context.Context) error) StatusProbe {
	return func(ctx context.Context) (ServiceStatus, string) {
		if err := call(ctx); err != nil {
			return ServiceOffline, probeError(err)
		}
		return ServiceOK, ""
	}
}

func arrProbe(c *client.ArrClient) StatusProbe {
	if !c.Configured() {
		return nil
	}
	return errProbe(func(ctx context.Context) error {
		_, err := c.DownloadClientConfig(ctx)
		return err
	})
}

func bazarrProbe(c *client.BazarrClient) StatusProbe {
	return errProbe(func(ctx context.Context) error {
		_, err := c.Subtitles(ctx, client.BazarrTarget{Movie: true})
		if errors.Is(err, client.ErrBazarrItemUnknown) {
			return nil
		}
		return err
	})
}

func lokiProbe(c *client.LokiClient) StatusProbe {
	if err := c.Err(); err != nil {
		return func(context.Context) (ServiceStatus, string) { return ServiceOffline, probeError(err) }
	}
	if !c.Configured() {
		return nil
	}
	return errProbe(func(ctx context.Context) error {
		now := time.Now()
		_, err := c.QueryRange(ctx, `{unit="mendarr-health"}`, now.Add(-lokiProbeWindow), now, 1)
		return err
	})
}

func decypharrProbe(d *agent.Dispatcher, disk diskFunc) StatusProbe {
	return func(ctx context.Context) (ServiceStatus, string) {
		_, err := d.Decypharr.RepairStatus(ctx)
		switch {
		case errors.Is(err, client.ErrNotFound):
			return ServiceDegraded, "repair status endpoint missing"
		case err != nil:
			return ServiceOffline, probeError(err)
		case !d.MediaAgent.Configured():
			return ServiceOK, ""
		}
		usage, err := disk()
		if err != nil {
			return ServiceDegraded, "mount check unavailable"
		}
		return mountStatus(usage)
	}
}

func mountStatus(usage *mediaagentapi.DiskResult) (ServiceStatus, string) {
	for _, mount := range usage.Mounts {
		switch {
		case mount.Path != envMountPath:
			continue
		case mountResult(mount).Status == StatusOK:
			return ServiceOK, ""
		case !mount.Accessible:
			return ServiceOffline, envMountPath + " is not accessible"
		}
		return ServiceOffline, envMountPath + " is not a mount point"
	}
	return ServiceDegraded, envMountPath + " not reported by the media agent"
}

const maxSeerrProbeBody = 64 << 10

func SeerrProbe(baseURL, apiKey string) StatusProbe {
	if baseURL == "" {
		return nil
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/api/v1/auth/me"
	hc := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return errProbe(func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-Api-Key", apiKey)
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("seerr: status %d", resp.StatusCode)
		}
		var body map[string]any
		if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxSeerrProbeBody)).Decode(&body); decodeErr != nil {
			return errors.New("invalid response")
		}
		return nil
	})
}

func probeError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "host unreachable"
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return probeError(ue.Err)
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "DNS lookup failed"
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return "network error"
	}
	if code, ok := extractHTTPStatus(err.Error()); ok {
		return "HTTP " + code
	}
	if errors.Is(err, client.ErrNotFound) {
		return "not found"
	}
	msg := strings.TrimSpace(err.Error())
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	if strings.Contains(msg, "://") {
		return "request failed"
	}
	return msg
}

func extractHTTPStatus(msg string) (string, bool) {
	lower := strings.ToLower(msg)
	for _, marker := range []string{"status ", "http "} {
		idx := strings.Index(lower, marker)
		if idx < 0 {
			continue
		}
		rest := msg[idx+len(marker):]
		if len(rest) >= 3 && isDigit(rest[0]) && isDigit(rest[1]) && isDigit(rest[2]) {
			if len(rest) == 3 || !isDigit(rest[3]) {
				return rest[:3], true
			}
		}
	}
	return "", false
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func terseDetail(detail string) string {
	r := []rune(client.RedactCredentials(detail))
	if len(r) > maxHealthDetail {
		return string(r[:maxHealthDetail-1]) + "…"
	}
	return string(r)
}

type requirement struct {
	anyOf      []string
	supporting bool
}

type capabilityRule struct {
	id    string
	label string
	needs []requirement
}

func capabilityRules() []capabilityRule {
	required := func(names ...string) requirement { return requirement{anyOf: names} }
	supporting := func(names ...string) requirement { return requirement{anyOf: names, supporting: true} }
	arr := required(ServiceSonarr, ServiceRadarr)
	return []capabilityRule{
		{CapPlayback, "Playback diagnosis", []requirement{
			required(ServiceJellyfin), supporting(ServiceMediaAgent), supporting(ServiceLoki),
		}},
		{CapAudio, "Audio & release alternatives", []requirement{
			arr, required(ServiceDecypharr), supporting(ServiceMediaAgent),
		}},
		{CapSubtitles, "Subtitle search & resync", []requirement{
			required(ServiceBazarr), required(ServiceJellyfin), arr,
		}},
		{CapMissingMedia, "Missing media search", []requirement{arr}},
		{CapStuckQueue, "Stuck queue recovery", []requirement{arr, required(ServiceDecypharr)}},
		{CapPackSweep, "Pack sweep", []requirement{required(ServiceSonarr), required(ServiceDecypharr)}},
		{CapNotifications, "User notifications", []requirement{required(ServiceDiscord, ServiceSeerr)}},
	}
}

func (r requirement) evaluate(s HealthSnapshot) (ServiceStatus, []string) {
	var labels, problems []string
	configured, ok, offline := 0, 0, 0
	for _, name := range r.anyOf {
		h, _ := s.Service(name)
		labels = append(labels, h.Label)
		if h.Status == ServiceUnconfigured {
			continue
		}
		configured++
		switch h.Status {
		case ServiceOK:
			ok++
			continue
		case ServiceOffline:
			offline++
		case ServiceDegraded, ServiceUnconfigured:
		}
		problems = append(problems, h.Label+" "+string(h.Status))
	}
	switch {
	case configured == 0 && r.supporting:
		return ServiceOK, nil
	case configured == 0:
		return ServiceUnconfigured, []string{strings.Join(labels, "/") + " not configured"}
	case ok == configured:
		return ServiceOK, nil
	case offline == configured && !r.supporting:
		return ServiceOffline, problems
	}
	return ServiceDegraded, problems
}

func severity(s ServiceStatus) int {
	return slices.Index([]ServiceStatus{ServiceOK, ServiceDegraded, ServiceOffline, ServiceUnconfigured}, s)
}

func (c capabilityRule) evaluate(s HealthSnapshot) CapabilityHealth {
	out := CapabilityHealth{ID: c.id, Label: c.label, Status: ServiceOK}
	var problems, missing []string
	for _, need := range c.needs {
		out.Dependencies = append(out.Dependencies, need.anyOf...)
		status, found := need.evaluate(s)
		if status == ServiceUnconfigured {
			missing = append(missing, found...)
		} else {
			problems = append(problems, found...)
		}
		if severity(status) > severity(out.Status) {
			out.Status = status
		}
	}
	switch out.Status {
	case ServiceOK:
		out.Summary = capabilityReady
	case ServiceUnconfigured:
		out.Summary = strings.Join(missing, ", ")
	case ServiceDegraded, ServiceOffline:
		out.Summary = strings.Join(problems, ", ")
	}
	return out
}

func newHealthSnapshot(at time.Time, services []ServiceHealth) HealthSnapshot {
	s := HealthSnapshot{CheckedAt: at, Services: services}
	for _, h := range services {
		if h.Status == ServiceDegraded || h.Status == ServiceOffline {
			s.Degraded = append(s.Degraded, DegradedService{
				Name: h.Name, Label: h.Label, Status: h.Status, Detail: h.Detail,
			})
		}
	}
	for _, rule := range capabilityRules() {
		s.Capabilities = append(s.Capabilities, rule.evaluate(s))
	}
	return s
}
