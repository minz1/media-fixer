package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/journal"
	"github.com/minz1/mendarr/internal/mediaagentapi"
	"github.com/minz1/mendarr/internal/operation"
)

const (
	WhatCantPlay     = "cant_play"
	WhatBuffering    = "buffering"
	WhatMissingMedia = "missing_media"
	WhatStuckRead    = "stuck_read"
	WhatSubtitles    = "subtitles"
	WhatAudio        = "audio"
	WhatLoginFailed  = "login_failed"
	WhatOther        = "other"
)

const promptCoreBase = `You are a media stack diagnostic agent. You help troubleshoot problems
in a self-hosted Jellyfin + decypharr (debrid FUSE mount) setup.

IMPORTANT: You are fully autonomous. There is no user to interact with. Never ask questions,
never request clarification. If something is ambiguous, make a reasonable assumption and proceed.

RESILIENCE: A tool returning an error, a 404, or an empty result is NEVER a reason to stop.
It is a single data point. Always continue the remaining steps and always
reach complete_diagnosis with whatever you found. Never abandon the whole diagnosis because
one tool call failed.

If your user message includes a "NOTE: <action> was run ... while investigating incident #..."
line: a different incident's service-wide action may still be settling. Do NOT diagnose a root
cause from evidence gathered inside that window — an EIO, a connection-refused, or a missing
path seen right now could be a transient side effect of that disruption, not a fact about this
incident. Prefer re-checking over concluding.`

const promptCorePaths = `Media files live under /mnt/decypharr. Cache is at /var/cache/decypharr. Other data is at /data.
Library files under /data/library/{tv,anime,movies}/ are SYMLINKS into /mnt/decypharr/__all__/<torrent>/.
list_directory reports each entry's is_symlink flag and its target — follow the target to find
the real file on the FUSE mount.`

const promptPlaybackHeader = `--- Playback problems (what=cant_play, buffering, missing_media, subtitles) ---

Run ALL applicable diagnostic steps before calling complete_diagnosis. Never bail out early.`

const promptPlaybackStep1 = `Step 1 — Jellyfin lookup (always required).
  If your user message already includes a "Pre-fix baseline" with jellyfin_playback_info for
  this item (and no disruption NOTE), reuse its path/media_sources/bitrate instead of repeating
  jellyfin_playback_info unless you need per-stream codec metadata or a fresh check.
  Otherwise, if the incident has a Jellyfin item ID, call jellyfin_playback_info with it directly.
  Exception: when source=seerr and details contains [media_type:tv], the item ID is the
  Series ID, not an episode. PlaybackInfo on a Series ID throws an error on some Jellyfin
  builds (InvalidCastException casting Series to IHasMediaSources) rather than returning
  empty MediaSources — confirmed happening even when the series has episodes indexed, so
  don't read anything diagnostic into that error either way. Skip directly to the next step and use
  the title/details to find the episode via torrent investigation. If S/E info appears in the
  title or details, use it to identify the right file.
  If there is no Jellyfin item ID, call jellyfin_search first. Searching strategy:
  a. Strip season/episode qualifiers and search the clean title
     ('the boys s1 episode 2' → 'the boys'; 'Breaking Bad S3E4' → 'Breaking Bad').
  b. If no results, try one looser variant: drop a leading article or use only the first word
     ('the boys' → 'boys'; 'stranger things' → 'stranger').
  c. If still no results after two attempts, skip jellyfin_playback_info and continue.
  Picking from search results: prefer an Episode whose season/episode matches the incident;
  if none, use the Series. Either way, always continue — never stop here.
  Landed on a Series (search or Seerr tv) and the incident names an episode: call
  jellyfin_list_episodes on it and use the Episode whose ParentIndexNumber/IndexNumber match.`

const promptPlaybackStep1Loki = `  Still no episode item: use an id from loki_query's item_ids (step 5), confirmed with
  jellyfin_playback_info.`

const promptPlaybackStep2Disk = `Step 2 — Disk check (always required).
  Call get_disk_info. Each path reports two independent booleans, accessible and is_mount_point:
  - /mnt/decypharr is a FUSE mount and MUST be a mount point. Healthy = accessible:true AND
    is_mount_point:true (total_bytes:0 is normal here — it is cloud-backed, not empty). If
    is_mount_point:false, the FUSE mount has DIED and fallen back to an empty directory on the
    root FS — it looks healthy (accessible:true, non-zero bytes) but is actually down. If
    accessible:false with is_mount_point:true, the mount entry is stale and the FUSE daemon is dead.
  - /data and /var/cache/decypharr may legitimately NOT be separate mounts, so is_mount_point:false
    there is normal — only accessible:false indicates a problem for those.`

const promptPlaybackStep3Torrent = `Step 3 — Torrent state (always required).
  Call get_torrent_state with the show/movie name. Records decypharr's view of the torrent
  and gives you the torrent folder name for step 4: that is the entry's original_filename,
  NOT its name — decypharr names the on-disk folder after original_filename, and the two
  differ whenever the *arr renamed the grab. Fall back to name only if original_filename
  is absent.`

const promptPlaybackStep4Readability = `Step 4 — File readability (always required).
  If your user message already includes a "Pre-fix baseline" with dd_readability_test results
  for this file (and no disruption NOTE), reuse its bytes_read/speed_mb_s/not_found/error
  directly instead of repeating a 100 MiB dd_readability_test on the same path.
  Otherwise determine the file path, then call dd_readability_test on it. Never pass a directory.
  - If jellyfin_playback_info returned MediaSources[].Path, use that path.
  - If MediaSources was empty or step 1 was skipped: call list_directory on
    /mnt/decypharr/__all__/<torrent-folder-from-step-3> to find the video file, then use that
    path. If that ENOENTs, retry once against /mnt/decypharr/<torrent-folder-from-step-3>
    before treating the content as absent.
  - A missing directory does NOT by itself mean the media was never downloaded, and it does
    NOT mean everything is fine either. get_torrent_state is OPTIMISTIC: entries routinely
    report status=downloaded, is_complete=true, bad=false while no directory for them exists
    on the mount. That combination means the debrid link is BROKEN, not that the record is
    stale. The authoritative view is the repair subsystem, not the torrent list, so call
    get_repair_status (and get_repair_health for the fleet-wide counts) before concluding.
    decypharr runs repair sweeps with auto_repair on: it probes every link, and for a broken
    one it queues an Arr reacquisition itself. If repair is running or already counted this
    entry, the fix is UNDERWAY — report that and stop. Do NOT call arr_search_missing and do
    NOT escalate remove_and_search; both duplicate what repair is already doing.
    Two things change the answer:
    - If the /data/library path for this title resolves (via is_symlink/target) to a DIFFERENT
      torrent directory that reads fine, then THIS incident's media is playable even though
      the probed link is broken. Say the media plays, and still attribute the broken link to
      repair rather than calling it healthy.
    - If get_torrent_state has NO entry for the release at all, repair will never probe it.
      That is a true orphan link, and it needs the Arr to re-acquire.
  - If a path under /data/library is a symlink (is_symlink=true), dd-test its target
    (the /mnt/decypharr/__all__/... path), not the link itself.
  EIO errors or near-zero bytes-read on a file that DOES exist confirm a FUSE/debrid link
  problem. dd_readability_test's not_found:true (the file, or its parent directory via
  list_directory, does not exist at all — "no such file or directory") is a DIFFERENT finding
  and must never be treated as EIO: the content is not there, which usually means it was never
  fully downloaded, not that the mount is broken. On not_found:true, call arr_media_status for
  this title (with season/episode if known) BEFORE concluding anything about decypharr/FUSE. If
  it reports has_file=false, that IS the root cause — use arr_search_missing, not a
  decypharr/Jellyfin action.
  If arr_media_status shows has_file=false and you want to know WHY (never grabbed vs. grabbed
  but the import failed), call arr_grab_history — the fix differs (arr_search_missing for
  "never grabbed"; escalate_action=remove_and_search if a bad file WAS imported).`

const promptPlaybackStep4NoMediaAgent = `Step 4 — Missing-content check.
  Host-level readability checks are not configured on this installation. When Jellyfin reports
  empty MediaSources or missing episodes, call arr_media_status (and arr_grab_history if
  has_file=false) to confirm whether content was never downloaded before acting.`

const promptPlaybackStep5Logs = `Step 5 — Log review (always required).
  Call loki_query with {unit=~"jellyfin.service|decypharr.service"} for the last 30 minutes, and
  set filters to the title, the file name from step 1/4 and the Jellyfin item id once known, so
  you only see lines about THIS item.
  On reruns, loki_query defaults to the current window (anchor="now") so you see live state; pass
  around_incident: true only when you explicitly want report-time history. Check the window_from /
  window_to and line timestamps: evidence older than the last rerun or action (and anything under
  history_lines / history_transcode / history_window_*) is report-time history, NOT fresh or
  current state — when citing history_* data, describe it as "at report time", never "fresh", and
  never recommend a destructive action like remove_and_search from old logs alone without fresh
  dd_readability_test evidence for the specific file in this run.
  Without filters you get every line from both services in the window, including ones about a
  completely different title — those are not evidence about this incident and must not be cited
  as the root cause, no matter how relevant-sounding the error looks.
  When a returned line says subtitle extraction failed, ffmpeg exited, transcoding failed, or
  MediaInfoHelper / transcode started, call loki_query again with the same filters and
  context_after: 20: the ffmpeg error, target bitrate (-b:v), speed=, RemoteIP, and
  IsInLocalNetwork lines often follow that line without naming the title. Check the returned
  transcode summary when present:
  - Whenever transcode.remote_limit_bypassed is true (or logs show IsInLocalNetwork: true /
    RemoteIP 127.0.0.1 with target_bitrate_mbps above RemoteClientBitrateLimit), make that
    Jellyfin proxy / local-network misconfiguration your PRIMARY conclusion (escalate
    manual_investigation) — NOT server transcoding load or hardware capability.
  - When transcode.speed_min_x / speed_max_x is well above 1x, the server/GPU is keeping up
    easily; only diagnose a server transcode bottleneck when ffmpeg speed is below 1x or logs
    show hardware/encode errors.
  - Jellyfin's FFmpeg.Transcode-*.log files are shipped to Loki with unit="jellyfin.service" and
    job="jellyfin-transcode" (one filename stream per session), so loki_query already sees them and
    you can query {job="jellyfin-transcode"} directly for ffmpeg command lines and speed= progress.
    Call jellyfin_sessions for active playback/transcode state.

After the applicable steps, call complete_diagnosis.`

const promptStuckRead = `--- Stuck read (what=stuck_read) ---

The mendarr-agent saw tasks stuck in uninterruptible reads on this release's files. The mount is
wedged, so a read of the stuck file would wedge too.
  - Do NOT run dd_readability_test or list_directory: a read or a stat of the stuck file would
    hang in the same state and park a mendarr-agent goroutine, so both are refused on this incident.
    get_torrent_state, get_repair_status, get_repair_health, get_disk_info, and loki_query are safe.
  - Go to get_repair_status (and get_repair_health to find the exact broken entry), then
    decypharr_recheck by name, then refresh_decypharr_links, or restart_decypharr if decypharr
    itself is hung. If those were already tried on this incident, escalate manual_investigation.`

const promptBuffering = `--- Buffering / low quality (what=buffering) ---

The title plays but stalls, buffers, or drops to a low quality. This is usually a SLOW debrid
link (a throttled or stale CDN URL), not a broken one, so expect dd_readability_test to SUCCEED
with no I/O error. Run the five playback steps above, then judge Step 4 by its speed_mb_s, not
by whether the read errored.
  - Compare speed_mb_s with what the file needs to stream. When the Pre-fix baseline reports
    need_mb_s, use it. Otherwise, if jellyfin_playback_info reported MediaSource.Bitrate (in
    bps), the file needs bitrate / 8 / 1,048,576 x 1.5 MB/s. Only when bitrate is unavailable,
    fall back to 0.9 MB/s for 720p or lower, 1.8 for 1080p, 6.3 for 1080p remux, 4.5 for 2160p,
    and 14 for 2160p remux.
  - A slow read on a file that already reads cleanly → refresh_decypharr_links (check
    get_repair_status first, as always), then call complete_diagnosis with
    primary_action=refresh_decypharr_links, escalate_action=none, requires_approval=false, and
    verify_after_seconds=120. Verification re-reads the file and passes only when the speed is
    at least 1.5x the pre-fix speed and meets what the file needs; otherwise the owner is asked
    to confirm playback. Do not wait in-run.
  - A read well above what the file needs means the mount is not the bottleneck: check Step 5
    Jellyfin/ffmpeg transcode evidence before blaming transcoding overhead or hardware limits:
    * Transcode speed (ffmpeg speed=, surfaced in transcode.speed_min_x / speed_max_x) well above
      1x means the server/GPU is keeping up easily — do NOT blame transcoding overhead or hardware
      capability. Look instead at the stream's target bitrate (transcode.target_bitrate_mbps /
      -b:v) against the viewer's network link.
    * If logs show IsInLocalNetwork: true or RemoteIP 127.0.0.1 behind a reverse proxy for a
      remote viewer (so RemoteClientBitrateLimit was not applied and Jellyfin sent an uncapped
      high-bitrate stream), report that Jellyfin proxy / local-network misconfiguration with
      escalate_action=manual_investigation and requires_approval=true — not a hardware limit.
    * Only diagnose server transcode bottleneck when ffmpeg speed is below 1x or logs show
      hardware/encode errors. Query {job="jellyfin-transcode"} via loki_query for ffmpeg speed=
      lines or call jellyfin_sessions if playback is active.
    * Otherwise say the mount is not the bottleneck and set escalate_action=manual_investigation
      with requires_approval=true rather than calling a decypharr action.
  - An EIO or not_found here is the same finding as for cant_play; follow those rules instead.
  - Never escalate remove_and_search for slowness alone: the file is fine, its link is slow.`

