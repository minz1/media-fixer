package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

const (
	releaseSearchBound   = 60 * time.Second
	maxReleaseCandidates = 8
	maxReleaseRejections = 3
	maxComparedTracks    = 24

	cachedYes     = "yes"
	cachedNo      = "no"
	cachedUnknown = "unknown"

	probeStreamAudio    = "audio"
	probeStreamSubtitle = "subtitle"

	swapNote = "Approving deletes the current file, blocklists its release and starts Sonarr/Radarr's own " +
		"search. Sonarr/Radarr picks the release, so it may not be the first candidate listed here."
	swapNoteNoBlocklist = "Approving deletes the current file and starts Sonarr/Radarr's own search without " +
		"blocklisting its release. Sonarr/Radarr picks the release, so it may not be the first candidate listed here."
)

var (
	errSeriesComparison = errors.New("releases are compared per episode, season or movie, not for a whole series")
	errNoCurrentFile    = errors.New("Sonarr/Radarr has no file for this target")
)

type MediaTrack struct {
	Index    int    `json:"index"`
	Codec    string `json:"codec,omitempty"`
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
	Default  bool   `json:"default,omitempty"`
}

type CurrentRelease struct {
	Filename          string       `json:"filename"`
	Path              string       `json:"path"`
	Size              int64        `json:"size"`
	CustomFormatScore *int         `json:"custom_format_score,omitempty"`
	Audio             []MediaTrack `json:"audio"`
	Subtitles         []MediaTrack `json:"subtitles"`
	SubtitleCount     int          `json:"subtitle_count"`
	Problem           string       `json:"problem,omitempty"`
}

type ReleaseCandidate struct {
	Title             string   `json:"title"`
	Indexer           string   `json:"indexer"`
	Protocol          string   `json:"protocol,omitempty"`
	Quality           string   `json:"quality,omitempty"`
	Size              int64    `json:"size"`
	Languages         []string `json:"languages"`
	HasWantedLanguage *bool    `json:"has_wanted_language,omitempty"`
	CustomFormatScore int      `json:"custom_format_score"`
	ScoreDelta        *int     `json:"score_delta,omitempty"`
	Cached            string   `json:"cached"`
	CurrentRelease    bool     `json:"current_release,omitempty"`
	Rejections        []string `json:"rejections,omitempty"`

	hash string
}

type ReleaseComparison struct {
	Current         *CurrentRelease    `json:"current"`
	WantedLanguage  string             `json:"wanted_language,omitempty"`
	Candidates      []ReleaseCandidate `json:"candidates"`
	TotalCandidates int                `json:"total_candidates"`
	Problem         string             `json:"problem,omitempty"`
}

type AudioSwapPlan struct {
	*client.ReplacePlan

	Comparison *ReleaseComparison `json:"comparison"`
	Note       string             `json:"note"`
}

func compareReleasesSpec() toolSpec {
	return toolSpec{
		Name: toolCompareReleases,
		Def: &openai.FunctionDefinition{
			Name: toolCompareReleases,
			Description: "Compare the file Sonarr/Radarr has with the releases its indexers offer now. Returns the " +
				"current file's audio and subtitle tracks, custom format score and size, and the best candidates " +
				"with score delta, languages, size and whether decypharr already has them. Read-only: nothing is " +
				"grabbed. Slow (an interactive indexer search), so call it once per target.",
			Parameters: jsonSchema(map[string]any{
				paramMediaType: param("string", "tv|movie"),
				paramTitle:     param("string", "Series or movie title"),
				paramSeason:    param("integer", "Season number (tv)"),
				paramEpisode:   param("integer", "Episode number (tv; omit to compare season packs)"),
				paramLanguage:  param("string", "Wanted audio language, e.g. en; ranks releases that have it first"),
			}, []string{paramMediaType, paramTitle}),
		},
		Risk:    riskRead,
		Handler: (*Dispatcher).readCompareReleases,
	}
}

func (d *Dispatcher) readCompareReleases(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	params := map[string]any{
		paramMediaType: args[paramMediaType], paramTitle: args[paramTitle],
		paramSeason: args[paramSeason], paramEpisode: args[paramEpisode],
		paramReason: client.ReplaceReasonOther, paramScope: client.ReplaceScopeEpisode,
	}
	if intArgOrSentinel(args, paramEpisode) < 0 {
		params[paramScope] = client.ReplaceScopeSeason
	}
	req, arrClient, err := d.buildReplaceRequest(params)
	if err != nil {
		return nil, err
	}
	if !arrClient.Configured() {
		return nil, fmt.Errorf("no client configured for media_type %q", req.MediaType)
	}
	plan, err := arrClient.PlanReplace(ctx, req)
	if err != nil {
		return nil, err
	}
	language, _ := args[paramLanguage].(string)
	return d.compareReleases(ctx, arrClient, plan, language), nil
}

