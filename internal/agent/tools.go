package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/mediaagentapi"
	"github.com/minz1/mendarr/internal/operation"
	"github.com/minz1/mendarr/internal/opexec"
)

const (
	phraseStorage = "fixing the media storage"
	phraseReload  = "reloading the app"
	phraseLibrary = "updating the library"
	phraseNewCopy = "looking for a new copy"
)

// Tool name constants used in both the registry and the system prompt.
const (
	toolJellyfinSearch       = "jellyfin_search"
	toolJellyfinPlayback     = "jellyfin_playback_info"
	toolJellyfinListEpisodes = "jellyfin_list_episodes"
	toolJellyfinScanStatus   = "jellyfin_scan_status"
	toolJellyfinSessions     = "jellyfin_sessions"
	toolJellyfinLibraryScan  = "jellyfin_library_scan"
	toolDDReadability        = "dd_readability_test"
	toolProbeStreams         = "probe_streams"
	toolStreamAlignment      = "stream_alignment"
	toolSubtitleExtractTest  = "subtitle_extract_test"
	toolListAlternatives     = "list_alternatives"
	toolGetTorrentState      = "get_torrent_state"
	toolLokiQuery            = "loki_query"
	toolRefreshLinks         = "refresh_decypharr_links"
	toolRepairSweep          = "decypharr_repair_sweep"
	toolRepairStatus         = "get_repair_status"
	toolRepairHealth         = "get_repair_health"
	toolCacheCleanup         = "decypharr_cache_cleanup"
	toolDecypharrRecheck     = "decypharr_recheck"
	toolRestartDecypharr     = "restart_decypharr"
	toolRestartJellyfin      = "restart_jellyfin"
	toolSonarrRescan         = "sonarr_rescan"
	toolRadarrRescan         = "radarr_rescan"
	toolClearJellyfinCache   = "clear_jellyfin_cache"
	toolJellyfinRefreshItem  = "jellyfin_refresh_item"
	toolCompareReleases      = "compare_releases"
	toolBazarrSearch         = "bazarr_search_subtitles"
	toolListDirectory        = "list_directory"
	toolGetDiskInfo          = "get_disk_info"
	toolCompleteDiagnosis    = "complete_diagnosis"
	toolArrRemoveAndSearch   = "arr_remove_and_search"
	toolArrMediaStatus       = "arr_media_status"
	toolArrGrabHistory       = "arr_grab_history"
	toolArrSearchMissing     = "arr_search_missing"
)

// Shared map key names for JSON results.
const (
	keyStatus = "status"
	keyError  = "error"
	keyRunID  = "run_id"
)

// statusStarted is the result value for an action that kicked off async work.
const statusStarted = "started"

// triggeredByAgent is the value stored in action log records for agent-initiated actions.
const triggeredByAgent = "agent"

// Loki query limits.
const (
	maxLokiMinutes     = 120
	defaultLokiMinutes = 30.0
	lokiResultLimit    = 100
)

var errMediaAgentNotConfigured = errors.New("mendarr-agent not configured")

// errLokiNotConfigured is returned when log search is unavailable — either no
// Loki URL is set or its mTLS material failed to load at startup. Surfaced to
// the model as a normal tool error so it diagnoses from the other 25 tools,
// rather than taking the whole service down at boot (which a hard failure in
// clientset.Build used to do).
var errLokiNotConfigured = errors.New("loki not configured; log search unavailable")

// diskInfoDesc documents the two independent per-path signals the tool returns.
const diskInfoDesc = "Get disk usage for the media host paths: /mnt/decypharr (FUSE media files), " +
	"/var/cache/decypharr (cache), and /data. Each entry has two independent booleans plus byte counts. " +
	"accessible = os.Stat succeeds (path reachable). is_mount_point = a filesystem is actually mounted there. " +
	"For /mnt/decypharr, is_mount_point=false means the FUSE mount died and fell back to an empty directory — " +
	"it looks healthy (accessible=true, non-zero bytes) but is down. total_bytes=0 with both booleans true is " +
	"normal (cloud-backed). For /data and /var/cache/decypharr, is_mount_point=false is normal."

const (
	paramTitle     = "title"
	paramItemID    = "item_id"
	paramFilePath  = "file_path"
	paramLanguage  = "language"
	paramStreamIdx = "stream_index"
	paramName      = "name"
	paramReason    = "reason"
	paramSeriesID  = "series_id"
	paramMovieID   = "movie_id"
	paramSearch    = "search"
	paramFilter    = "filter"
	keyTruncated   = "truncated"
	keyEntries     = "entries"
)

// Escalation action names the agent may set in complete_diagnosis.escalate_action.
// These are the only owner-approval-required actions the agent may recommend;
// each is executed via the dashboard's approve-escalation flow, never autonomously.
const (
	EscalateNone                = "none"
	EscalateRemoveAndSearch     = "remove_and_search"
	EscalateManualInvestigation = "manual_investigation"
)

// ToolArrSearchMissing is arr_search_missing's registry name, exported so
// other packages never hardcode the string a second time.
const ToolArrSearchMissing = toolArrSearchMissing

// escalateActionEnum lists every value the escalate_action schema accepts.
func escalateActionEnum() []string {
	return []string{
		EscalateNone, EscalateRemoveAndSearch, EscalateManualInvestigation,
	}
}

// Field names inside complete_diagnosis.escalate_params, used when
// escalate_action is remove_and_search.
const (
	paramMediaType = "media_type"
	paramScope     = "scope"
	paramSeason    = "season"
	paramEpisode   = "episode"
	paramBlocklist = "blocklist"
)

// toolRisk classifies what invoking a tool does to the system, and therefore
// how the agent loop and any live-check tooling are allowed to treat it.
type toolRisk int

const (
	// riskRead tools have no side effects: free to call, never counts as an action.
	riskRead toolRisk = iota
	// riskWrite tools are autonomous actions: they count against MaxAutonomousActions.
	riskWrite
	// riskApproval tools require owner approval and are never offered to the LLM
	// as a callable tool — they exist in the registry so an approval workflow
	// (and live-check tooling) can dispatch them by name.
	riskApproval
	// riskControl is complete_diagnosis, handled specially by the agent loop.
	riskControl
)

type toolImpact int

const (
	impactNone toolImpact = iota
	impactItem
	impactShared
	impactHeavy
)

type toolScope uint8

const (
	scopePlayback toolScope = 1 << iota
	scopeSubtitles
	scopeStuckRead
	scopeInfra
	scopeAudio
	scopeCantPlay
	scopeAll = scopePlayback | scopeSubtitles | scopeStuckRead | scopeInfra | scopeAudio | scopeCantPlay

	scopeItem   = scopePlayback | scopeSubtitles | scopeAudio
	scopeTracks = scopeSubtitles | scopeAudio | scopeCantPlay
)

type toolSpec struct {
	Name       string
	Def        *openai.FunctionDefinition
	Risk       toolRisk
	Impact     toolImpact
	Handler    func(*Dispatcher, context.Context, *toolCall, map[string]any) (any, error)
	Needs      toolNeed
	Scopes     toolScope
	UserPhrase string
	settleCap  time.Duration
}

type toolGroup struct {
	names []string
	build func() []toolSpec
}

func toolGroups() []toolGroup {
	return []toolGroup{
		{
			names: []string{
				toolJellyfinSearch, toolJellyfinPlayback, toolJellyfinListEpisodes,
				toolJellyfinScanStatus, toolJellyfinSessions,
			},
			build: jellyfinReadToolSpecs,
		},
		{
			names: []string{
				toolDDReadability, toolProbeStreams, toolGetTorrentState,
				toolLokiQuery, toolListDirectory, toolGetDiskInfo,
			},
			build: hostReadToolSpecs,
		},
		{
			names: []string{toolStreamAlignment, toolSubtitleExtractTest, toolListAlternatives},
			build: subtitleReadToolSpecs,
		},
		{
			names: []string{toolArrMediaStatus, toolArrGrabHistory},
			build: arrReadToolSpecs,
		},
		{
			names: []string{toolCompareReleases},
			build: func() []toolSpec { return []toolSpec{compareReleasesSpec()} },
		},
		{
			names: []string{toolRepairStatus, toolRepairHealth},
			build: repairReadToolSpecs,
		},
		{
			names: []string{toolRefreshLinks, toolRepairSweep, toolCacheCleanup, toolDecypharrRecheck},
			build: decypharrActionToolSpecs,
		},
		{
			names: []string{toolJellyfinLibraryScan, toolRestartDecypharr, toolRestartJellyfin},
			build: jellyfinAndArrActionToolSpecs,
		},
		{
			names: []string{toolSonarrRescan, toolRadarrRescan, toolClearJellyfinCache, toolArrSearchMissing},
			build: arrActionToolSpecs,
		},
		{
			names: []string{toolJellyfinRefreshItem},
			build: func() []toolSpec { return []toolSpec{refreshItemSpec()} },
		},
		{
			names: []string{toolBazarrSearch},
			build: bazarrToolSpecs,
		},
		{
			names: []string{toolBazarrResync},
			build: func() []toolSpec { return []toolSpec{resyncToolSpec()} },
		},
		{
			names: []string{toolArrRemoveAndSearch},
			build: approvalToolSpecs,
		},
		{
			names: []string{toolCompleteDiagnosis},
			build: func() []toolSpec { return []toolSpec{completionSpec()} },
		},
	}
}

func toolScopes() map[string]toolScope {
	return map[string]toolScope{
		toolJellyfinSearch:       scopeItem,
		toolJellyfinPlayback:     scopeItem,
		toolJellyfinListEpisodes: scopeItem,
		toolJellyfinScanStatus:   scopePlayback,
		toolJellyfinSessions:     scopePlayback,
		toolDDReadability:        scopeItem,
		toolProbeStreams:         scopeTracks,
		toolStreamAlignment:      scopeSubtitles | scopeAudio,
		toolSubtitleExtractTest:  scopeSubtitles,
		toolListAlternatives:     scopeTracks,
		toolGetTorrentState:      scopePlayback | scopeStuckRead,
		toolLokiQuery:            scopeAll,
		toolListDirectory:        scopePlayback,
		toolGetDiskInfo:          scopePlayback | scopeStuckRead | scopeInfra,
		toolRepairStatus:         scopePlayback | scopeStuckRead,
		toolRepairHealth:         scopePlayback | scopeStuckRead,
		toolArrMediaStatus:       scopePlayback | scopeAudio,
		toolArrGrabHistory:       scopePlayback | scopeAudio,
		toolRefreshLinks:         scopePlayback | scopeStuckRead,
		toolRepairSweep:          scopePlayback,
		toolCacheCleanup:         scopePlayback,
		toolDecypharrRecheck:     scopePlayback | scopeStuckRead,
		toolJellyfinLibraryScan:  scopePlayback,
		toolRestartDecypharr:     scopePlayback | scopeStuckRead | scopeInfra,
		toolRestartJellyfin:      scopePlayback | scopeInfra,
		toolSonarrRescan:         scopePlayback,
		toolRadarrRescan:         scopePlayback,
		toolClearJellyfinCache:   scopeItem,
		toolArrSearchMissing:     scopePlayback,
		toolBazarrSearch:         scopeSubtitles,
		toolBazarrResync:         scopeSubtitles,
		toolJellyfinRefreshItem:  scopeItem,
		toolCompareReleases:      scopeAudio,
		toolArrRemoveAndSearch:   scopePlayback | scopeAudio,
		toolCompleteDiagnosis:    scopeAll,
	}
}

func scopeForWhat(what string) toolScope {
	switch what {
	case WhatCantPlay, whatOtherMedia:
		return scopePlayback | scopeCantPlay
	case WhatBuffering, WhatMissingMedia:
		return scopePlayback
	case WhatAudio:
		return scopeAudio
	case WhatSubtitles:
		return scopeSubtitles
	case WhatStuckRead:
		return scopeStuckRead
	case WhatLoginFailed, WhatOther:
		return scopeInfra
	default:
		return scopeAll
	}
}

func decorateSpecs(specs []toolSpec) []toolSpec {
	needs := toolNeeds()
	scopes := toolScopes()
	for i := range specs {
		specs[i].Needs = needs[specs[i].Name]
		specs[i].Scopes = scopes[specs[i].Name]
	}
	return specs
}

func toolRegistry() []toolSpec {
	groups := toolGroups()
	total := 0
	for _, g := range groups {
		total += len(g.names)
	}
	specs := make([]toolSpec, 0, total)
	for _, g := range groups {
		specs = append(specs, g.build()...)
	}
	return decorateSpecs(specs)
}

