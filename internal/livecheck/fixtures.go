package livecheck

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

// Fixtures are the live data samples checks run against — a real series, a
// real movie, a real torrent, a real file path. Discovery runs once per
// Runner.Run and is itself reported (Report.Fixtures), so "no fixture found"
// is visible instead of silently skipping every dependent check.
type Fixtures struct {
	JellyfinItemID   string `json:"jellyfin_item_id,omitempty"`
	JellyfinItemType string `json:"jellyfin_item_type,omitempty"`
	// JellyfinPlaybackItemID is what jellyfin_playback_info is actually
	// called against. On at least some Jellyfin builds, PlaybackInfo on a
	// Series throws (InvalidCastException: Series -> IHasMediaSources)
	// instead of returning empty MediaSources, regardless of whether the
	// series has episodes indexed — confirmed against a live instance whose
	// series had 51 indexed episodes and still 500'd. So when JellyfinItemID
	// is a Series, this is resolved to its first episode instead.
	JellyfinPlaybackItemID string `json:"jellyfin_playback_item_id,omitempty"`
	SeriesTitle            string `json:"series_title,omitempty"`
	MovieTitle             string `json:"movie_title,omitempty"`
	TorrentName            string `json:"torrent_name,omitempty"`
	TorrentFolder          string `json:"torrent_folder,omitempty"`
	SamplePath             string `json:"sample_path,omitempty"`
	TorrentIsFile          bool   `json:"torrent_is_file,omitempty"`
	RepairEntryName        string `json:"repair_entry_name,omitempty"`

	// Notes records why a fixture could not be discovered, so a "degraded"
	// dependent check has an explanation instead of a bare "no fixture".
	Notes []string `json:"notes,omitempty"`
}

// missing records why a fixture couldn't be found.
func (fx *Fixtures) missing(reason string) {
	fx.Notes = append(fx.Notes, reason)
}

type fixtureNeed uint8

const (
	fixSonarr fixtureNeed = 1 << iota
	fixRadarr
	fixJellyfinItem
	fixJellyfinPlayback
	fixTorrent
	fixSamplePath
	fixRepairEntry
)

func discoverFixtures(ctx context.Context, disp *agent.Dispatcher, override Fixtures, need fixtureNeed) Fixtures {
	fx := override

	wantJFItem := need&fixJellyfinItem != 0 || (need&fixJellyfinPlayback != 0 && fx.JellyfinPlaybackItemID == "")
	if need&fixSonarr != 0 || (wantJFItem && fx.JellyfinItemID == "") {
		discoverSonarrTitle(ctx, disp, &fx)
	}
	if need&fixRadarr != 0 {
		discoverRadarrTitle(ctx, disp, &fx)
	}
	if wantJFItem {
		discoverJellyfinItemOnly(ctx, disp, &fx)
	}
	if need&fixJellyfinPlayback != 0 {
		discoverJellyfinPlaybackItem(ctx, disp, &fx)
	}
	switch {
	case need&(fixTorrent|fixSamplePath) == fixTorrent|fixSamplePath:
		discoverTorrentAndSample(ctx, disp, &fx)
	case need&fixSamplePath != 0 && fx.SamplePath == "":
		discoverTorrentAndSample(ctx, disp, &fx)
	case need&fixTorrent != 0 && fx.TorrentName == "":
		discoverTorrentNames(ctx, disp, &fx)
	}
	if need&fixRepairEntry != 0 {
		discoverRepairEntry(ctx, disp, &fx)
	}

	return fx
}

func discoverArrTitles(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	discoverSonarrTitle(ctx, disp, fx)
	discoverRadarrTitle(ctx, disp, fx)
}

func discoverSonarrTitle(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if fx.SeriesTitle != "" {
		return
	}
	if !disp.Sonarr.Configured() {
		fx.missing("sonarr not configured")
	} else if series, err := disp.Sonarr.ListSeries(ctx); err != nil {
		fx.missing("sonarr series discovery: " + err.Error())
	} else if len(series) == 0 {
		fx.missing("sonarr has no series")
	} else {
		fx.SeriesTitle = series[0].Title
	}
}

func discoverRadarrTitle(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if fx.MovieTitle != "" {
		return
	}
	if !disp.Radarr.Configured() {
		fx.missing("radarr not configured")
	} else if movies, err := disp.Radarr.ListMovies(ctx); err != nil {
		fx.missing("radarr movie discovery: " + err.Error())
	} else if len(movies) == 0 {
		fx.missing("radarr has no movies")
	} else {
		fx.MovieTitle = movies[0].Title
	}
}

