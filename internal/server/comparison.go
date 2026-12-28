package server

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
)

type releaseRow struct {
	Current    bool
	Title      string
	Indexer    string
	Quality    string
	Audio      string
	Wanted     bool
	Subtitles  string
	Score      string
	Delta      string
	DeltaTone  string
	Size       int64
	Cached     string
	Rejections []string
}

type comparisonView struct {
	Wanted         string
	Shown          int
	Total          int
	CurrentProblem string
	SearchProblem  string
	Note           string
	Rows           []releaseRow
}

func splitReplacePlan(plan any) (*client.ReplacePlan, *comparisonView) {
	switch p := plan.(type) {
	case *client.ReplacePlan:
		return p, nil
	case *agent.AudioSwapPlan:
		return p.ReplacePlan, newComparisonView(p)
	}
	return nil, nil
}

func newComparisonView(p *agent.AudioSwapPlan) *comparisonView {
	c := p.Comparison
	if c == nil {
		return nil
	}
	v := &comparisonView{
		Wanted: c.WantedLanguage, Shown: len(c.Candidates), Total: c.TotalCandidates,
		SearchProblem: c.Problem, Note: p.Note,
	}
	if cur := c.Current; cur != nil {
		v.CurrentProblem = cur.Problem
		if cur.Filename != "" {
			v.Rows = append(v.Rows, currentRow(cur))
		}
	}
	for i := range c.Candidates {
		v.Rows = append(v.Rows, candidateRow(&c.Candidates[i]))
	}
	return v
}

func currentRow(cur *agent.CurrentRelease) releaseRow {
	row := releaseRow{Current: true, Title: cur.Filename, Audio: trackList(cur.Audio), Size: cur.Size}
	if cur.SubtitleCount > 0 {
		row.Subtitles = strconv.Itoa(cur.SubtitleCount)
		if langs := trackLanguages(cur.Subtitles); langs != "" {
			row.Subtitles += " (" + langs + ")"
		}
	}
	if cur.CustomFormatScore != nil {
		row.Score = strconv.Itoa(*cur.CustomFormatScore)
	}
	return row
}

func candidateRow(c *agent.ReleaseCandidate) releaseRow {
	row := releaseRow{
		Title: c.Title, Indexer: c.Indexer, Quality: c.Quality, Size: c.Size, Cached: c.Cached,
		Audio: strings.Join(c.Languages, ", "), Wanted: c.HasWantedLanguage != nil && *c.HasWantedLanguage,
		Score: strconv.Itoa(c.CustomFormatScore), Rejections: c.Rejections,
	}
	if c.CurrentRelease {
		row.Rejections = append([]string{"same release as the current file"}, c.Rejections...)
	}
	if c.ScoreDelta != nil {
		row.Delta, row.DeltaTone = signedDelta(*c.ScoreDelta)
	}
	return row
}

func signedDelta(n int) (string, string) {
	switch {
	case n > 0:
		return fmt.Sprintf("+%d", n), toneGreen
	case n < 0:
		return strconv.Itoa(n), toneRed
	}
	return "0", toneGray
}

func trackList(tracks []agent.MediaTrack) string {
	parts := make([]string, 0, len(tracks))
	for _, t := range tracks {
		label := strings.TrimSpace(trackLanguage(t) + " " + t.Codec)
		if t.Default && len(tracks) > 1 {
			label += " (default)"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func trackLanguages(tracks []agent.MediaTrack) string {
	var langs []string
	seen := map[string]bool{}
	for _, t := range tracks {
		if lang := trackLanguage(t); !seen[lang] {
			seen[lang] = true
			langs = append(langs, lang)
		}
	}
	return strings.Join(langs, ", ")
}

func trackLanguage(t agent.MediaTrack) string {
	if t.Language == "" {
		return "und"
	}
	return t.Language
}
