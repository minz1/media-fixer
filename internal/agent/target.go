package agent

import (
	"context"
	"strings"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

const (
	streamTypeAudio  = "Audio"
	langUndetermined = "und"
	noAudioTracks    = "none"
	unreadableBefore = "unreadable before the fix"
)

type targetRank int

const (
	rankNone targetRank = iota
	rankSeries
	rankSingle
	rankProbed
	rankWritten
)

type mediaTarget struct {
	itemID  string
	broken  string
	title   string
	season  int
	episode int
}

type targetTracker struct {
	target   mediaTarget
	rank     targetRank
	captured mediaTarget
	preFix   *FixSignature
	mutated  bool
}

func (t *targetTracker) noteItem(id string, rank targetRank) {
	if id != "" && rank >= t.rank {
		t.target.itemID, t.rank = id, rank
	}
}

func (t *targetTracker) noteItems(items []client.JellyfinItem) {
	if len(items) != 1 {
		return
	}
	rank := rankSingle
	if items[0].Type == itemSeries {
		rank = rankSeries
	}
	t.noteItem(items[0].ID, rank)
}

func (t *targetTracker) noteArr(status *MediaStatusResult, args map[string]any) {
	t.target.title = status.Title
	t.target.season, t.target.episode = noArgValue, noArgValue
	if status.MediaType == client.ReplaceMediaTV && status.foundEpisode {
		t.target.season = intArgOrSentinel(args, paramSeason)
		t.target.episode = intArgOrSentinel(args, paramEpisode)
	}
}

func (t *targetTracker) noteRead(tool string, args map[string]any, result any, err error) {
	itemID, _ := args[paramItemID].(string)
	switch tool {
	case toolJellyfinPlayback, toolStreamAlignment:
		if err == nil || client.JellyfinRejected(err) {
			t.noteItem(itemID, rankProbed)
		}
		return
	case toolJellyfinListEpisodes:
		if err == nil {
			t.noteItem(itemID, rankSeries)
		}
	}
	if err != nil {
		return
	}
	switch res := result.(type) {
	case []client.JellyfinItem:
		t.noteItems(res)
	case *BoundedEpisodesResult:
		t.noteItems(res.Episodes)
	case *MediaStatusResult:
		t.noteArr(res, args)
	case *mediaagentapi.DDTestResult:
		if unreadableProbe(res) {
			t.target.broken, _ = args[paramFilePath].(string)
		}
	}
}

func (o *runObservations) baseline(claimed *FixSignature) *FixSignature {
	if o.Target.preFix != nil {
		return o.Target.preFix
	}
	return claimed
}

func tracksMediaTarget(inc *db.Incident) bool {
	if inc.JellyfinItemID != "" {
		return false
	}
	switch routeFor(inc) {
	case WhatCantPlay, WhatBuffering, WhatMissingMedia, WhatAudio, whatOtherMedia:
		return true
	}
	return false
}

func (a *Agent) captureBeforeMutation(
	ctx context.Context, inc *db.Incident, obs *runObservations, args map[string]any,
) {
	if obs == nil || obs.Target.mutated || !tracksMediaTarget(inc) {
		return
	}
	t := &obs.Target
	if id, _ := args[paramItemID].(string); id != "" {
		rank := rankWritten
		if a.disp != nil && a.disp.Jellyfin.Configured() {
			if info, err := a.disp.Jellyfin.ItemInfo(ctx, id); err == nil && info.Type == itemSeries {
				rank = rankSeries
			}
		}
		t.noteItem(id, rank)
	}
	if t.target == (mediaTarget{}) || (t.preFix != nil && t.target == t.captured) {
		return
	}
	title, details := inc.Title, inc.Title+" "+inc.Details
	season, episode := noArgValue, noArgValue
	if t.target.title != "" {
		title, season, episode = t.target.title, t.target.season, t.target.episode
	}
	sig, _ := a.captureBaselineForTarget(ctx, baselineTarget{
		itemID:       t.target.itemID,
		title:        title,
		details:      details,
		season:       season,
		episode:      episode,
		forceEpisode: episode >= 0,
	})
	if t.target.title != "" {
		sig.ArrTitle = title
	}
	if sig.Unprobed && t.target.broken != "" {
		sig.Path, sig.DDError = t.target.broken, unreadableBefore
	}
	t.preFix, t.captured = keepAudioTracks(inc.What, sig), t.target
}

func keepAudioTracks(what string, sig *FixSignature) *FixSignature {
	if what != WhatAudio {
		sig.AudioTracks = ""
	}
	return sig
}

func audioTracksOf(streams []client.MediaStream) string {
	var langs []string
	for _, s := range streams {
		if s.Type != streamTypeAudio {
			continue
		}
		lang := strings.ToLower(strings.TrimSpace(s.Language))
		if _, iso3, ok := langCodes(lang); ok {
			lang = iso3
		}
		if lang == "" {
			lang = langUndetermined
		}
		langs = append(langs, lang)
	}
	if len(langs) == 0 {
		return noAudioTracks
	}
	return strings.Join(langs, ",")
}

func audioGained(pre, post string) bool {
	if pre == "" || post == "" || post == noAudioTracks {
		return false
	}
	if pre == noAudioTracks {
		return true
	}
	had := map[string]int{}
	for lang := range strings.SplitSeq(pre, ",") {
		had[lang]++
	}
	for lang := range strings.SplitSeq(post, ",") {
		had[lang]--
		if lang != langUndetermined && had[lang] < 0 {
			return true
		}
	}
	return false
}
