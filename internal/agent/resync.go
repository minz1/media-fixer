package agent

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/client"
)

const (
	toolBazarrResync                = "bazarr_resync_subtitle"
	phraseResync                    = "resyncing subtitles"
	resyncGuardWindow               = 24 * time.Hour
	resyncStatusStarted             = "started"
	defaultResyncVerifyAfterSeconds = 120
	paramPath                       = "path"
	bytesPerGB                      = 1 << 30
)

type BazarrResyncResult struct {
	Submitted bool   `json:"submitted,omitempty"`
	Status    string `json:"status,omitempty"`
	Synced    bool   `json:"synced"`
	Summary   string `json:"summary"`
	Language  string `json:"language"`
	Path      string `json:"path,omitempty"`
	Offset    string `json:"offset,omitempty"`
	Waited    string `json:"waited,omitempty"`
	Target    string `json:"target,omitempty"`
	Baseline  int    `json:"baseline,omitempty"`
	SeriesID  int    `json:"series_id,omitempty"`
	EpisodeID int    `json:"episode_id,omitempty"`
	MovieID   int    `json:"movie_id,omitempty"`
	Movie     bool   `json:"movie,omitempty"`
	Title     string `json:"title,omitempty"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
}

func (r *BazarrResyncResult) coversEpisode(info *client.ItemInfo) bool {
	return r != nil && !r.Movie && strings.EqualFold(r.Title, info.SeriesName) &&
		r.Season == info.Season && r.Episode == info.Episode
}

func (r *BazarrResyncResult) coversMovie(info *client.ItemInfo) bool {
	return r != nil && r.Movie && strings.EqualFold(r.Title, info.Name)
}

type ResyncCheck struct {
	Target   client.BazarrTarget
	Path     string
	Baseline int
	ItemID   string
	Language string
}

type ResyncProbe string

const (
	ResyncFixed   ResyncProbe = "fixed"
	ResyncNotYet  ResyncProbe = "not_yet"
	ResyncUnknown ResyncProbe = "unknown"
)

type ResyncProbeResult struct {
	Status  ResyncProbe
	Synced  bool
	Offset  string
	Summary string
}

var resyncOffsetRE = regexp.MustCompile(`offset of (-?[0-9.]+) seconds`)

func resyncOffset(description string) string {
	m := resyncOffsetRE.FindStringSubmatch(description)
	if m == nil {
		return ""
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%+.1f s", v)
}

func resyncLangLabel(lang string) string {
	if iso1, _, ok := langCodes(lang); ok {
		return iso1
	}
	return lang
}

func (a *Agent) VerifyResync(ctx context.Context, check ResyncCheck) ResyncProbeResult {
	if a.disp == nil || a.disp.Bazarr == nil || check.Path == "" {
		return ResyncProbeResult{Status: ResyncUnknown, Summary: "Could not read Bazarr sync state"}
	}
	base := path.Base(check.Path)
	count, latest, err := a.disp.Bazarr.SyncHistory(ctx, check.Target, check.Path)
	if err != nil {
		return ResyncProbeResult{
			Status:  ResyncUnknown,
			Summary: fmt.Sprintf("Could not read Bazarr sync state for %s", base),
		}
	}
	if count <= check.Baseline {
		return ResyncProbeResult{
			Status:  ResyncNotYet,
			Summary: fmt.Sprintf("Bazarr did not report a finished sync of %s before verification timed out", base),
		}
	}
	offset := resyncOffset(latest)
	if check.ItemID == "" || !a.VerifySubtitle(ctx, check.ItemID, SubtitleLanguage(check.Language)) {
		return ResyncProbeResult{
			Status: ResyncNotYet,
			Offset: offset,
			Summary: fmt.Sprintf(
				"Subtitle resync finished in Bazarr for %s, but subtitle extraction verification failed",
				base,
			),
		}
	}
	lang := resyncLangLabel(check.Language)
	summary := fmt.Sprintf("Resynced %s subtitles to the audio", lang)
	if offset != "" {
		summary = fmt.Sprintf("Resynced %s subtitles to the audio (offset %s)", lang, offset)
	}
	return ResyncProbeResult{
		Status:  ResyncFixed,
		Synced:  true,
		Offset:  offset,
		Summary: summary,
	}
}

func resyncToolSpec() toolSpec {
	return toolSpec{
		Name: toolBazarrResync,
		Def: &openai.FunctionDefinition{
			Name: toolBazarrResync,
			Description: "Only for a subtitles-out-of-sync report, after bazarr_search_subtitles did not fix it: ask " +
				"Bazarr to align the one external subtitle file of this language to the audio. Rewrites that " +
				"subtitle file in place asynchronously and returns immediately with submitted=true; complete " +
				"diagnosis with verify_subtitle_language, verify_item_id, and verify_after_seconds (e.g. 120) so " +
				"deferred verification observes completion. Give season and episode for tv.",
			Parameters: jsonSchema(map[string]any{
				paramMediaType: param("string", "tv|movie"),
				paramTitle:     param("string", "Series or movie title"),
				paramSeason:    param("integer", "Season number (tv only)"),
				paramEpisode:   param("integer", "Episode number (tv only)"),
				paramLanguage:  param("string", "Subtitle language to resync (en, eng or english)"),
			}, []string{paramMediaType, paramTitle, paramLanguage}),
		},
		Risk:       riskWrite,
		Impact:     impactItem,
		Handler:    (*Dispatcher).dispatchBazarrResync,
		UserPhrase: phraseResync,
	}
}

func (d *Dispatcher) videoSize(ctx context.Context, target client.BazarrTarget, season int) (int64, error) {
	if target.Movie {
		files, err := d.Radarr.GetMovieFiles(ctx, target.MovieID)
		if err != nil {
			return 0, refuse("could not read the movie file size: " + err.Error())
		}
		if len(files) != 1 {
			return 0, refuse(fmt.Sprintf("radarr lists %d files for this movie, want exactly one", len(files)))
		}
		return files[0].Size, nil
	}
	episodes, err := d.Sonarr.GetEpisodes(ctx, target.SeriesID, season)
	if err != nil {
		return 0, refuse("could not read the episode file: " + err.Error())
	}
	fileID := 0
	for _, ep := range episodes {
		if ep.ID == target.EpisodeID {
			fileID = ep.EpisodeFileID
		}
	}
	if fileID == 0 {
		return 0, refuse("sonarr has no file for this episode")
	}
	files, err := d.Sonarr.GetEpisodeFiles(ctx, target.SeriesID)
	if err != nil {
		return 0, refuse("could not read the episode file size: " + err.Error())
	}
	for _, f := range files {
		if f.ID == fileID {
			return f.Size, nil
		}
	}
	return 0, refuse("sonarr does not list this episode's file")
}

func resyncSidecar(subs []client.BazarrSubtitle, iso1 string) (client.BazarrSubtitle, error) {
	var plain, hi []client.BazarrSubtitle
	for _, s := range subs {
		switch strings.ToLower(path.Ext(s.Path)) {
		case ".srt", ".ass", ".ssa":
		default:
			continue
		}
		if s.Code2 != iso1 || s.Forced {
			continue
		}
		if s.HI {
			hi = append(hi, s)
		} else {
			plain = append(plain, s)
		}
	}
	pick := plain
	if len(pick) == 0 {
		pick = hi
	}
	if len(pick) != 1 {
		return client.BazarrSubtitle{}, refuse(fmt.Sprintf(
			"want exactly one external %s .srt, .ass or .ssa subtitle that is not forced, found %d", iso1, len(pick)))
	}
	return pick[0], nil
}

func (d *Dispatcher) resyncedRecently(ctx context.Context, subPath string) error {
	if d.Attempts == nil {
		return refuse("resync attempt history is unavailable")
	}
	attempts, err := d.Attempts.AttemptsSince(ctx, toolBazarrResync, time.Now().Add(-resyncGuardWindow))
	if err != nil {
		return refuse("could not read earlier resync attempts: " + err.Error())
	}
	for _, a := range attempts {
		if p, _ := a.Params[paramPath].(string); p == subPath {
			return refuse("this subtitle was already resynced in the last 24 hours")
		}
	}
	return nil
}

func (d *Dispatcher) dispatchBazarrResync(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	language, _ := args[paramLanguage].(string)
	iso1, _, known := langCodes(language)
	if !known {
		return nil, refuseCause(ErrUnknownLanguage)
	}
	if c.scope.What != WhatSubtitles {
		return nil, refuse("resync only runs on a subtitles report")
	}
	scratch := &BazarrSearchResult{}
	target, key, err := d.bazarrTarget(ctx, args, scratch)
	if err != nil {
		return nil, err
	}
	size, err := d.videoSize(ctx, target, scratch.Season)
	if err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, refuse("the video file size is unknown")
	}
	if size > d.ResyncMaxBytes {
		return nil, refuse(fmt.Sprintf(
			"the video is %d GB, over the %d GB resync cap", size/bytesPerGB, d.ResyncMaxBytes/bytesPerGB))
	}
	subs, err := d.Bazarr.Subtitles(ctx, target)
	if err != nil {
		return nil, err
	}
	sub, err := resyncSidecar(subs, iso1)
	if err != nil {
		return nil, err
	}
	if err = d.resyncedRecently(ctx, sub.Path); err != nil {
		return nil, err
	}
	baseline, _, err := d.Bazarr.SyncHistory(ctx, target, sub.Path)
	if err != nil {
		return nil, err
	}
	title, _ := args[paramTitle].(string)
	sctx, err := c.act(ctx, map[string]any{
		paramMediaType: args[paramMediaType], paramTitle: title, paramSeason: args[paramSeason],
		paramEpisode: args[paramEpisode], paramLanguage: language, paramPath: sub.Path,
	})
	if err != nil {
		return nil, err
	}
	if err = d.Bazarr.Sync(sctx, target, sub.Path, iso1, sub.HI); err != nil {
		return nil, err
	}
	return &BazarrResyncResult{
		Submitted: true,
		Status:    resyncStatusStarted,
		Summary: fmt.Sprintf(
			"Started %s subtitle resync for %s; verification will check completion",
			iso1,
			path.Base(sub.Path),
		),
		Language:  iso1,
		Path:      sub.Path,
		Target:    key,
		Baseline:  baseline,
		SeriesID:  target.SeriesID,
		EpisodeID: target.EpisodeID,
		MovieID:   target.MovieID,
		Movie:     scratch.Movie,
		Title:     scratch.Title,
		Season:    scratch.Season,
		Episode:   scratch.Episode,
	}, nil
}