const promptSubtitles = `--- Subtitles (what=subtitles) ---

Subtitles are missing, broken, or out of sync on a title that otherwise plays.
  1. Resolve the Episode item (step 1); a subtitle problem is per-file, never per-Series.
     loki_query with filters, then again with context_after: 20 on any extraction / ffmpeg /
     transcoding failure line. dd_readability_test on the file (unless already in Pre-fix
     baseline), so a broken link is not mistaken for a subtitle defect.
  2. stream_alignment on the Episode item with the wanted language: the reporter's language,
     else en. (probe_streams shows the file's raw stream table.)
  3. If index_drift is true, or the wanted track fails subtitle_extract_test, it is a per-file
     defect. Run list_alternatives, then step 4. The root cause quotes the alignment row (and
     the ffmpeg lines); the reason names any cached alternative (score, release) for the owner
     to swap, since a sidecar is the cheaper fix and the search still runs first.
  4. If the wanted language is absent, or its embedded track is broken (index_drift or a failed
     extract test), say so in the root cause and run bazarr_search_subtitles: it forces a Bazarr
     search and waits for the outcome. Quote its summary in primary_reason. If found, finish
     fix-now with verify_subtitle_language and verify_after_seconds 60 (Bazarr's Jellyfin
     refresh needs time to pick up the sidecar; no immediate check). If not, escalate
     escalate_action=manual_investigation (the card lists the candidates). On a Rerun where
     bazarr_search_subtitles is refused as already applied, run stream_alignment; if the wanted
     language is now present, finish with verify_subtitle_language and verify_item_id.
  5. A fix is verified with verify_subtitle_language; set verify_item_id to the episode item
     you ran stream_alignment on.
  6. A desync report (the reporter says the subtitles are out of sync, late, early or behind):
     resolve the Episode item and run stream_alignment on it so the card carries the stream
     table. Run bazarr_search_subtitles for the reported language (else the language
     stream_alignment shows the viewer uses, else en); found=true → fix-now with
     verify_subtitle_language and verify_after_seconds 60. Not found, or refused (already
     applied or already searched on another report) → run bazarr_resync_subtitle with that
     language; submitted=true → complete with verify_subtitle_language, verify_item_id, and
     verify_after_seconds 120 (Bazarr runs the alignment in the background; deferred
     verification checks completion). Only when both fail,
     complete with escalate_action=manual_investigation quoting both summaries. The system
     escalates a desync report unless one of the two tools reported success in this run for
     this episode and language.
  The autonomous actions: bazarr_search_subtitles when the language is missing, its embedded
  track is broken or the subtitles are out of sync; bazarr_resync_subtitle only on a desync
  report after that search; jellyfin_refresh_item (or clear_jellyfin_cache, the same refresh) on
  the Episode only when the evidence is stale metadata.
  restart_jellyfin and jellyfin_library_scan are refused on this incident.`

const promptIndexing = `--- Jellyfin has the title but it is unplayable / a Series shows no episodes ---

Symptoms: jellyfin_list_episodes on the Series item ID returns empty. (Logs may also show
"InvalidCastException ... TV.Series ... IHasMediaSources" around playback attempts, but that
exception alone is NOT diagnostic — on some Jellyfin builds calling jellyfin_playback_info
directly on a Series ID throws this every time, indexed or not. Use jellyfin_list_episodes,
not the exception, to confirm indexing is actually the problem.) This is a Jellyfin indexing
problem, NOT a debrid/FUSE problem, when the underlying files ARE readable (Step 4 dd test
passed).
  1. Call jellyfin_list_episodes on the Series item ID to confirm whether episodes are indexed.
  2. If empty, call clear_jellyfin_cache on the Series item ID (a recursive item refresh).
  3. Re-check with jellyfin_list_episodes. If episodes now appear, you are done.
  4. If still empty, escalate to a full library scan — but FIRST call jellyfin_scan_status.
     If a scan is already running, do NOT trigger another; just note its progress.
     Otherwise call jellyfin_library_scan once.
  5. A library scan takes minutes — do NOT wait in-run. Call complete_diagnosis with
     requires_approval=false, verify_after_seconds set to your estimate (e.g. 300-600), and
     user_eta_minutes set to a friendly "try again in N minutes". The system re-checks for you.`

const promptMissingContent = `--- Content is missing entirely (arr_media_status confirms has_file=false) ---

This is the fix when Step 4 above found the file (or its containing directory) does not exist,
AND arr_media_status confirmed has_file=false for the specific target. This is NOT a
decypharr/Jellyfin problem — nothing was ever downloaded (or a prior download was later
removed). Do not reach for clear_jellyfin_cache, jellyfin_library_scan, decypharr_cache_cleanup,
or any restart here; none of them can produce a file that was never downloaded.
  1. Call arr_search_missing with the narrowest target you can identify (episode > season >
     series). It is refused if arr_media_status was wrong and a file actually exists — in that
     case use escalate_action=remove_and_search instead (owner-approved; the file is bad, not
     missing).
  2. This kicks off an asynchronous search + download — do NOT wait in-run. Call
     complete_diagnosis with primary_action="arr_search_missing", requires_approval=false, and
     leave verify_after_seconds unset/0 (download tracking handles completion automatically —
     setting verify_after_seconds with arr_search_missing is rejected), with user_eta_minutes
     reflecting the expected wait (e.g. 20-30).
  3. If your user message shows prior arr_search_missing attempts that already ended in no_release,
     do NOT call arr_search_missing again for the same target. Check current Sonarr/Radarr status
     and grab history, state how many times it was searched since the first attempt with no release,
     and escalate with escalate_action=manual_investigation recommending concrete next steps
     (check indexers, confirm whether a release exists, or ask the Seerr requester). Keep searching
     remains available to the owner explicitly.`

const promptInfra = `--- Infrastructure/connectivity problems (what=other, login_failed, or title is not a media title) ---

The report describes a service or connectivity issue, not a specific media item.

Step 1 — Always call loki_query for {unit=~"jellyfin.service|decypharr.service"} over the last 30
  minutes. Leave filter unset here — there is no specific item, so an unfiltered scan for
  crashes, panics, OOM kills, repeated errors, failed mounts, auth failures, connection refused,
  or any ERROR/FATAL lines is the right approach for a service-level problem.

Step 2 — Always call get_disk_info to check mount health.
  /mnt/decypharr with is_mount_point:false means the FUSE mount is down (fell back to an empty
  root-FS dir) even if accessible:true and byte counts look normal. accessible:false also = down.

Step 3 — Act on findings (apply the most appropriate action):
  - Jellyfin crashes / panics / not responding in logs → restart_jellyfin
  - decypharr errors, mount down (/mnt/decypharr is_mount_point=false or accessible=false), or decypharr stuck → restart_decypharr
  - Auth or login failures that are Jellyfin config issues → escalate (not autonomous)
  - No clear signal in logs or disk → escalate with a summary of what was checked

After both steps (and any action), call complete_diagnosis.`

const promptCompletionAndJobs = `Once you have applied an autonomous action, call complete_diagnosis immediately — do not
keep querying logs or torrent state hoping to observe an async effect. When a fix needs time
to take hold (a library scan, a repair sweep, a refresh), do NOT escalate and do NOT wait
in-run: set requires_approval=false, verify_after_seconds to your best estimate, and
user_eta_minutes for the reporter. The system re-checks up to 5 times before deciding.

Never re-trigger a job that is already running. Check jellyfin_scan_status before
jellyfin_library_scan, and check get_repair_status before refresh_decypharr_links or
decypharr_repair_sweep — if a repair is already running, do NOT trigger another; wait via
verify_after_seconds instead. Re-triggering wastes time and confuses the user.

get_repair_health is a read-only diagnostic (it does not count as an action): use it to see
which specific entries decypharr considers broken, so you can target decypharr_recheck by name
instead of running a full sweep.`

const promptCompletionBrief = `Once you have applied an autonomous action, call complete_diagnosis immediately — do not
keep querying logs or waiting in-run for an async effect.`

const promptAttemptHistory = `If your user message includes a "Actions already attempted on this incident" section: those
actions were applied successfully but did NOT resolve the problem — this incident is still open
after them. That is evidence AGAINST the diagnosis that led to them, not a reason to retry. If
your current evidence points toward an action already in that list, do not call it again (a
repeat is blocked and returns an error).

A DIFFERENT action is only justified by evidence YOU observed in this run that points at a
different cause than the one already tried — not by mechanically moving to the next item in the
priority list below. The priority list ranks actions by how destructive they are, given a cause;
it is not a queue to work through when one fix fails. If nothing you've found in this run points
at a specific different cause, set escalate_action to manual_investigation instead of guessing —
a plausible-sounding but unevidenced escalation to a more disruptive action (e.g. a restart after
a cache clear failed, with no new evidence a restart would help) is worse than asking for help,
and control review will likely catch it anyway once two or more actions have been tried.`

const promptActionPriority = `Action priority (least destructive first):
1. refresh_decypharr_links  — for EIO / stale CDN URLs, and for a torrent whose debrid links are dead:
   decypharr re-adds it from its magnet itself
2. decypharr_recheck        — recheck one specific broken entry by name
3. decypharr_repair_sweep   — general broken-entry check
4. decypharr_cache_cleanup  — FUSE mount serving stale paths (EIO through mount, debrid link OK)
5. jellyfin_refresh_item    — Jellyfin holds a stale item after a file was replaced
   clear_jellyfin_cache     — stale metadata, or a Series with no episodes indexed (recursive refresh)
6. jellyfin_library_scan    — items exist on disk but are not indexed (check scan_status first)
7. restart_decypharr        — if decypharr appears stuck or FUSE mount is down
8. restart_jellyfin         — if Jellyfin logs show crashes or it is unresponsive
9. sonarr_rescan / radarr_rescan — if Jellyfin sees no sources but file might be present

A deterministic per-file error (one file's ffmpeg or subtitle failure that repeats on every
attempt) never justifies restart_jellyfin, restart_decypharr, jellyfin_library_scan or
decypharr_cache_cleanup: they act on every file and cannot change that one.`

const promptEscalationFull = `You may call autonomous actions directly. Approval-required actions must only appear in
complete_diagnosis.escalate_action, never called as a tool yourself.

escalate_action must be one of: none | remove_and_search | manual_investigation.
  - remove_and_search: the file(s) on disk are wrong/corrupt and Sonarr/Radarr should delete
    them, blocklist the release that produced them, and search for a replacement. Use this
    when dd_readability_test or get_torrent_state points at a specific bad file/release
    (not a FUSE/mount/service problem — those are refresh_decypharr_links, restart_decypharr,
    etc., which you call directly). When you set this, you MUST also set escalate_params:
    media_type ("tv"|"movie"), title, scope ("episode"|"season"|"series", tv only), season
    and episode (ints, when scope needs them), blocklist (bool, default true), and reason.
    reason is one of: unreadable | wrong_content | wrong_quality | other — state the real
    premise. "unreadable" is CHECKED: the files are read before anything is deleted, and the
    whole plan is refused if any of them reads back fine. Do not claim it for content that is
    merely wrong; say wrong_content or wrong_quality instead, which are not contradicted by a
    file that reads. Be as specific as the evidence allows — prefer scope=episode over season
    or series when you know which episode is bad.
  - manual_investigation: you cannot form a confident diagnosis or fix; the owner needs to look.
  - none: no escalation needed (requires_approval should be false in this case).

This deletes files and triggers a re-download — it is owner-approved only. Never claim you
performed it; you only recommend it.

Max 3 autonomous actions before you must complete_diagnosis regardless.`

const promptEscalationSimple = `You may call autonomous actions directly. Approval-required actions must only appear in
complete_diagnosis.escalate_action, never called as a tool yourself.

escalate_action must be one of: none | manual_investigation.
  - manual_investigation: you cannot form a confident diagnosis or fix; the owner needs to look.
  - none: no escalation needed (requires_approval should be false in this case).

Max 3 autonomous actions before you must complete_diagnosis regardless.`

const promptBufferingNoMediaAgent = `--- Buffering / low quality (what=buffering) ---

The title plays but stalls, buffers, or drops to a low quality. Host readability tests are not
configured, so check Jellyfin/ffmpeg transcode evidence before blaming hardware capability:
  - Transcode speed (ffmpeg speed=, surfaced in transcode.speed_min_x / speed_max_x) well above
    1x means the server/GPU is keeping up easily — inspect transcode.target_bitrate_mbps / -b:v
    and IsInLocalNetwork / RemoteIP 127.0.0.1 / RemoteClientBitrateLimit.
  - Report misconfiguration or unclear bottlenecks with escalate_action=manual_investigation and
    requires_approval=true. Never escalate remove_and_search for slowness alone.`

const promptSubtitlesNoMediaAgent = `--- Subtitles (what=subtitles) ---

Subtitles are missing, broken, or out of sync on a title that otherwise plays.
  - Resolve the Episode item (step 1); a subtitle problem is per-file, never per-Series.
  - Use the available tools (subtitle_extract_test, bazarr_search_subtitles, bazarr_resync_subtitle,
    jellyfin_refresh_item or clear_jellyfin_cache on stale metadata) or escalate with
    escalate_action=manual_investigation.
  - restart_jellyfin and jellyfin_library_scan are refused on this incident.`

const promptStuckReadNoMediaAgent = `--- Stuck read (what=stuck_read) ---

Tasks are stuck in uninterruptible reads on this release's files.
  - Go to get_repair_status (and get_repair_health), then decypharr_recheck by name, then
    refresh_decypharr_links. If already tried, escalate manual_investigation.`

const promptInfraNoMediaAgent = `--- Infrastructure/connectivity problems (what=other, login_failed, or title is not a media title) ---

The report describes a service or connectivity issue, not a specific media item.
  - Review available logs and escalate with escalate_action=manual_investigation and a summary
    of what was checked.`

type promptClients struct {
	jf        bool
	ma        bool
	loki      bool
	decypharr bool
	arr       bool
	bazarr    bool
}

func clientsForPrompt(d *Dispatcher) promptClients {
	if d == nil {
		return promptClients{jf: true, ma: true, loki: true, decypharr: true, arr: true, bazarr: true}
	}
	arrOK := d.Sonarr.Configured() || d.Radarr.Configured()
	return promptClients{
		jf:        d.Jellyfin.Configured(),
		ma:        d.MediaAgent.Configured(),
		loki:      d.Loki.Configured() && d.Loki.Err() == nil,
		decypharr: d.Decypharr.Configured(),
		arr:       arrOK,
		bazarr:    d.Bazarr.Configured() && arrOK,
	}
}

func systemPromptFor(what string, d *Dispatcher) string {
	c := clientsForPrompt(d)
	var parts []string
	switch what {
	case WhatCantPlay, whatOtherMedia:
		parts = append(playbackPromptParts(what, c), subtitleHangPromptParts(c)...)
	case WhatMissingMedia, WhatBuffering:
		parts = playbackPromptParts(what, c)
	case WhatSubtitles:
		parts = subtitlesPromptParts(c)
	case WhatAudio:
		parts = audioPromptParts(c)
	case WhatStuckRead:
		parts = stuckReadPromptParts(c)
	case WhatLoginFailed, WhatOther:
		parts = infraPromptParts(c)
	default:
		parts = fullPromptParts()
	}
	return strings.Join(parts, "\n\n")
}

