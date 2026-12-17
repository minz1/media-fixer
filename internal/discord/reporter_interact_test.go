package discord_test

import (
	"context"
	"testing"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/discord"
)

func TestInteract_ReporterButtonAllowsNonOwnerAndPassesUserID(t *testing.T) {
	t.Parallel()
	e := newClickEnv(t, "owner-1")
	var gotAction card.Action
	e.handlers[card.KindReporter] = func(_ context.Context, a card.Action) (card.Result, error) {
		gotAction = a
		return card.Result{Line: "ok"}, nil
	}
	e.handlers["inc"] = func(_ context.Context, _ card.Action) (card.Result, error) {
		t.Error("owner handler invoked by non-owner")
		return card.Result{}, nil
	}
	e.start(nil)

	repID, _ := card.Encode(card.Action{Kind: card.KindReporter, Verb: "works", Args: []string{"inc-42"}})
	discord.OnInteractionForTest(e.bot, dmClick("reporter-9", "m-rep", repID))
	if gotAction.Kind != card.KindReporter || gotAction.UserID != "reporter-9" || gotAction.Verb != "works" {
		t.Fatalf("gotAction = %+v, want rep/works with UserID=reporter-9", gotAction)
	}

	ownerID, _ := card.Encode(card.Action{Kind: "inc", Verb: "resolve", Args: []string{"inc-42", "v1"}})
	discord.OnInteractionForTest(e.bot, dmClick("reporter-9", "m-own", ownerID))
	resps := e.click.respondList()
	if len(resps) < 2 || resps[len(resps)-1].Data.Content != msgNotOwner {
		t.Errorf("owner button by non-owner = %+v, want %q", resps, msgNotOwner)
	}
}
