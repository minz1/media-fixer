package incident_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident/lifecycle"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
)

func TestHandleAgentError_LLMConfigSendsOneAlertForNIncidents(t *testing.T) {
	t.Parallel()
	notif := &captureNotifier{}
	fx := newEscalationFixtureNotifier(t, newEscalationAgent(), notif)

	ce := &agent.LLMConfigError{
		Role:       agent.LLMRoleAgent,
		Model:      "google/gemini-2.5-flash",
		StatusCode: http.StatusNotFound,
		Message:    "google/gemini-2.5-flash is no longer available",
	}

	titles := []string{"Batman", "Dune", "Matrix"}
	ids := make([]string, 0, len(titles))
	for _, title := range titles {
		inc := &db.Incident{Status: db.StatusInvestigating, Source: "discord", What: "cant_play", Title: title}
		lifecycletest.Incident(t, fx.db, inc)
		ids = append(ids, inc.ID)
		fx.svc.RouteExitForTest(context.Background(), inc, agent.RunExit{
			State: agent.RunLLMFailed, Err: ce, Started: true,
		})
	}

	for _, id := range ids {
		s := routeSnap(t, fx, id)
		if s.Status != lifecycle.ManualTestNeeded || s.Reason != lifecycle.ReasonAgentError {
			t.Errorf("incident %s = %s/%q, want manual_test_needed/agent_error", id, s.Status, s.Reason)
		}
	}

	fx.svc.FlushOutboxForTest(context.Background(), time.Now())
	if len(notif.cards) != 1 {
		t.Fatalf("owner cards = %d (%+v), want 1 deduplicated LLM misconfigured card", len(notif.cards), notif.cards)
	}
	if !strings.Contains(notif.cards[0].Title, "LLM misconfigured: 404") {
		t.Errorf("owner card title = %q", notif.cards[0].Title)
	}
}
