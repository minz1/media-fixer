package server_test

import (
	"testing"

	"github.com/minz1/mendarr/internal/server"
)

func TestShowName(t *testing.T) {
	t.Parallel()
	for title, want := range map[string]string{
		"Link Click S01E04 has no English audio": "Link Click",
		"Link Click s01e04":                      "Link Click",
		"Severance (S02)":                        "Severance",
		"Severance - Season 2 stuck":             "Severance",
		"Doctor Who 2x05 skips":                  "Doctor Who",
		"The Boys Episode 3":                     "The Boys",
		"The.Boys.S01E03":                        "The Boys",
		"The_Boys_S01E03":                        "The Boys",
		"Dune: Part Two":                         "Dune: Part Two",
		"Open Season":                            "Open Season",
		"Four Season Hotel":                      "Four Season Hotel",
		"S01E01":                                 "S01E01",
		"1080x":                                  "1080x",
		"  Spaced   Out  ":                       "Spaced Out",
		"":                                       "",
	} {
		if got := server.ShowName(title); got != want {
			t.Errorf("ShowName(%q) = %q, want %q", title, got, want)
		}
	}
}