func discoverJellyfinItem(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	discoverJellyfinItemOnly(ctx, disp, fx)
	discoverJellyfinPlaybackItem(ctx, disp, fx)
}

func discoverJellyfinItemOnly(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if fx.JellyfinItemID != "" || fx.SeriesTitle == "" {
		return
	}
	items, err := disp.Jellyfin.SearchItem(ctx, fx.SeriesTitle)
	if err != nil {
		fx.missing("jellyfin item discovery: " + err.Error())
		return
	}
	best := pickJellyfinFixtureItem(ctx, disp, items)
	fx.JellyfinItemID = best.ID
	fx.JellyfinItemType = best.Type
}

// discoverJellyfinPlaybackItem resolves the item ID jellyfin_playback_info is
// actually safe to call: itself if it's not a Series, otherwise its first
// indexed episode.
// pickJellyfinFixtureItem chooses the item the Jellyfin checks run against.
//
// A Series is preferred because it exercises the most surface (list_episodes
// as well as playback_info), but only one with indexed episodes: picking a
// Series with none left jellyfin_playback_info permanently degraded on "no
// playback-safe item discovered", so the check that most needs a real
// playable file was the one check never actually exercised. Observed live —
// discovery picked a series Jellyfin had not indexed and Sonarr had no file
// for.
//
// Falls back to the first item of any type, which is what the old code always
// did, so a library with no episode-bearing series is no worse off. items is
// never empty: SearchItem returns ErrNotFound rather than an empty slice, and
// the caller returns on that error.
func pickJellyfinFixtureItem(
	ctx context.Context, disp *agent.Dispatcher, items []client.JellyfinItem,
) client.JellyfinItem {
	for _, item := range items {
		if item.Type != "Series" {
			continue
		}
		episodes, err := disp.Jellyfin.ListEpisodes(ctx, item.ID)
		if err == nil && len(episodes) > 0 {
			return item
		}
	}
	// No series with episodes; an Episode or Movie is directly playable and
	// is a better fixture than an empty series.
	for _, item := range items {
		if item.Type == "Episode" || item.Type == "Movie" {
			return item
		}
	}
	return items[0]
}

func discoverJellyfinPlaybackItem(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if fx.JellyfinPlaybackItemID != "" || fx.JellyfinItemID == "" {
		return
	}
	if fx.JellyfinItemType != "Series" {
		fx.JellyfinPlaybackItemID = fx.JellyfinItemID
		return
	}
	episodes, err := disp.Jellyfin.ListEpisodes(ctx, fx.JellyfinItemID)
	if err != nil {
		fx.missing("jellyfin playback item discovery: " + err.Error())
		return
	}
	if len(episodes) == 0 {
		fx.missing("series has no indexed episodes to test playback info against")
		return
	}
	fx.JellyfinPlaybackItemID = episodes[0].ID
}

// discoverTorrentAndSample finds a torrent name from decypharr, then a
// readable file under it via the media-agent, trying both directory layouts
// this stack has used (see systemPrompt's note that /data/library entries
// are symlinks into /mnt/decypharr/__all__/<torrent>/).
func discoverTorrentAndSample(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if fx.TorrentName == "" {
		discoverTorrentNames(ctx, disp, fx)
	}
	switch {
	case fx.TorrentName == "":
	case fx.SamplePath == "":
		discoverSamplePath(ctx, disp, fx)
	case disp.MediaAgent.Configured():
		if _, ok := singleFileTorrentPath(ctx, disp, fx); ok {
			fx.TorrentIsFile = true
		}
	}
}

func discoverTorrentNames(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	torrents, err := disp.Decypharr.ListTorrents(ctx, "", "")
	if err != nil {
		fx.missing("decypharr torrent discovery: " + err.Error())
		return
	}
	if len(torrents) == 0 {
		fx.missing("decypharr has no torrents")
		return
	}
	pickTorrentFixture(fx, torrents)
}

func pickTorrentFixture(fx *Fixtures, torrents []*client.TorrentEntry) {
	for _, t := range torrents {
		if !t.Bad {
			fx.TorrentName = t.Name
			fx.TorrentFolder = t.OriginalFilename
			return
		}
	}
	fx.missing("every decypharr torrent on the newest page is marked bad")
}

const decypharrAllDir = "/mnt/decypharr/__all__"