func (d *Dispatcher) planAudioSwap(ctx context.Context, args map[string]any) (any, error) {
	planned, err := d.planRemoveAndSearch(ctx, args, true)
	if err != nil {
		return nil, err
	}
	plan, ok := planned.(*client.ReplacePlan)
	if !ok {
		return planned, nil
	}
	arrClient := d.Sonarr
	if plan.MediaType == client.ReplaceMediaMovie {
		arrClient = d.Radarr
	}
	language, _ := args[paramLanguage].(string)
	note := swapNote
	if plan.SkipBlocklist {
		note = swapNoteNoBlocklist
	}
	return &AudioSwapPlan{
		ReplacePlan: plan,
		Comparison:  d.compareReleases(ctx, arrClient, plan, language),
		Note:        note,
	}, nil
}

func (d *Dispatcher) compareReleases(
	ctx context.Context, arrClient *client.ArrClient, plan *client.ReplacePlan, language string,
) *ReleaseComparison {
	out := &ReleaseComparison{
		Current:        d.currentRelease(ctx, arrClient, plan),
		WantedLanguage: strings.TrimSpace(language),
		Candidates:     []ReleaseCandidate{},
	}
	sctx, cancel := context.WithTimeout(ctx, releaseSearchBound)
	defer cancel()
	releases, err := searchReleases(sctx, arrClient, plan)
	if err != nil {
		out.Problem = "release search failed: " + client.RedactCredentials(err.Error())
		return out
	}
	if plan.Scope == client.ReplaceScopeSeason {
		releases = slices.DeleteFunc(releases, func(r client.Release) bool { return !r.FullSeason })
	}
	currentGrabs := latestGrabs(plan)
	out.TotalCandidates = len(releases)
	all := make([]ReleaseCandidate, 0, len(releases))
	for i := range releases {
		all = append(all, candidateOf(&releases[i], currentGrabs, out.Current.CustomFormatScore, out.WantedLanguage))
	}
	slices.SortStableFunc(all, compareCandidates)
	out.Candidates = all[:min(len(all), maxReleaseCandidates)]
	for i := range out.Candidates {
		out.Candidates[i].Cached = d.cachedState(ctx, out.Candidates[i].hash)
	}
	return out
}

func searchReleases(
	ctx context.Context, arrClient *client.ArrClient, plan *client.ReplacePlan,
) ([]client.Release, error) {
	switch {
	case plan.MediaType == client.ReplaceMediaMovie:
		return arrClient.MovieReleases(ctx, plan.MediaID)
	case plan.Scope == client.ReplaceScopeEpisode:
		return arrClient.EpisodeReleases(ctx, plan.EpisodeID)
	case plan.Scope == client.ReplaceScopeSeason:
		return arrClient.Releases(ctx, plan.MediaID, plan.SeasonNumber)
	}
	return nil, errSeriesComparison
}

func (d *Dispatcher) currentRelease(
	ctx context.Context, arrClient *client.ArrClient, plan *client.ReplacePlan,
) *CurrentRelease {
	cur := &CurrentRelease{Audio: []MediaTrack{}, Subtitles: []MediaTrack{}}
	if len(plan.Files) == 0 {
		cur.Problem = errNoCurrentFile.Error()
		return cur
	}
	file := plan.Files[0]
	cur.Filename, cur.Path, cur.Size = filepath.Base(file.Path), file.Path, file.Size
	if len(plan.Files) > 1 {
		cur.Problem = fmt.Sprintf("showing the first of %d files", len(plan.Files))
	}
	fileScores := arrClient.EpisodeFileScores
	if plan.MediaType == client.ReplaceMediaMovie {
		fileScores = arrClient.MovieFileScores
	}
	if scores, err := fileScores(ctx, plan.MediaID); err == nil {
		if score, ok := scores[file.ID]; ok {
			cur.CustomFormatScore = &score
		}
	}
	if err := d.addTracks(ctx, cur); err != nil {
		cur.Problem = strings.TrimPrefix(cur.Problem+"; tracks unknown: "+client.RedactCredentials(err.Error()), "; ")
	}
	return cur
}