// arrReadToolSpecs returns the Sonarr/Radarr read-only diagnostic tools:
// whether Sonarr/Radarr actually has a file for a title, and its grab
// history. Without these the agent has no way to tell "this content was
// never downloaded" apart from "decypharr/FUSE is serving it badly" — both
// look identical from the Jellyfin/dd-test side (empty sources, ENOENT) but
// need completely different fixes (arr_search_missing vs. a decypharr/
// Jellyfin action).
func arrReadToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolArrMediaStatus,
			Def: &openai.FunctionDefinition{
				Name: toolArrMediaStatus,
				Description: "Check whether Sonarr/Radarr actually has a file for this title (and, for TV, " +
					"a specific season/episode). Returns has_file, the on-disk path/size Sonarr/Radarr " +
					"tracks, and for TV every episode of the requested season with its own has_file. Call " +
					"this whenever content appears to be missing (dd_readability_test or list_directory " +
					"returned \"no such file or directory\") BEFORE concluding it's a FUSE/decypharr " +
					"problem — a missing file usually means nothing was ever downloaded, which is an *arr " +
					"problem, not a mount problem.",
				Parameters: jsonSchema(map[string]any{
					paramMediaType: param("string", "tv|movie"),
					paramTitle:     param("string", "Series or movie title"),
					paramSeason:    param("integer", "Season number (tv only; omit to check every season)"),
					paramEpisode:   param("integer", "Episode number (tv only; omit to check the whole season)"),
				}, []string{paramMediaType, paramTitle}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readArrMediaStatus,
		},
		{
			Name: toolArrGrabHistory,
			Def: &openai.FunctionDefinition{
				Name: toolArrGrabHistory,
				Description: "List recent Sonarr/Radarr grab events for a title (and, for TV, a season). " +
					"Use this to distinguish \"this was never grabbed\" from \"it was grabbed but the " +
					"download or import failed\" — arr_media_status alone can't tell those apart, and the " +
					"fix differs (arr_search_missing vs. escalate_action=remove_and_search on a corrupt " +
					"file that WAS imported).",
				Parameters: jsonSchema(map[string]any{
					paramMediaType: param("string", "tv|movie"),
					paramTitle:     param("string", "Series or movie title"),
					paramSeason:    param("integer", "Season number (tv only; omit for all seasons)"),
				}, []string{paramMediaType, paramTitle}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readArrGrabHistory,
		},
	}
}

// jellyfinReadToolSpecs returns the Jellyfin read-only diagnostic tools.
func jellyfinReadToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolJellyfinSearch,
			Def: &openai.FunctionDefinition{
				Name: toolJellyfinSearch,
				Description: "Search Jellyfin for a media item by title. Returns up to 5 matches with item ID, type (Movie/Series/Episode), and file path. " +
					"For TV episodes, search by series name only — strip season/episode qualifiers before calling " +
					"(e.g. for 'The Boys S01E02' or 'the boys s1 episode 2', search 'The Boys'). " +
					"Use this first when the incident has no Jellyfin item ID.",
				Parameters: jsonSchema(map[string]any{
					paramTitle: param("string", "Show or movie name (TV: series name only, no S/E numbers)"),
				}, []string{paramTitle}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readJellyfinSearch,
		},
		{
			Name: toolJellyfinPlayback,
			Def: &openai.FunctionDefinition{
				Name:        toolJellyfinPlayback,
				Description: "Call Jellyfin PlaybackInfo for an item. Returns media sources, whether transcoding is needed, and any error codes. Empty sources mean Jellyfin cannot open the file.",
				Parameters: jsonSchema(map[string]any{
					paramItemID: param("string", "Jellyfin item ID"),
				}, []string{paramItemID}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readJellyfinPlayback,
		},
		{
			Name: toolJellyfinListEpisodes,
			Def: &openai.FunctionDefinition{
				Name: toolJellyfinListEpisodes,
				Description: "List the episodes Jellyfin has indexed for a Series item. An empty result means the " +
					"series exists but has no playable episodes indexed — the classic cause of an unplayable show. " +
					"Use this to confirm/verify episode indexing for a series item ID.",
				Parameters: jsonSchema(map[string]any{
					paramItemID:  param("string", "Jellyfin Series item ID"),
					paramSeason:  param("integer", "Optional season number filter"),
					paramEpisode: param("integer", "Optional episode number filter"),
				}, []string{paramItemID}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readJellyfinListEpisodes,
		},
		{
			Name: toolJellyfinScanStatus,
			Def: &openai.FunctionDefinition{
				Name: toolJellyfinScanStatus,
				Description: "Check whether a Jellyfin library scan is currently running and its progress percentage. " +
					"Call this before jellyfin_library_scan so you never re-trigger a scan that is already in progress.",
				Parameters: jsonSchema(map[string]any{}, []string{}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readJellyfinScanStatus,
		},
		{
			Name: toolJellyfinSessions,
			Def: &openai.FunctionDefinition{
				Name: toolJellyfinSessions,
				Description: "Inspect active Jellyfin playback sessions (pseudonymized user, is_reporter, client, " +
					"device, remote_endpoint with IP class [loopback/private/cgnat/public], PlayState, " +
					"NowPlayingItem, and TranscodingInfo including TranscodeReasons, Bitrate, Framerate, " +
					"CompletionPercentage, IsVideoDirect, IsAudioDirect). Useful during live buffering or quality-drop reports.",
				Parameters: jsonSchema(map[string]any{
					"include_idle": param("boolean", "Include idle sessions without a playing item (default false)"),
				}, []string{}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readJellyfinSessions,
		},
	}
}

// hostReadToolSpecs returns the media-host read-only diagnostic tools (dd
// test, torrent state, logs, directory listing, disk info).
func hostReadToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolDDReadability,
			Def: &openai.FunctionDefinition{
				Name: toolDDReadability,
				Description: "Run a non-destructive dd read test on a file path on the media host. Returns " +
					"bytes read, speed, and any I/O error. not_found:true means the path (or its parent " +
					"directory) doesn't exist at all — a missing-content problem, NOT a FUSE/debrid one; " +
					"check arr_media_status before concluding anything about decypharr. Any other error " +
					"(e.g. EIO) on a path that DOES exist confirms a FUSE/debrid link problem.",
				Parameters: jsonSchema(map[string]any{
					paramFilePath: param("string", "Absolute path to the file on the media host FUSE mount"),
				}, []string{paramFilePath}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readDDReadability,
		},
		{
			Name: toolProbeStreams,
			Def: &openai.FunctionDefinition{
				Name: toolProbeStreams,
				Description: "Read a file's stream table with ffprobe (headers only, safe on the debrid mount): " +
					"index, codec, language, title, forced/default, and any Matroska codec ids ffmpeg can't read. " +
					"Use it for subtitle and audio-track problems.",
				Parameters: jsonSchema(map[string]any{
					paramFilePath: param("string", "Absolute path to the file on the media host FUSE mount"),
				}, []string{paramFilePath}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readProbeStreams,
		},
		{
			Name: toolGetTorrentState,
			Def: &openai.FunctionDefinition{
				Name:        toolGetTorrentState,
				Description: "List decypharr torrents matching a search term, returning their name, state, debrid provider, and download hash.",
				Parameters: jsonSchema(map[string]any{
					paramSearch: param("string", "Search term (title or hash)"),
				}, []string{paramSearch}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readTorrentState,
		},
		{
			Name: toolLokiQuery,
			Def: &openai.FunctionDefinition{
				Name:        toolLokiQuery,
				Description: "Query Loki for recent log lines from jellyfin or decypharr around the incident time. Returns up to 100 relevant lines.",
				Parameters: jsonSchema(map[string]any{
					"units":        param("string", lokiUnitParamDesc),
					"minutes_back": param("number", "How many minutes before now to search (max 120)"),
					"filters": stringArrayParam(
						"Terms; a line matching any one is kept (case and punctuation ignored): " +
							"pass the title, the release or file name, and the Jellyfin item id once known. " +
							"Strongly recommended for media incidents: without it you get every line from both " +
							"services in the window, including ones about a completely different title. Omit " +
							"only for a general infrastructure/connectivity incident with no specific item."),
					"filter": param("string", "Deprecated alias for one entry of filters."),
					"context_after": param("number", "Lines to return after each matching line, from the "+
						"same service (max 30, 0 = none). Use 20 on subtitle extraction / ffmpeg / transcoding failures."),
					"around_incident": param("boolean",
						"Center the window on when the incident was reported instead of the current time. "+
							"Defaults to true on a first run and false on reruns so reruns inspect current logs. "+
							"Pass true explicitly if you want report-time history on a rerun."),
				}, []string{"units", "minutes_back"}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readLokiQuery,
		},
		{
			Name: toolListDirectory,
			Def: &openai.FunctionDefinition{
				Name:        toolListDirectory,
				Description: "List the contents of a directory on the media host. Use this to find the actual video file inside a torrent folder before calling dd_readability_test. Only paths under /mnt/decypharr, /var/cache/decypharr, or /data are allowed.",
				Parameters: jsonSchema(map[string]any{
					paramPath:   param("string", "Absolute directory path to list"),
					paramFilter: param("string", "Optional substring filter on entry name or symlink target"),
				}, []string{paramPath}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readListDirectory,
		},
		{
			Name: toolGetDiskInfo,
			Def: &openai.FunctionDefinition{
				Name:        toolGetDiskInfo,
				Description: diskInfoDesc,
				Parameters:  jsonSchema(map[string]any{}, []string{}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readDiskInfo,
		},
	}
}

// repairReadToolSpecs returns the read-only decypharr repair diagnostics that let
// the agent inspect repair state without spending an autonomous action.
func repairReadToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolRepairStatus,
			Def: &openai.FunctionDefinition{
				Name: toolRepairStatus,
				Description: "Check whether a decypharr repair job is currently running. Call this before " +
					"refresh_decypharr_links or decypharr_repair_sweep so you never stack a second repair on " +
					"top of one already in progress.",
				Parameters: jsonSchema(map[string]any{}, []string{}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readRepairStatus,
		},
		{
			Name: toolRepairHealth,
			Def: &openai.FunctionDefinition{
				Name: toolRepairHealth,
				Description: "List decypharr entry health records (read-only). Use this to identify which " +
					"specific entries are broken so you can target decypharr_recheck by name instead of running " +
					"a full repair sweep.",
				Parameters: jsonSchema(map[string]any{
					paramSearch: param("string", "Optional substring filter on entry name or path"),
				}, []string{}),
			},
			Risk:    riskRead,
			Handler: (*Dispatcher).readRepairHealth,
		},
	}
}

// decypharrActionToolSpecs returns the decypharr-side autonomous actions.
func decypharrActionToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolRefreshLinks,
			Def: &openai.FunctionDefinition{
				Name: toolRefreshLinks,
				Description: "Trigger decypharr's link-refresh repair sweep (auto_repair + unrestrict_link): it " +
					"re-unrestricts download URLs for broken entries and re-adds a torrent whose debrid hash is " +
					"dead from its magnet. Use when dd shows EIO errors or the debrid links are dead.",
				Parameters: jsonSchema(map[string]any{}, []string{}),
			},
			Risk:       riskWrite,
			Impact:     impactShared,
			Handler:    (*Dispatcher).dispatchRefreshLinks,
			settleCap:  disruptionBriefCap,
			UserPhrase: phraseStorage,
		},
		{
			Name: toolRepairSweep,
			Def: &openai.FunctionDefinition{
				Name:        toolRepairSweep,
				Description: "Trigger a general decypharr repair sweep without link refresh. Use after link refresh fails or to check for other broken entries.",
				Parameters:  jsonSchema(map[string]any{}, []string{}),
			},
			Risk:       riskWrite,
			Impact:     impactShared,
			Handler:    (*Dispatcher).dispatchRepairSweep,
			settleCap:  disruptionBriefCap,
			UserPhrase: phraseStorage,
		},
		{
			Name: toolCacheCleanup,
			Def: &openai.FunctionDefinition{
				Name: toolCacheCleanup,
				Description: "Run a decypharr FUSE mount cache cleanup cycle. Use when the mount serves stale " +
					"paths (EIO through the mount but the underlying debrid link is fine) — a lighter fix than " +
					"restart_decypharr.",
				Parameters: jsonSchema(map[string]any{}, []string{}),
			},
			Risk:       riskWrite,
			Impact:     impactShared,
			Handler:    (*Dispatcher).dispatchCacheCleanup,
			settleCap:  disruptionBriefCap,
			UserPhrase: phraseStorage,
		},
		{
			Name: toolDecypharrRecheck,
			Def: &openai.FunctionDefinition{
				Name: toolDecypharrRecheck,
				Description: "Recheck a single decypharr entry by name (and optionally apply a fix). More targeted than a " +
					"full repair sweep — use when get_torrent_state shows one specific broken/errored entry.",
				Parameters: jsonSchema(map[string]any{
					paramName: param("string", "Entry/torrent name as shown by get_torrent_state"),
					"fix":     param("boolean", "Whether to apply a fix (default true)"),
				}, []string{paramName}),
			},
			Risk:       riskWrite,
			Impact:     impactItem,
			Handler:    (*Dispatcher).dispatchDecypharrRecheck,
			UserPhrase: phraseStorage,
		},
	}
}

// jellyfinAndArrActionToolSpecs returns the Jellyfin, Sonarr, and Radarr
// autonomous actions.
func jellyfinAndArrActionToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolJellyfinLibraryScan,
			Def: &openai.FunctionDefinition{
				Name: toolJellyfinLibraryScan,
				Description: "Trigger a full Jellyfin library scan (rebuilds the index so on-disk items get picked up). " +
					"Non-destructive but server-wide and slow. Always call jellyfin_scan_status first; if a scan is " +
					"already running, do NOT call this — wait for it instead. Returns status started or already_running.",
				Parameters: jsonSchema(map[string]any{}, []string{}),
			},
			Risk:       riskWrite,
			Impact:     impactHeavy,
			Handler:    (*Dispatcher).dispatchLibraryScan,
			settleCap:  disruptionCap,
			UserPhrase: phraseLibrary,
		},
		{
			Name: toolRestartDecypharr,
			Def: &openai.FunctionDefinition{
				Name:        toolRestartDecypharr,
				Description: "Restart the decypharr service. Use when decypharr appears stuck or the repair sweep hangs.",
				Parameters:  jsonSchema(map[string]any{}, []string{}),
			},
			Risk:       riskWrite,
			Impact:     impactHeavy,
			Handler:    (*Dispatcher).dispatchRestartDecypharr,
			settleCap:  disruptionCap,
			UserPhrase: phraseStorage,
		},
		{
			Name: toolRestartJellyfin,
			Def: &openai.FunctionDefinition{
				Name:        toolRestartJellyfin,
				Description: "Restart the Jellyfin service on the media host.",
				Parameters:  jsonSchema(map[string]any{}, []string{}),
			},
			Risk:       riskWrite,
			Impact:     impactHeavy,
			Handler:    (*Dispatcher).dispatchRestartJellyfin,
			settleCap:  disruptionCap,
			UserPhrase: phraseReload,
		},
	}
}

func arrActionToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolSonarrRescan,
			Def: &openai.FunctionDefinition{
				Name:        toolSonarrRescan,
				Description: "Trigger Sonarr to rescan the disk for a series by title.",
				Parameters: jsonSchema(map[string]any{
					paramTitle: param("string", "Series title as known in Sonarr"),
				}, []string{paramTitle}),
			},
			Risk:       riskWrite,
			Impact:     impactItem,
			Handler:    (*Dispatcher).dispatchSonarrRescan,
			UserPhrase: phraseLibrary,
		},
		{
			Name: toolRadarrRescan,
			Def: &openai.FunctionDefinition{
				Name:        toolRadarrRescan,
				Description: "Trigger Radarr to rescan the disk for a movie by title.",
				Parameters: jsonSchema(map[string]any{
					paramTitle: param("string", "Movie title as known in Radarr"),
				}, []string{paramTitle}),
			},
			Risk:       riskWrite,
			Impact:     impactItem,
			Handler:    (*Dispatcher).dispatchRadarrRescan,
			UserPhrase: phraseLibrary,
		},
		{
			Name: toolClearJellyfinCache,
			Def: &openai.FunctionDefinition{
				Name: toolClearJellyfinCache,
				Description: "Full refresh and re-probe of a Jellyfin item; provider metadata and images are not " +
					"replaced. On a Series it reaches every episode; use the Episode id for one episode.",
				Parameters: jsonSchema(map[string]any{
					paramItemID: param("string", "Jellyfin item ID"),
				}, []string{paramItemID}),
			},
			Risk:       riskWrite,
			Impact:     impactItem,
			Handler:    (*Dispatcher).dispatchClearJellyfinCache,
			UserPhrase: phraseReload,
		},
		{
			Name: toolArrSearchMissing,
			Def: &openai.FunctionDefinition{
				Name: toolArrSearchMissing,
				Description: "Trigger Sonarr/Radarr to search for and download missing content. Refused " +
					"unless arr_media_status just confirmed has_file=false for this exact target — an " +
					"existing (bad) file is only ever replaced via escalate_action=remove_and_search, which " +
					"is owner-approved, never this tool. Non-destructive: with nothing on disk there is " +
					"nothing to delete or blocklist. Give season+episode for one episode, season only for a " +
					"whole season, neither for the whole series (tv); season/episode are ignored for movie. " +
					"This kicks off an async download tracked automatically — call complete_diagnosis with " +
					"primary_action=arr_search_missing, requires_approval=false, and verify_after_seconds omitted/0.",
				Parameters: jsonSchema(map[string]any{
					paramMediaType: param("string", "tv|movie"),
					paramTitle:     param("string", "Series or movie title"),
					paramSeason:    param("integer", "Season number (tv only)"),
					paramEpisode:   param("integer", "Episode number (tv only; requires season)"),
				}, []string{paramMediaType, paramTitle}),
			},
			Risk:       riskWrite,
			Impact:     impactItem,
			Handler:    (*Dispatcher).dispatchArrSearchMissing,
			UserPhrase: phraseNewCopy,
		},
	}
}

// approvalToolSpecs returns tools that require owner approval and are never
// offered to the LLM as a callable tool (see toolDefs). The handler here is a
// read-only PlanReplace preview — never a delete — which is what makes it
// safe for live-check tooling to exercise unconditionally. Actually deleting
// files and searching only happens through the operation Agent.OperationFor builds, run by the
// dashboard's approve-escalation flow after an owner reviews this same plan.
func approvalToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolArrRemoveAndSearch,
			Def: &openai.FunctionDefinition{
				Name: toolArrRemoveAndSearch,
				Description: "Preview a Sonarr/Radarr remove-and-re-search: which file(s) would be deleted, " +
					"which grabs would be blocklisted, and what search would follow. Owner-approval-only — " +
					"never called by the agent directly; recommend it via complete_diagnosis.escalate_action " +
					"instead.",
				Parameters: jsonSchema(arrRemoveAndSearchProps(),
					[]string{paramMediaType, paramTitle, paramReason}),
			},
			Risk:       riskApproval,
			Handler:    (*Dispatcher).readArrRemoveAndSearchPlan,
			UserPhrase: phraseNewCopy,
		},
	}
}

// arrRemoveAndSearchProps is the parameter schema shared by the
// arr_remove_and_search tool and complete_diagnosis's escalate_params.
func arrRemoveAndSearchProps() map[string]any {
	return map[string]any{
		paramMediaType: param("string", "tv|movie"),
		paramTitle:     param("string", "Series or movie title"),
		paramScope:     param("string", "episode|season|series (tv only; ignored for movie)"),
		paramSeason:    param("integer", "Season number (tv, required when scope is episode or season)"),
		paramEpisode:   param("integer", "Episode number (tv, required when scope is episode)"),
		paramBlocklist: param(
			"boolean",
			"Whether to blocklist the bad release so it isn't grabbed again (default true)",
		),
		paramReason: enumParam("string",
			"Why these files must be deleted. State the real premise: 'unreadable' is checked "+
				"against the files and the plan is REFUSED if any of them reads fine, so do not "+
				"claim it for content that is merely wrong.",
			client.ReplaceReasons()),
		paramLanguage: param("string", "Audio reports: the wanted audio language"),
	}
}

func completionSpec() toolSpec {
	return toolSpec{
		Name: toolCompleteDiagnosis,
		Def: &openai.FunctionDefinition{
			Name:        toolCompleteDiagnosis,
			Description: "Record the agent's diagnostic conclusion and ranked action recommendations, then end the diagnostic phase.",
			Parameters: jsonSchema(map[string]any{
				"root_cause":      param("string", "Concise description of the diagnosed root cause"),
				"confidence":      param("string", "high|medium|low"),
				"primary_action":  param("string", "The first action to take"),
				"primary_reason":  param("string", "Why this action addresses the root cause"),
				"fallback_action": param("string", "Action to take if primary fails (optional)"),
				"escalate_action": enumParam(
					"string",
					"Owner-approval-required action if autonomous fixes fail (optional). "+
						"remove_and_search deletes the bad file(s), blocklists the release, and re-searches — "+
						"set escalate_params when using it.",
					escalateActionEnum(),
				),
				"escalate_params": objectParam(
					"Parameters for escalate_action; required when escalate_action is remove_and_search.",
					arrRemoveAndSearchProps(),
				),
				"requires_approval": param(
					"boolean",
					"Whether any recommended action requires owner approval",
				),
				"verify_after_seconds": param(
					"integer",
					"If you applied a non-destructive fix that needs time (e.g. a library scan or "+
						"refresh), set this to your best estimate in seconds before the fix should be "+
						"verified. The system will re-check up to 5 times instead of escalating. Set 0/omit "+
						"if no verification is needed.",
				),
				"verify_item_id": param(
					"string",
					"Jellyfin item ID to re-check during verification (optional; defaults to the incident item)",
				),
				"verify_subtitle_language": param(
					"string",
					"Subtitle incidents: the language the fix must make work (e.g. en). "+
						"Verification then extracts that track instead of checking playback.",
				),
				"user_eta_minutes": param(
					"integer",
					"Friendly estimate in minutes for when the reporter should try again, used in the "+
						"\"should be fixed soon\" message (optional)",
				),
			}, []string{"root_cause", "confidence", "primary_action", "primary_reason"}),
		},
		Risk:    riskControl,
		Handler: (*Dispatcher).completeDiagnosis,
	}
}

func cloneToolDef(def *openai.FunctionDefinition) *openai.FunctionDefinition {
	if def == nil {
		return nil
	}
	cp := *def
	if raw, ok := def.Parameters.(json.RawMessage); ok {
		cp.Parameters = slices.Clone(raw)
	}
	return &cp
}

func toolDefs() []openai.Tool {
	return toolDefsFromSpecs(toolRegistry(), "", nil)
}

func toolDefsFromSpecs(reg []toolSpec, what string, d *Dispatcher) []openai.Tool {
	wantScope := scopeForWhat(what)
	tools := make([]openai.Tool, 0, len(reg))
	for _, spec := range reg {
		if spec.Risk == riskApproval {
			continue
		}
		if spec.Scopes&wantScope == 0 {
			continue
		}
		if d != nil && spec.Needs != nil {
			if _, met := spec.Needs(d); !met {
				continue
			}
		}
		tools = append(tools, openai.Tool{Type: openai.ToolTypeFunction, Function: cloneToolDef(spec.Def)})
	}
	return tools
}

func ToolNames() []string {
	groups := toolGroups()
	total := 0
	for _, g := range groups {
		total += len(g.names)
	}
	names := make([]string, 0, total)
	for _, g := range groups {
		names = append(names, g.names...)
	}
	return names
}

type LiveTier string

const (
	LiveTierRead       LiveTier = "read"
	LiveTierWrite      LiveTier = "write"
	LiveTierDisruptive LiveTier = "disrupt"
	LiveTierPreview    LiveTier = "approval-preview"
)

func (s toolSpec) disruptive() bool { return s.Impact >= impactShared }

func Disruptive(action string) bool {
	spec, ok := specByName(action)
	return ok && spec.disruptive()
}

const (
	restartBound   = 35 * time.Second
	writeToolBound = 35 * time.Second
)

func (s toolSpec) bound() time.Duration {
	if s.Risk != riskWrite {
		return 0
	}
	switch s.Name {
	case toolRestartDecypharr, toolRestartJellyfin:
		return restartBound
	}
	return writeToolBound
}

func LiveTierOf(name string) (LiveTier, bool) {
	spec, ok := specByName(name)
	if !ok || awaitsLiveCheck(name) {
		return "", false
	}
	switch spec.Risk {
	case riskRead:
		return LiveTierRead, true
	case riskWrite:
		if spec.Impact == impactHeavy {
			return LiveTierDisruptive, true
		}
		return LiveTierWrite, true
	case riskApproval:
		return LiveTierPreview, true
	case riskControl:
		return "", false
	}
	return "", false
}

// ExcludedFromLiveCheck reports whether a tool has no external system to
// exercise live — currently just complete_diagnosis, which the agent loop
// handles internally rather than dispatching to any client. Live-check
// tooling uses this to scope its "every tool has a check" coverage
// requirement to tools that actually call out to a service.
func ExcludedFromLiveCheck(name string) bool {
	spec, ok := specByName(name)
	return ok && (spec.Risk == riskControl || awaitsLiveCheck(name))
}

func awaitsLiveCheck(name string) bool {
	return name == toolCompareReleases || name == toolJellyfinRefreshItem
}

func specByName(name string) (toolSpec, bool) {
	if spec, ok := readToolMeta(name); ok {
		return spec, true
	}
	return writeToolMeta(name)
}

func readToolMeta(name string) (toolSpec, bool) {
	switch name {
	case toolJellyfinSearch:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readJellyfinSearch,
			Needs: needJellyfin, Scopes: scopeItem,
		}, true
	case toolJellyfinPlayback:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readJellyfinPlayback,
			Needs: needJellyfin, Scopes: scopeItem,
		}, true
	case toolJellyfinListEpisodes:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readJellyfinListEpisodes,
			Needs: needJellyfin, Scopes: scopeItem,
		}, true
	case toolJellyfinScanStatus:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readJellyfinScanStatus,
			Needs: needJellyfin, Scopes: scopePlayback,
		}, true
	case toolJellyfinSessions:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readJellyfinSessions,
			Needs: needJellyfin, Scopes: scopePlayback,
		}, true
	case toolDDReadability:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readDDReadability,
			Needs: needMediaAgent, Scopes: scopeItem,
		}, true
	case toolProbeStreams:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readProbeStreams,
			Needs: needMediaAgent, Scopes: scopeTracks,
		}, true
	case toolStreamAlignment:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readStreamAlignment,
			Needs: needJellyfinAndMediaAgent, Scopes: scopeSubtitles | scopeAudio,
		}, true
	case toolSubtitleExtractTest:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readSubtitleExtractTest,
			Needs: needJellyfin, Scopes: scopeSubtitles,
		}, true
	case toolListAlternatives:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readListAlternatives,
			Needs: needArrAndDecypharr, Scopes: scopeTracks,
		}, true
	case toolGetTorrentState:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readTorrentState,
			Needs: needDecypharr, Scopes: scopePlayback | scopeStuckRead,
		}, true
	case toolLokiQuery:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readLokiQuery,
			Needs: needLoki, Scopes: scopeAll,
		}, true
	case toolListDirectory:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readListDirectory,
			Needs: needMediaAgent, Scopes: scopePlayback,
		}, true
	case toolGetDiskInfo:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readDiskInfo,
			Needs: needMediaAgent, Scopes: scopePlayback | scopeStuckRead | scopeInfra,
		}, true
	case toolRepairStatus:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readRepairStatus,
			Needs: needDecypharr, Scopes: scopePlayback | scopeStuckRead,
		}, true
	case toolRepairHealth:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readRepairHealth,
			Needs: needDecypharr, Scopes: scopePlayback | scopeStuckRead,
		}, true
	case toolArrMediaStatus:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readArrMediaStatus,
			Needs: needArr, Scopes: scopePlayback | scopeAudio,
		}, true
	case toolArrGrabHistory:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readArrGrabHistory,
			Needs: needArr, Scopes: scopePlayback | scopeAudio,
		}, true
	case toolCompareReleases:
		return toolSpec{
			Name: name, Risk: riskRead, Handler: (*Dispatcher).readCompareReleases,
			Needs: needArr, Scopes: scopeAudio,
		}, true
	default:
		return toolSpec{}, false
	}
}

