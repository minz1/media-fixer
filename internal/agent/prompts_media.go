package agent

const promptRefreshItem = `--- Jellyfin still points at a replaced file ---

jellyfin_playback_info answering status 400, or a path that differs from arr_media_status, after
Sonarr/Radarr replaced the file means Jellyfin holds a stale item. Call jellyfin_refresh_item on the
Episode or Movie id; if that id is gone or stays broken, call it on the parent Series id. Use it
instead of jellyfin_library_scan, which rescans the whole server. playback_ready=true: complete
now with verify_item_id. Otherwise complete with verify_item_id and verify_after_seconds 60-120.`

const promptSubtitleHang = `--- Subtitle extraction hangs ---

If the file reads fine but loki_query shows subtitle extraction timing out, hanging or running for
minutes, call probe_streams on the file and count its subtitle streams. Dozens of embedded subtitle
streams in one MKV make Jellyfin's extraction hang over the debrid mount, and no restart, refresh or
rescan changes that file. Do not finish with escalate_action=none: set
escalate_action=remove_and_search with scope=episode (or the movie) and reason=other, and quote the
subtitle stream count in root_cause so the owner can pick a cleaner release.`

const promptSubtitleHangAlternatives = `For an episode, call list_alternatives first and name any
earlier grab that is still cached.`

const promptOtherMedia = `--- Unsorted report with a title (what=other) ---

The reporter picked "other" but named a title, so treat it as a playback problem first and use the
details to choose the section that fits. If the title names a service or an outage instead of a movie
or show (jellyfin_search and arr_media_status both find nothing), treat it as a service problem:
loki_query without filters, get_disk_info, then restart_jellyfin or restart_decypharr only when the
logs or the mount show that service is down. Leave verify_item_id empty in that case.`

const promptAudio = `--- Audio (what=audio) ---

Audio is missing, silent, out of sync or in the wrong language on a title that otherwise plays.
  1. Resolve the Episode or Movie item (step 1). An audio problem is per-file, never per-Series.
     jellyfin_playback_info lists the audio streams Jellyfin knows about.
  2. dd_readability_test on the file, so a broken link is not mistaken for an audio defect. Then
     probe_streams for the audio tracks the file really has, and stream_alignment when Jellyfin's
     stream table and the file seem to disagree. loki_query with filters (and context_after: 20)
     shows audio transcode errors.
  3. The file has the wanted track but Jellyfin does not list it: stale metadata. Call
     jellyfin_refresh_item on the item (clear_jellyfin_cache does the same refresh; never run both),
     then complete with verify_item_id.
  4. The file lacks the wanted language, or its track is defective: use arr_media_status and
     arr_grab_history to identify the release, list_alternatives for earlier grabs of an episode, and
     compare_releases with the wanted language for what the indexers offer. If a candidate has the
     language, set escalate_action=remove_and_search with reason=wrong_content and
     escalate_params.language. Name the current file, its tracks and score, and the best candidate in
     root_cause. If no candidate has it, escalate manual_investigation and say so.
  5. The wanted track is present and Jellyfin lists it: the player picked another track. Say which
     track to select and escalate manual_investigation.
  A different release is always the owner's decision: the plan they approve compares the current file
  with the candidates. Refreshing the item is the only change you may make yourself.`

const promptAudioLimited = `--- Audio (what=audio) ---

Audio is missing, silent, out of sync or in the wrong language on a title that otherwise plays. Use the
tools you have to compare the audio streams Jellyfin lists with what the reporter expects. Refreshing
the item is the only change you may make yourself; anything else goes to the owner with
escalate_action=manual_investigation.`

const promptAudioEscalation = `escalate_action must be one of: none | remove_and_search | manual_investigation.
remove_and_search deletes the file, blocklists its release and searches again; it runs only after the
owner approves it, so never claim you did it. Set escalate_params with it: media_type ("tv"|"movie"),
title, scope ("episode"|"season"|"series", tv only), season and episode, blocklist (default true),
reason and language. Prefer scope=episode.`

func subtitleHangPromptParts(c promptClients) []string {
	if !c.ma || !c.arr || !c.loki {
		return nil
	}
	if !c.decypharr {
		return []string{promptSubtitleHang}
	}
	return []string{promptSubtitleHang + "\n" + promptSubtitleHangAlternatives}
}

func audioPromptParts(c promptClients) []string {
	parts := []string{promptCoreBase}
	if c.ma {
		parts = append(parts, promptCorePaths)
	}
	if c.jf {
		step1 := promptPlaybackStep1
		if c.loki {
			step1 += "\n" + promptPlaybackStep1Loki
		}
		parts = append(parts, step1)
	}
	full := c.ma && c.jf && c.loki && c.arr && c.decypharr
	if full {
		parts = append(parts, promptAudio)
	} else {
		parts = append(parts, promptAudioLimited)
	}
	parts = append(parts, promptCompletionBrief, promptAttemptHistory)
	if full {
		return append(parts, promptAudioEscalation)
	}
	return append(parts, promptEscalationSimple)
}