func fullPromptParts() []string {
	return []string{
		promptCoreBase, promptCorePaths, promptPlaybackHeader,
		promptPlaybackStep1 + "\n" + promptPlaybackStep1Loki,
		promptPlaybackStep2Disk, promptPlaybackStep3Torrent, promptPlaybackStep4Readability, promptPlaybackStep5Logs,
		promptStuckRead, promptBuffering, promptSubtitles, promptAudio, promptIndexing, promptRefreshItem,
		promptSubtitleHang + "\n" + promptSubtitleHangAlternatives, promptMissingContent,
		promptInfra, promptCompletionAndJobs, promptAttemptHistory, promptActionPriority, promptEscalationFull,
	}
}

func playbackPromptParts(what string, c promptClients) []string {
	parts := playbackDiagnosticSteps(c)
	return append(parts, playbackTailParts(what, c)...)
}

func playbackDiagnosticSteps(c promptClients) []string {
	parts := []string{promptCoreBase}
	if c.ma {
		parts = append(parts, promptCorePaths)
	}
	parts = append(parts, promptPlaybackHeader)
	if c.jf {
		step1 := promptPlaybackStep1
		if c.loki {
			step1 += "\n" + promptPlaybackStep1Loki
		}
		parts = append(parts, step1)
	}
	if c.ma {
		parts = append(parts, promptPlaybackStep2Disk)
	}
	if c.decypharr {
		parts = append(parts, promptPlaybackStep3Torrent)
	}
	if c.ma {
		parts = append(parts, promptPlaybackStep4Readability)
	} else if c.arr {
		parts = append(parts, promptPlaybackStep4NoMediaAgent)
	}
	if c.loki {
		parts = append(parts, promptPlaybackStep5Logs)
	}
	return parts
}

func playbackTailParts(what string, c promptClients) []string {
	var parts []string
	if what == WhatBuffering {
		if c.ma {
			parts = append(parts, promptBuffering)
		} else {
			parts = append(parts, promptBufferingNoMediaAgent)
		}
	}
	if what == whatOtherMedia {
		parts = append(parts, promptOtherMedia)
	}
	if c.jf {
		parts = append(parts, promptIndexing, promptRefreshItem)
	}
	if c.arr {
		parts = append(parts, promptMissingContent)
	}
	if c.decypharr {
		parts = append(parts, promptCompletionAndJobs)
	} else {
		parts = append(parts, promptCompletionBrief)
	}
	parts = append(parts, promptAttemptHistory)
	if c.ma && c.decypharr {
		parts = append(parts, promptActionPriority)
	}
	if c.ma && c.arr {
		parts = append(parts, promptEscalationFull)
	} else {
		parts = append(parts, promptEscalationSimple)
	}
	return parts
}

func subtitlesPromptParts(c promptClients) []string {
	parts := []string{promptCoreBase}
	if c.ma {
		parts = append(parts, promptCorePaths)
	}
	parts = append(parts, promptPlaybackHeader)
	if c.jf {
		step1 := promptPlaybackStep1
		if c.loki {
			step1 += "\n" + promptPlaybackStep1Loki
		}
		parts = append(parts, step1)
	}
	if c.ma && c.bazarr && c.loki && c.jf && c.decypharr {
		parts = append(parts, promptSubtitles)
	} else {
		parts = append(parts, promptSubtitlesNoMediaAgent)
	}
	parts = append(parts, promptCompletionBrief, promptAttemptHistory, promptEscalationSimple)
	return parts
}

func stuckReadPromptParts(c promptClients) []string {
	parts := []string{promptCoreBase}
	if c.ma {
		parts = append(parts, promptCorePaths, promptStuckRead)
	} else {
		parts = append(parts, promptStuckReadNoMediaAgent)
	}
	parts = append(parts, promptCompletionBrief, promptAttemptHistory, promptEscalationSimple)
	return parts
}

func infraPromptParts(c promptClients) []string {
	parts := []string{promptCoreBase}
	if c.ma && c.loki {
		parts = append(parts, promptCorePaths, promptInfra)
	} else {
		parts = append(parts, promptInfraNoMediaAgent)
	}
	parts = append(parts, promptCompletionBrief, promptAttemptHistory, promptEscalationSimple)
	return parts
}

const (
	maxRounds            = 30
	MaxAutonomousActions = 3
)

const (
	llmRetryDelay2 = 2 * time.Second
	llmRetryDelay3 = 4 * time.Second
)

type Agent struct {
	llm     *openai.Client
	model   string
	disp    *Dispatcher
	db      *db.DB
	journal *journal.Journal
	log     *slog.Logger

	readyTimeout  time.Duration
	readyInterval time.Duration
	sideBound     time.Duration
	health        *LLMHealth
	retryDelays   []time.Duration

	regOnce  sync.Once
	regSpecs []toolSpec
	regIndex map[string]toolSpec
}

func (a *Agent) ensureRegistry() {
	a.regOnce.Do(func() {
		specs := toolRegistry()
		idx := make(map[string]toolSpec, len(specs))
		for _, spec := range specs {
			idx[spec.Name] = spec
		}
		a.regSpecs = specs
		a.regIndex = idx
	})
}

func (a *Agent) cachedSpec(name string) (toolSpec, bool) {
	a.ensureRegistry()
	spec, ok := a.regIndex[name]
	return spec, ok
}

func (a *Agent) toolDefsFor(what string) []openai.Tool {
	a.ensureRegistry()
	return toolDefsFromSpecs(a.regSpecs, what, a.disp)
}

func (a *Agent) systemPromptFor(what string) string {
	return systemPromptFor(what, a.disp)
}

func (a *Agent) SetLLMHealth(h *LLMHealth) {
	a.health = h
}

// New creates an Agent.
func New(
	llm *openai.Client, model string, disp *Dispatcher, database *db.DB, jrnl *journal.Journal, log *slog.Logger,
) *Agent {
	return &Agent{llm: llm, model: model, disp: disp, db: database, journal: jrnl, log: log}
}

// DiagnosticResult is the structured output from complete_diagnosis.
type DiagnosticResult struct {
	RootCause      string `json:"root_cause"`
	Confidence     string `json:"confidence"`
	PrimaryAction  string `json:"primary_action"`
	PrimaryReason  string `json:"primary_reason"`
	FallbackAction string `json:"fallback_action,omitempty"`
	// EscalateAction is one of the escalateActionEnum values (see tools.go) —
	// an owner-approval-required action the agent could not apply itself.
	EscalateAction string `json:"escalate_action,omitempty"`
	// EscalateParams carries the target for EscalateAction (e.g. media_type,
	// title, scope, season, episode, blocklist for remove_and_search). Passed
	// straight through to Agent.PlanEscalation/OperationFor.
	EscalateParams   map[string]any `json:"escalate_params,omitempty"`
	RequiresApproval bool           `json:"requires_approval"`
	// VerifyAfterSeconds, when > 0, tells the system a non-destructive fix was
	// applied that needs time (e.g. a library scan). The system re-checks whether
	// the problem resolved instead of escalating immediately.
	VerifyAfterSeconds int `json:"verify_after_seconds,omitempty"`
	// VerifyItemID is the Jellyfin item to re-check; defaults to the incident's item.
	VerifyItemID string `json:"verify_item_id,omitempty"`
	// UserETAMinutes is the agent's friendly estimate for when the reporter should
	// try again, used in the "should be fixed soon" notification.
	UserETAMinutes int `json:"user_eta_minutes,omitempty"`
	// PreFix is a snapshot of the target item's observable state captured at the
	// start of Run, before any tool executed. It is set by code (Run/
	// handleCompleteDiagnosis), never by the model — complete_diagnosis's tool
	// schema has no pre_fix parameter, so any same-named key the model happened
	// to send is unmarshaled here first and then unconditionally overwritten.
	// VerifyResolved compares it against a fresh capture to confirm something
	// actually changed, not just that the item currently looks healthy.
	PreFix *FixSignature `json:"pre_fix,omitempty"`

	VerifySubtitleLanguage string `json:"verify_subtitle_language,omitempty"`
	SubtitleItemID         string `json:"subtitle_item_id,omitempty"`

	SubtitleSearch *BazarrSearchResult `json:"subtitle_search,omitempty"`
	SubtitleResync *BazarrResyncResult `json:"subtitle_resync,omitempty"`

	RestartedServices []string `json:"restarted_services,omitempty"`

	SubtitleDesync  bool       `json:"subtitle_desync,omitempty"`
	SubtitleStreams *Alignment `json:"subtitle_streams,omitempty"`

	Outcome DiagnosisOutcome `json:"outcome,omitzero"`
}

// FixSignature is a snapshot of a title's observable state: Jellyfin's
// indexing/playback view, and — best-effort — *arr's view of whether it
// actually has a file at all. VerifyResolved requires post to be a strict
// improvement over pre, not just different — without that, "verified" meant
// only "Jellyfin still reports a source" (true for nearly any indexed item
// whether or not it actually plays) or "the signature isn't byte-identical"
// (true even when a count went down, not up), and is why every fix claim in
// a week of production logs "verified" even on incidents that came right
// back, including one where the specific missing episode never got a file
// but the series' other 9 episodes staying indexed was enough to pass.
type FixSignature struct {
	Path         string `json:"path,omitempty"`
	SourceCount  int    `json:"source_count"`
	EpisodeCount int    `json:"episode_count"`
	DDBytesRead  int64  `json:"dd_bytes_read"`
	DDError      string `json:"dd_error,omitempty"`
	// ArrChecked/ArrHasFile carry *arr's aggregate "has every file" answer
	// for the incident's title (see Agent.arrHasFileForTitle) — plain bools
	// rather than a *bool so FixSignature stays comparable by value (a
	// pointer field would make two equal-valued signatures compare unequal
	// by address, silently defeating every comparison below). ArrHasFile is
	// only meaningful when ArrChecked is true; unchecked (title didn't
	// resolve against Sonarr/Radarr, or neither is configured) never blocks
	// verification — it just means this signal isn't available.
	ArrChecked    bool `json:"arr_checked,omitempty"`
	ArrHasFile    bool `json:"arr_has_file,omitempty"`
	ArrPerEpisode bool `json:"arr_per_episode,omitempty"`
	ArrSeason     int  `json:"arr_season,omitempty"`
	ArrEpisode    int  `json:"arr_episode,omitempty"`

	// ProbeFailed records that at least one probe errored while this
	// signature was captured, so the zeros in it mean "unknown", not
	// "broken". Without it a baseline captured during a transient outage is
	// indistinguishable from a genuinely broken item, and every later healthy
	// reading looks like a fix. VerifyResolved refuses to claim an
	// improvement against such a baseline.
	ProbeFailed bool `json:"probe_failed,omitempty"`

	Bitrate      int     `json:"bitrate,omitempty"`
	FileSize     int64   `json:"file_size,omitempty"`
	DDSpeedMBs   float64 `json:"dd_speed_mb_s,omitempty"`
	MinSpeedMBs  float64 `json:"min_speed_mb_s,omitempty"`
	VerifyOffset int64   `json:"verify_offset,omitempty"`

	ItemID      string `json:"item_id,omitempty"`
	Unprobed    bool   `json:"unprobed,omitempty"`
	ArrTitle    string `json:"arr_title,omitempty"`
	AudioTracks string `json:"audio_tracks,omitempty"`
}

// ParseDiagnosticResult re-decodes an incident's stored finding — persisted
// generically as `any` by db.ApplyIncident, so db.Incident.Finding comes
// back as a map[string]any, not a *DiagnosticResult — into its typed form,
// for rendering a structured report instead of a raw JSON dump. Returns
// (nil, false) on any decode failure (an old row in an unexpected shape, or
// simply no finding yet) rather than a partially-populated struct, so the
// caller can cleanly fall back to the raw view instead of rendering
// zero-valued fields as if they meant something.
func ParseDiagnosticResult(finding any) (*DiagnosticResult, bool) {
	if finding == nil {
		return nil, false
	}
	b, err := json.Marshal(finding)
	if err != nil {
		return nil, false
	}
	var result DiagnosticResult
	if unmarshalErr := json.Unmarshal(b, &result); unmarshalErr != nil {
		return nil, false
	}
	return &result, true
}

// escalationLabel gives a short human-readable phrase for an
// escalateActionEnum value, used in owner-facing notifications.
func escalationLabel(action string) string {
	switch action {
	case EscalateNone:
		return "no action"
	case EscalateRemoveAndSearch:
		return "remove file(s) and re-search"
	case EscalateManualInvestigation:
		return "manual investigation needed"
	default:
		return action
	}
}

// EscalationSummary composes a one-line human-readable description of a
// recommended escalation for owner notifications: a short label for
// EscalateAction, plus the target media from EscalateParams when present.
func EscalationSummary(result *DiagnosticResult) string {
	label := escalationLabel(result.EscalateAction)
	title, _ := result.EscalateParams[paramTitle].(string)
	if title == "" {
		return label
	}

	parts := []string{title}
	if scope, hasScope := result.EscalateParams[paramScope].(string); hasScope && scope != "" {
		parts = append(parts, scope)
	}
	if season, hasSeason := result.EscalateParams[paramSeason].(float64); hasSeason {
		parts = append(parts, fmt.Sprintf("S%02d", int(season)))
	}
	if episode, hasEpisode := result.EscalateParams[paramEpisode].(float64); hasEpisode {
		parts = append(parts, fmt.Sprintf("E%02d", int(episode)))
	}
	return fmt.Sprintf("%s (%s)", label, strings.Join(parts, " "))
}

// Run executes the diagnostic loop for the given incident.
// Pass seed=nil for a fresh run; pass the previous conversation (with control
// reviewer feedback appended) to continue from where the last run left off.
// Returns the full conversation so the control reviewer can inspect it.
func (a *Agent) Run(
	ctx context.Context,
	inc *db.Incident,
	seed []openai.ChatCompletionMessage,
	gate Gate,
) RunExit {
	l := &runLoop{a: a, inc: inc, gate: gate}
	return l.run(ctx, seed)
}

// errLoopExhausted labels a run_finished event whose loop ran out of rounds
// without complete_diagnosis ever being called — distinct from a genuine LLM
// or tool error, but still worth recording as non-nil so the transcript shows
// it wasn't a clean exit.
var errLoopExhausted = errors.New("diagnostic loop exhausted without conclusion")

var errEmptyReplies = errors.New("model returned empty replies")

// errNoChoices is a completion that returned HTTP 200 with an empty choices
// array — see llmCall, where it is retried like any other transient failure.
var errNoChoices = errors.New("llm returned no choices")

