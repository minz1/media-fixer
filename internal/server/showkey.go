package server

import (
	"strings"
	"unicode"
)

func showName(title string) string {
	words := strings.Fields(title)
	for i, w := range words {
		if i > 0 && startsEpisode(words[i:], w) {
			return strings.TrimRight(strings.Join(words[:i], " "), " -–—:·,(")
		}
	}
	return strings.Join(words, " ")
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
