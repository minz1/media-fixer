package agent

import (
	"context"
	"slices"
	"strings"

	"github.com/minz1/mendarr/internal/db"
)

const whatOtherMedia = "other_media"

const (
	serviceJellyfin  = "jellyfin"
	serviceDecypharr = "decypharr"
)

func hasMediaSubject(itemID, title string) bool {
	return itemID != "" || strings.TrimSpace(title) != ""
}

func routeFor(inc *db.Incident) string {
	if inc.What == WhatOther && hasMediaSubject(inc.JellyfinItemID, inc.Title) {
		return whatOtherMedia
	}
	return inc.What
}

func restartedServices(calls []CallRecord) []string {
	var out []string
	for _, call := range calls {
		if call.Status != outcomeApplied {
			continue
		}
		switch call.Tool {
		case toolRestartJellyfin:
			out = append(out, serviceJellyfin)
		case toolRestartDecypharr:
			out = append(out, serviceDecypharr)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func InfraVerification(inc *db.Incident, result *DiagnosticResult) ([]string, bool) {
	services := slices.Clone(result.RestartedServices)
	switch {
	case inc.What == WhatLoginFailed:
		if len(services) > 0 && !slices.Contains(services, serviceJellyfin) {
			services = append(services, serviceJellyfin)
		}
		return services, true
	case inc.What != WhatOther:
		return nil, false
	case !hasMediaSubject(inc.JellyfinItemID, inc.Title):
		return services, true
	}
	resolved := inc.JellyfinItemID != "" || result.VerifyItemID != ""
	return services, len(services) > 0 && !resolved
}

func (a *Agent) VerifyInfra(ctx context.Context, services []string) bool {
	if a.disp == nil {
		return false
	}
	if len(services) == 0 {
		services = a.disp.configuredServices()
	}
	for _, service := range services {
		if err := a.disp.serviceHealthy(ctx, service); err != nil {
			a.log.WarnContext(ctx, "service health check failed", "service", service, "error", err)
			return false
		}
	}
	return len(services) > 0
}

func (d *Dispatcher) configuredServices() []string {
	var out []string
	if d.Jellyfin.Configured() {
		out = append(out, serviceJellyfin)
	}
	if d.Decypharr.Configured() {
		out = append(out, serviceDecypharr)
	}
	return out
}

const decypharrMountPath = "/mnt/decypharr"

func (d *Dispatcher) serviceHealthy(ctx context.Context, service string) error {
	if service == serviceDecypharr {
		if detail, ok := needDecypharr(d); !ok {
			return refuse(detail)
		}
		if _, err := d.Decypharr.RepairStatus(ctx); err != nil {
			return err
		}
		return d.decypharrMountHealthy(ctx)
	}
	if detail, ok := needJellyfin(d); !ok {
		return refuse(detail)
	}
	return d.jellyfinServing(ctx)
}

func (d *Dispatcher) decypharrMountHealthy(ctx context.Context) error {
	if !d.MediaAgent.Configured() {
		return nil
	}
	disk, err := d.MediaAgent.DiskUsage(ctx)
	if err != nil {
		return err
	}
	for _, m := range disk.Mounts {
		if m.Path != decypharrMountPath {
			continue
		}
		if !m.Accessible || !m.IsMountPoint {
			return refuse("decypharr mount is not accessible or not mounted")
		}
	}
	return nil
}