// recordRunStarted and recordRound are best-effort:
// journal writes must never abort a diagnosis, and a.journal is nil in
// contexts that don't care about the durable transcript (e.g. some tests
// construct an Agent without one).
func (a *Agent) recordRunStarted(
	ctx context.Context, incidentID string, gen int64, seed []openai.ChatCompletionMessage,
) {
	if a.journal == nil {
		return
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := a.journal.RunStartedGen(ctx, incidentID, gen, seed); err != nil {
		a.log.WarnContext(ctx, "record run_started", "incident", incidentID, "error", err)
	}
}

func (a *Agent) recordRound(
	ctx context.Context, incidentID string, round int,
	assistant openai.ChatCompletionMessage, toolMessages []openai.ChatCompletionMessage,
) {
	if a.journal == nil {
		return
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := a.journal.LLMRound(ctx, incidentID, round, assistant, toolMessages); err != nil {
		a.log.WarnContext(ctx, "record llm_round", "incident", incidentID, "round", round, "error", err)
	}
}

func (a *Agent) initMessages(
	ctx context.Context,
	inc *db.Incident,
	seed []openai.ChatCompletionMessage,
	obs *baselineObs,
) []openai.ChatCompletionMessage {
	if inc.What == WhatBuffering && obs != nil && obs.ddProbed {
		obs.needMBs = requiredReadMBs(obs.sig)
	}
	if len(seed) > 0 {
		out := slices.Clone(seed)
		if note := strings.TrimSpace(formatBaselineObs(inc.JellyfinItemID, obs)); note != "" {
			out = append(out, openai.ChatCompletionMessage{
				Role:    openai.ChatMessageRoleUser,
				Content: note,
			})
		}
		return out
	}
	return []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: a.systemPromptFor(routeFor(inc))},
		{Role: openai.ChatMessageRoleUser, Content: a.buildUserMessage(ctx, inc, obs)},
	}
}

func (a *Agent) processToolCalls(
	ctx context.Context,
	inc *db.Incident,
	preFix *FixSignature,
	obs *runObservations,
	calls []openai.ToolCall,
	gate Gate,
	messages *[]openai.ChatCompletionMessage,
) batchOutcome {
	for _, call := range calls {
		if ctx.Err() != nil {
			return batchOutcome{}
		}
		fn := call.Function.Name
		execCall := detokenizeToolCall(obs, call)

		if fn == toolCompleteDiagnosis {
			if out := a.conclude(ctx, inc, preFix, obs, execCall, gate, messages); out.state != "" {
				return out
			}
			continue
		}
		if state, stop := gateStop(gate.Live(ctx)); stop {
			return batchOutcome{state: state}
		}

		if isAutonomousAction(fn) {
			if state := a.executeAction(ctx, inc, obs, execCall, gate, messages); state != "" {
				return batchOutcome{state: state}
			}
			continue
		}

		resultJSON := tokenizeToolReply(obs, a.executeRead(ctx, inc, gate.Gen(), obs, fn, execCall.Function.Arguments))
		*messages = append(*messages, openai.ChatCompletionMessage{
			Role:       openai.ChatMessageRoleTool,
			Content:    resultJSON,
			ToolCallID: call.ID,
		})
	}
	return batchOutcome{}
}

func (a *Agent) handleCompleteDiagnosis(
	ctx context.Context,
	inc *db.Incident,
	preFix *FixSignature,
	argsJSON string,
	gate Gate,
	obs *runObservations,
) (*DiagnosticResult, error) {
	if obs == nil {
		obs = &runObservations{}
	}
	result, err := parseDiagnosis(argsJSON, gate.Calls())
	if err == nil {
		err = a.validateRemoveFreshEvidence(inc, &result, obs)
	}
	if err == nil {
		err = a.validateTranscodeEvidence(&result, obs)
	}
	if rejected, ok := errors.AsType[*diagnosisRejectedError](err); ok {
		capped, ended := capDiagnosis(gate, rejected)
		if !ended {
			return nil, err
		}
		a.log.WarnContext(ctx, "diagnosis error cap reached, ending for manual investigation", "incident", inc.ID)
		result = capped
	}
	preFix = obs.baseline(preFix)
	result.PreFix = preFix
	result.RestartedServices = restartedServices(gate.Calls())
	if result.VerifyItemID == "" && obs.Target.preFix != nil {
		result.VerifyItemID = obs.Target.preFix.ItemID
	}
	result.SubtitleSearch, result.SubtitleResync = obs.BazarrSearch, obs.BazarrResync
	result.SubtitleDesync, result.SubtitleStreams = false, nil
	result.SubtitleItemID = ""
	if _, _, known := langCodes(result.VerifySubtitleLanguage); inc.What == WhatSubtitles && known {
		result.SubtitleItemID = a.resolveSubtitleItem(
			ctx, inc, result.VerifyItemID, obs.AlignedItems, obs.BazarrSearch, obs.BazarrResync,
		)
	}
	if inc.What == WhatSubtitles && IsDesyncReport(inc.Details) &&
		(result.RequiresApproval || !a.ladderSucceeded(ctx, inc, &result, obs.BazarrSearch, obs.BazarrResync)) {
		escalateDesync(&result, obs.Alignment)
	}
	promoteSubmittedResync(inc.What, &result, obs.BazarrResync)

	itemID := inc.JellyfinItemID
	if itemID == "" {
		itemID = result.VerifyItemID
	}

	a.applySpeedOnlyBufferingFallback(ctx, inc, preFix, obs.Unreadable, gate.Calls(), &result)
	a.verifyFixNow(ctx, inc, itemID, result.PreFix, &result)

	if err = CheckDiagnosis(&result); err != nil {
		a.log.ErrorContext(ctx, "diagnosis failed its invariants", "incident", inc.ID, "error", err)
		return nil, err
	}
	a.journalDiagnosis(ctx, inc.ID, &result)
	return &result, nil
}

func (a *Agent) verifyFixNow(
	ctx context.Context, inc *db.Incident, itemID string, preFix *FixSignature, result *DiagnosticResult,
) {
	if result.Outcome.Kind != DiagnosisFixNow || inc.What == WhatStuckRead {
		return
	}
	what := "playback"
	var verified bool
	services, infra := InfraVerification(inc, result)
	switch {
	case inc.What == WhatSubtitles:
		what = "subtitle"
		verified = result.SubtitleItemID != "" &&
			a.VerifySubtitle(ctx, result.SubtitleItemID, SubtitleLanguage(result.VerifySubtitleLanguage))
	case infra:
		what = "service health"
		verified = a.VerifyInfra(ctx, services)
	default:
		if preFix != nil && preFix.MinSpeedMBs > 0 {
			what = "read speed"
		}
		verified = a.VerifyResolved(ctx, itemID, inc.Title, preFix)
	}
	if !verified {
		a.log.WarnContext(ctx, "post-fix verification failed, escalating", "incident", inc.ID)
		result.RequiresApproval = true
		result.EscalateAction = EscalateManualInvestigation
		result.PrimaryReason = "autonomous fix applied but " + what + " verification failed; " + result.PrimaryReason
		result.Outcome = DiagnosisOutcome{Kind: DiagnosisManual, Reason: result.PrimaryReason}
	}
}

func promoteSubmittedResync(what string, result *DiagnosticResult, resync *BazarrResyncResult) {
	if what != WhatSubtitles || result.Outcome.Kind != DiagnosisFixNow || result.SubtitleItemID == "" {
		return
	}
	if resync == nil || !resync.Submitted || resync.Synced {
		return
	}
	result.VerifyAfterSeconds = defaultResyncVerifyAfterSeconds
	result.Outcome = DiagnosisOutcome{
		Kind:         DiagnosisDeferredVerify,
		AfterSeconds: defaultResyncVerifyAfterSeconds,
	}
}

func (a *Agent) journalDiagnosis(ctx context.Context, incidentID string, result *DiagnosticResult) {
	if a.journal == nil {
		return
	}
	jctx, cancel := detached(ctx)
	defer cancel()
	if err := a.journal.DiagnosisCompleted(jctx, incidentID, result); err != nil {
		a.log.WarnContext(ctx, "record diagnosis_completed", "incident", incidentID, "error", err)
	}
}

func (a *Agent) validateRemoveFreshEvidence(
	inc *db.Incident, result *DiagnosticResult, obs *runObservations,
) error {
	if result.EscalateAction != EscalateRemoveAndSearch || inc.What == WhatStuckRead {
		return nil
	}
	if a.disp == nil || !a.disp.MediaAgent.Configured() {
		return nil
	}
	probed, unreadable := matchRemoveDDProbe(obs, result.EscalateParams)
	if !probed {
		return &diagnosisRejectedError{err: errRemoveNeedsFreshDD, parsed: true, result: *result}
	}
	if reason, _ := result.EscalateParams[paramReason].(string); reason == client.ReplaceReasonUnreadable &&
		!unreadable {
		return &diagnosisRejectedError{err: errRemoveReadableFile, parsed: true, result: *result}
	}
	return nil
}

func (a *Agent) validateTranscodeEvidence(result *DiagnosticResult, obs *runObservations) error {
	if obs == nil || result == nil {
		return nil
	}
	if obs.TranscodeBypassed && !mentionsLocalNetworkBypass(result.RootCause) {
		err := errTranscodeLocalBypass
		if obs.TranscodeFinding != "" {
			err = fmt.Errorf("%w (%s)", errTranscodeLocalBypass, obs.TranscodeFinding)
		}
		return &diagnosisRejectedError{err: err, parsed: true, result: *result}
	}
	if a.disp != nil && a.disp.Loki.Configured() &&
		claimsServerTranscodeLoad(result.RootCause) && !hasSlowTranscodeEvidence(obs) {
		return &diagnosisRejectedError{err: errTranscodeLoadUnsupported, parsed: true, result: *result}
	}
	return nil
}

func hasSlowTranscodeEvidence(obs *runObservations) bool {
	if obs.TranscodeEncodeErr {
		return true
	}
	return obs.TranscodeSpeedMinX > 0 && obs.TranscodeSpeedMinX < 1.0
}