func writeToolMeta(name string) (toolSpec, bool) {
	switch name {
	case toolRefreshLinks:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactShared, Handler: (*Dispatcher).dispatchRefreshLinks,
			Needs: needDecypharr, Scopes: scopePlayback | scopeStuckRead,
			UserPhrase: phraseStorage, settleCap: disruptionBriefCap,
		}, true
	case toolRepairSweep:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactShared, Handler: (*Dispatcher).dispatchRepairSweep,
			Needs: needDecypharr, Scopes: scopePlayback,
			UserPhrase: phraseStorage, settleCap: disruptionBriefCap,
		}, true
	case toolCacheCleanup:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactShared, Handler: (*Dispatcher).dispatchCacheCleanup,
			Needs: needDecypharr, Scopes: scopePlayback,
			UserPhrase: phraseStorage, settleCap: disruptionBriefCap,
		}, true
	case toolDecypharrRecheck:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchDecypharrRecheck,
			Needs: needDecypharr, Scopes: scopePlayback | scopeStuckRead, UserPhrase: phraseStorage,
		}, true
	case toolJellyfinLibraryScan:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactHeavy, Handler: (*Dispatcher).dispatchLibraryScan,
			Needs: needJellyfin, Scopes: scopePlayback, UserPhrase: phraseLibrary, settleCap: disruptionCap,
		}, true
	case toolRestartDecypharr:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactHeavy, Handler: (*Dispatcher).dispatchRestartDecypharr,
			Needs: needMediaAgent, Scopes: scopePlayback | scopeStuckRead | scopeInfra,
			UserPhrase: phraseStorage, settleCap: disruptionCap,
		}, true
	case toolRestartJellyfin:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactHeavy, Handler: (*Dispatcher).dispatchRestartJellyfin,
			Needs: needMediaAgent, Scopes: scopePlayback | scopeInfra,
			UserPhrase: phraseReload, settleCap: disruptionCap,
		}, true
	case toolSonarrRescan:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchSonarrRescan,
			Needs: needSonarr, Scopes: scopePlayback, UserPhrase: phraseLibrary,
		}, true
	case toolRadarrRescan:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchRadarrRescan,
			Needs: needRadarr, Scopes: scopePlayback, UserPhrase: phraseLibrary,
		}, true
	case toolClearJellyfinCache:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchClearJellyfinCache,
			Needs: needJellyfin, Scopes: scopeItem, UserPhrase: phraseReload,
		}, true
	case toolJellyfinRefreshItem:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchRefreshItem,
			Needs: needJellyfin, Scopes: scopeItem, UserPhrase: phraseReload,
		}, true
	case toolArrSearchMissing:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchArrSearchMissing,
			Needs: needArr, Scopes: scopePlayback, UserPhrase: phraseNewCopy,
		}, true
	case toolBazarrSearch:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchBazarrSearch,
			Needs: needBazarrAndArr, Scopes: scopeSubtitles, UserPhrase: phraseSubtitles,
		}, true
	case toolBazarrResync:
		return toolSpec{
			Name: name, Risk: riskWrite, Impact: impactItem, Handler: (*Dispatcher).dispatchBazarrResync,
			Needs: needBazarrAndArr, Scopes: scopeSubtitles, UserPhrase: phraseResync,
		}, true
	case toolArrRemoveAndSearch:
		return toolSpec{
			Name: name, Risk: riskApproval, Handler: (*Dispatcher).readArrRemoveAndSearchPlan,
			Needs: needArr, Scopes: scopePlayback | scopeAudio, UserPhrase: phraseNewCopy,
		}, true
	case toolCompleteDiagnosis:
		return toolSpec{
			Name: name, Risk: riskControl, Handler: (*Dispatcher).completeDiagnosis, Scopes: scopeAll,
		}, true
	default:
		return toolSpec{}, false
	}
}

