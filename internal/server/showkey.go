package server

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/minz1/mendarr/internal/db"
)

func showGroupKey(inc *db.Incident) string {
	if inc == nil {
		return ""
	}
	if inc.Media != nil && inc.Media.TmdbID > 0 && inc.Media.MediaType != "" {
		return fmt.Sprintf("tmdb:%s:%d", inc.Media.MediaType, inc.Media.TmdbID)
	}
	return strings.ToLower(showName(inc.Title))
}

func showName(title string) string {
	words := strings.Fields(title)
	if name, ok := trimAtEpisode(words); ok {
		return name
	}
	if sepWords := splitSeparators(title); len(sepWords) > len(words) {
		if name, ok := trimAtEpisode(sepWords); ok {
			return name
		}
	}
	return strings.Join(words, " ")
}

func trimAtEpisode(words []string) (string, bool) {
	for i, w := range words {
		if i > 0 && startsEpisode(words[i:], w) {
			return strings.TrimRight(strings.Join(words[:i], " "), " -–—:·,("), true
		}
	}
	return "", false
}

func splitSeparators(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '.' || r == '_'
	})
}

func startsEpisode(rest []string, word string) bool {
	w := strings.ToLower(strings.Trim(word, "()[]-–—:·,"))
	if w == "season" || w == "episode" {
		return len(rest) > 1 && leadingDigits(rest[1]) > 0
	}
	if after, ok := strings.CutPrefix(w, "s"); ok {
		n := leadingDigits(after)
		return n > 0 && (n == len(after) || after[n] == 'e')
	}
	n := leadingDigits(w)
	return n > 0 && n < len(w)-1 && w[n] == 'x' && leadingDigits(w[n+1:]) > 0
}

func leadingDigits(s string) int {
	for i, r := range s {
		if !unicode.IsDigit(r) {
			return i
		}
	}
	return len(s)
}
