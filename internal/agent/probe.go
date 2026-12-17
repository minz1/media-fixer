package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/minz1/mediafixer/internal/card"
)

const (
	defaultOpenAIBaseURL = "https://api.openai.com/v1"
	probeHTTPTimeout     = 15 * time.Second
	probeIntervalDefault = 24 * time.Hour
	probeWarnDays        = 14
	probeWarnWindow      = probeWarnDays * 24 * time.Hour
	probeMaxBodyBytes    = 8 << 20
	hoursPerDay          = 24
)

type ModelTarget struct {
	Role    string
	BaseURL string
	APIKey  string
	Model   string
}

type ModelProbe struct {
	Targets    []ModelTarget
	Health     *LLMHealth
	Client     *http.Client
	Now        func() time.Time
	Interval   time.Duration
	WarnWithin time.Duration
	Log        *slog.Logger

	wg sync.WaitGroup
}

type modelCatalogEntry struct {
	ID             string `json:"id"`
	ExpirationDate string `json:"expiration_date"`
}

type modelCatalogResponse struct {
	Data []modelCatalogEntry `json:"data"`
}

func (p *ModelProbe) Start(ctx context.Context) {
	if len(p.Targets) == 0 {
		return
	}
	interval := p.Interval
	if interval <= 0 {
		interval = probeIntervalDefault
	}
	p.wg.Go(func() {
		p.runOnce(ctx)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				p.runOnce(ctx)
			}
		}
	})
}

func (p *ModelProbe) Wait() {
	p.wg.Wait()
}

func (p *ModelProbe) runOnce(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, probeHTTPTimeout)
	defer cancel()
	p.ProbeOnce(pctx)
}

func (p *ModelProbe) ProbeOnce(ctx context.Context) {
	type endpointKey struct {
		baseURL string
		apiKey  string
	}
	cache := make(map[endpointKey]map[string]modelCatalogEntry)
	failed := make(map[endpointKey]bool)

	for _, target := range p.Targets {
		if target.Model == "" {
			continue
		}
		base := strings.TrimRight(target.BaseURL, "/")
		if base == "" {
			base = defaultOpenAIBaseURL
		}
		ek := endpointKey{baseURL: base, apiKey: target.APIKey}
		if failed[ek] {
			continue
		}
		catalog, ok := cache[ek]
		if !ok {
			var err error
			catalog, err = p.fetchCatalog(ctx, base, target.APIKey)
			if err != nil {
				failed[ek] = true
				p.logger().WarnContext(ctx, "llm model probe failed",
					"role", target.Role, "model", target.Model, "error", err)
				continue
			}
			cache[ek] = catalog
		}
		p.evaluateTarget(ctx, target, catalog)
	}
}

func (p *ModelProbe) fetchCatalog(
	ctx context.Context, baseURL, apiKey string,
) (map[string]modelCatalogEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", http.NoBody)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	req.Header.Set("Accept", "application/json")

	hc := p.Client
	if hc == nil {
		hc = &http.Client{Timeout: probeHTTPTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models endpoint returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, probeMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	var parsed modelCatalogResponse
	if err = json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}
	if len(parsed.Data) == 0 {
		return nil, errors.New("models response contained no entries")
	}
	catalog := make(map[string]modelCatalogEntry, len(parsed.Data))
	for _, entry := range parsed.Data {
		if entry.ID != "" {
			catalog[entry.ID] = entry
		}
	}
	return catalog, nil
}

func (p *ModelProbe) evaluateTarget(
	ctx context.Context, target ModelTarget, catalog map[string]modelCatalogEntry,
) {
	entry, found := lookupCatalogModel(catalog, target.Model)
	if !found {
		p.logger().WarnContext(ctx, "llm model not found in provider catalog",
			"role", target.Role, "model", target.Model)
		p.Health.ReportProbeFinding(ctx, target.Role, target.Model, "missing", card.Card{
			Tone:  card.Alert,
			Title: fmt.Sprintf("LLM misconfigured: model %s not available", target.Model),
			Body: fmt.Sprintf(
				"Role: %s · Model %q is no longer listed by the configured provider. "+
					"Update the model configuration before incidents hit 404 errors.",
				target.Role, target.Model,
			),
		})
		return
	}
	if entry.ExpirationDate != "" {
		exp, ok := parseExpirationDate(entry.ExpirationDate)
		if !ok {
			p.logger().WarnContext(ctx, "llm model has unparseable expiration_date",
				"role", target.Role, "model", target.Model, "expiration_date", entry.ExpirationDate)
			return
		}
		nowFn := p.Now
		if nowFn == nil {
			nowFn = time.Now
		}
		today := nowFn().UTC().Truncate(hoursPerDay * time.Hour)
		warnWithin := p.WarnWithin
		if warnWithin <= 0 {
			warnWithin = probeWarnWindow
		}
		if !exp.After(today.Add(warnWithin)) {
			days := int(exp.Sub(today).Hours() / hoursPerDay)
			p.logger().WarnContext(ctx, "llm model expiring soon",
				"role", target.Role, "model", target.Model,
				"expiration_date", entry.ExpirationDate, "days_left", days)
			p.Health.ReportProbeFinding(ctx, target.Role, target.Model, "expiring", card.Card{
				Tone:  card.Warn,
				Title: fmt.Sprintf("LLM model %s expires on %s", target.Model, entry.ExpirationDate),
				Body: fmt.Sprintf(
					"Role: %s · Model %q is scheduled for retirement on %s (%d days remaining). "+
						"Switch to a replacement model before it returns 404.",
					target.Role, target.Model, entry.ExpirationDate, days,
				),
			})
			return
		}
	}
	p.Health.ClearProbeFindings(target.Role, target.Model)
}

func lookupCatalogModel(catalog map[string]modelCatalogEntry, model string) (modelCatalogEntry, bool) {
	if entry, ok := catalog[model]; ok {
		return entry, true
	}
	for _, suffix := range []string{":nitro", ":floor", ":online", ":exacto"} {
		if base, cut := strings.CutSuffix(model, suffix); cut {
			if entry, ok := catalog[base]; ok {
				return entry, true
			}
		}
	}
	return modelCatalogEntry{}, false
}

func parseExpirationDate(raw string) (time.Time, bool) {
	for _, layout := range []string{time.DateOnly, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Truncate(hoursPerDay * time.Hour), true
		}
	}
	return time.Time{}, false
}

func (p *ModelProbe) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.New(slog.DiscardHandler)
}