func (d *Dispatcher) addTracks(ctx context.Context, cur *CurrentRelease) error {
	if !d.MediaAgent.Configured() {
		return errMediaAgentNotConfigured
	}
	probe, err := d.MediaAgent.ProbeStreams(ctx, cur.Path)
	switch {
	case err != nil:
		return err
	case probe.NotFound:
		return fmt.Errorf("%w: %s", client.ErrNotFound, cur.Path)
	case probe.Error != "":
		return errors.New(probe.Error)
	}
	for _, s := range probe.Streams {
		switch s.CodecType {
		case probeStreamAudio:
			cur.Audio = append(cur.Audio, trackOf(s))
		case probeStreamSubtitle:
			cur.SubtitleCount++
			if len(cur.Subtitles) < maxComparedTracks {
				cur.Subtitles = append(cur.Subtitles, trackOf(s))
			}
		}
	}
	return nil
}

func trackOf(s mediaagentapi.ProbeStream) MediaTrack {
	return MediaTrack{Index: s.Index, Codec: s.CodecName, Language: s.Language, Title: s.Title, Default: s.Default}
}

func latestGrabs(plan *client.ReplacePlan) []client.HistoryRecord {
	if len(plan.GrabsToBlocklist) <= 1 {
		return plan.GrabsToBlocklist
	}
	byKey := make(map[int]client.HistoryRecord, len(plan.GrabsToBlocklist))
	for _, g := range plan.GrabsToBlocklist {
		key := 0
		if plan.Scope == client.ReplaceScopeSeason {
			key = g.EpisodeID
		}
		prev, ok := byKey[key]
		if !ok || grabNewer(g, prev) {
			byKey[key] = g
		}
	}
	out := make([]client.HistoryRecord, 0, len(byKey))
	for _, g := range byKey {
		out = append(out, g)
	}
	return out
}

func grabNewer(a, b client.HistoryRecord) bool {
	if !a.Date.Equal(b.Date) {
		return a.Date.After(b.Date)
	}
	return a.ID > b.ID
}

func candidateOf(
	r *client.Release, currentGrabs []client.HistoryRecord, current *int, wanted string,
) ReleaseCandidate {
	out := ReleaseCandidate{
		Title: r.Title, Indexer: r.Indexer, Protocol: r.Protocol, Quality: r.Quality.Quality.Name, Size: r.Size,
		Languages: releaseLanguages(r.Languages), CustomFormatScore: r.CustomFormatScore, Cached: cachedUnknown,
		Rejections: r.Rejections[:min(len(r.Rejections), maxReleaseRejections)], hash: strings.ToLower(r.InfoHash),
	}
	if current != nil {
		delta := r.CustomFormatScore - *current
		out.ScoreDelta = &delta
	}
	if wanted != "" {
		has := slices.ContainsFunc(out.Languages, func(lang string) bool { return matchesLanguage(lang, wanted) })
		out.HasWantedLanguage = &has
	}
	for i := range currentGrabs {
		grab := &currentGrabs[i]
		if grab.SourceTitle != r.Title && (out.hash == "" || !strings.EqualFold(grab.DownloadID, out.hash)) {
			continue
		}
		out.CurrentRelease = true
		if out.hash == "" && hashRE.MatchString(grab.DownloadID) {
			out.hash = strings.ToLower(grab.DownloadID)
		}
	}
	return out
}

func releaseLanguages(raw json.RawMessage) []string {
	var langs []struct {
		Name string `json:"name"`
	}
	out := []string{}
	if len(raw) == 0 || json.Unmarshal(raw, &langs) != nil {
		return out
	}
	for _, l := range langs {
		if l.Name != "" {
			out = append(out, l.Name)
		}
	}
	return out
}

func matchesLanguage(a, b string) bool {
	isoA, _, okA := langCodes(a)
	isoB, _, okB := langCodes(b)
	if okA && okB {
		return isoA == isoB
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func compareCandidates(a, b ReleaseCandidate) int {
	return cmp.Or(
		cmp.Compare(boolInt(a.CurrentRelease), boolInt(b.CurrentRelease)),
		cmp.Compare(boolInt(hasWanted(b)), boolInt(hasWanted(a))),
		cmp.Compare(boolInt(len(a.Rejections) > 0), boolInt(len(b.Rejections) > 0)),
		cmp.Compare(b.CustomFormatScore, a.CustomFormatScore),
	)
}

func hasWanted(c ReleaseCandidate) bool { return c.HasWantedLanguage != nil && *c.HasWantedLanguage }

func (d *Dispatcher) cachedState(ctx context.Context, hash string) string {
	if !hashRE.MatchString(hash) || !d.Decypharr.Configured() {
		return cachedUnknown
	}
	present, err := d.Decypharr.TorrentByHash(ctx, hash)
	switch {
	case err != nil:
		return cachedUnknown
	case present:
		return cachedYes
	}
	return cachedNo
}
