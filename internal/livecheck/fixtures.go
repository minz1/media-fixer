package livecheck

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/mediaagentapi"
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
		discoverTorrentAndSampleFromList(ctx, disp, fx)
		return
	}
	switch {
	case fx.SamplePath == "":
		discoverSamplePath(ctx, disp, fx)
	case disp.MediaAgent.Configured():
		if _, ok := singleFileTorrentPath(ctx, disp, fx); ok {
			fx.TorrentIsFile = true
		}
	}
}

const maxLegacySampleCandidates = 5

func discoverTorrentAndSampleFromList(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	torrents := listDecypharrTorrents(ctx, disp, fx)
	if len(torrents) == 0 {
		return
	}
	candidates := goodTorrentCandidates(torrents)
	if len(candidates) == 0 {
		fx.missing(noCandidateReason(torrents))
		return
	}
	if !disp.MediaAgent.Configured() {
		setTorrentFixture(fx, candidates[0])
		if fx.SamplePath == "" {
			fx.missing("mendarr-agent not configured, cannot discover sample file")
		}
		return
	}
	if fx.SamplePath != "" {
		setTorrentFixture(fx, candidates[0])
		if _, ok := singleFileTorrentPath(ctx, disp, fx); ok {
			fx.TorrentIsFile = true
		}
		return
	}
	if matchCandidateSample(ctx, disp, candidates, fx) {
		return
	}
	setTorrentFixture(fx, candidates[0])
	fx.missing("no readable file found under torrent directory for " + fx.TorrentName)
}

func setTorrentFixture(fx *Fixtures, t *client.TorrentEntry) {
	fx.TorrentName = t.Name
	fx.TorrentFolder = t.OriginalFilename
}

func matchCandidateSample(
	ctx context.Context, disp *agent.Dispatcher, candidates []*client.TorrentEntry, fx *Fixtures,
) bool {
	// Fast path: probe the top candidate's directory directly under __all__ so
	// we avoid listing the ~8k-entry __all__ root when candidate #1 is mounted.
	tried := make(map[string]bool)
	if tryDirectAllDir(ctx, disp, candidates[0], fx, tried) {
		return true
	}
	if matchFromAllIndex(ctx, disp, candidates, fx, tried) {
		return true
	}
	// Legacy layout fallback: /mnt/decypharr/<name> without __all__.
	limit := min(len(candidates), maxLegacySampleCandidates)
	for _, t := range candidates[:limit] {
		if tryLegacyDir(ctx, disp, t, fx) {
			return true
		}
	}
	return false
}

func tryDirectAllDir(
	ctx context.Context, disp *agent.Dispatcher, t *client.TorrentEntry, fx *Fixtures, tried map[string]bool,
) bool {
	for _, name := range candidateNames(t.OriginalFilename, t.Name) {
		dir := decypharrAllDir + "/" + name
		tried[dir] = true
		if path, ok := firstFileInDir(ctx, disp, dir); ok {
			setTorrentFixture(fx, t)
			fx.SamplePath = path
			return true
		}
	}
	return false
}

func matchFromAllIndex(
	ctx context.Context, disp *agent.Dispatcher, candidates []*client.TorrentEntry, fx *Fixtures, tried map[string]bool,
) bool {
	index := listAllDirIndex(ctx, disp)
	if len(index) == 0 {
		return false
	}
	for _, t := range candidates {
		if matchCandidateInIndex(ctx, disp, t, index, fx, tried) {
			return true
		}
	}
	return false
}

func listAllDirIndex(ctx context.Context, disp *agent.Dispatcher) map[string]mediaagentapi.ListDirEntry {
	result, err := disp.MediaAgent.ListDirectory(ctx, decypharrAllDir)
	if err != nil || result == nil {
		return nil
	}
	index := make(map[string]mediaagentapi.ListDirEntry, len(result.Entries))
	for _, e := range result.Entries {
		if e.Name != "" {
			index[e.Name] = e
		}
	}
	return index
}

func matchCandidateInIndex(
	ctx context.Context,
	disp *agent.Dispatcher,
	t *client.TorrentEntry,
	index map[string]mediaagentapi.ListDirEntry,
	fx *Fixtures,
	tried map[string]bool,
) bool {
	for _, name := range candidateNames(t.OriginalFilename, t.Name) {
		entry, ok := index[name]
		if !ok {
			continue
		}
		if !entry.IsDir {
			setTorrentFixture(fx, t)
			fx.SamplePath = entryPath(decypharrAllDir, entry)
			fx.TorrentIsFile = true
			return true
		}
		dir := decypharrAllDir + "/" + entry.Name
		if tried[dir] {
			continue
		}
		tried[dir] = true
		if path, found := firstFileInDir(ctx, disp, dir); found {
			setTorrentFixture(fx, t)
			fx.SamplePath = path
			return true
		}
	}
	return false
}

func tryLegacyDir(ctx context.Context, disp *agent.Dispatcher, t *client.TorrentEntry, fx *Fixtures) bool {
	for _, name := range candidateNames(t.OriginalFilename, t.Name) {
		if path, ok := firstFileInDir(ctx, disp, "/mnt/decypharr/"+name); ok {
			setTorrentFixture(fx, t)
			fx.SamplePath = path
			return true
		}
	}
	return false
}

func firstFileInDir(ctx context.Context, disp *agent.Dispatcher, dir string) (string, bool) {
	result, err := disp.MediaAgent.ListDirectory(ctx, dir)
	if err != nil || result == nil {
		return "", false
	}
	return firstFilePath(dir, result.Entries)
}

func candidateNames(folder, name string) []string {
	var names []string
	for _, n := range []string{folder, name} {
		if n == "" || slices.Contains(names, n) {
			continue
		}
		names = append(names, n)
	}
	return names
}

