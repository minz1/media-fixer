package discord_test

import (
	"testing"

	"github.com/minz1/mendarr/internal/discord"
)

func TestReportCommand_OffersBuffering(t *testing.T) {
	t.Parallel()
	cmd := discord.ReportCommandForTest()
	for _, opt := range cmd.Options {
		if opt.Name != "what" {
			continue
		}
		for _, c := range opt.Choices {
			if c.Value == "buffering" {
				if c.Name != "It plays but buffers / low quality" {
					t.Errorf("buffering choice name = %q", c.Name)
				}
				return
			}
		}
		t.Fatalf("what choices = %+v, want a buffering choice", opt.Choices)
	}
	t.Fatal("report command has no what option")
}

func TestG1_ReportOffersSubtitles(t *testing.T) {
	t.Parallel()
	for _, opt := range discord.ReportCommandForTest().Options {
		if opt.Name != "what" {
			continue
		}
		for _, c := range opt.Choices {
			if c.Name == "Subtitles" && c.Value == "subtitles" {
				return
			}
		}
		t.Fatalf("what choices = %+v, want Subtitles", opt.Choices)
	}
	t.Fatal("report command has no what option")
}

func TestReportCommand_OffersAudioAndOptionalTitle(t *testing.T) {
	t.Parallel()
	cmd := discord.ReportCommandForTest()
	optionalSeen, audio := false, false
	for _, opt := range cmd.Options {
		if opt.Required && optionalSeen {
			t.Errorf("required option %q follows an optional one; Discord rejects that", opt.Name)
		}
		optionalSeen = optionalSeen || !opt.Required
		if opt.Name == "title" && opt.Required {
			t.Error("title must be optional")
		}
		for _, c := range opt.Choices {
			audio = audio || (c.Name == "Audio" && c.Value == "audio")
		}
	}
	if !audio {
		t.Error("what has no Audio choice")
	}
}