func fullSpecByName(name string) (toolSpec, bool) {
	for _, g := range toolGroups() {
		if !slices.Contains(g.names, name) {
			continue
		}
		for _, spec := range decorateSpecs(g.build()) {
			if spec.Name == name {
				return spec, true
			}
		}
	}
	return toolSpec{}, false
}

func UserPhrase(tool string) string {
	if tool == EscalateRemoveAndSearch {
		tool = toolArrRemoveAndSearch
	}
	spec, _ := specByName(tool)
	return spec.UserPhrase
}

func isAutonomousAction(toolName string) bool {
	spec, ok := specByName(toolName)
	return ok && spec.Risk == riskWrite
}

// Dispatcher holds the clients needed to execute tool calls.
type Dispatcher struct {
	Decypharr   *client.DecypharrClient
	Jellyfin    *client.JellyfinClient
	Sonarr      *client.ArrClient
	Radarr      *client.ArrClient
	Loki        *client.LokiClient
	MediaAgent  *client.MediaAgentClient
	Bazarr      *client.BazarrClient
	BazarrWaits *BazarrWaits

	Attempts       AttemptHistory
	ResyncMaxBytes int64
}

type AttemptHistory interface {
	AttemptsSince(ctx context.Context, tool string, since time.Time) ([]journal.Attempt, error)
}

// Call executes a tool by name with already-decoded arguments and returns the
// typed result. Errors are returned rather than folded into
// the JSON payload — this is what live-check tooling uses to tell "tool
// errored" apart from "tool returned an error-shaped result".
func (d *Dispatcher) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	result, err := d.call(ctx, &toolCall{}, name, args)
	var ref *refusal
	if errors.As(err, &ref) && ref.cause == nil {
		if ref.reply != nil {
			return ref.reply, nil
		}
		return map[string]string{keyError: ref.reason}, nil
	}
	return result, err
}

func (d *Dispatcher) call(ctx context.Context, c *toolCall, name string, args map[string]any) (any, error) {
	spec, ok := specByName(name)
	if !ok {
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
	c.tool = name
	defer c.finish()
	if spec.Needs != nil {
		if reason, met := spec.Needs(d); !met {
			return nil, refuseCause(errors.New(reason))
		}
	}
	return spec.Handler(d, ctx, c, args)
}

// completeDiagnosis is handled by the agent loop directly; the dispatcher just
// hands the arguments back unchanged so it can share the same Call path.
func (d *Dispatcher) completeDiagnosis(_ context.Context, _ *toolCall, args map[string]any) (any, error) {
	return args, nil
}

// --- read handlers ---

func (d *Dispatcher) readJellyfinSearch(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	title, _ := args[paramTitle].(string)
	return d.Jellyfin.SearchItem(ctx, title)
}

func (d *Dispatcher) readJellyfinPlayback(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	itemID, _ := args[paramItemID].(string)
	return d.Jellyfin.PlaybackInfo(ctx, itemID)
}

const (
	maxMediaStatusEpisodes = 40
	maxListDirEntries      = 50
	maxJellyfinEpisodes    = 40
	maxRepairSample        = 25
	maxRepairBytes         = 8192
	maxRepairDepth         = 2
)

type BoundedEpisodesResult struct {
	TotalEpisodes int                   `json:"total_episodes"`
	SeasonCounts  map[int]int           `json:"season_counts,omitempty"`
	Truncated     bool                  `json:"truncated"`
	Episodes      []client.JellyfinItem `json:"episodes"`
}

func (d *Dispatcher) readJellyfinListEpisodes(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	itemID, _ := args[paramItemID].(string)
	eps, err := d.Jellyfin.ListEpisodes(ctx, itemID)
	if err != nil {
		return nil, err
	}
	season := intArgOrSentinel(args, paramSeason)
	episode := intArgOrSentinel(args, paramEpisode)
	if season < 0 && episode < 0 && len(eps) <= maxJellyfinEpisodes {
		return eps, nil
	}
	return boundJellyfinEpisodes(eps, season, episode), nil
}

func boundJellyfinEpisodes(eps []client.JellyfinItem, season, episode int) *BoundedEpisodesResult {
	counts := make(map[int]int)
	var matched, rest []client.JellyfinItem
	for _, ep := range eps {
		s := -1
		if ep.ParentIndexNumber != nil {
			s = *ep.ParentIndexNumber
			counts[s]++
		}
		e := -1
		if ep.IndexNumber != nil {
			e = *ep.IndexNumber
		}
		isMatch := (season >= 0 || episode >= 0) &&
			(season < 0 || s == season) &&
			(episode < 0 || e == episode)
		if isMatch {
			matched = append(matched, ep)
		} else {
			rest = append(rest, ep)
		}
	}
	picked := make([]client.JellyfinItem, 0, min(len(eps), maxJellyfinEpisodes))
	if len(matched) > 0 {
		picked = append(picked, matched[:min(len(matched), maxJellyfinEpisodes)]...)
	} else if season < 0 && episode < 0 {
		picked = sampleJellyfinEpisodes(rest, maxJellyfinEpisodes)
	}
	return &BoundedEpisodesResult{
		TotalEpisodes: len(eps),
		SeasonCounts:  counts,
		Truncated:     len(picked) < len(eps),
		Episodes:      picked,
	}
}

func sampleJellyfinEpisodes(eps []client.JellyfinItem, limit int) []client.JellyfinItem {
	if len(eps) <= limit {
		return eps
	}
	const sampleHalves = 2
	head := limit / sampleHalves
	tail := limit - head
	out := make([]client.JellyfinItem, 0, limit)
	out = append(out, eps[:head]...)
	out = append(out, eps[len(eps)-tail:]...)
	return out
}

func (d *Dispatcher) readJellyfinScanStatus(ctx context.Context, _ *toolCall, _ map[string]any) (any, error) {
	return d.Jellyfin.ScanStatus(ctx)
}

var (
	errStuckReadNoProbe = errors.New(
		"dd_readability_test is disabled for stuck_read incidents: reading the stuck file would wedge too; " +
			"use get_torrent_state and get_repair_status instead")
	errStuckReadNoStreamProbe = errors.New(
		"probe_streams is disabled for stuck_read incidents: reading the stuck file would wedge too; " +
			"use get_torrent_state and get_repair_status instead")
	errStuckReadNoAlignment = errors.New(
		"stream_alignment is disabled for stuck_read incidents: reading the stuck file would wedge too; " +
			"use get_torrent_state and get_repair_status instead")
	errStuckReadNoExtract = errors.New(
		"subtitle_extract_test is disabled for stuck_read incidents: reading the stuck file would wedge too; " +
			"use get_torrent_state and get_repair_status instead")
	errStuckReadNoList = errors.New(
		"list_directory is disabled for stuck_read incidents: it stats every file in the folder, " +
			"and a stat of the stuck file would wedge too; use get_torrent_state and get_repair_status instead")
	errSubtitlesNoServiceWide = errors.New(
		"restart_jellyfin and jellyfin_library_scan are disabled for subtitle incidents: a subtitle defect is " +
			"per-file and a service-wide action can't fix it; escalate with escalate_action=manual_investigation")
)

type redactedSession struct {
	User            string                         `json:"user,omitempty"`
	IsReporter      bool                           `json:"is_reporter,omitempty"`
	Client          string                         `json:"client,omitempty"`
	Device          string                         `json:"device,omitempty"`
	RemoteEndPoint  string                         `json:"remote_endpoint,omitempty"`
	NowPlayingItem  *client.SessionItem            `json:"now_playing_item,omitempty"`
	PlayState       *client.SessionPlayState       `json:"play_state,omitempty"`
	TranscodingInfo *client.SessionTranscodingInfo `json:"transcoding_info,omitempty"`
}

func (d *Dispatcher) readJellyfinSessions(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	sessions, err := d.Jellyfin.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	includeIdle, _ := args["include_idle"].(bool)
	p := c.scope.Pseudonymizer
	if p == nil {
		p = NewPseudonymizer(c.scope.Reporters...)
	}
	filtered := make([]redactedSession, 0, len(sessions))
	for _, s := range sessions {
		if !includeIdle && s.NowPlayingItem == nil {
			continue
		}
		filtered = append(filtered, redactedSession{
			User:            p.TokenForUser(s.UserName),
			IsReporter:      matchesAnyReporter(s.UserName, c.scope.Reporters),
			Client:          s.Client,
			Device:          p.TokenForDevice(s.DeviceName),
			RemoteEndPoint:  p.TokenForIP(s.RemoteEndPoint),
			NowPlayingItem:  s.NowPlayingItem,
			PlayState:       s.PlayState,
			TranscodingInfo: s.TranscodingInfo,
		})
	}
	return map[string]any{
		"total_sessions": len(sessions),
		"active_count":   len(filtered),
		"sessions":       filtered,
	}, nil
}

func (d *Dispatcher) readDDReadability(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	filePath, _ := args[paramFilePath].(string)
	if c.scope.What == WhatStuckRead {
		return nil, errStuckReadNoProbe
	}
	return d.MediaAgent.DDReadabilityTest(ctx, filePath)
}

func (d *Dispatcher) readProbeStreams(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	filePath, _ := args[paramFilePath].(string)
	if c.scope.What == WhatStuckRead {
		return nil, errStuckReadNoStreamProbe
	}
	return d.MediaAgent.ProbeStreams(ctx, filePath)
}

func (d *Dispatcher) readStreamAlignment(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	if c.scope.What == WhatStuckRead {
		return nil, errStuckReadNoAlignment
	}
	itemID, _ := args[paramItemID].(string)
	language, _ := args[paramLanguage].(string)
	if _, _, ok := langCodes(language); !ok {
		return nil, fmt.Errorf("unknown language %q", language)
	}
	info, err := d.Jellyfin.PlaybackInfo(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if len(info.MediaSources) == 0 {
		return nil, fmt.Errorf("item %s has no media source", itemID)
	}
	src := info.MediaSources[0]
	probe, err := d.MediaAgent.ProbeStreams(ctx, src.Path)
	if err != nil {
		return nil, err
	}
	if probe.Error != "" || probe.NotFound {
		return nil, fmt.Errorf("probe of %s failed: %s", src.Path, probe.Error)
	}
	al := alignStreams(probe.Streams, src.MediaStreams, language)
	al.Path = src.Path
	al.UnknownCodecIDs = probe.UnknownCodecIDs
	return al, nil
}

func (d *Dispatcher) readSubtitleExtractTest(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	if c.scope.What == WhatStuckRead {
		return nil, errStuckReadNoExtract
	}
	itemID, _ := args[paramItemID].(string)
	index, err := intArg(args, paramStreamIdx)
	if err != nil {
		return nil, err
	}
	if index < 0 {
		return nil, fmt.Errorf("%s is required", paramStreamIdx)
	}
	return d.extractTest(ctx, itemID, index)
}

func (d *Dispatcher) readTorrentState(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	search, _ := args[paramSearch].(string)
	entries, err := d.Decypharr.ListTorrents(ctx, search, "")
	if err != nil || len(entries) > 0 || strings.TrimSpace(search) == "" {
		return entries, err
	}
	words := torrentSearchWords(search)
	if len(words) == 0 {
		return entries, nil
	}
	if dotted := strings.Join(words, "."); dotted != search {
		if retry, rErr := d.Decypharr.ListTorrents(ctx, dotted, ""); rErr == nil && len(retry) > 0 {
			return retry, nil
		}
	}
	if len(words) > 1 {
		longest := longestWord(words)
		if len(longest) >= minTorrentFallbackLen && longest != search {
			if retry, rErr := d.Decypharr.ListTorrents(ctx, longest, ""); rErr == nil && len(retry) > 0 {
				return filterTorrentsByWords(retry, words), nil
			}
		}
	}
	return entries, nil
}

const minTorrentFallbackLen = 4

func torrentSearchWords(s string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return words
}

func longestWord(words []string) string {
	best := ""
	for _, w := range words {
		if len(w) > len(best) {
			best = w
		}
	}
	return best
}

func filterTorrentsByWords(entries []*client.TorrentEntry, words []string) []*client.TorrentEntry {
	var out []*client.TorrentEntry
	for _, e := range entries {
		hay := strings.ToLower(e.Name + " " + e.OriginalFilename)
		matched := true
		for _, w := range words {
			if !strings.Contains(hay, strings.ToLower(w)) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, e)
		}
	}
	return out
}

func (d *Dispatcher) readRepairStatus(ctx context.Context, _ *toolCall, _ map[string]any) (any, error) {
	raw, err := d.Decypharr.RepairStatus(ctx)
	if err != nil {
		return nil, err
	}
	return boundRepairPayload(raw, ""), nil
}

func (d *Dispatcher) readRepairHealth(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	raw, err := d.Decypharr.RepairHealth(ctx)
	if err != nil {
		return nil, err
	}
	search, _ := args[paramSearch].(string)
	return boundRepairPayload(raw, search), nil
}

func boundRepairPayload(raw json.RawMessage, search string) any {
	needle := strings.ToLower(strings.TrimSpace(search))
	if needle == "" && len(raw) <= maxRepairBytes {
		return raw
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return raw
	}
	switch v := decoded.(type) {
	case []any:
		return boundRepairSlice(v, needle)
	case map[string]any:
		return boundRepairObject(v, needle, 0)
	default:
		return raw
	}
}

func boundRepairSlice(items []any, needle string) map[string]any {
	matches, broken, healthy, brokenTotal := classifyRepairItems(items, needle)
	picked := pickRepairItems(matches, broken, healthy, maxRepairSample)
	out := map[string]any{
		"total":        len(items),
		"broken_count": brokenTotal,
		keyTruncated:   len(picked) < len(items),
		keyEntries:     picked,
	}
	if needle != "" {
		out["matched_count"] = len(matches)
	}
	return out
}

func boundRepairObject(obj map[string]any, needle string, depth int) map[string]any {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		switch tv := v.(type) {
		case []any:
			boundRepairSliceField(out, k, tv, needle)
		case map[string]any:
			if depth < maxRepairDepth {
				out[k] = boundRepairObject(tv, needle, depth+1)
			} else {
				out[k] = tv
			}
		default:
			out[k] = v
		}
	}
	return out
}