// decypharrCandidateDirs are the directory layouts this stack has used for a
// torrent's files, tried in order (see systemPrompt's note that
// /data/library entries are symlinks into /mnt/decypharr/__all__/<torrent>/).
func decypharrCandidateDirs(folder, name string) []string {
	var dirs []string
	for _, n := range []string{folder, name} {
		if n == "" || slices.Contains(dirs, decypharrAllDir+"/"+n) {
			continue
		}
		dirs = append(dirs, decypharrAllDir+"/"+n, "/mnt/decypharr/"+n)
	}
	return dirs
}

func discoverSamplePath(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if !disp.MediaAgent.Configured() {
		fx.missing("media-agent not configured, cannot discover sample file")
		return
	}
	listed := false
	for _, dir := range decypharrCandidateDirs(fx.TorrentFolder, fx.TorrentName) {
		result, err := disp.MediaAgent.ListDirectory(ctx, dir)
		if err != nil || result == nil {
			continue
		}
		listed = true
		if path, ok := firstFilePath(dir, result.Entries); ok {
			fx.SamplePath = path
			return
		}
	}
	if !listed {
		if path, ok := singleFileTorrentPath(ctx, disp, fx); ok {
			fx.SamplePath = path
			fx.TorrentIsFile = true
			return
		}
	}
	fx.missing("no readable file found under torrent directory for " + fx.TorrentName)
}

func singleFileTorrentPath(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) (string, bool) {
	result, err := disp.MediaAgent.ListDirectory(ctx, decypharrAllDir)
	if err != nil || result == nil {
		return "", false
	}
	for _, entry := range result.Entries {
		if entry.IsDir || entry.Name == "" {
			continue
		}
		if entry.Name == fx.TorrentFolder || entry.Name == fx.TorrentName {
			return decypharrAllDir + "/" + entry.Name, true
		}
	}
	return "", false
}

// firstFilePath returns the first non-directory entry's path, following a
// symlink to its target when present.
func firstFilePath(dir string, entries []mediaagentapi.ListDirEntry) (string, bool) {
	for _, entry := range entries {
		if entry.IsDir {
			continue
		}
		if entry.IsSymlink && entry.Target != "" {
			return entry.Target, true
		}
		return dir + "/" + entry.Name, true
	}
	return "", false
}

// discoverRepairEntry best-effort extracts an entry name from decypharr's
// repair-health response, whose exact shape isn't documented and has proven
// to shift between decypharr builds — a missing/renamed field here degrades
// only the decypharr_recheck fixture, not the whole run.
func discoverRepairEntry(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if fx.RepairEntryName != "" {
		return
	}
	raw, err := disp.Decypharr.RepairHealth(ctx)
	if err != nil {
		fx.missing("decypharr repair health discovery: " + err.Error())
		return
	}
	name, ok := firstRepairEntryName(raw)
	if !ok {
		fx.missing("no entry name found in repair health response")
		return
	}
	fx.RepairEntryName = name
}

// firstRepairEntryName best-effort extracts the first entry's name from
// decypharr's repair-health JSON, tolerating a few plausible shapes.
func firstRepairEntryName(raw json.RawMessage) (string, bool) {
	if name, ok := firstRepairEntryNameInArray(raw); ok {
		return name, true
	}
	return firstRepairEntryNameInWrapper(raw)
}

// firstRepairEntryNameInArray handles the shape where the response is a bare
// array of entry objects.
func firstRepairEntryNameInArray(raw json.RawMessage) (string, bool) {
	// Field names tried, in order, for an entry's identifying name across
	// decypharr's various repair-health response shapes. entry_name is the
	// confirmed field on the live minz branch; the others are speculative
	// fallbacks for other builds.
	entryKeys := []string{"entry_name", "name", "entry", "id"}

	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		return "", false
	}
	for _, entry := range arr {
		for _, key := range entryKeys {
			if s, ok := entry[key].(string); ok && s != "" {
				return s, true
			}
		}
	}
	return "", false
}

// firstRepairEntryNameInWrapper handles the shape where the response is an
// object wrapping the entry list under one of a few plausible keys.
func firstRepairEntryNameInWrapper(raw json.RawMessage) (string, bool) {
	listKeys := []string{"entries", "health", "items", "results"}

	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return "", false
	}
	for _, key := range listKeys {
		inner, ok := wrapper[key]
		if !ok {
			continue
		}
		if name, found := firstRepairEntryNameInArray(inner); found {
			return name, true
		}
	}
	return "", false
}