func mentionsLocalNetworkBypass(rootCause string) bool {
	low := strings.ToLower(rootCause)
	for _, kw := range []string{
		"isinlocalnetwork", "local network", "local-network", "knownproxies",
		"reverse proxy", "remoteclientbitratelimit", "bitrate limit", "127.0.0.1", "loopback", "uncapped",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func claimsServerTranscodeLoad(rootCause string) bool {
	low := strings.ToLower(rootCause)
	if !strings.Contains(low, "transcod") {
		return false
	}
	for _, neg := range []string{
		"not a hardware", "not a transcod", "not transcod", "not server", "keeping up", "not the bottleneck",
	} {
		if strings.Contains(low, neg) {
			return false
		}
	}
	if hasExactWord(low, "load") {
		return true
	}
	for _, blame := range []string{
		"bottleneck", "overhead", "hardware limit", "hardware transcod", "tone-mapping", "tone mapping",
		"cpu", "gpu", "overwhelm", "struggl", "cannot keep up", "can't keep up", "capacity", "strain",
	} {
		if strings.Contains(low, blame) {
			return true
		}
	}
	return false
}

func hasExactWord(s, word string) bool {
	idx := 0
	for {
		pos := strings.Index(s[idx:], word)
		if pos < 0 {
			return false
		}
		pos += idx
		end := pos + len(word)
		leftOK := pos == 0 || !isASCIIAlphaNum(s[pos-1])
		rightOK := end == len(s) || !isASCIIAlphaNum(s[end])
		if leftOK && rightOK {
			return true
		}
		idx = pos + len(word)
	}
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func matchRemoveDDProbe(obs *runObservations, params map[string]any) (bool, bool) {
	if obs == nil || !obs.DDProbed {
		return false, false
	}
	if len(obs.DDProbes) == 0 {
		return true, obs.Unreadable
	}
	var matched, unreadable bool
	for path, bad := range obs.DDProbes {
		if pathMatchesRemoveTarget(path, params) {
			matched = true
			if bad {
				unreadable = true
			}
		}
	}
	return matched, unreadable
}

func pathMatchesRemoveTarget(path string, params map[string]any) bool {
	if len(params) == 0 {
		return true
	}
	title, _ := params[paramTitle].(string)
	if !pathMatchesTitleTokens(path, title) {
		return false
	}
	mediaType, _ := params[paramMediaType].(string)
	if mediaType != client.ReplaceMediaTV {
		return true
	}
	season := intArgOrSentinel(params, paramSeason)
	episode := intArgOrSentinel(params, paramEpisode)
	if season < 0 {
		return true
	}
	pathEp := db.EpisodeKey(path, "")
	if pathEp == "" {
		return true
	}
	if episode >= 0 {
		want := fmt.Sprintf("s%de%d", season, episode)
		return pathEp == want
	}
	return strings.HasPrefix(pathEp, fmt.Sprintf("s%de", season))
}

func pathMatchesTitleTokens(path, title string) bool {
	normPath := normalizeAlnum(path)
	if normPath == "" {
		return true
	}
	tokens := titleTokens(title)
	if len(tokens) == 0 {
		return true
	}
	for _, tok := range tokens {
		if !strings.Contains(normPath, tok) {
			return false
		}
	}
	return true
}

func titleTokens(s string) []string {
	const minTokenLen = 3
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= minTokenLen {
			out = append(out, cur.String())
		}
		cur.Reset()
	}
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func normalizeAlnum(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (a *Agent) initPseudonymizer(ctx context.Context, inc *db.Incident) ([]string, *Pseudonymizer) {
	var p *Pseudonymizer
	if a.db != nil && inc != nil && inc.ID != "" {
		if existing, err := a.db.ListIncidentPseudonyms(ctx, inc.ID); err == nil && len(existing) > 0 {
			p = LoadPseudonymizer(existing)
		}
	}
	if p == nil {
		p = NewPseudonymizer()
	}
	reporters := a.seedIncidentIdentities(ctx, inc, p)
	if a.disp != nil && a.disp.Jellyfin != nil && a.disp.Jellyfin.Configured() {
		if users, err := a.disp.Jellyfin.ListUsers(ctx); err == nil {
			for _, u := range users {
				p.TokenForUser(u)
			}
		}
		if sessions, err := a.disp.Jellyfin.Sessions(ctx); err == nil {
			for _, s := range sessions {
				p.TokenForUser(s.UserName)
				p.TokenForDevice(s.DeviceName)
				p.TokenForIP(s.RemoteEndPoint)
			}
		}
	}
	if inc != nil {
		a.savePseudonyms(ctx, inc.ID, p)
	}
	return reporters, p
}

func detokenizeToolCall(obs *runObservations, call openai.ToolCall) openai.ToolCall {
	if obs != nil && obs.Pseudonymizer != nil {
		call.Function.Arguments = obs.Pseudonymizer.DetokenizeJSON(call.Function.Arguments)
	}
	return call
}

func tokenizeToolReply(obs *runObservations, reply string) string {
	if obs != nil && obs.Pseudonymizer != nil {
		return obs.Pseudonymizer.Tokenize(reply)
	}
	return reply
}

func (a *Agent) seedIncidentIdentities(ctx context.Context, inc *db.Incident, p *Pseudonymizer) []string {
	var out []string
	seen := map[string]bool{}
	add := func(name string) {
		c := cleanPrincipal(name)
		if c == "" {
			return
		}
		p.TokenForUser(c)
		k := strings.ToLower(c)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, c)
	}
	if inc != nil {
		add(inc.ReportedBy)
	}
	if a.db == nil || inc == nil || inc.ID == "" {
		return out
	}
	a.seedDBReporters(ctx, inc.ID, p, add, &out)
	return out
}

func (a *Agent) seedDBReporters(
	ctx context.Context, incidentID string, p *Pseudonymizer, add func(string), out *[]string,
) {
	if reps, err := a.db.ListReporters(ctx, incidentID); err == nil {
		for _, r := range reps {
			add(r)
		}
	}
	if folded, err := a.db.ListFoldedReports(ctx, incidentID); err == nil {
		for _, f := range folded {
			add(f.Reporter)
			if f.DiscordUserID != "" {
				p.LinkUserAlias(f.Reporter, f.DiscordUserID)
			}
		}
	}
	if ids, err := a.db.ListDiscordReporterIDs(ctx, incidentID); err == nil {
		for _, id := range ids {
			if len(*out) == 1 && len(ids) == 1 {
				p.LinkUserAlias((*out)[0], id)
			} else {
				p.TokenForUser(id)
			}
		}
	}
}

func (a *Agent) savePseudonyms(ctx context.Context, incidentID string, p *Pseudonymizer) {
	if a.db == nil || incidentID == "" || p == nil {
		return
	}
	dctx, cancel := detached(ctx)
	defer cancel()
	_ = a.db.SaveIncidentPseudonyms(dctx, incidentID, p.Entries())
}

func (a *Agent) executeRead(
	ctx context.Context, inc *db.Incident, gen int64, obs *runObservations, fn, argsJSON string,
) string {
	var reporters []string
	var p *Pseudonymizer
	var releaseHint string
	if obs != nil {
		reporters = obs.Reporters
		p = obs.Pseudonymizer
		releaseHint = obs.ReleaseHint
	}
	c := &toolCall{scope: Scope{
		IncidentID: inc.ID, What: inc.What, ReportedAt: inc.CreatedAt,
		Generation: max(gen, inc.Generation), Desync: IsDesyncReport(inc.Details),
		JellyfinItemID: inc.JellyfinItemID, ReleaseHint: releaseHint,
		Reporters: reporters, Pseudonymizer: p,
	}}
	var args map[string]any
	_ = json.Unmarshal([]byte(argsJSON), &args)
	result, err := a.disp.call(ctx, c, fn, args)
	if obs != nil {
		obs.Target.noteRead(fn, args, result, err)
	}
	if err == nil {
		obs.recordRead(fn, args, result)
	}
	resultJSON := jsonResult(result)
	if err != nil {
		resultJSON = errorReply(err.Error())
	}
	a.log.DebugContext(ctx, "tool call", "tool", fn, "result", resultJSON)
	return resultJSON
}

func (a *Agent) executeAction(
	ctx context.Context,
	inc *db.Incident,
	obs *runObservations,
	call openai.ToolCall,
	gate Gate,
	messages *[]openai.ChatCompletionMessage,
) RunState {
	fn := call.Function.Name
	spec, _ := a.cachedSpec(fn)
	var args map[string]any
	_ = json.Unmarshal([]byte(call.Function.Arguments), &args)

	reply, stopState := a.runAction(ctx, inc, obs, fn, spec, call.Function.Arguments, args, gate)
	if obs != nil && obs.Pseudonymizer != nil {
		reply = obs.Pseudonymizer.Tokenize(reply)
	}
	*messages = append(*messages, openai.ChatCompletionMessage{
		Role:       openai.ChatMessageRoleTool,
		Content:    reply,
		ToolCallID: call.ID,
	})
	return stopState
}

func errorReply(text string) string {
	return jsonResult(map[string]any{keyError: client.RedactCredentials(text)})
}

func notRunReply(v Verdict) string {
	switch v {
	case GateTripped:
		return errorReply(notRunTripped)
	case GatePaused:
		return errorReply(notRunPaused)
	case GateSuperseded:
		return errorReply(notRunSuperseded)
	case GateAllowed, GateDiagnosisOnly:
	}
	return errorReply(notRunDiagnosisOnly)
}

func (a *Agent) runAction(
	ctx context.Context,
	inc *db.Incident,
	obs *runObservations,
	fn string,
	spec toolSpec,
	argsJSON string,
	args map[string]any,
	gate Gate,
) (string, RunState) {
	if inc.What == WhatAudio && spec.Scopes&scopeAudio == 0 {
		return errorReply(notRunAudioScope), ""
	}
	if reply, stopState, blocked := a.screenAction(ctx, inc.ID, fn, spec, argsJSON, args, gate); blocked {
		return reply, stopState
	}
	a.captureBeforeMutation(ctx, inc, obs, args)
	c := &toolCall{
		scope: Scope{
			IncidentID: inc.ID, What: inc.What, ReportedAt: inc.CreatedAt,
			Generation: max(gate.Gen(), inc.Generation), Desync: IsDesyncReport(inc.Details),
		},
		callID:        uuid.NewString(),
		gate:          gate,
		journal:       a.journal,
		readyTimeout:  a.readyTimeout,
		readyInterval: a.readyInterval,
		sideBound:     a.sideBound,
	}
	result, err := a.disp.call(ctx, c, fn, args)
	a.log.DebugContext(ctx, "tool call", "tool", fn, "result", jsonResult(result))
	if !c.acted {
		return a.handleUnactedAction(ctx, inc.ID, fn, args, err, gate, c.callID), ""
	}
	switch {
	case c.gateErr != nil:
		a.log.ErrorContext(ctx, "record autonomous action", "tool", fn, "error", c.gateErr)
		return errorReply(notRunUnrecorded), ""
	case c.verdict != GateAllowed:
		return notRunReply(c.verdict), verdictStop(c.verdict)
	}
	if obs != nil {
		obs.Target.mutated = true
	}
	return a.finishActedAction(ctx, inc.ID, obs, fn, spec.disruptive(), c, result, err), ""
}

func (a *Agent) screenAction(
	ctx context.Context, incidentID, fn string, spec toolSpec, argsJSON string, args map[string]any, gate Gate,
) (string, RunState, bool) {
	if live := gate.Live(ctx); live != GateAllowed {
		if stopState, stop := gateStop(live); stop {
			return notRunReply(live), stopState, true
		}
	}
	if a.actionAlreadyApplied(ctx, incidentID, gate.Gen(), fn, argsJSON) {
		a.log.WarnContext(ctx, "duplicate action blocked, already applied on this incident", "tool", fn)
		return errorReply(fmt.Sprintf(
			"%s (with these parameters) was already applied on this incident and did not "+
				"resolve it. Do not repeat it — choose a different action, or set "+
				"escalate_action and call complete_diagnosis.", fn)), "", true
	}
	if reply, blocked := a.unknownBlock(ctx, incidentID, fn, spec, args); blocked {
		return reply, "", true
	}
	if rec, ok := earlierCall(gate, fn, args); ok {
		a.log.WarnContext(ctx, "duplicate action blocked", "tool", fn)
		return errorReply(repeatMessage(fn, rec)), "", true
	}
	return "", "", false
}

func (a *Agent) unknownBlock(
	ctx context.Context, incidentID, fn string, spec toolSpec, args map[string]any,
) (string, bool) {
	if !spec.disruptive() || a.journal == nil {
		return "", false
	}
	unknown, err := a.unknownAttempts(ctx, incidentID)
	if err != nil {
		a.log.ErrorContext(ctx, "read attempt history", "tool", fn, "error", err)
		return errorReply("not run: the incident's attempt history could not be read; check the service or escalate"),
			true
	}
	for _, u := range unknown {
		if !u.lifted && u.Tool == fn && identityParamsMatch(args, u.Params) {
			msg := "not run: an earlier %s attempt was interrupted and its outcome is unknown; " +
				"check the service or escalate"
			return errorReply(fmt.Sprintf(msg, fn)), true
		}
	}
	return "", false
}

type unknownAttempt struct {
	journal.Attempt

	lifted bool
}

func (a *Agent) unknownAttempts(ctx context.Context, incidentID string) ([]unknownAttempt, error) {
	if a.journal == nil {
		return nil, nil
	}
	log, err := a.journal.ActionAttempts(ctx, incidentID)
	if err != nil {
		return nil, err
	}
	paired := make([]bool, len(log.Attempts))
	for _, done := range log.Applied {
		if done.Status == string(db.ActionRefused) {
			continue
		}
		for i, at := range log.Attempts {
			if !paired[i] && at.Generation == done.Generation && at.Tool == done.Action &&
				identityParamsMatch(at.Params, done.Params) {
				paired[i] = true
				break
			}
		}
	}
	var out []unknownAttempt
	for i, at := range log.Attempts {
		if !paired[i] {
			out = append(out, unknownAttempt{Attempt: at, lifted: log.OwnerRerun > at.Generation})
		}
	}
	return out, nil
}

func (a *Agent) handleUnactedAction(
	ctx context.Context, incidentID, fn string, args map[string]any, err error, gate Gate, callID string,
) string {
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		return a.recordRefusal(ctx, incidentID, fn, args, ref, gate, callID)
	case err != nil:
		return errorReply("not run: " + err.Error())
	default:
		a.log.ErrorContext(ctx, "write handler returned without act", "tool", fn)
		return errorReply("not run: handler did not reach act")
	}
}

func (a *Agent) recordRefusal(
	ctx context.Context, incidentID, fn string, args map[string]any, ref *refusal, gate Gate, callID string,
) string {
	params := identitySubset(args)
	a.recordCall(ctx, incidentID, fn, params, db.ActionRefused, ref.reason, false, gate.Gen(), callID)
	gate.Record(CallRecord{
		Tool:   fn,
		Params: params,
		Status: outcomeRefused,
		Err:    client.RedactCredentials(ref.reason),
	})
	if ref.reply != nil {
		return jsonResult(ref.reply)
	}
	return errorReply(ref.reason)
}

func (a *Agent) finishActedAction(
	ctx context.Context,
	incidentID string,
	obs *runObservations,
	fn string,
	disruptive bool,
	c *toolCall,
	result any,
	err error,
) string {
	switch {
	case err == nil:
		obs.recordWrite(fn, result)
		a.recordCall(ctx, incidentID, fn, c.params, db.ActionApplied, "", disruptive, c.gate.Gen(), c.callID)
		c.gate.ActionLogged(ctx)
		c.gate.Record(CallRecord{Tool: fn, Params: c.params, Status: outcomeApplied, Counted: true})
		return jsonResult(result)
	case errors.Is(err, errAppliedNotReady):
		errText := err.Error()
		a.recordCall(ctx, incidentID, fn, c.params, db.ActionApplied, errText, disruptive, c.gate.Gen(), c.callID)
		c.gate.ActionLogged(ctx)
		c.gate.Record(CallRecord{
			Tool: fn, Params: c.params, Status: outcomeApplied,
			Err: client.RedactCredentials(errText), Counted: true,
		})
		return errorReply(errText)
	case c.cut:
		errText := err.Error()
		a.log.WarnContext(ctx, "action outcome unknown", "tool", fn, "error", client.RedactCredentials(errText))
		c.gate.Record(CallRecord{
			Tool: fn, Params: c.params, Status: outcomeInterrupted,
			Err: client.RedactCredentials(errText), Counted: true,
		})
		return errorReply(fmt.Sprintf(
			"%s was interrupted and its outcome is unknown (interrupted). Check the service before repeating it, "+
				"or call complete_diagnosis with your current findings.", fn))
	default:
		errText := err.Error()
		a.recordCall(ctx, incidentID, fn, c.params, db.ActionFailed, errText, disruptive, c.gate.Gen(), c.callID)
		c.gate.Record(CallRecord{
			Tool: fn, Params: c.params, Status: outcomeFailed,
			Err: client.RedactCredentials(errText), Counted: true,
		})
		return errorReply(errText)
	}
}

func identitySubset(args map[string]any) map[string]any {
	var out map[string]any
	for _, k := range identityParamKeys() {
		if val, ok := args[k]; ok {
			if out == nil {
				out = map[string]any{}
			}
			out[k] = val
		}
	}
	return out
}

func (a *Agent) recordCall(
	ctx context.Context, incidentID, tool string, params map[string]any, status db.ActionStatus,
	errText string, disruptive bool, generation int64, callID string,
) {
	if a.journal == nil {
		return
	}
	jctx, cancel := detached(ctx)
	defer cancel()
	err := a.journal.LogActionGen(jctx, &db.ActionLog{
		IncidentID:  incidentID,
		Action:      tool,
		Params:      params,
		TriggeredBy: triggeredByAgent,
		Status:      status,
		Error:       client.RedactCredentials(errText),
	}, disruptive, generation, callID)
	if err != nil {
		a.log.ErrorContext(ctx, "action record lost", "tool", tool, "outcome", status, "error", err)
	}
}

type baselineObs struct {
	sig               *FixSignature
	playbackChecked   bool
	playbackErr       string
	playbackErrorCode string
	needMBs           float64
	episodesChecked   bool
	episodesErr       string
	ddProbed          bool
	ddNotFound        bool
}

type baselineTarget struct {
	itemID       string
	title        string
	details      string
	season       int
	episode      int
	forceEpisode bool
	ddOffset     int64
}

func (a *Agent) captureSignature(ctx context.Context, itemID, title string) *FixSignature {
	sig, _ := a.captureBaselineForTarget(ctx, baselineTarget{
		itemID:  itemID,
		title:   title,
		season:  -1,
		episode: -1,
	})
	return sig
}

func (a *Agent) captureBaseline(ctx context.Context, itemID, title, details string) (*FixSignature, *baselineObs) {
	return a.captureBaselineForTarget(ctx, baselineTarget{
		itemID:  itemID,
		title:   title,
		details: details,
		season:  -1,
		episode: -1,
	})
}

func (a *Agent) captureBaselineForTarget(
	ctx context.Context, target baselineTarget,
) (*FixSignature, *baselineObs) {
	sig := &FixSignature{}
	obs := &baselineObs{sig: sig}
	if a.disp == nil {
		return sig, obs
	}
	if target.itemID == "" {
		sig.Unprobed = true
	} else {
		sig.ItemID = target.itemID
		a.probeItemBaseline(ctx, target.itemID, target.ddOffset, sig, obs)
	}
	a.populateArrBaseline(ctx, sig, target.title, target.details, target.season, target.episode, target.forceEpisode)
	return sig, obs
}

func (a *Agent) probeItemBaseline(
	ctx context.Context, itemID string, ddOffset int64, sig *FixSignature, obs *baselineObs,
) {
	obs.playbackChecked = true
	if info, err := a.disp.Jellyfin.PlaybackInfo(ctx, itemID); err == nil {
		sig.SourceCount = len(info.MediaSources)
		obs.playbackErrorCode = info.ErrorCode
		if sig.SourceCount > 0 {
			sig.Path = info.MediaSources[0].Path
			sig.AudioTracks = audioTracksOf(info.MediaSources[0].MediaStreams)
			sig.Bitrate = mediaSourceBitrate(info.MediaSources[0])
			sig.FileSize = info.MediaSources[0].Size
		}
	} else {
		obs.playbackErr = client.RedactCredentials(err.Error())
		sig.ProbeFailed = !client.JellyfinRejected(err) && !a.isSeries(ctx, itemID)
	}
	obs.episodesChecked = true
	if eps, err := a.disp.Jellyfin.ListEpisodes(ctx, itemID); err == nil {
		sig.EpisodeCount = len(eps)
	} else {
		obs.episodesErr = client.RedactCredentials(err.Error())
		sig.ProbeFailed = sig.ProbeFailed || !client.JellyfinRejected(err)
	}
	a.probeReadabilityBaseline(ctx, ddOffset, sig, obs)
}

func (a *Agent) probeReadabilityBaseline(
	ctx context.Context, ddOffset int64, sig *FixSignature, obs *baselineObs,
) {
	if sig.Path == "" || a.disp.MediaAgent == nil {
		return
	}
	obs.ddProbed = true
	var (
		dd  *mediaagentapi.DDTestResult
		err error
	)
	if ddOffset > 0 {
		dd, err = a.disp.MediaAgent.DDReadabilityTestAt(ctx, sig.Path, ddOffset)
	} else {
		dd, err = a.disp.MediaAgent.DDReadabilityTest(ctx, sig.Path)
	}
	if err != nil {
		sig.DDError = err.Error()
		sig.ProbeFailed = true
		return
	}
	sig.DDBytesRead = dd.BytesRead
	sig.DDError = dd.Error
	sig.DDSpeedMBs = dd.SpeedMBs
	sig.VerifyOffset = dd.OffsetBytes
	if sig.FileSize == 0 && dd.FileSize > 0 {
		sig.FileSize = dd.FileSize
	}
	obs.ddNotFound = dd.NotFound
}

func (a *Agent) isSeries(ctx context.Context, itemID string) bool {
	info, err := a.disp.Jellyfin.ItemInfo(ctx, itemID)
	return err == nil && info.Type == itemSeries
}

func (a *Agent) populateArrBaseline(
	ctx context.Context, sig *FixSignature, title, details string, season, episode int, forceEpisode bool,
) {
	hasEp := forceEpisode
	if !hasEp {
		if sn, en, ok := db.ParseEpisodeRef(title, details); ok {
			season, episode, hasEp = sn, en, true
		} else if sig.Path != "" {
			if ps, pe, pathOK := db.ParseEpisodeRef(sig.Path, ""); pathOK {
				season, episode, hasEp = ps, pe, true
			}
		}
	}
	if hasEp {
		if hasFile, checked := a.arrHasFileForEpisode(ctx, title, season, episode); checked {
			sig.ArrHasFile, sig.ArrChecked = hasFile, true
			sig.ArrPerEpisode, sig.ArrSeason, sig.ArrEpisode = true, season, episode
			return
		}
	}
	sig.ArrHasFile, sig.ArrChecked = a.arrHasFileForTitle(ctx, title)
}

func (a *Agent) applySpeedOnlyBufferingFallback(
	ctx context.Context, inc *db.Incident, preFix *FixSignature, unreadable bool,
	calls []CallRecord, result *DiagnosticResult,
) {
	if result.Outcome.Kind != DiagnosisFixNow && result.Outcome.Kind != DiagnosisDeferredVerify {
		return
	}
	if !isSpeedOnlyBufferingBaseline(inc.What, inc.JellyfinItemID, preFix, unreadable) {
		return
	}
	if result.PrimaryAction == toolRefreshLinks && appliedRefreshLinks(calls) && hasSpeedBaseline(preFix) {
		if verifyOffset, ok := uncachedVerifyOffset(preFix); ok {
			gated := *preFix
			gated.MinSpeedMBs = max(requiredReadMBs(preFix), preFix.DDSpeedMBs*readSpeedGain)
			gated.VerifyOffset = verifyOffset
			result.PreFix = &gated
			return
		}
	}
	a.log.InfoContext(ctx, "speed-only buffering fix needs playback confirmation; no read speed to compare",
		"incident", inc.ID)
	result.RequiresApproval = true
	result.EscalateAction = EscalateManualInvestigation
	result.VerifyAfterSeconds = 0
	result.PrimaryReason = "autonomous fix applied; there is no read speed to compare, so owner/reporter " +
		"playback confirmation is needed; " + result.PrimaryReason
	result.Outcome = DiagnosisOutcome{Kind: DiagnosisManual, Reason: result.PrimaryReason}
}

func appliedRefreshLinks(calls []CallRecord) bool {
	return slices.ContainsFunc(calls, func(c CallRecord) bool {
		return c.Tool == toolRefreshLinks && c.Status == outcomeApplied
	})
}

func uncachedVerifyOffset(sig *FixSignature) (int64, bool) {
	if sig == nil || sig.FileSize < verifyWindowCount*ddReadBytes {
		return 0, false
	}
	return min(sig.FileSize/verifyWindowCount, sig.FileSize-ddReadBytes), true
}

func isSpeedOnlyBufferingBaseline(what, incItemID string, pre *FixSignature, observedUnreadable bool) bool {
	if what != WhatBuffering {
		return false
	}
	if pre != nil {
		if pre.ProbeFailed || (pre.ArrChecked && !pre.ArrHasFile) {
			return false
		}
		if pre.DDBytesRead > 0 && pre.DDError == "" {
			return true
		}
		if incItemID != "" || pre.Path != "" {
			return false
		}
	}
	return !observedUnreadable
}

const (
	readSpeedGain     = 1.5
	readHeadroom      = 1.5
	bitsPerByte       = 8
	bytesPerMiB       = 1 << 20
	ddReadBytes       = 100 * bytesPerMiB
	verifyWindowCount = 2
	bitrate720p       = 5_000_000
	bitrate1080p      = 10_000_000
	bitrate1080pRemux = 35_000_000
	bitrate2160p      = 25_000_000
	bitrate2160pRemux = 80_000_000
	streamTypeVideo   = "Video"
	height2160p       = 2160
	height1080p       = 1080
)

func mediaSourceBitrate(src client.MediaSource) int {
	if src.Bitrate > 0 {
		return src.Bitrate
	}
	var videoBitrate, audioBitrate, videoHeight int
	for _, s := range src.MediaStreams {
		switch s.Type {
		case streamTypeVideo:
			videoBitrate = max(videoBitrate, s.BitRate)
			videoHeight = max(videoHeight, s.Height)
		case streamTypeAudio:
			audioBitrate = max(audioBitrate, s.BitRate)
		}
	}
	if videoBitrate > 0 {
		return videoBitrate + audioBitrate
	}
	if videoHeight > 0 {
		remux := strings.Contains(strings.ToLower(src.Path), "remux")
		switch {
		case videoHeight >= height2160p && remux:
			return bitrate2160pRemux
		case videoHeight >= height2160p:
			return bitrate2160p
		case videoHeight >= height1080p && remux:
			return bitrate1080pRemux
		case videoHeight >= height1080p:
			return bitrate1080p
		default:
			return bitrate720p
		}
	}
	return 0
}

func typicalBitrate(path string) int {
	lower := strings.ToLower(path)
	words := strings.FieldsFunc(lower, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	named := func(tags ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return slices.Contains(tags, w) })
	}
	uhd, remux := named("2160p", "4k", "uhd"), strings.Contains(lower, "remux")
	switch {
	case uhd && remux:
		return bitrate2160pRemux
	case uhd:
		return bitrate2160p
	case remux:
		return bitrate1080pRemux
	case named("720p", "576p", "480p"):
		return bitrate720p
	}
	return bitrate1080p
}

func requiredReadMBs(sig *FixSignature) float64 {
	bitrate := sig.Bitrate
	if bitrate <= 0 {
		bitrate = typicalBitrate(sig.Path)
	}
	return float64(bitrate) / bitsPerByte / bytesPerMiB * readHeadroom
}

func hasSpeedBaseline(sig *FixSignature) bool {
	return sig != nil && sig.Path != "" && sig.DDError == "" && sig.DDBytesRead > 0 && sig.DDSpeedMBs > 0
}

func (a *Agent) arrHasFileForEpisode(ctx context.Context, title string, season, episode int) (bool, bool) {
	if title == "" || !a.disp.Sonarr.Configured() {
		return false, false
	}
	status, err := a.disp.resolveMediaStatus(ctx, client.ReplaceMediaTV, title, season, episode, false)
	if err != nil || !status.foundEpisode {
		return false, false
	}
	return status.HasFile, true
}

func (a *Agent) arrHasFileForTitle(ctx context.Context, title string) (bool, bool) {
	if title == "" {
		return false, false
	}
	if a.disp.Sonarr.Configured() {
		if status, err := a.disp.resolveMediaStatus(ctx, client.ReplaceMediaTV, title, -1, -1, false); err == nil {
			return status.HasFile, true
		}
	}
	if a.disp.Radarr.Configured() {
		if status, err := a.disp.resolveMediaStatus(ctx, client.ReplaceMediaMovie, title, -1, -1, false); err == nil {
			return status.HasFile, true
		}
	}
	return false, false
}

func verifyTarget(itemID, title string, pre *FixSignature) (baselineTarget, bool) {
	target := baselineTarget{itemID: itemID, title: title, season: -1, episode: -1}
	if pre == nil {
		return target, true
	}
	if pre.MinSpeedMBs > 0 {
		if pre.VerifyOffset <= 0 {
			return baselineTarget{}, false
		}
		target.ddOffset = pre.VerifyOffset
	}
	if pre.ArrTitle != "" {
		target.title = pre.ArrTitle
	}
	if pre.ArrPerEpisode {
		target.season, target.episode, target.forceEpisode = pre.ArrSeason, pre.ArrEpisode, true
	}
	return target, true
}

// VerifyResolved reports whether a playback problem looks resolved for an
// item. Two independent requirements, both needed:
//
//  1. A hard gate: if *arr's file state could be confirmed and it says the
//     content is missing, nothing else matters — Jellyfin/dd signals can't
//     make missing content playable, and this is exactly the gap that let
//     the Rick and Morty S09E09 incident "verify" purely because the series'
//     other 9 episodes stayed indexed throughout.
//  2. Real usability evidence, and — when pre is non-nil — that post is a
//     STRICT IMPROVEMENT over it, not just different (see improved). An
//     identical-or-worse signature used to pass as long as it merely
//     differed from pre in any direction, including a lower episode count.
func (a *Agent) VerifyResolved(ctx context.Context, itemID, title string, pre *FixSignature) bool {
	target, ok := verifyTarget(itemID, title, pre)
	if !ok {
		return false
	}
	post, _ := a.captureBaselineForTarget(ctx, target)

	if post.ArrChecked && !post.ArrHasFile {
		return false
	}

	sourceOK := post.SourceCount > 0 && post.Path != "" && post.DDBytesRead > 0 && post.DDError == ""
	episodesOK := post.EpisodeCount > 0
	// With no Jellyfin item to probe, sourceOK and episodesOK are structurally
	// unreachable, so requiring them meant VerifyResolved could never return
	// true — which is every Discord-reported incident, since only the Seerr
	// path carries a Jellyfin item ID. Fall back to *arr's confirmed file
	// presence, the one ground-truth signal available without an item. Only
	// when there is no item at all: when there IS one, the Jellyfin/dd
	// evidence stays mandatory, because *arr having a file says nothing about
	// whether it is actually readable through the FUSE mount.
	arrOnlyOK := itemID == "" && post.ArrChecked && post.ArrHasFile
	if !sourceOK && !episodesOK && !arrOnlyOK {
		return false
	}
	if pre == nil {
		return true
	}
	if pre.MinSpeedMBs > 0 {
		return post.Path == pre.Path &&
			post.VerifyOffset == pre.VerifyOffset &&
			hasSpeedBaseline(post) &&
			post.DDSpeedMBs >= pre.MinSpeedMBs
	}
	if itemID != "" && (pre.Unprobed || (pre.ItemID != "" && pre.ItemID != itemID)) {
		return a.changedSinceBaseline(ctx, target.title, pre, post)
	}
	// A baseline whose probes errored is all zeros, which improved() reads as
	// "it was completely broken before" — so any healthy post-state passed as
	// a fix. That happens for real: a concurrent incident's restart_jellyfin
	// makes this run's baseline capture fail (see disruptionNote, which exists
	// because the codebase already knows runs overlap that way). Refuse to
	// claim an improvement we cannot substantiate; the caller escalates.
	if pre.ProbeFailed {
		return false
	}
	return improved(pre, post)
}

func (a *Agent) changedSinceBaseline(ctx context.Context, title string, pre, post *FixSignature) bool {
	if pre.ArrChecked && !pre.ArrHasFile && post.ArrChecked && post.ArrHasFile {
		return true
	}
	switch {
	case pre.ProbeFailed:
		return false
	case pre.ItemID != "":
		return improved(pre, a.captureSignature(ctx, pre.ItemID, title))
	case pre.Path == "" || pre.DDError == "":
		return false
	case pre.Path == post.Path:
		return post.DDBytesRead > 0 && post.DDError == ""
	}
	return a.readsNow(ctx, pre.Path)
}

func (a *Agent) readsNow(ctx context.Context, path string) bool {
	if a.disp == nil || !a.disp.MediaAgent.Configured() {
		return false
	}
	dd, err := a.disp.MediaAgent.DDReadabilityTest(ctx, path)
	return err == nil && !unreadableProbe(dd)
}

// improved reports whether post is a genuine improvement over pre along at
// least one dimension VerifyResolved cares about, not merely different from
// it: newly readable when it wasn't, now resolving to a different path that
// itself reads successfully (the underlying file was replaced/relinked),
// more episodes indexed than before (not fewer, not the same), or *arr's
// file state newly confirmed present when it previously wasn't known or
// wasn't there.
func improved(pre, post *FixSignature) bool {
	preReadable := pre.DDBytesRead > 0 && pre.DDError == ""
	postReadable := post.DDBytesRead > 0 && post.DDError == ""
	switch {
	case postReadable && !preReadable:
		return true
	case postReadable && preReadable && post.Path != "" && post.Path != pre.Path:
		return true
	case post.EpisodeCount > pre.EpisodeCount:
		return true
	case audioGained(pre.AudioTracks, post.AudioTracks):
		return true
	case post.ArrChecked && post.ArrHasFile && (!pre.ArrChecked || !pre.ArrHasFile):
		return true
	default:
		return false
	}
}

// ErrIncidentNotInvestigatable is returned by Run when the incident's status
// was not one Run is allowed to claim (e.g. it was concurrently resolved or
// blocked) — the incident changed out from under this run before it could
// start. The caller treats this the same as a superseded run: exit quietly,
// do not escalate to the owner.
var ErrIncidentNotInvestigatable = errors.New("incident not in an investigatable status")

// errNoEscalationPlan is returned by PlanEscalation/OperationFor for
// escalate_action values that have no automated preview or execution — the
// owner must act on them manually from the diagnosis alone.
var errNoEscalationPlan = errors.New("escalate_action has no automated plan; act manually")

// PlanEscalation resolves what an approved escalation would do for a diagnostic
// result's recommended escalation, without making any changes. Used by the
// dashboard's Preview button and by live-check tooling.
func (a *Agent) PlanEscalation(ctx context.Context, result *DiagnosticResult, what string) (any, error) {
	switch result.EscalateAction {
	case EscalateRemoveAndSearch:
		if what == WhatAudio {
			return a.disp.planAudioSwap(ctx, result.EscalateParams)
		}
		return a.disp.planRemoveAndSearch(ctx, result.EscalateParams, what != WhatStuckRead)
	default:
		return nil, fmt.Errorf("%w: %q", errNoEscalationPlan, result.EscalateAction)
	}
}

func (a *Agent) OperationFor(
	subject operation.Subject, result *DiagnosticResult, planJSON []byte,
) (operation.Spec, error) {
	switch result.EscalateAction {
	case EscalateRemoveAndSearch:
		return a.disp.replaceOperation(subject, planJSON)
	default:
		return operation.Spec{}, fmt.Errorf("%w: %q", errNoEscalationPlan, result.EscalateAction)
	}
}

// PendingOutcomeObservation is what CheckPendingOutcome reports after polling
// live *arr state for one pending arr_search_missing outcome. Deliberately
// pure observation with no time-based decisions (grace periods, stall
// timeouts) — those live in lifecycle.Next, which has the
// outcome's history (StartedAt, LastProgressAt) to compare a fresh
// observation against.
type PendingOutcomeObservation struct {
	// HasFile is true once *arr actually has a file for the target — the
	// terminal "resolved" signal.
	HasFile bool
	// QueueStage is Sonarr/Radarr's queue status string ("queued",
	// "downloading", "completed", ...) for the matching queue item, or ""
	// if nothing is currently in the queue for this target (still waiting
	// on an indexer, no release exists yet, or it already imported and
	// dropped out of the queue — HasFile is what distinguishes the last case).
	QueueStage string
	// ProgressPct is 0-100, meaningful only when QueueStage != "".
	ProgressPct float64
}

// CheckPendingOutcome polls live Sonarr/Radarr state for one pending
// arr_search_missing outcome: whether the target now has a file, and — if
// not — whether anything is actively in the download queue for it. Matching
// a queue record to the target uses series/movie ID, which resolveMediaStatus
// already resolved from the title, rather than the more granular episode ID:
// good enough to answer "is anything happening for this show/movie", which
// is the question that matters for the season/series-scope searches this
// also has to support.
func (a *Agent) CheckPendingOutcome(ctx context.Context, po *db.PendingOutcome) (*PendingOutcomeObservation, error) {
	status, err := a.disp.resolveMediaStatus(ctx, po.MediaType, po.Title, po.Season, po.Episode, false)
	if err != nil {
		return nil, err
	}
	obs := &PendingOutcomeObservation{HasFile: status.HasFile}
	if obs.HasFile {
		return obs, nil
	}

	queue, queueErr := a.fetchQueue(ctx, po.MediaType)
	if queueErr != nil {
		// Propagate rather than degrade to "nothing in the queue": the
		// caller (Service.downloadCheck) already treats a
		// CheckPendingOutcome error as "reschedule and retry, don't advance
		// any grace-period/stall state" — exactly what a transient fetch
		// failure needs. Returning obs (HasFile:false, QueueStage:"") here
		// instead would risk a genuinely wrong outcome, not just a missed
		// update: if the grace period happens to elapse on the very poll
		// where the queue fetch hiccups, advanceNoQueueItem would escalate
		// with "no release was found" even though a release could well be
		// downloading right now — the fetch failure just couldn't say so.
		return nil, queueErr
	}
	for _, q := range queue {
		if !queueRecordMatches(q, po, status) {
			continue
		}
		obs.QueueStage = q.Status
		if q.Size > 0 {
			obs.ProgressPct = (q.Size - q.SizeLeft) / q.Size * progressPercentScale
		}
		break
	}
	return obs, nil
}

const progressPercentScale = 100.0

func (a *Agent) fetchQueue(ctx context.Context, mediaType string) ([]client.QueueRecord, error) {
	switch mediaType {
	case client.ReplaceMediaMovie:
		if !a.disp.Radarr.Configured() {
			return nil, errRadarrNotConfigured
		}
		return a.disp.Radarr.GetQueue(ctx)
	default:
		if !a.disp.Sonarr.Configured() {
			return nil, errSonarrNotConfigured
		}
		return a.disp.Sonarr.GetQueue(ctx)
	}
}

func queueRecordMatches(q client.QueueRecord, po *db.PendingOutcome, status *MediaStatusResult) bool {
	if po.MediaType == client.ReplaceMediaMovie {
		return q.MovieID == status.MovieID
	}
	if q.SeriesID != status.SeriesID {
		return false
	}
	if po.Season >= 0 && po.Episode >= 0 {
		return status.foundEpisode && status.episodeID > 0 && q.EpisodeID > 0 && q.EpisodeID == status.episodeID
	}
	return true
}

// ScanRunning reports whether a Jellyfin library scan is currently in progress.
func (a *Agent) ScanRunning(ctx context.Context) bool {
	st, err := a.disp.Jellyfin.ScanStatus(ctx)
	return err == nil && st.Running
}

func (a *Agent) scanSettled(ctx context.Context) bool {
	if a.disp == nil || a.disp.Jellyfin == nil {
		return false
	}
	st, err := a.disp.Jellyfin.ScanStatus(ctx)
	return err == nil && !st.Running
}

func (a *Agent) buildUserMessage(ctx context.Context, inc *db.Incident, obs *baselineObs) string {
	return fmt.Sprintf(`New incident reported.
Title: %s
Problem type: %s
Source: %s
Reported by: %s
Details: %s
Jellyfin item ID: %s
Report time: %s
%s%s%s%s%s%s
Please diagnose the root cause and apply the least-destructive fix(es) autonomously.
Call complete_diagnosis when done.`,
		inc.Title,
		inc.What,
		inc.Source,
		inc.ReportedBy,
		inc.Details,
		inc.JellyfinItemID,
		inc.CreatedAt.Format(time.RFC3339),
		a.serviceHealthNote(ctx, inc.ID),
		formatBaselineObs(inc.JellyfinItemID, obs),
		a.foldedReportsNote(ctx, inc.ID),
		a.siblingIncidentsNote(ctx, inc),
		a.attemptHistory(ctx, inc.ID),
		a.disruptionNote(ctx, inc.ID),
	)
}

func (a *Agent) serviceHealthNote(ctx context.Context, incidentID string) string {
	if a.db == nil {
		return ""
	}
	health, err := a.db.GetIncidentHealth(ctx, incidentID)
	if errors.Is(err, db.ErrNotFound) {
		return ""
	}
	var down []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	if err == nil {
		err = json.Unmarshal(health.Degraded, &down)
	}
	if err != nil {
		a.log.WarnContext(ctx, "read service health at intake", "incident", incidentID, "error", err)
		return ""
	}
	if len(down) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n[Service Health at Intake] checked %s; a service may have recovered since.\n",
		health.CapturedAt.UTC().Format(time.RFC3339))
	var restarts []string
	for _, s := range down {
		fmt.Fprintf(&sb, "  - %s: %s", s.Name, s.Status)
		if s.Detail != "" {
			fmt.Fprintf(&sb, " (%s)", s.Detail)
		}
		sb.WriteByte('\n')
		switch s.Name {
		case "jellyfin":
			restarts = append(restarts, toolRestartJellyfin)
		case "decypharr":
			restarts = append(restarts, toolRestartDecypharr)
		}
	}
	sb.WriteString("Errors from these services are expected while they are down; " +
		"do not spend tool calls diagnosing the errors themselves.\n")
	if len(restarts) > 0 {
		fmt.Fprintf(&sb, "If it is still down, %s is the fix where that tool is offered.\n",
			strings.Join(restarts, " / "))
	}
	return sb.String()
}