func boundRepairSliceField(out map[string]any, k string, items []any, needle string) {
	if len(items) <= maxRepairSample && needle == "" {
		out[k] = items
		return
	}
	matches, broken, healthy, brokenTotal := classifyRepairItems(items, needle)
	picked := pickRepairItems(matches, broken, healthy, maxRepairSample)
	out[k] = picked
	out[k+"_total"] = len(items)
	if brokenTotal > 0 {
		out[k+"_broken"] = brokenTotal
	}
	if needle != "" {
		out[k+"_matched"] = len(matches)
	}
	if len(picked) < len(items) {
		out[keyTruncated] = true
	}
}

func classifyRepairItems(items []any, needle string) ([]any, []any, []any, int) {
	var matches, broken, healthy []any
	brokenTotal := 0
	for _, item := range items {
		isBroken := isRepairItemBroken(item)
		if isBroken {
			brokenTotal++
		}
		if needle != "" && repairItemMatches(item, needle) {
			matches = append(matches, item)
			continue
		}
		if isBroken {
			broken = append(broken, item)
		} else {
			healthy = append(healthy, item)
		}
	}
	return matches, broken, healthy, brokenTotal
}

func pickRepairItems(matches, broken, healthy []any, limit int) []any {
	out := make([]any, 0, limit)
	for _, group := range [][]any{matches, broken, healthy} {
		for _, item := range group {
			if len(out) >= limit {
				return out
			}
			out = append(out, item)
		}
	}
	return out
}

func isRepairItemBroken(item any) bool {
	m, ok := item.(map[string]any)
	if !ok {
		return false
	}
	for _, k := range []string{keyError, "err", "last_error"} {
		if s, isStr := m[k].(string); isStr && strings.TrimSpace(s) != "" {
			return true
		}
	}
	for _, k := range []string{"broken", "bad"} {
		if b, isBool := m[k].(bool); isBool && b {
			return true
		}
	}
	if b, isBool := m["healthy"].(bool); isBool && !b {
		return true
	}
	for _, k := range []string{keyStatus, "state"} {
		if s, isStr := m[k].(string); isStr && isRepairBrokenStatus(s) {
			return true
		}
	}
	return false
}

func isRepairBrokenStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "ok", "healthy", "good", "idle", "completed", "success":
		return false
	default:
		return true
	}
}

func repairItemMatches(item any, needle string) bool {
	return strings.Contains(strings.ToLower(jsonResult(item)), needle)
}

func lokiFilterTerms(args map[string]any) []string {
	var terms []string
	if filter, ok := args["filter"].(string); ok && filter != "" {
		terms = append(terms, filter)
	}
	if raw, ok := args["filters"].([]any); ok {
		for _, v := range raw {
			if s, isStr := v.(string); isStr {
				terms = append(terms, s)
			}
		}
	}
	return terms
}

func (d *Dispatcher) readLokiQuery(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	rawUnits := FixLokiUnitSelector(stringArg(args, "units"))
	baseUnits, inlineTerms, hasRawPipeline := splitLokiInlineFilter(rawUnits)
	units := baseUnits
	filtered := hasRawPipeline
	terms := append(lokiFilterTerms(args), inlineTerms...)
	if hasRawPipeline {
		units = rawUnits
	}
	if len(terms) > 0 {
		re := lokiFilterRegexWithScope(terms, c.scope)
		if re == "" {
			return nil, errors.New("no usable filter terms: use the release/file name or item id")
		}
		units += ` |~ "` + escapeLogQLString(re) + `"`
		filtered = true
	} else if !hasRawPipeline {
		if journalSel := excludeLokiJob(baseUnits, jellyfinTranscodeJob); journalSel != "" {
			units = journalSel
		}
	}

	minutes, _ := args["minutes_back"].(float64)
	if minutes <= 0 {
		minutes = defaultLokiMinutes
	}
	minutes = min(minutes, maxLokiMinutes)

	aroundIncident := c.scope.Generation <= 1
	explicitAround := false
	if v, ok := args["around_incident"].(bool); ok {
		aroundIncident = v
		explicitAround = true
	}
	now := time.Now()
	anchorName, from, to := lokiPrimaryWindow(aroundIncident, c.scope.ReportedAt, minutes, now)
	after, _ := args["context_after"].(float64)
	ctxAfter := min(int(after), maxLokiContextAfter)
	lines, err := d.queryLokiWindow(ctx, units, from, to, ctxAfter)
	if err != nil {
		return nil, err
	}
	shouldEnrich := filtered || strings.Contains(baseUnits, jellyfinTranscodeJob)
	if shouldEnrich {
		lines = d.enrichTranscodeContext(ctx, baseUnits, lines, now)
	}
	summary := extractTranscodeSummary(lines)
	lines = compactFFmpegProgressLines(lines)
	out := &LokiQueryOutput{
		Anchor:     anchorName,
		WindowFrom: from.UTC(),
		WindowTo:   to.UTC(),
		Lines:      lines,
		ItemIDs:    subtitleItemIDs(lines),
		Transcode:  summary,
	}
	if !explicitAround && anchorName == "now" && len(lines) == 0 &&
		!c.scope.ReportedAt.IsZero() && c.scope.ReportedAt.Before(from) {
		d.appendLokiReportHistory(ctx, out, baseUnits, units, shouldEnrich, c.scope.ReportedAt, minutes, now, ctxAfter)
	}
	return out, nil
}

func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

func lokiPrimaryWindow(
	around bool, reportedAt time.Time, minutes float64, now time.Time,
) (string, time.Time, time.Time) {
	if around && !reportedAt.IsZero() {
		from, to := reportTimeWindow(reportedAt, minutes, now)
		return "reported_at", from, to
	}
	return "now", now.Add(-time.Duration(minutes) * time.Minute), now
}

func (d *Dispatcher) appendLokiReportHistory(
	ctx context.Context, out *LokiQueryOutput, baseUnits, units string, shouldEnrich bool,
	reportedAt time.Time, minutes float64, now time.Time, ctxAfter int,
) {
	hFrom, hTo := reportTimeWindow(reportedAt, minutes, now)
	hLines, err := d.queryLokiWindow(ctx, units, hFrom, hTo, ctxAfter)
	if err != nil || len(hLines) == 0 {
		return
	}
	if shouldEnrich {
		hLines = d.enrichTranscodeContext(ctx, baseUnits, hLines, now)
	}
	hSummary := extractTranscodeSummary(hLines)
	hLines = compactFFmpegProgressLines(hLines)
	out.HistoryWindowFrom = hFrom.UTC()
	out.HistoryWindowTo = hTo.UTC()
	out.HistoryLines = hLines
	out.HistoryTranscode = hSummary
	if len(out.ItemIDs) == 0 {
		out.ItemIDs = subtitleItemIDs(hLines)
	}
}

const (
	transcodeCtxBefore   = 30 * time.Second
	transcodeCtxAfter    = 60 * time.Second
	transcodeFileAfter   = 2 * time.Minute
	transcodeAnchorDedup = 60 * time.Second
	transcodeCtxLimit    = 80
	maxTranscodeAnchors  = 3
	maxTranscodeFiles    = 3
	jellyfinTranscodeJob = "jellyfin-transcode"
)

const transcodeJournalContextFilter = ` |~ "(?i)(RemoteIP|RemoteEndPoint|IsInLocalNetwork|RemoteClientBitrateLimit|` +
	`VideoBitrate|-b:v|-maxrate|ffmpeg exited|transcoding failed|conversion failed|error initializing|` +
	`device creation failed|failed to create|cannot open hardware|vaapi|qsv|nvenc)"`

type transcodeFileAnchor struct {
	filename string
	anchor   time.Time
}

func selectorHasJob(selector string) bool {
	return strings.Contains(selector, "job=") || strings.Contains(selector, "job!=")
}

func excludeLokiJob(selector, job string) string {
	trimmed := strings.TrimSpace(selector)
	if trimmed == "" || !strings.HasSuffix(trimmed, "}") || selectorHasJob(trimmed) {
		return ""
	}
	clause := `job!="` + escapeLogQLString(job) + `"`
	prefix := strings.TrimSpace(trimmed[:len(trimmed)-1])
	if prefix == "{" {
		return "{" + clause + "}"
	}
	return prefix + "," + clause + "}"
}

func jellyfinJournalSelector(baseUnits string) string {
	if strings.Contains(strings.ToLower(baseUnits), "jellyfin") {
		return `{unit="jellyfin.service",job!="` + jellyfinTranscodeJob + `"}`
	}
	return excludeLokiJob(baseUnits, jellyfinTranscodeJob)
}

func matchedTranscodeFiles(lines []client.LokiLine) []transcodeFileAnchor {
	idx := map[string]int{}
	var out []transcodeFileAnchor
	for _, l := range lines {
		if l.Filename == "" {
			continue
		}
		if l.Job != jellyfinTranscodeJob && !strings.Contains(l.Filename, "FFmpeg.Transcode-") {
			continue
		}
		if pos, ok := idx[l.Filename]; ok {
			if l.Timestamp.After(out[pos].anchor) {
				out[pos].anchor = l.Timestamp
			}
			continue
		}
		if len(out) >= maxTranscodeFiles {
			continue
		}
		idx[l.Filename] = len(out)
		out = append(out, transcodeFileAnchor{filename: l.Filename, anchor: l.Timestamp})
	}
	return out
}

func (d *Dispatcher) enrichTranscodeContext(
	ctx context.Context, baseUnits string, lines []client.LokiLine, now time.Time,
) []client.LokiLine {
	if len(lines) == 0 || baseUnits == "" {
		return lines
	}
	ts := extractTranscodeSummary(lines)
	needsJournal := ts != nil && (ts.IsInLocalNetwork == nil || ts.RemoteLimitBps == 0 || ts.SpeedMaxX == 0)
	anchors := findTranscodeAnchors(lines)
	files := matchedTranscodeFiles(lines)
	if !needsJournal && len(anchors) == 0 && len(files) == 0 {
		return lines
	}
	if len(anchors) == 0 {
		anchors = []time.Time{lines[len(lines)-1].Timestamp}
	}
	if journalSel := jellyfinJournalSelector(baseUnits); journalSel != "" {
		q := journalSel + transcodeJournalContextFilter
		for _, anchor := range anchors {
			ctxFrom := anchor.Add(-transcodeCtxBefore)
			ctxTo := minTime(anchor.Add(transcodeCtxAfter), now)
			res, err := d.Loki.QueryRange(ctx, q, ctxFrom, ctxTo, transcodeCtxLimit)
			if err == nil && len(res.Lines) > 0 {
				lines = mergeTranscodeLines(lines, res.Lines)
			}
		}
	}
	for _, f := range files {
		sel := `{job="` + jellyfinTranscodeJob + `",filename="` + escapeLogQLString(f.filename) + `"}`
		fFrom := f.anchor.Add(-transcodeCtxBefore)
		fTo := minTime(f.anchor.Add(transcodeFileAfter), now)
		if res, err := d.Loki.QueryRange(ctx, sel, fFrom, fTo, transcodeCtxLimit); err == nil && len(res.Lines) > 0 {
			lines = mergeTranscodeLines(lines, res.Lines)
		}
	}
	return lines
}

func minTime(a, b time.Time) time.Time {
	if a.After(b) {
		return b
	}
	return a
}

