package discord_test

import (
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/minz1/mendarr/internal/discord"
)

func titlelessReport(what string) *discordgo.InteractionCreate {
	i := reportInteraction("")
	i.Data = discordgo.ApplicationCommandInteractionData{
		Name: "report",
		Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: "what", Type: discordgo.ApplicationCommandOptionString, Value: what},
			{Name: "details", Type: discordgo.ApplicationCommandOptionString, Value: "it stops"},
		},
	}
	return i
}

func TestReport_MediaProblemsNeedATitle(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"cant_play", "buffering", "subtitles", "audio", "missing_media"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			b, api, d := reportEnv(t)
			discord.OnInteractionForTest(b, titlelessReport(what))
			rs := api.respondList()
			if len(rs) != 1 {
				t.Fatalf("responses = %d, want 1", len(rs))
			}
			if got := ephemeralContent(t, rs[0]); got != "Please add the movie or show title and send /report again." {
				t.Errorf("content = %q", got)
			}
			incs, err := d.ListIncidents(t.Context(), "", 10, 0)
			if err != nil || len(incs) != 0 {
				t.Errorf("incidents = %d (err %v), want none", len(incs), err)
			}
		})
	}
}

func TestReport_BlankTitleIsRefused(t *testing.T) {
	t.Parallel()
	b, api, d := reportEnv(t)
	discord.OnInteractionForTest(b, reportInteraction("   "))
	if rs := api.respondList(); len(rs) != 1 {
		t.Fatalf("responses = %d, want 1", len(rs))
	}
	incs, err := d.ListIncidents(t.Context(), "", 10, 0)
	if err != nil || len(incs) != 0 {
		t.Errorf("incidents = %d (err %v), want none", len(incs), err)
	}
}

func TestReport_LoginAndOtherNeedNoTitle(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"login_failed", "other"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			b, _, d := reportEnv(t)
			discord.OnInteractionForTest(b, titlelessReport(what))
			incs, err := d.ListIncidents(t.Context(), "", 10, 0)
			if err != nil || len(incs) != 1 {
				t.Fatalf("incidents = %d (err %v), want one", len(incs), err)
			}
			if incs[0].Title != "" || incs[0].What != what {
				t.Errorf("stored title %q what %q", incs[0].Title, incs[0].What)
			}
		})
	}
}