func listDecypharrTorrents(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) []*client.TorrentEntry {
	torrents, err := disp.Decypharr.ListTorrents(ctx, "", "")
	if err != nil {
		fx.missing("decypharr torrent discovery: " + err.Error())
		return nil
	}
	if len(torrents) == 0 {
		fx.missing("decypharr has no torrents")
		return nil
	}
	return torrents
}

func discoverTorrentNames(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	torrents := listDecypharrTorrents(ctx, disp, fx)
	if len(torrents) == 0 {
		return
	}
	pickTorrentFixture(fx, torrents)
}

func goodTorrentCandidates(torrents []*client.TorrentEntry) []*client.TorrentEntry {
	var completedVideo, completedOther, other, nzb []*client.TorrentEntry
	for _, t := range torrents {
		if !isUsableTorrent(t) {
			continue
		}
		switch {
		case isNZBEntry(t):
			nzb = append(nzb, t)
		case isCompletedTorrent(t) && !isNonVideoCategory(t.Category):
			completedVideo = append(completedVideo, t)
		case isCompletedTorrent(t):
			completedOther = append(completedOther, t)
		default:
			other = append(other, t)
		}
	}
	out := make([]*client.TorrentEntry, 0, len(completedVideo)+len(completedOther)+len(other)+len(nzb))
	out = append(out, completedVideo...)
	out = append(out, completedOther...)
	out = append(out, other...)
	return append(out, nzb...)
}

func isUsableTorrent(t *client.TorrentEntry) bool {
	if t.Bad {
		return false
	}
	if strings.TrimSpace(t.Name) == "" && strings.TrimSpace(t.OriginalFilename) == "" {
		return false
	}
	if strings.EqualFold(t.State, "error") || strings.EqualFold(t.Status, "error") {
		return false
	}
	return true
}

func isCompletedTorrent(t *client.TorrentEntry) bool {
	return strings.EqualFold(t.Status, "downloaded") ||
		strings.EqualFold(t.State, "pausedUP") ||
		t.Progress >= 1
}

func isNonVideoCategory(cat string) bool {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "bindery", "audiobook", "audiobooks", "books", "music":
		return true
	default:
		return false
	}
}

func isNZBEntry(t *client.TorrentEntry) bool {
	return strings.EqualFold(t.Protocol, "nzb") ||
		strings.HasSuffix(strings.ToLower(t.Name), ".nzb") ||
		strings.HasSuffix(strings.ToLower(t.OriginalFilename), ".nzb")
}

func noCandidateReason(torrents []*client.TorrentEntry) string {
	for _, t := range torrents {
		if !t.Bad {
			return "no usable decypharr torrent found on the newest page"
		}
	}
	return "every decypharr torrent on the newest page is marked bad"
}

func pickTorrentFixture(fx *Fixtures, torrents []*client.TorrentEntry) {
	candidates := goodTorrentCandidates(torrents)
	if len(candidates) == 0 {
		fx.missing(noCandidateReason(torrents))
		return
	}
	setTorrentFixture(fx, candidates[0])
}

const decypharrAllDir = "/mnt/decypharr/__all__"

// decypharrCandidateDirs are the directory layouts this stack has used for a
// torrent's files, tried in order (see systemPrompt's note that
// /data/library entries are symlinks into /mnt/decypharr/__all__/<torrent>/).
func decypharrCandidateDirs(folder, name string) []string {
	var dirs []string
	for _, n := range candidateNames(folder, name) {
		dirs = append(dirs, decypharrAllDir+"/"+n, "/mnt/decypharr/"+n)
	}
	return dirs
}

func discoverSamplePath(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) {
	if !disp.MediaAgent.Configured() {
		fx.missing("mendarr-agent not configured, cannot discover sample file")
		return
	}
	if !findSamplePath(ctx, disp, fx) {
		fx.missing("no readable file found under torrent directory for " + fx.TorrentName)
	}
}

func findSamplePath(ctx context.Context, disp *agent.Dispatcher, fx *Fixtures) bool {
	listed := false
	for _, dir := range decypharrCandidateDirs(fx.TorrentFolder, fx.TorrentName) {
		result, err := disp.MediaAgent.ListDirectory(ctx, dir)
		if err != nil || result == nil {
			continue
		}
		listed = true
		if path, ok := firstFilePath(dir, result.Entries); ok {
			fx.SamplePath = path
			return true
		}
	}
	if !listed {
		if path, ok := singleFileTorrentPath(ctx, disp, fx); ok {
			fx.SamplePath = path
			fx.TorrentIsFile = true
			return true
		}
	}
	return false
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
			return entryPath(decypharrAllDir, entry), true
		}
	}
	return "", false
}

func entryPath(dir string, entry mediaagentapi.ListDirEntry) string {
	if entry.IsSymlink && entry.Target != "" {
		return entry.Target
	}
	return dir + "/" + entry.Name
}

func isVideoFile(name string) bool {
	lower := strings.ToLower(name)
	for _, ext := range []string{".mkv", ".mp4", ".avi", ".ts", ".m4v", ".mov", ".webm"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// firstFilePath returns the first video file's path if present, otherwise the
// first non-directory entry's path, following a symlink to its target.
func firstFilePath(dir string, entries []mediaagentapi.ListDirEntry) (string, bool) {
	var fallback string
	for _, entry := range entries {
		if entry.IsDir {
			continue
		}
		p := entryPath(dir, entry)
		if isVideoFile(entry.Name) {
			return p, true
		}
		if fallback == "" {
			fallback = p
		}
	}
	if fallback != "" {
		return fallback, true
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