func isPlaybackOrTranscodeLine(l client.LokiLine) bool {
	if l.Job == jellyfinTranscodeJob || strings.Contains(l.Filename, "FFmpeg.Transcode-") {
		return true
	}
	low := strings.ToLower(l.Message)
	for _, needle := range []string{
		"ffmpeg", "-b:v", "-maxrate", "transcod", "mediainfohelper",
		"playbackinfo", "streambuilder", "playing ", "playback start", "videobitrate=", "/videos/",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func findTranscodeAnchors(lines []client.LokiLine) []time.Time {
	var anchors []time.Time
	for i := len(lines) - 1; i >= 0 && len(anchors) < maxTranscodeAnchors; i-- {
		if !isPlaybackOrTranscodeLine(lines[i]) {
			continue
		}
		ts := lines[i].Timestamp
		near := false
		for _, prev := range anchors {
			diff := prev.Sub(ts)
			if diff < 0 {
				diff = -diff
			}
			if diff < transcodeAnchorDedup {
				near = true
				break
			}
		}
		if !near {
			anchors = append(anchors, ts)
		}
	}
	return anchors
}

type speedStreamBounds struct {
	minIdx int
	maxIdx int
	minVal float64
	maxVal float64
}

func isPureFFmpegProgressLine(msg string) bool {
	if !reFFmpegSpeed.MatchString(msg) {
		return false
	}
	if reRemoteIP.MatchString(msg) || reLocalNetwork.MatchString(msg) ||
		reRemoteLimit.MatchString(msg) || reTargetBitrate.MatchString(msg) ||
		isTranscodeEncodeErrorLine(msg) {
		return false
	}
	return true
}

func firstFFmpegSpeed(msg string) (float64, bool) {
	m := reFFmpegSpeed.FindStringSubmatch(msg)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	return v, err == nil && v > 0
}

func compactFFmpegProgressLines(lines []client.LokiLine) []client.LokiLine {
	bounds := map[string]*speedStreamBounds{}
	pure := make([]bool, len(lines))
	for i, l := range lines {
		if !isPureFFmpegProgressLine(l.Message) {
			continue
		}
		spd, ok := firstFFmpegSpeed(l.Message)
		if !ok {
			continue
		}
		pure[i] = true
		b, exists := bounds[l.Filename]
		if !exists {
			bounds[l.Filename] = &speedStreamBounds{minIdx: i, maxIdx: i, minVal: spd, maxVal: spd}
			continue
		}
		if spd < b.minVal {
			b.minVal, b.minIdx = spd, i
		}
		if spd >= b.maxVal {
			b.maxVal, b.maxIdx = spd, i
		}
	}
	if len(bounds) == 0 {
		return lines
	}
	const speedBoundsPerStream = 2
	keep := make(map[int]bool, len(bounds)*speedBoundsPerStream)
	for _, b := range bounds {
		keep[b.minIdx] = true
		keep[b.maxIdx] = true
	}
	out := make([]client.LokiLine, 0, len(lines))
	for i, l := range lines {
		if !pure[i] || keep[i] {
			out = append(out, l)
		}
	}
	return out
}

func isTranscodeContextLine(msg string) bool {
	if reRemoteIP.MatchString(msg) || reLocalNetwork.MatchString(msg) ||
		reRemoteLimit.MatchString(msg) || reTargetBitrate.MatchString(msg) || reFFmpegSpeed.MatchString(msg) {
		return true
	}
	return isTranscodeEncodeErrorLine(msg)
}

func mergeTranscodeLines(base, extra []client.LokiLine) []client.LokiLine {
	seen := make(map[string]bool, len(base))
	out := make([]client.LokiLine, 0, len(base)+len(extra))
	for _, l := range base {
		seen[lokiLineKey(l)] = true
		out = append(out, l)
	}
	for _, l := range extra {
		if !isTranscodeContextLine(l.Message) {
			continue
		}
		k := lokiLineKey(l)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, l)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out
}

func lokiLineKey(l client.LokiLine) string {
	return strconv.FormatInt(l.Timestamp.UnixNano(), 10) + "\x00" + l.Message
}

func reportTimeWindow(anchor time.Time, minutes float64, now time.Time) (time.Time, time.Time) {
	const windowHalves = 2
	half := time.Duration(minutes/windowHalves) * time.Minute
	from, to := anchor.Add(-half), anchor.Add(half)
	if to.After(now) {
		to = now
	}
	return from, to
}

func (d *Dispatcher) queryLokiWindow(
	ctx context.Context, units string, from, to time.Time, ctxAfter int,
) ([]client.LokiLine, error) {
	res, err := d.Loki.QueryRange(ctx, units, from, to, lokiResultLimit)
	if err != nil {
		return nil, err
	}
	lines := res.Lines
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Timestamp.Before(lines[j].Timestamp) })
	return d.withLokiContext(ctx, lines, ctxAfter, to), nil
}

type LokiQueryOutput struct {
	Anchor            string            `json:"anchor,omitempty"`
	WindowFrom        time.Time         `json:"window_from,omitzero"`
	WindowTo          time.Time         `json:"window_to,omitzero"`
	Lines             []client.LokiLine `json:"lines"`
	ItemIDs           []string          `json:"item_ids,omitempty"`
	Transcode         *TranscodeSummary `json:"transcode,omitempty"`
	HistoryWindowFrom time.Time         `json:"history_window_from,omitzero"`
	HistoryWindowTo   time.Time         `json:"history_window_to,omitzero"`
	HistoryLines      []client.LokiLine `json:"history_lines,omitempty"`
	HistoryTranscode  *TranscodeSummary `json:"history_transcode,omitempty"`
}

const (
	maxLokiContextAfter   = 30
	maxLokiContextMatches = 5
)

func (d *Dispatcher) withLokiContext(
	ctx context.Context,
	lines []client.LokiLine,
	n int,
	to time.Time,
) []client.LokiLine {
	if n <= 0 {
		return lines
	}
	type lineKey struct {
		at  int64
		msg string
	}
	seen := make(map[lineKey]bool, len(lines))
	var picked []int
	for i, l := range lines {
		seen[lineKey{l.Timestamp.UnixNano(), l.Message}] = true
		if key, _ := lokiContextStream(l); key != "" {
			picked = append(picked, i)
		}
	}
	if len(picked) > maxLokiContextMatches {
		picked = picked[len(picked)-maxLokiContextMatches:]
	}
	windowEnd := map[string]time.Time{}
	blocks := map[int][]client.LokiLine{}
	for _, i := range picked {
		m := lines[i]
		streamKey, streamSel := lokiContextStream(m)
		if end, ok := windowEnd[streamKey]; ok && !m.Timestamp.After(end) {
			continue
		}
		res, err := d.Loki.QueryForward(ctx, streamSel, m.Timestamp, to, n+1)
		if err != nil {
			continue
		}
		end := m.Timestamp
		for _, l := range res.Lines {
			if l.Timestamp.After(end) {
				end = l.Timestamp
			}
			k := lineKey{l.Timestamp.UnixNano(), l.Message}
			if seen[k] {
				continue
			}
			seen[k] = true
			l.Context = true
			blocks[i] = append(blocks[i], l)
		}
		windowEnd[streamKey] = end
	}
	out := make([]client.LokiLine, 0, len(lines))
	for i, l := range lines {
		out = append(out, l)
		out = append(out, blocks[i]...)
	}
	return out
}

var subtitleCachePathID = regexp.MustCompile(
	`(?i)/subtitles/[0-9a-f]{2}/([0-9a-f]{32}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/`)