func formatBaselineObs(itemID string, obs *baselineObs) string {
	if obs == nil || obs.sig == nil {
		return ""
	}
	sig := obs.sig
	if !obs.playbackChecked && !obs.episodesChecked && !obs.ddProbed && !sig.ArrChecked {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\nPre-fix baseline (already probed at run start — reuse these values instead of repeating " +
		"jellyfin_playback_info or dd_readability_test unless you need stream metadata or a fresh check):\n")
	if obs.playbackChecked {
		writePlaybackBaseline(&sb, itemID, obs)
	}
	if obs.episodesChecked {
		writeEpisodesBaseline(&sb, itemID, obs)
	}
	if obs.ddProbed {
		fmt.Fprintf(&sb, "  - dd_readability_test(%q): bytes_read=%d speed_mb_s=%.2f not_found=%t",
			sig.Path, sig.DDBytesRead, sig.DDSpeedMBs, obs.ddNotFound)
		if obs.needMBs > 0 {
			fmt.Fprintf(&sb, " need_mb_s=%.2f", obs.needMBs)
		}
		if sig.DDError != "" {
			fmt.Fprintf(&sb, " error=%q", client.RedactCredentials(sig.DDError))
		}
		sb.WriteByte('\n')
	}
	if sig.ArrChecked {
		if sig.ArrPerEpisode {
			fmt.Fprintf(&sb, "  - arr S%02dE%02d has_file=%t\n", sig.ArrSeason, sig.ArrEpisode, sig.ArrHasFile)
		} else {
			fmt.Fprintf(&sb, "  - arr whole-title has_file=%t\n", sig.ArrHasFile)
		}
	}
	return sb.String()
}

func writePlaybackBaseline(sb *strings.Builder, itemID string, obs *baselineObs) {
	if obs.playbackErr != "" {
		fmt.Fprintf(sb, "  - jellyfin_playback_info(%s): error=%q\n", itemID, obs.playbackErr)
		return
	}
	fmt.Fprintf(sb, "  - jellyfin_playback_info(%s): media_sources=%d path=%q",
		itemID, obs.sig.SourceCount, obs.sig.Path)
	if obs.sig.Bitrate > 0 {
		fmt.Fprintf(sb, " bitrate=%d", obs.sig.Bitrate)
	}
	if obs.playbackErrorCode != "" {
		fmt.Fprintf(sb, " error_code=%q", obs.playbackErrorCode)
	}
	sb.WriteByte('\n')
}

func writeEpisodesBaseline(sb *strings.Builder, itemID string, obs *baselineObs) {
	if obs.episodesErr != "" {
		fmt.Fprintf(sb, "  - jellyfin_list_episodes(%s): error=%q\n", itemID, obs.episodesErr)
		return
	}
	fmt.Fprintf(sb, "  - jellyfin_list_episodes(%s): episode_count=%d\n", itemID, obs.sig.EpisodeCount)
}

// disruptionCap is how long after a service-wide disruptive action a
// newly-starting run keeps being warned about it when nothing settles it
// sooner (a restart's readiness probe, or a scan that finished).
const disruptionCap = 30 * time.Minute

const (
	scanStartGrace     = time.Minute
	disruptionBriefCap = 2 * time.Minute
)

// disruptionNote returns a warning for a run starting shortly after a
// service-wide action (restart, scan, cleanup, sweep) was applied — possibly
// by a different, concurrently-running incident (see runManager.globalSlot,
// which prevents them literally overlapping, but not a fresh run starting
// just after one finishes while the disrupted service is still settling).
// Returns "" when nothing was recorded, the disruption has settled or is past
// the cap, or it was this same incident's own action (already covered by
// attemptHistory, and not something to warn an incident about itself).
func (a *Agent) disruptionNote(ctx context.Context, incidentID string) string {
	if a.journal == nil {
		return ""
	}
	disp, err := a.journal.LastDisruption(ctx)
	if err != nil || disp.IncidentID == incidentID {
		return ""
	}
	limit := disruptionCap
	if spec, ok := a.cachedSpec(disp.Action); ok && spec.settleCap > 0 {
		limit = spec.settleCap
	}
	if time.Since(disp.At) > limit {
		return ""
	}
	if _, settled := a.journal.DisruptionSettledAt(ctx, disp.CallID); settled {
		return ""
	}
	if disp.Action == toolJellyfinLibraryScan && time.Since(disp.At) >= scanStartGrace && a.scanSettled(ctx) {
		return ""
	}
	return fmt.Sprintf(
		"\nNOTE: %s was run %s ago while investigating incident #%s. Transient errors or missing "+
			"paths seen just now may be artifacts of that disruption, not this incident's own "+
			"problem — see the RESILIENCE note above.\n",
		disp.Action, time.Since(disp.At).Round(time.Second), shortID(disp.IncidentID),
	)
}

// shortID returns the first 8 characters of a UUID for compact display, or
// the whole string if it's shorter (defensive — every real incident ID is a
// full UUID, but a test fixture might not be).
func shortID(id string) string {
	const shortLen = 8
	if len(id) <= shortLen {
		return id
	}
	return id[:shortLen]
}

// attemptHistory renders every action already logged against this incident, so
// a resumed or rerun diagnosis knows what has already been tried instead of
// re-discovering — and re-applying — the same fix from a blank slate. Returns ""
// when nothing has been logged yet, the common case for a brand-new incident.
func (a *Agent) attemptHistory(ctx context.Context, incidentID string) string {
	actions, err := a.db.ListActions(ctx, incidentID)
	if err != nil {
		return ""
	}
	unknown, err := a.unknownAttempts(ctx, incidentID)
	if err != nil {
		a.log.WarnContext(ctx, "attempt history: read unknown attempts", "incident", incidentID, "error", err)
	}
	if len(actions) == 0 && len(unknown) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\nActions already attempted on this incident, each marked applied, failed, refused or " +
		"outcome unknown (interrupted). They " +
		"did NOT resolve the problem (the incident is still open). Do not repeat any of them; if your " +
		"evidence points toward one again, that is a signal to look for a different cause or to " +
		"escalate, not to retry it:\n")
	for _, act := range actions {
		params, _ := json.Marshal(act.Params)
		when := "unknown time"
		if act.AppliedAt != nil {
			when = act.AppliedAt.Format(time.RFC3339)
		}
		fmt.Fprintf(&sb, "  - %s %s (%s %s", act.Action, params, act.Status, when)
		if act.Error != "" {
			fmt.Fprintf(&sb, ": %s", act.Error)
		}
		sb.WriteString(")\n")
	}
	for _, u := range unknown {
		params, _ := json.Marshal(u.Params)
		fmt.Fprintf(&sb, "  - %s %s (outcome unknown (interrupted) %s)\n", u.Tool, params, u.At.Format(time.RFC3339))
	}
	sb.WriteString(a.noReleaseHistoryNote(ctx, incidentID))
	return sb.String()
}

