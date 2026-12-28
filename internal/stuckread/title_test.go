package stuckread_test

import (
	"testing"

	"github.com/minz1/mendarr/internal/stuckread"
)

func TestTitle(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"/mnt/decypharr/__all__/Show.S01.1080p/e1.mkv": "Show.S01.1080p",
		"/data/downloads/sonarr/Show.S01/e1.mkv":       "Show.S01 [sonarr]",
		"/data/downloads/custom-tv/Show.S01/e1.mkv":    "Show.S01 [custom-tv]",
		"/data/downloads/sonarr/Show.S01/sub/e1.mkv":   "Show.S01 [sonarr]",
		"/data/downloads/radarr/Film (2020).mkv":       "Film (2020).mkv [radarr]",
		"/data/downloads/stray.mkv":                    "stray.mkv",
		"/data/media/tv/Show/S01/e1.mkv":               "e1.mkv",
		"/mnt/decypharr/__all__/e1.mkv":                "e1.mkv",
	}
	for path, want := range cases {
		if got := stuckread.Title(path); got != want {
			t.Errorf("Title(%q) = %q, want %q", path, got, want)
		}
	}
}
