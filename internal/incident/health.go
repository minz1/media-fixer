package incident

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/livecheck"
)

type HealthProvider interface {
	Snapshot() livecheck.HealthSnapshot
	Refresh(ctx context.Context) (livecheck.HealthSnapshot, error)
}

func (s *Service) SetHealthProvider(p HealthProvider) {
	s.health = p
}

func (s *Service) recordIntakeHealth(ctx context.Context, incidentID string) {
	if s.health == nil {
		return
	}
	snap := s.health.Snapshot()
	if snap.DegradedCount() == 0 {
		return
	}
	degraded, err := snap.DegradedJSON()
	if err == nil {
		err = s.db.SetIncidentHealth(ctx, db.IncidentHealth{IncidentID: incidentID, Degraded: degraded})
	}
	if err != nil {
		s.log.WarnContext(ctx, "record service health at intake", "incident", incidentID, "error", err)
	}
}

func (s *Service) holdForDependency(ctx context.Context, inc *db.Incident, gen int64) bool {
	if s.health == nil || s.agent == nil {
		return false
	}
	if blockedReason(inc, s.health.Snapshot()) == "" {
		return false
	}
	snap, err := s.health.Refresh(ctx)
	if err != nil {
		return ctx.Err() != nil
	}
	reason := blockedReason(inc, snap)
	if reason == "" {
		return false
	}
	gate := s.gateFor(ctx, inc.ID, gen)
	if s.stopBeforeRetry(ctx, inc, gate) {
		return true
	}
	if err = gate.Claim(ctx); err != nil {
		if errors.Is(err, lifecycle.ErrPaused) {
			s.park(ctx, inc, gen)
		} else {
			s.log.InfoContext(ctx, "held run could not claim the incident", "incident", inc.ID, "error", err)
		}
		return true
	}
	s.log.InfoContext(ctx, "run held, a required service is offline", "incident", inc.ID, "reason", reason)
	s.attemptFinished(ctx, gate, agent.RunExit{
		State: agent.RunConcluded, Started: true,
		Finding: &agent.DiagnosticResult{
			RootCause:        reason,
			Confidence:       "high",
			PrimaryAction:    agent.EscalateManualInvestigation,
			PrimaryReason:    reason,
			EscalateAction:   agent.EscalateManualInvestigation,
			RequiresApproval: true,
			Outcome:          agent.DiagnosisOutcome{Kind: agent.DiagnosisManual},
		},
	})
	s.escalate(ctx, inc, gen, lifecycle.ReasonNeedsOwner, ownerCard(inc, card.Warn, fmt.Sprintf(
		"⚠️ **%s** (#%s) is waiting on a service.", inc.Title, inc.ShortID(),
	), reason+" Rerun once it is back."))
	return true
}

func blockedReason(inc *db.Incident, snap livecheck.HealthSnapshot) string {
	switch inc.What {
	case agent.WhatSubtitles:
		if h, ok := snap.Service(livecheck.ServiceBazarr); ok && h.Status == livecheck.ServiceOffline {
			return offlineReason([]string{h.Label}, "subtitle search/resync")
		}
	case agent.WhatMissingMedia:
		return offlineReason(offlineArrs(inc, snap), "the missing media search")
	case agent.WhatAudio:
		return offlineReason(offlineArrs(inc, snap), "release comparison and replacement")
	}
	return ""
}

func offlineArrs(inc *db.Incident, snap livecheck.HealthSnapshot) []string {
	names := []string{livecheck.ServiceSonarr, livecheck.ServiceRadarr}
	if inc.Media != nil {
		switch inc.Media.MediaType {
		case db.MediaTV:
			names = []string{livecheck.ServiceSonarr}
		case db.MediaMovie:
			names = []string{livecheck.ServiceRadarr}
		}
	}
	var offline []string
	for _, name := range names {
		h, ok := snap.Service(name)
		if !ok || h.Status == livecheck.ServiceUnconfigured {
			continue
		}
		if h.Status != livecheck.ServiceOffline {
			return nil
		}
		offline = append(offline, h.Label)
	}
	return offline
}

func offlineReason(services []string, work string) string {
	if len(services) == 0 {
		return ""
	}
	verb, recovery := "is", services[0]+" recovers"
	if len(services) > 1 {
		verb, recovery = "are", "they recover"
	}
	return fmt.Sprintf("%s %s currently offline — %s cannot run until %s.",
		strings.Join(services, " and "), verb, work, recovery)
}
