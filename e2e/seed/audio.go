package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/livecheck"
)

const (
	gib          = 1 << 30
	audioEpisode = 4
	allReleases  = 14
	currentScore = 40
	betterScore  = 120
	worseScore   = 10
	currentPath  = "/tv/Link Click/Season 01/Link.Click.S01E04.1080p.WEB.mkv"
)

func audioPlan() *agent.AudioSwapPlan {
	score, up, down := currentScore, betterScore-currentScore, worseScore-currentScore
	yes, no := true, false
	subs := []agent.MediaTrack{{Language: "eng"}, {Language: "spa"}}
	return &agent.AudioSwapPlan{
		ReplacePlan: &client.ReplacePlan{
			MediaType: client.ReplaceMediaTV, Title: linkTitle, Scope: client.ReplaceScopeEpisode,
			MediaID: linkID, SeasonNumber: 1, EpisodeNumber: audioEpisode,
			Files:       []client.ReplaceFile{{ID: 1, Path: currentPath, Size: gib}},
			Reason:      client.ReplaceReasonOther,
			Readability: &client.ReadabilityProbe{Checked: true, Probed: 1, ReadableFile: currentPath},
		},
		Comparison: &agent.ReleaseComparison{
			Current: &agent.CurrentRelease{
				Filename:          "Link.Click.S01E04.1080p.WEB.mkv",
				Path:              currentPath,
				Size:              gib,
				CustomFormatScore: &score,
				Audio:             []agent.MediaTrack{{Index: 1, Codec: "aac", Language: "chi", Default: true}},
				Subtitles:         subs,
				SubtitleCount:     len(subs),
			},
			WantedLanguage: "en", TotalCandidates: allReleases,
			Candidates: []agent.ReleaseCandidate{
				{
					Title:             "Link.Click.S01E04.1080p.BluRay.Dual.Audio.x265-GRP",
					Indexer:           indexer,
					Quality:           "Bluray-1080p",
					Size:              gib + gib/2,
					Languages:         []string{"English", "Chinese"},
					HasWantedLanguage: &yes,
					CustomFormatScore: betterScore,
					ScoreDelta:        &up,
					Cached:            "yes",
				},
				{
					Title:   "Link.Click.S01E04.720p.WEB",
					Indexer: indexer,
					Quality: "WEBDL-720p",
					Size:    gib,
					Languages: []string{
						"Chinese",
					},
					HasWantedLanguage: &no,
					CustomFormatScore: worseScore,
					ScoreDelta:        &down,
					Cached:            "no",
					Rejections:        []string{"Not an upgrade for existing episode file(s)"},
				},
			},
		},
		Note: "Sonarr/Radarr picks the release, so it may not be the first candidate listed here.",
	}
}

func seedAudio(ctx context.Context, d *db.DB) (string, error) {
	finding := map[string]any{
		"root_cause": "The file only has a Chinese audio track.", "confidence": "high",
		"primary_action": "none", "requires_approval": true,
		"escalate_action": lifecycle.EscalateRemoveAndSearch,
		"escalate_params": map[string]any{"media_type": client.ReplaceMediaTV, "title": linkTitle},
	}
	id, err := seedIncident(ctx, d, "Link Click S01E04 has no English audio", agent.WhatAudio,
		db.StatusManualTestNeeded, finding)
	if err != nil {
		return "", err
	}
	plan, err := json.Marshal(audioPlan())
	if err != nil {
		return "", err
	}
	preview := lifecycle.Event{Kind: lifecycle.OwnerPreview, Plan: plan, PlanFP: card.Fingerprint(plan)}
	if err = (seeder{d: d, l: seedLimits()}).step(ctx, id, preview); err != nil {
		return "", err
	}
	degraded, err := json.Marshal([]livecheck.DegradedService{
		{
			Name:   livecheck.ServiceBazarr,
			Label:  "Bazarr",
			Status: livecheck.ServiceOffline,
			Detail: "connection refused",
		},
		{Name: livecheck.ServiceSeerr, Label: "Seerr", Status: livecheck.ServiceDegraded, Detail: "HTTP 503"},
	})
	if err != nil {
		return "", err
	}
	return id, d.SetIncidentHealth(ctx, db.IncidentHealth{
		IncidentID: id, CapturedAt: time.Now().Add(-time.Hour), Degraded: degraded,
	})
}