func subtitleItemIDs(lines []client.LokiLine) []string {
	var ids []string
	for _, l := range lines {
		for _, m := range subtitleCachePathID.FindAllStringSubmatch(l.Message, -1) {
			id := strings.ToLower(strings.ReplaceAll(m[1], "-", ""))
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

var (
	lokiAlnumRun      = regexp.MustCompile(`[A-Za-z0-9]+`)
	lokiInlineEqStage = regexp.MustCompile(`^\s*\|=\s*"((?:\\.|[^"\\])*)"`)
)

const (
	maxLokiFilterTerms = 5
	minLokiTermAlnum   = 3
	uuidHexLen         = 32
	uuidSeg1End        = 8
	uuidSeg2End        = 12
	uuidSeg3End        = 16
	uuidSeg4End        = 20
)

func splitLokiInlineFilter(selector string) (string, []string, bool) {
	trimmed := strings.TrimSpace(selector)
	closeIdx := findSelectorClose(trimmed)
	if closeIdx < 0 {
		return trimmed, nil, false
	}
	base := strings.TrimSpace(trimmed[:closeIdx+1])
	rest := strings.TrimSpace(trimmed[closeIdx+1:])
	if rest == "" {
		return base, nil, false
	}
	var literals []string
	cur := rest
	for cur != "" {
		m := lokiInlineEqStage.FindStringSubmatchIndex(cur)
		if m == nil {
			return base, nil, true
		}
		raw := cur[m[2]:m[3]]
		raw = strings.ReplaceAll(raw, `\"`, `"`)
		raw = strings.ReplaceAll(raw, `\\`, `\`)
		literals = append(literals, raw)
		cur = strings.TrimSpace(cur[m[1]:])
	}
	return base, literals, false
}

func findSelectorClose(s string) int {
	if !strings.HasPrefix(s, "{") {
		return -1
	}
	inQuote := false
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		switch s[i] {
		case '\\':
			if inQuote {
				escaped = true
			}
		case '"':
			inQuote = !inQuote
		case '}':
			if !inQuote {
				return i
			}
		}
	}
	return -1
}

func lokiTermPattern(t string) string {
	rawRuns := lokiAlnumRun.FindAllString(t, -1)
	seen := make(map[string]bool, len(rawRuns))
	runs := make([]string, 0, len(rawRuns))
	total := 0
	for _, r := range rawRuns {
		key := strings.ToLower(r)
		if seen[key] {
			continue
		}
		seen[key] = true
		total += len(r)
		runs = append(runs, regexp.QuoteMeta(r))
	}
	if total < minLokiTermAlnum {
		return ""
	}
	return strings.Join(runs, ".*")
}

func lokiUUIDPattern(id string) string {
	hex := strings.ReplaceAll(strings.TrimSpace(id), "-", "")
	if len(hex) != uuidHexLen {
		return ""
	}
	for i := range len(hex) {
		c := hex[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return ""
		}
	}
	return hex[:uuidSeg1End] + "-?" +
		hex[uuidSeg1End:uuidSeg2End] + "-?" +
		hex[uuidSeg2End:uuidSeg3End] + "-?" +
		hex[uuidSeg3End:uuidSeg4End] + "-?" +
		hex[uuidSeg4End:]
}

func lokiFilterRegex(terms []string) string {
	return lokiFilterRegexWithScope(terms, Scope{})
}

func lokiFilterRegexWithScope(terms []string, scope Scope) string {
	var alts []string
	for _, t := range terms {
		pat := lokiTermPattern(t)
		if pat == "" || slices.Contains(alts, pat) {
			continue
		}
		alts = append(alts, pat)
		if len(alts) == maxLokiFilterTerms {
			break
		}
	}
	if len(alts) == 0 {
		return ""
	}
	if uid := lokiUUIDPattern(scope.JellyfinItemID); uid != "" && !slices.Contains(alts, uid) {
		alts = append(alts, uid)
	}
	if hint := lokiTermPattern(scope.ReleaseHint); hint != "" && !slices.Contains(alts, hint) {
		alts = append(alts, hint)
	}
	return "(?i)(" + strings.Join(alts, "|") + ")"
}

// escapeLogQLString escapes backslashes and double quotes so a filter string
// can be safely embedded in a double-quoted LogQL string literal.
func escapeLogQLString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `"`, `\"`)
}

type BoundedListDirResult struct {
	Path           string                       `json:"path"`
	TotalEntries   int                          `json:"total_entries"`
	MatchedEntries int                          `json:"matched_entries,omitempty"`
	Truncated      bool                         `json:"truncated"`
	Entries        []mediaagentapi.ListDirEntry `json:"entries"`
}

func (d *Dispatcher) readListDirectory(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	path, _ := args[paramPath].(string)
	if c.scope.What == WhatStuckRead {
		return nil, errStuckReadNoList
	}
	res, err := d.MediaAgent.ListDirectory(ctx, path)
	if err != nil {
		return nil, err
	}
	filter, _ := args[paramFilter].(string)
	needle := strings.ToLower(strings.TrimSpace(filter))
	if needle == "" && len(res.Entries) <= maxListDirEntries {
		return res, nil
	}
	return boundListDir(res, needle), nil
}

func boundListDir(res *mediaagentapi.ListDirResult, needle string) *BoundedListDirResult {
	var matched, rest []mediaagentapi.ListDirEntry
	for _, e := range res.Entries {
		if needle != "" && (strings.Contains(strings.ToLower(e.Name), needle) ||
			strings.Contains(strings.ToLower(e.Target), needle)) {
			matched = append(matched, e)
		} else {
			rest = append(rest, e)
		}
	}
	source := rest
	if needle != "" {
		source = matched
	}
	picked := slices.Clone(source[:min(len(source), maxListDirEntries)])
	return &BoundedListDirResult{
		Path:           res.Path,
		TotalEntries:   len(res.Entries),
		MatchedEntries: len(matched),
		Truncated:      len(picked) < len(res.Entries),
		Entries:        picked,
	}
}

func (d *Dispatcher) readDiskInfo(ctx context.Context, _ *toolCall, _ map[string]any) (any, error) {
	return d.MediaAgent.DiskUsage(ctx)
}

// EpisodeStatus is one episode's presence/file state, as reported by
// resolveMediaStatus for a TV title.
type EpisodeStatus struct {
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	HasFile bool   `json:"has_file"`
	Path    string `json:"path,omitempty"`
	Size    int64  `json:"size,omitempty"`
}

type MediaStatusResult struct {
	MediaType       string          `json:"media_type"`
	Title           string          `json:"title"`
	SeriesID        int             `json:"series_id,omitempty"`
	MovieID         int             `json:"movie_id,omitempty"`
	HasFile         bool            `json:"has_file"`
	Path            string          `json:"path,omitempty"`
	Size            int64           `json:"size,omitempty"`
	TotalEpisodes   int             `json:"total_episodes,omitempty"`
	MissingEpisodes int             `json:"missing_episodes,omitempty"`
	Truncated       bool            `json:"truncated,omitempty"`
	Episodes        []EpisodeStatus `json:"episodes,omitempty"`

	episodeID    int
	foundEpisode bool
}

func (d *Dispatcher) resolveMediaStatus(
	ctx context.Context, mediaType, title string, season, episode int, includeFiles bool,
) (*MediaStatusResult, error) {
	switch mediaType {
	case client.ReplaceMediaMovie:
		return d.resolveMovieStatus(ctx, title, includeFiles)
	case client.ReplaceMediaTV:
		return d.resolveTVStatus(ctx, title, season, episode, includeFiles)
	default:
		return nil, fmt.Errorf("arr_media_status: unknown media_type %q", mediaType)
	}
}

func (d *Dispatcher) resolveMovieStatus(
	ctx context.Context, title string, includeFiles bool,
) (*MediaStatusResult, error) {
	movie, err := d.Radarr.SearchMovie(ctx, title)
	if err != nil {
		return nil, err
	}
	res := &MediaStatusResult{
		MediaType: client.ReplaceMediaMovie,
		Title:     movie.Title,
		MovieID:   movie.ID,
		HasFile:   movie.HasFile,
	}
	if !movie.HasFile || !includeFiles {
		return res, nil
	}
	files, err := d.Radarr.GetMovieFiles(ctx, movie.ID)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.ID == movie.MovieFileID {
			res.Path, res.Size = f.Path, f.Size
			break
		}
	}
	return res, nil
}

func (d *Dispatcher) resolveTVStatus(
	ctx context.Context, title string, season, episode int, includeFiles bool,
) (*MediaStatusResult, error) {
	series, err := d.Sonarr.SearchSeries(ctx, title)
	if err != nil {
		return nil, err
	}
	res := &MediaStatusResult{MediaType: client.ReplaceMediaTV, Title: series.Title, SeriesID: series.ID}

	episodes, err := d.Sonarr.GetEpisodes(ctx, series.ID, season)
	if err != nil {
		return nil, err
	}
	fileByID, err := d.loadEpisodeFiles(ctx, series.ID, episodes, includeFiles)
	if err != nil {
		return nil, err
	}

	allHaveFile := len(episodes) > 0
	all := make([]EpisodeStatus, 0, len(episodes))
	targetIdx := -1
	missingCount := 0
	for i, ep := range episodes {
		es := EpisodeStatus{Season: ep.SeasonNumber, Episode: ep.EpisodeNumber, HasFile: ep.HasFile}
		if ep.HasFile {
			if f, ok := fileByID[ep.EpisodeFileID]; ok {
				es.Path, es.Size = f.Path, f.Size
			}
		} else {
			allHaveFile = false
			missingCount++
		}
		all = append(all, es)

		if !res.foundEpisode && matchesEpisodeTarget(ep, season, episode) {
			res.HasFile, res.Path, res.Size = es.HasFile, es.Path, es.Size
			res.episodeID, res.foundEpisode = ep.ID, true
			targetIdx = i
		}
	}
	if episode < 0 {
		res.HasFile = allHaveFile
	}
	if includeFiles {
		res.Episodes, res.TotalEpisodes, res.MissingEpisodes, res.Truncated = boundEpisodeStatuses(
			all, targetIdx, missingCount,
		)
	}
	return res, nil
}

func matchesEpisodeTarget(ep client.Episode, season, episode int) bool {
	return episode >= 0 && ep.EpisodeNumber == episode && (season < 0 || ep.SeasonNumber == season)
}

func (d *Dispatcher) loadEpisodeFiles(
	ctx context.Context, seriesID int, episodes []client.Episode, includeFiles bool,
) (map[int]client.EpisodeFile, error) {
	if !includeFiles || !slices.ContainsFunc(episodes, func(ep client.Episode) bool { return ep.HasFile }) {
		return map[int]client.EpisodeFile{}, nil
	}
	files, err := d.Sonarr.GetEpisodeFiles(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	fileByID := make(map[int]client.EpisodeFile, len(files))
	for _, f := range files {
		fileByID[f.ID] = f
	}
	return fileByID, nil
}

func boundEpisodeStatuses(all []EpisodeStatus, targetIdx, missingCount int) ([]EpisodeStatus, int, int, bool) {
	if len(all) <= maxMediaStatusEpisodes {
		return all, 0, 0, false
	}
	picked := make([]EpisodeStatus, 0, maxMediaStatusEpisodes)
	seen := make([]bool, len(all))
	add := func(i int) {
		if i < 0 || i >= len(all) || seen[i] || len(picked) >= maxMediaStatusEpisodes {
			return
		}
		seen[i] = true
		picked = append(picked, all[i])
	}
	add(targetIdx)
	for i, es := range all {
		if !es.HasFile {
			add(i)
		}
	}
	for i := range all {
		add(i)
	}
	return picked, len(all), missingCount, true
}

func (d *Dispatcher) readArrMediaStatus(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	mediaType, _ := args[paramMediaType].(string)
	title, _ := args[paramTitle].(string)
	return d.resolveMediaStatus(
		ctx,
		mediaType,
		title,
		intArgOrSentinel(args, paramSeason),
		intArgOrSentinel(args, paramEpisode),
		true,
	)
}

func (d *Dispatcher) readArrGrabHistory(ctx context.Context, _ *toolCall, args map[string]any) (any, error) {
	mediaType, _ := args[paramMediaType].(string)
	title, _ := args[paramTitle].(string)
	season := intArgOrSentinel(args, paramSeason)

	switch mediaType {
	case client.ReplaceMediaMovie:
		movie, err := d.Radarr.SearchMovie(ctx, title)
		if err != nil {
			return nil, err
		}
		return d.Radarr.MovieGrabHistory(ctx, movie.ID)
	case client.ReplaceMediaTV:
		series, err := d.Sonarr.SearchSeries(ctx, title)
		if err != nil {
			return nil, err
		}
		return d.Sonarr.SeriesGrabHistory(ctx, series.ID, season)
	default:
		return nil, fmt.Errorf("arr_grab_history: unknown media_type %q", mediaType)
	}
}

// --- write (autonomous action) handlers ---

func (d *Dispatcher) dispatchRefreshLinks(ctx context.Context, c *toolCall, _ map[string]any) (any, error) {
	sctx, err := c.act(ctx, nil)
	if err != nil {
		return nil, err
	}
	runID, err := d.Decypharr.RefreshLinks(sctx)
	if err != nil {
		return nil, err
	}
	return map[string]string{keyRunID: runID, keyStatus: statusStarted}, nil
}

func (d *Dispatcher) dispatchRepairSweep(ctx context.Context, c *toolCall, _ map[string]any) (any, error) {
	sctx, err := c.act(ctx, nil)
	if err != nil {
		return nil, err
	}
	runID, err := d.Decypharr.RunRepairSweep(sctx)
	if err != nil {
		return nil, err
	}
	return map[string]string{keyRunID: runID, keyStatus: statusStarted}, nil
}

func (d *Dispatcher) dispatchCacheCleanup(ctx context.Context, c *toolCall, _ map[string]any) (any, error) {
	sctx, actErr := c.act(ctx, nil)
	if actErr != nil {
		return nil, actErr
	}
	if err := d.Decypharr.MountCacheCleanup(sctx); err != nil {
		return nil, err
	}
	return map[string]string{keyStatus: statusStarted}, nil
}

func (d *Dispatcher) dispatchLibraryScan(ctx context.Context, c *toolCall, _ map[string]any) (any, error) {
	if c.scope.What == WhatSubtitles {
		return nil, errSubtitlesNoServiceWide
	}
	status, err := d.Jellyfin.ScanStatus(ctx)
	if err == nil && status.Running {
		return nil, refuseWith("a library scan is already running", map[string]any{
			keyStatus:      "already_running",
			"progress_pct": status.ProgressPct,
			"note":         "a library scan is already in progress — do not trigger another; wait for it to finish",
		})
	}
	sctx, actErr := c.act(ctx, nil)
	if actErr != nil {
		return nil, actErr
	}
	if scanErr := d.Jellyfin.LibraryScan(sctx); scanErr != nil {
		return nil, scanErr
	}
	return map[string]string{keyStatus: statusStarted}, nil
}

// restartReadyTimeout/Interval bound how long a restart dispatch waits for
// the service to actually accept requests after systemd reports the restart
// done. systemd's "active" state only means the process launched — it says
// nothing about whether the app inside has finished initializing. Confirmed
// live: restart_jellyfin reported success in 3.1s, but Jellyfin didn't
// finish loading plugins/probing ffmpeg and start accepting connections
// until ~6s in, and the very next tool call in the same run hit it during
// that gap and got connection-refused.
const (
	restartReadyTimeout  = 30 * time.Second
	restartReadyInterval = time.Second
)

// waitUntilReady polls probe until it succeeds or timeout elapses, returning
// the last error if it never succeeds (or ctx.Err() if ctx is canceled
// first).
func waitUntilReady(ctx context.Context, timeout, interval time.Duration, probe func(context.Context) error) error {
	deadline := time.Now().Add(timeout)
	lastErr := probe(ctx)
	for lastErr != nil && time.Now().Before(deadline) {
		select {
		case <-time.After(interval):
		case <-ctx.Done():
			return ctx.Err()
		}
		lastErr = probe(ctx)
	}
	return lastErr
}

func (c *toolCall) settleRestart(ctx context.Context) {
	if c.journal == nil || c.scope.IncidentID == "" {
		return
	}
	jctx, cancel := detached(ctx)
	defer cancel()
	var gen int64
	if c.gate != nil {
		gen = c.gate.Gen()
	}
	_ = c.journal.SettleDisruption(jctx, journal.Disruption{
		Action: c.tool, IncidentID: c.scope.IncidentID, Generation: gen, CallID: c.callID,
	})
}

func (d *Dispatcher) dispatchRestartDecypharr(ctx context.Context, c *toolCall, _ map[string]any) (any, error) {
	sctx, actErr := c.act(ctx, nil)
	if actErr != nil {
		return nil, actErr
	}
	if err := d.MediaAgent.RestartService(sctx, "decypharr"); err != nil {
		return nil, err
	}
	probe := func(ctx context.Context) error {
		_, err := d.Decypharr.RepairStatus(ctx)
		return err
	}
	timeout, interval := c.ready()
	if err := waitUntilReady(ctx, timeout, interval, probe); err != nil {
		return nil, notReady(fmt.Errorf("decypharr restarted but did not become ready: %w", err))
	}
	c.settleRestart(ctx)
	return map[string]string{keyStatus: "restarted"}, nil
}

// jellyfinServing reports whether Jellyfin will actually serve an
// application request, not merely accept a connection.
//
// Ping alone was too weak a readiness signal: a library scan triggered
// immediately after a restart returned 503 while Ping was already answering
// 200 — observed on a live -disruptive sweep. This is the same failure the
// Ping probe was itself introduced to fix (a restart reporting success before
// Jellyfin was up), one layer in: the process is listening, but the app has
// not finished initialising.
//
// ScanStatus is used as the second probe because it is authenticated and
// library-scoped, so it exercises roughly what the callers that follow a
// restart need. It can only ever make readiness later, never earlier, so a
// slightly conservative verdict costs a few seconds of a 30s budget.
func (d *Dispatcher) jellyfinServing(ctx context.Context) error {
	if err := d.Jellyfin.Ping(ctx); err != nil {
		return err
	}
	_, err := d.Jellyfin.ScanStatus(ctx)
	return err
}

func (d *Dispatcher) dispatchRestartJellyfin(ctx context.Context, c *toolCall, _ map[string]any) (any, error) {
	if c.scope.What == WhatSubtitles {
		return nil, errSubtitlesNoServiceWide
	}
	sctx, actErr := c.act(ctx, nil)
	if actErr != nil {
		return nil, actErr
	}
	if err := d.MediaAgent.RestartService(sctx, "jellyfin"); err != nil {
		return nil, err
	}
	timeout, interval := c.ready()
	if err := waitUntilReady(ctx, timeout, interval, d.jellyfinServing); err != nil {
		return nil, notReady(fmt.Errorf("jellyfin restarted but did not become ready: %w", err))
	}
	c.settleRestart(ctx)
	return map[string]string{keyStatus: "restarted"}, nil
}

// dispatchDecypharrRecheck rechecks a single named decypharr entry.
func (d *Dispatcher) dispatchDecypharrRecheck(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	name, _ := args[paramName].(string)
	if name == "" {
		return nil, refuse("name is required")
	}
	fix := true
	if v, ok := args["fix"].(bool); ok {
		fix = v
	}
	sctx, actErr := c.act(ctx, map[string]any{paramName: name, "fix": fix})
	if actErr != nil {
		return nil, actErr
	}
	if err := d.Decypharr.RecheckEntry(sctx, name, fix); err != nil {
		return nil, err
	}
	return map[string]string{keyStatus: "rechecked"}, nil
}

func (d *Dispatcher) dispatchSonarrRescan(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	title, _ := args[paramTitle].(string)
	series, err := d.Sonarr.SearchSeries(ctx, title)
	if errors.Is(err, client.ErrNotFound) {
		return nil, refuse("series not found in sonarr")
	}
	if err != nil {
		return nil, err
	}
	sctx, actErr := c.act(ctx, map[string]any{paramSeriesID: series.ID, paramTitle: title})
	if actErr != nil {
		return nil, actErr
	}
	if rescanErr := d.Sonarr.RescanSeries(sctx, series.ID); rescanErr != nil {
		return nil, rescanErr
	}
	return map[string]any{paramSeriesID: series.ID, keyStatus: "rescan_queued"}, nil
}

func (d *Dispatcher) dispatchRadarrRescan(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	title, _ := args[paramTitle].(string)
	movie, err := d.Radarr.SearchMovie(ctx, title)
	if errors.Is(err, client.ErrNotFound) {
		return nil, refuse("movie not found in radarr")
	}
	if err != nil {
		return nil, err
	}
	sctx, actErr := c.act(ctx, map[string]any{paramMovieID: movie.ID, paramTitle: title})
	if actErr != nil {
		return nil, actErr
	}
	if rescanErr := d.Radarr.RescanMovie(sctx, movie.ID); rescanErr != nil {
		return nil, rescanErr
	}
	return map[string]any{paramMovieID: movie.ID, keyStatus: "rescan_queued"}, nil
}

func (d *Dispatcher) dispatchClearJellyfinCache(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	itemID, _ := args[paramItemID].(string)
	sctx, actErr := c.act(ctx, map[string]any{paramItemID: itemID})
	if actErr != nil {
		return nil, actErr
	}
	if err := d.Jellyfin.DeleteCache(sctx, itemID); err != nil {
		return nil, err
	}
	return map[string]string{keyStatus: "cache_cleared"}, nil
}

// ErrArrTargetHasFile is returned by dispatchArrSearchMissing's precondition
// check — exported (rather than an ad-hoc [fmt.Errorf] at the call site) so
// both tests and live-check tooling can assert on it with [errors.Is] instead
// of matching message text. Live-check in particular expects to see this on
// a healthy library: the discovered fixture title normally already has a
// file, so the check exercising this tool is expected to hit the refusal
// path, not a real search.
var ErrArrTargetHasFile = errors.New(
	"arr_search_missing refused: a file already exists for this target — use " +
		"escalate_action=remove_and_search (owner-approved) if it's bad, not this tool")

// dispatchArrSearchMissing triggers Sonarr/Radarr to search for content
// confirmed missing by arr_media_status. The safety property is this
// precondition, not a prompt instruction: it re-resolves the target itself
// (never trusts a possibly-stale earlier arr_media_status call) and refuses
// unless HasFile is false, so this tool can never become a backdoor around
// owner-approved remove_and_search — with nothing on disk there is nothing
// to delete or blocklist, so triggering a search is always non-destructive.
func (d *Dispatcher) dispatchArrSearchMissing(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	mediaType, _ := args[paramMediaType].(string)
	title, _ := args[paramTitle].(string)
	season := intArgOrSentinel(args, paramSeason)
	episode := intArgOrSentinel(args, paramEpisode)

	status, err := d.resolveMediaStatus(ctx, mediaType, title, season, episode, false)
	if err != nil {
		return nil, err
	}
	if status.HasFile {
		return nil, refuseCause(ErrArrTargetHasFile)
	}

	params := map[string]any{
		paramMediaType: mediaType, paramTitle: title, paramSeason: season, paramEpisode: episode,
	}
	scope, searchErr := d.triggerArrSearch(ctx, c, params, mediaType, status, season, episode)
	if searchErr != nil {
		return nil, searchErr
	}
	return map[string]any{keyStatus: statusStarted, paramScope: scope}, nil
}

func (d *Dispatcher) triggerArrSearch(
	ctx context.Context, c *toolCall, params map[string]any, mediaType string, status *MediaStatusResult,
	season, episode int,
) (string, error) {
	switch {
	case mediaType == client.ReplaceMediaMovie:
		sctx, err := c.act(ctx, params)
		if err != nil {
			return "", err
		}
		return "movie", d.Radarr.SearchMovieNow(sctx, status.MovieID)
	case episode >= 0:
		if !status.foundEpisode {
			return "", refuse("episode not found in sonarr")
		}
		sctx, err := c.act(ctx, params)
		if err != nil {
			return "", err
		}
		_, err = d.Sonarr.SearchEpisodes(sctx, []int{status.episodeID})
		return "episode", err
	case season >= 0:
		sctx, err := c.act(ctx, params)
		if err != nil {
			return "", err
		}
		return "season", d.Sonarr.SeasonSearch(sctx, status.SeriesID, season)
	default:
		sctx, err := c.act(ctx, params)
		if err != nil {
			return "", err
		}
		return "series", d.Sonarr.SeriesSearch(sctx, status.SeriesID)
	}
}

// findSonarrEpisodeID looks up Sonarr's internal episode ID for a
// season/episode number — SearchEpisodes takes that ID, not the human-facing
// episode number MediaStatusResult reports.
func (d *Dispatcher) findSonarrEpisodeID(ctx context.Context, seriesID, season, episode int) (int, error) {
	episodes, err := d.Sonarr.GetEpisodes(ctx, seriesID, season)
	if err != nil {
		return 0, err
	}
	for _, ep := range episodes {
		if ep.EpisodeNumber == episode {
			return ep.ID, nil
		}
	}
	return 0, refuse("episode not found in sonarr")
}

// --- approval (owner-approved escalation) handlers ---

// readArrRemoveAndSearchPlan builds a read-only preview of a Sonarr/Radarr
// remove-and-re-search — never deletes anything. This is the tool's Handler,
// so it is what a live-check (and the dashboard's Preview button) both call.
func (d *Dispatcher) readArrRemoveAndSearchPlan(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	return d.planRemoveAndSearch(ctx, args, c.scope.What != WhatStuckRead)
}

func (d *Dispatcher) planRemoveAndSearch(ctx context.Context, args map[string]any, probe bool) (any, error) {
	req, arrClient, err := d.buildReplaceRequest(args)
	if err != nil {
		return nil, err
	}
	plan, err := arrClient.PlanReplace(ctx, req)
	if err != nil {
		return nil, err
	}
	if probe {
		plan.Readability = d.probeReplaceReadability(ctx, plan)
	} else {
		plan.Readability = &client.ReadabilityProbe{}
	}
	return plan, nil
}

// maxReadabilityProbes bounds how many of a plan's files get read. Each probe
// pulls up to 100MiB through the FUSE mount, and a series-scope plan can list
// far more files than that is worth spending on.
const maxReadabilityProbes = 10

// probeReplaceReadability tests whether any file this plan would delete can
// actually be read, so replaceOperation can check the agent's
// stated premise against reality.
//
// Stops at the first readable file: one is enough to contradict an
// "unreadable" claim, and if a plan contains both readable and unreadable
// files then its scope is too wide, which is equally a reason not to run it.
// A missing media-agent yields Checked:false — an absent signal must never
// read as either healthy or broken.
func (d *Dispatcher) probeReplaceReadability(ctx context.Context, plan *client.ReplacePlan) *client.ReadabilityProbe {
	probe := &client.ReadabilityProbe{}
	if !d.MediaAgent.Configured() {
		return probe
	}
	probe.Checked = true
	for _, f := range plan.Files {
		if probe.Probed >= maxReadabilityProbes {
			break
		}
		if f.Path == "" {
			continue
		}
		probe.Probed++
		result, err := d.MediaAgent.DDReadabilityTest(ctx, f.Path)
		if err != nil || result == nil {
			continue
		}
		if result.Error == "" && result.BytesRead > 0 {
			probe.ReadableFile, probe.BytesRead = f.Path, result.BytesRead
			return probe
		}
	}
	return probe
}

func (d *Dispatcher) replaceOperation(subject operation.Subject, planJSON []byte) (operation.Spec, error) {
	var plan client.ReplacePlan
	if err := json.Unmarshal(planJSON, &plan); err != nil {
		return operation.Spec{}, fmt.Errorf("decode approved escalation plan: %w", err)
	}
	if err := checkReplacePremise(&plan); err != nil {
		return operation.Spec{}, err
	}
	arrClient := d.Sonarr
	if plan.MediaType == client.ReplaceMediaMovie {
		arrClient = d.Radarr
	}
	if arrClient == nil {
		return operation.Spec{}, fmt.Errorf("no client configured for media_type %q", plan.MediaType)
	}
	return opexec.ReplaceSpec(subject, &plan, planJSON)
}

// checkReplacePremise refuses a plan whose stated reason is contradicted by
// what probing its targets found.
//
// Only the "unreadable" premise is mechanically checkable, so only it is
// enforced: wrong_content and wrong_quality are claims about what the file
// contains, which a successful read says nothing about. Those still reach the
// owner with the readability result rendered in the preview, which is where
// the judgement belongs.
func checkReplacePremise(plan *client.ReplacePlan) error {
	if plan.Reason != client.ReplaceReasonUnreadable {
		return nil
	}
	probe := plan.Readability
	if probe == nil || !probe.Checked || probe.ReadableFile == "" {
		return nil
	}
	return fmt.Errorf(
		"refusing to delete: this plan claims %q but %s read back fine (%d bytes). "+
			"Either the diagnosis is wrong or the scope is too wide — re-diagnose, or "+
			"state the real reason",
		client.ReplaceReasonUnreadable, probe.ReadableFile, probe.BytesRead)
}

// buildReplaceRequest validates the arguments for the one tool that deletes
// media files. Everything here comes from LLM output via escalate_params, so
// each field is checked rather than coerced: a silently-wrong value does not
// produce a wrong answer, it produces a wrong deletion. The owner approves a
// preview built from these same values, so a field that degrades quietly also
// makes the approval dialog a lie.
func (d *Dispatcher) buildReplaceRequest(args map[string]any) (client.ReplaceRequest, *client.ArrClient, error) {
	mediaType, _ := args[paramMediaType].(string)
	title, _ := args[paramTitle].(string)
	scope, _ := args[paramScope].(string)

	if strings.TrimSpace(title) == "" {
		// An empty title matches the first item in the library (every string
		// contains ""), so this would delete an unrelated movie or series.
		return client.ReplaceRequest{}, nil, errors.New("arr_remove_and_search: title is required")
	}

	season, err := intArg(args, paramSeason)
	if err != nil {
		return client.ReplaceRequest{}, nil, fmt.Errorf("arr_remove_and_search: %w", err)
	}
	episode, err := intArg(args, paramEpisode)
	if err != nil {
		return client.ReplaceRequest{}, nil, fmt.Errorf("arr_remove_and_search: %w", err)
	}

	reason, _ := args[paramReason].(string)
	if !slices.Contains(client.ReplaceReasons(), reason) {
		return client.ReplaceRequest{}, nil, fmt.Errorf(
			"arr_remove_and_search: reason must be one of %v, got %q",
			client.ReplaceReasons(), reason)
	}

	req := client.ReplaceRequest{
		MediaType: mediaType,
		Title:     title,
		Scope:     scope,
		Season:    season,
		Episode:   episode,
		Reason:    reason,
	}
	if blocklist, ok := args[paramBlocklist].(bool); ok {
		req.SkipBlocklist = !blocklist
	}

	// A missing season/episode must never widen the blast radius by falling
	// through to the series-wide branch: GetEpisodes and SeriesGrabHistory
	// both treat a negative season as "no filter".
	if mediaType == client.ReplaceMediaTV {
		switch scope {
		case client.ReplaceScopeEpisode:
			if season < 0 || episode < 0 {
				return client.ReplaceRequest{}, nil, errors.New(
					"arr_remove_and_search: scope=episode requires both season and episode")
			}
		case client.ReplaceScopeSeason:
			if season < 0 {
				return client.ReplaceRequest{}, nil, errors.New(
					"arr_remove_and_search: scope=season requires season")
			}
		}
	}

	switch mediaType {
	case client.ReplaceMediaTV:
		return req, d.Sonarr, nil
	case client.ReplaceMediaMovie:
		return req, d.Radarr, nil
	default:
		return req, nil, fmt.Errorf("arr_remove_and_search: unknown media_type %q", mediaType)
	}
}

// noArgValue is the sentinel intArg returns for an absent season or episode
// argument, matching the "-1 means not applicable" convention used throughout
// this package and internal/client for the same fields.
const noArgValue = -1

// intArg extracts an int from a JSON-decoded args map. Absent means
// noArgValue with no error; present-but-uncoercible is an error, NOT the
// sentinel.
//
// Collapsing the two used to be a data-loss bug: only float64 was accepted,
// so a quoted number — routine output from the Gemini models this runs
// against — silently became -1, and -1 does not mean "bad input" downstream,
// it means "not applicable". ArrClient.GetEpisodes omits seasonNumber
// entirely when season < 0, so an owner approving a "season" delete on a
// dialog that said season 2 got every episode of every season deleted and
// every release blocklisted.
func intArg(args map[string]any, key string) (int, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return noArgValue, nil
	}
	switch v := raw.(type) {
	case float64:
		return int(v), nil
	case int:
		return v, nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("%s: %q is not a whole number", key, v.String())
		}
		return int(n), nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return noArgValue, nil
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, fmt.Errorf("%s: %q is not a whole number", key, v)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("%s: expected a whole number, got %T", key, raw)
	}
}

// intArgOrSentinel is intArg for the read-only callers, where an uncoercible
// value can safely degrade to "not specified" — a wrong season on a status
// lookup returns the wrong rows, it does not delete anything.
func intArgOrSentinel(args map[string]any, key string) int {
	n, err := intArg(args, key)
	if err != nil {
		return noArgValue
	}
	return n
}

// --- helpers ---

// unitSelectorRe matches the quoted value of a LogQL unit label selector,
// capturing the operator+opening-quote, the value, and the closing quote.
var unitSelectorRe = regexp.MustCompile(`(unit=~?")([^"]*)(")`)

// lokiUnitParamDesc is the tool parameter description for the `units` field.
// Kept as a constant to stay within the 120-char line limit at the call site.
const lokiUnitParamDesc = `LogQL stream selector, e.g. {unit=~"jellyfin.service|decypharr.service"} or ` +
	`{job="jellyfin-transcode"} (Jellyfin FFmpeg.Transcode-*.log streams). ` +
	`Loki unit labels always carry the .service suffix; bare names like "jellyfin" will never match.`

func lokiContextStream(m client.LokiLine) (string, string) {
	if m.Job == jellyfinTranscodeJob && m.Filename != "" {
		return m.Filename, `{job="` + jellyfinTranscodeJob + `",filename="` + escapeLogQLString(m.Filename) + `"}`
	}
	if m.Unit != "" {
		return m.Unit, `{unit="` + escapeLogQLString(m.Unit) + `",job!="` + jellyfinTranscodeJob + `"}`
	}
	return "", ""
}

// FixLokiUnitSelector ensures every unit name in a LogQL stream selector
// carries the ".service" suffix required by systemd-journal labels in Loki.
// LogQL =~ is a fully-anchored RE2 match, so {unit=~"jellyfin"} never
// matches an entry labelled "jellyfin.service".
func FixLokiUnitSelector(selector string) string {
	return unitSelectorRe.ReplaceAllStringFunc(selector, func(m string) string {
		sub := unitSelectorRe.FindStringSubmatch(m)
		const wantGroups = 4
		if len(sub) != wantGroups {
			return m
		}
		op, val := sub[1], sub[2]
		isRegex := strings.Contains(op, "~")
		parts := strings.Split(val, "|")
		for i, p := range parts {
			bare := strings.Trim(p, "()")
			if strings.HasSuffix(bare, ".service") || strings.HasSuffix(bare, `\.service`) {
				continue
			}
			if isRegex {
				parts[i] = bare + `\.service`
			} else {
				parts[i] = bare + ".service"
			}
		}
		return op + strings.Join(parts, "|") + `"`
	})
}

func jsonResult(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// jsonSchemaTypeKey is the JSON Schema "type" key, shared by jsonSchema,
// param, and objectParam. jsonSchemaTypeObject is its value wherever the
// schema node itself is an object (the root schema and objectParam).
const (
	jsonSchemaTypeKey    = "type"
	jsonSchemaTypeObject = "object"
)

func jsonSchema(props map[string]any, required []string) json.RawMessage {
	s := map[string]any{
		jsonSchemaTypeKey: jsonSchemaTypeObject,
		"properties":      props,
		"required":        required,
	}
	b, _ := json.Marshal(s)
	return b
}

func param(typ, desc string) map[string]any {
	return map[string]any{jsonSchemaTypeKey: typ, "description": desc}
}

// enumParam is param with a fixed set of accepted values.
func enumParam(typ, desc string, enum []string) map[string]any {
	p := param(typ, desc)
	p["enum"] = enum
	return p
}

// objectParam describes an optional nested object parameter with its own properties.
func objectParam(desc string, props map[string]any) map[string]any {
	return map[string]any{jsonSchemaTypeKey: jsonSchemaTypeObject, "description": desc, "properties": props}
}

func stringArrayParam(desc string) map[string]any {
	p := param("array", desc)
	p["items"] = map[string]any{jsonSchemaTypeKey: "string"}
	return p
}