func (a *Agent) noReleaseHistoryNote(ctx context.Context, incidentID string) string {
	if a.db == nil {
		return ""
	}
	hist, err := a.db.SearchHistory(ctx, incidentID)
	if err != nil || hist.Searches == 0 || len(hist.NoReleaseDates) == 0 {
		return ""
	}
	dates := make([]string, 0, len(hist.NoReleaseDates))
	for _, at := range hist.NoReleaseDates {
		dates = append(dates, at.Format(time.DateOnly))
	}
	since := "unknown date"
	if !hist.FirstAt.IsZero() {
		since = hist.FirstAt.Format(time.DateOnly)
	}
	return fmt.Sprintf(
		"\nPrior missing-content search outcome: searched %d time(s) since %s with %d no_release outcome(s) (%s). "+
			"Repeating arr_search_missing for the same target is blocked; inspect current Arr status/grab history "+
			"and escalate with escalate_action=manual_investigation stating the search count/date and recommending "+
			"next steps (check indexers, confirm whether a release exists, or ask the Seerr requester).\n",
		hist.Searches, since, len(hist.NoReleaseDates), strings.Join(dates, ", "),
	)
}

const maxPromptSiblings = 5

func (a *Agent) foldedReportsNote(ctx context.Context, incidentID string) string {
	if a.db == nil {
		return ""
	}
	reps, err := a.db.ListFoldedReports(ctx, incidentID)
	if err != nil || len(reps) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\nAdditional reports folded into this incident:\n")
	for _, rep := range reps {
		fmt.Fprintf(&sb, "  - %s via %s (%s)", rep.Reporter, rep.Source, rep.At.UTC().Format(time.RFC3339))
		if d := strings.TrimSpace(rep.Details); d != "" {
			fmt.Fprintf(&sb, ": %s", d)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

func (a *Agent) siblingIncidentsNote(ctx context.Context, inc *db.Incident) string {
	if a.db == nil || inc == nil {
		return ""
	}
	sibs, err := a.db.FindSiblingIncidents(ctx, inc)
	if err != nil || len(sibs) == 0 {
		return ""
	}
	n := min(len(sibs), maxPromptSiblings)
	var sb strings.Builder
	sb.WriteString("\nRelated unresolved incidents for the same item or series (check for shared root causes " +
		"like a broken season pack or duplicate reports; verify live state before contradicting them):\n")
	for _, sib := range sibs[:n] {
		fmt.Fprintf(&sb, "  - #%s [%s] %s (%s)", sib.ShortID(), sib.Status, sib.Title, sib.What)
		if res, ok := ParseDiagnosticResult(sib.Finding); ok && res.RootCause != "" {
			fmt.Fprintf(&sb, " — prior finding: %s", res.RootCause)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// identify *what* an action targets, checked by identityParamsMatch.
func identityParamKeys() []string {
	return []string{
		paramItemID,
		paramName,
		paramTitle,
		paramSeriesID,
		paramMovieID,
		paramSeason,
		paramEpisode,
		paramLanguage,
	}
}

// identityParamsMatch reports whether a and b identify the same target: both
// empty (a parameterless action like restart_jellyfin), or agreeing on every
// identity key present in both. Checked individually instead of comparing
// full JSON objects because recordCall sometimes records extra resolved
// fields the LLM's own call arguments never contain — e.g. sonarr_rescan
// logs series_id alongside the title the LLM passed.
//
// Every shared key must match, not just the first one found: with only the
// first checked, two arr_search_missing calls for different episodes of the
// same series (season/episode differ, but title — checked earlier in the
// key list — is identical) were wrongly treated as the same action and the
// second was blocked as a duplicate before ever running. season/episode
// must both be checked for a title match to mean anything for that tool.
func identityParamsMatch(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	// A parameterless action (restart_jellyfin, decypharr_repair_sweep, ...)
	// is logged with params nil, so nothing shares an identity key with a
	// later call that carried an unrequested extra field like
	// {"reason": "still broken"} — which models add routinely. Falling
	// through to matchedAny=false then reported "different action" and let
	// the repeat run, restarting Jellyfin twice in one diagnosis. Compare on
	// identity keys alone: if neither side has any, it is the same action.
	if !hasAnyIdentityParam(a) && !hasAnyIdentityParam(b) {
		return true
	}
	matchedAny := false
	for _, k := range identityParamKeys() {
		av, aok := a[k]
		bv, bok := b[k]
		if !aok || !bok {
			continue
		}
		if identityValue(k, av) != identityValue(k, bv) {
			return false
		}
		matchedAny = true
	}
	return matchedAny
}

// hasAnyIdentityParam reports whether m carries any of the keys that identify
// what an action targeted.
func hasAnyIdentityParam(m map[string]any) bool {
	for _, k := range identityParamKeys() {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

// actionAlreadyApplied reports whether this exact action — same tool name,
// same identifying target — has already been logged as successfully applied
// on this incident.
func (a *Agent) actionAlreadyApplied(ctx context.Context, incidentID string, gen int64, action, argsJSON string) bool {
	actions, err := a.db.ListActions(ctx, incidentID)
	if err != nil {
		return false
	}
	var args map[string]any
	_ = json.Unmarshal([]byte(argsJSON), &args)
	search := action == toolArrSearchMissing
	if search {
		args = resolveSearchScope(args)
	}
	lifted, log := a.searchRerunLifted(ctx, incidentID, gen, search)
	for _, act := range actions {
		if act.Action != action || act.Status != db.ActionApplied {
			continue
		}
		if lifted && !appliedSince(log, act, log.OwnerRerun) {
			continue
		}
		params, _ := act.Params.(map[string]any)
		if search {
			params = resolveSearchScope(params)
			if params[paramEpisode] == noArgValue {
				delete(params, paramEpisode)
			}
		}
		if identityParamsMatch(args, params) {
			return true
		}
	}
	return false
}

func (a *Agent) searchRerunLifted(
	ctx context.Context, incidentID string, gen int64, search bool,
) (bool, journal.AttemptLog) {
	if !search || a.journal == nil {
		return false, journal.AttemptLog{}
	}
	log, err := a.journal.ActionAttempts(ctx, incidentID)
	if err != nil || log.OwnerRerun <= 0 || log.OwnerRerun != gen {
		return false, log
	}
	if a.db != nil {
		if hist, herr := a.db.SearchHistory(ctx, incidentID); herr == nil && len(hist.NoReleaseDates) > 0 {
			return false, log
		}
	}
	return true, log
}

type turnMeta struct {
	FinishReason        string
	NativeFinishReason  string
	Usage               openai.Usage
	HasReasoningDetails bool
}

func (a *Agent) logTurn(
	ctx context.Context, incidentID string, round int, msg openai.ChatCompletionMessage, meta turnMeta,
) {
	b, _ := json.Marshal(msg)
	attrs := []slog.Attr{
		slog.String("incident_id", incidentID),
		slog.Int("round", round),
		slog.String("finish_reason", meta.FinishReason),
		slog.Any("message", json.RawMessage(b)),
	}
	if meta.NativeFinishReason != "" {
		attrs = append(attrs, slog.String("native_finish_reason", meta.NativeFinishReason))
	}
	if meta.HasReasoningDetails {
		attrs = append(attrs, slog.Bool("has_reasoning_details", true))
	}
	if meta.Usage.TotalTokens > 0 || meta.Usage.PromptTokens > 0 || meta.Usage.CompletionTokens > 0 {
		usageArgs := []any{
			slog.Int("prompt_tokens", meta.Usage.PromptTokens),
			slog.Int("completion_tokens", meta.Usage.CompletionTokens),
			slog.Int("total_tokens", meta.Usage.TotalTokens),
		}
		if d := meta.Usage.CompletionTokensDetails; d != nil && d.ReasoningTokens > 0 {
			usageArgs = append(usageArgs, slog.Int("reasoning_tokens", d.ReasoningTokens))
		}
		attrs = append(attrs, slog.Group("usage", usageArgs...))
	}
	a.log.LogAttrs(ctx, slog.LevelInfo, "agent_turn", attrs...)
}

func (a *Agent) llmCall(ctx context.Context, req openai.ChatCompletionRequest) (openai.ChatCompletionResponse, error) {
	req = pseudonymizerFrom(ctx).TokenizeRequest(req)
	delays := a.retryDelays
	if len(delays) == 0 {
		delays = []time.Duration{time.Second, llmRetryDelay2, llmRetryDelay3}
	}
	var lastErr error
	for i, delay := range delays {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return openai.ChatCompletionResponse{}, ctxErr
		}
		if i > 0 {
			a.log.WarnContext(ctx, "llm transient error, retrying", "attempt", i, "error", lastErr)

			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return openai.ChatCompletionResponse{}, ctx.Err()
			}
		}
		resp, err := a.llm.CreateChatCompletion(ctx, req)
		switch {
		case err != nil:
			perm, cfgErr, status, msg := classifyLLMError(err)
			if perm {
				if cfgErr {
					ce := &LLMConfigError{
						Role: LLMRoleAgent, Model: a.model, StatusCode: status, Message: msg, Err: err,
					}
					a.health.ReportConfigError(ctx, ce)
					return openai.ChatCompletionResponse{}, ce
				}
				return openai.ChatCompletionResponse{}, fmt.Errorf("llm permanent error (status %d): %w", status, err)
			}
			lastErr = err
		case len(resp.Choices) == 0:
			lastErr = errNoChoices
		default:
			a.health.RecordSuccess(LLMRoleAgent, a.model)
			return resp, nil
		}
	}
	return openai.ChatCompletionResponse{}, fmt.Errorf("llm failed after %d attempts: %w", len(delays), lastErr)
}

// BuildSummarySeed constructs the seed messages for a resumed run from a
// prior-session summary. The summary is explicitly labeled as unverified
// prior inference, not established fact, and the seed requires the FULL
// protocol to be re-run (not just two of five steps) before any conclusion.
//
// A resumed run re-diagnosing "100 meters" once cited ffprobe errors from a
// two-day-old summary as its root cause — the errors were actually about a
// completely different file, but the seed only mandated refreshing
// loki_query and get_disk_info, so nothing else was re-checked and the stale
// inference was never challenged. Requiring the full protocol, and requiring
// the eventual diagnosis to cite evidence gathered in THIS run rather than
// just repeating what the summary said, closes both halves of that gap.
func (a *Agent) BuildSummarySeed(ctx context.Context, inc *db.Incident, summary string) []openai.ChatCompletionMessage {
	return []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: a.systemPromptFor(routeFor(inc))},
		{Role: openai.ChatMessageRoleUser, Content: fmt.Sprintf(
			"This is a resumed investigation of incident %q (type: %s).\n\n"+
				"Previous findings — UNVERIFIED prior inference from an earlier run, NOT established fact. "+
				"Conditions may have changed since, and even at the time it may have drawn a conclusion from "+
				"evidence about a different file, a transient disruption, or a stale log window:\n%s\n%s%s%s%s%s\n\n"+
				"Continue the diagnosis. Before calling complete_diagnosis you MUST re-run the FULL protocol "+
				"for this incident type from the system prompt above — for a playback problem, all five "+
				"steps (including dd_readability_test, and arr_media_status if content appears missing), not "+
				"just loki_query and get_disk_info; for an infrastructure problem, both steps. Do not skip a "+
				"step because the summary already contains similar-looking data — that data may be stale or "+
				"about the wrong file. Your complete_diagnosis.primary_reason MUST cite evidence YOU observed "+
				"in this run; a claim carried over from the previous findings above, on its own, is not "+
				"sufficient grounds for an action.",
			inc.Title,
			inc.What,
			summary,
			a.serviceHealthNote(ctx, inc.ID),
			a.foldedReportsNote(ctx, inc.ID),
			a.siblingIncidentsNote(ctx, inc),
			a.attemptHistory(ctx, inc.ID),
			a.disruptionNote(ctx, inc.ID),
		)},
	}
}

func resolveSearchScope(args map[string]any) map[string]any {
	sentinels := []string{paramSeason, paramEpisode}
	resolved := make(map[string]any, len(args)+len(sentinels))
	maps.Copy(resolved, args)
	for _, k := range sentinels {
		resolved[k] = intArgOrSentinel(args, k)
	}
	return resolved
}

func earlierCall(gate Gate, fn string, args map[string]any) (CallRecord, bool) {
	if fn == toolArrSearchMissing {
		args = resolveSearchScope(args)
	}
	calls := gate.Calls()
	for _, rec := range slices.Backward(calls) {
		if rec.Tool == fn && identityParamsMatch(args, rec.Params) {
			return rec, true
		}
	}
	return CallRecord{}, false
}

func repeatMessage(tool string, rec CallRecord) string {
	var earlier string
	switch rec.Status {
	case outcomeApplied:
		earlier = "already applied in this run"
	case outcomeFailed:
		earlier = "already tried in this run and it failed: " + rec.Err
	case outcomeRefused:
		earlier = "already refused in this run: " + rec.Err
	case outcomeInterrupted, outcomeInvalid:
		earlier = "already tried in this run; its outcome is unknown (interrupted)"
	}
	return fmt.Sprintf("%s (with these parameters) was %s. Do not repeat it. Choose a different action, "+
		"or call complete_diagnosis with your current findings.", tool, earlier)
}

func appliedSince(log journal.AttemptLog, act *db.ActionLog, gen int64) bool {
	for _, done := range log.Applied {
		if done.Generation >= gen && done.Action == act.Action && done.Status == string(act.Status) &&
			reflect.DeepEqual(done.Params, act.Params) {
			return true
		}
	}
	return false
}

func identityValue(key string, v any) string {
	s := fmt.Sprint(v)
	if key != paramLanguage {
		return s
	}
	if iso1, _, ok := langCodes(s); ok {
		return iso1
	}
	return s
}
