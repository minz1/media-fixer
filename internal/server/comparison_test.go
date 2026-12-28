package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/server"
)

const audioFile = "/tv/The Boys/Season 01/The.Boys.S01E01.mkv"

func audioSwapPlan() *agent.AudioSwapPlan {
	score, up, down := 40, 80, -30
	yes, no := true, false
	return &agent.AudioSwapPlan{
		ReplacePlan: &client.ReplacePlan{
			MediaType: client.ReplaceMediaTV, Title: "The Boys",
			Readability: &client.ReadabilityProbe{Checked: true, Probed: 1, ReadableFile: audioFile},
		},
		Comparison: &agent.ReleaseComparison{
			Current: &agent.CurrentRelease{
				Filename: "The.Boys.S01E01.mkv", Size: 1 << 30, CustomFormatScore: &score,
				Audio: []agent.MediaTrack{
					{Codec: "aac", Language: "chi", Default: true}, {Codec: "ac3"},
				},
				Subtitles:     []agent.MediaTrack{{Language: "eng"}, {Language: "eng"}, {Language: "spa"}},
				SubtitleCount: 3,
			},
			WantedLanguage: "en", TotalCandidates: 14,
			Candidates: []agent.ReleaseCandidate{
				{
					Title: "Better", Indexer: "Nyaa", Quality: "Bluray-1080p", Languages: []string{"English"},
					HasWantedLanguage: &yes, CustomFormatScore: 120, ScoreDelta: &up, Cached: "yes",
				},
				{
					Title: "Worse<b>", HasWantedLanguage: &no, CustomFormatScore: 10, ScoreDelta: &down,
					CurrentRelease: true, Rejections: []string{"Not an upgrade"},
				},
			},
		},
		Note: "Sonarr picks the release.",
	}
}

func previewPage(t *testing.T, plan any) (*server.Server, string, string) {
	t.Helper()
	srv, database := newEscalationTestServer(t, &stubEscalationAgent{planResult: plan})
	inc := newManualTestNeededIncidentWhat(t, database, agent.WhatAudio)
	path := "/media/incidents/" + inc.ID
	rec := do(t, srv, http.MethodPost, path+"/escalation-preview", url.Values{"v": {curV(t, database, inc.ID)}})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	return srv, path, rec.Body.String()
}

func TestAudioSwapPreview_ShowsWarningAndComparison(t *testing.T) {
	t.Parallel()
	plan := audioSwapPlan()
	plan.Files = []client.ReplaceFile{{ID: 1, Path: audioFile}}
	plan.Scope = "episode"
	plan.SkipBlocklist = true
	srv, path, preview := previewPage(t, plan)
	for where, body := range map[string]string{"preview": preview, "incident page": getBody(srv, path)} {
		for _, want := range []string{
			"Target file is readable", audioFile, `id="release-comparison"`, "wanted audio: en", "2 of 14",
			`class="row-current"`, "chi aac (default), und ac3", "3 (eng, spa)", "1.0 GiB",
			"Nyaa · Bluray-1080p", `class="delta-green">&#43;80<`, `class="delta-red">-30<`,
			"Worse&lt;b&gt;", "same release as the current file", "Not an upgrade",
			"Sonarr picks the release.", "Raw plan", "Approve &amp; Run",
			"Deletes 1 file (episode), skips blocklisting, and starts a fresh search.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s misses %q:\n%s", where, want, body)
			}
		}
	}
}

func TestAudioSwapPreview_SurvivesStreamFrame(t *testing.T) {
	t.Parallel()
	assertPreviewSurvivesStreamFrame(t, audioSwapPlan(), audioFile)
}

func TestAudioSwapPreview_NamesWhatCouldNotBeRead(t *testing.T) {
	t.Parallel()
	plan := audioSwapPlan()
	plan.Readability = &client.ReadabilityProbe{}
	plan.Comparison = &agent.ReleaseComparison{
		Current: &agent.CurrentRelease{Problem: "ffprobe failed"}, Problem: "Sonarr search failed",
	}
	_, _, preview := previewPage(t, plan)
	mustContain(t, preview, "Readability unknown", "Current file: ffprobe failed", "Sonarr search failed")
	if strings.Contains(preview, "tbl-compare") {
		t.Errorf("empty comparison drew a table:\n%s", preview)
	}
}

func TestAudioSwapPreview_WithoutComparison(t *testing.T) {
	t.Parallel()
	plan := audioSwapPlan()
	plan.Comparison = nil
	srv, path, preview := previewPage(t, plan)
	for _, body := range []string{preview, getBody(srv, path)} {
		mustContain(t, body, "Target file is readable", audioFile)
		if strings.Contains(body, "release-comparison") {
			t.Errorf("comparison shown without data:\n%s", body)
		}
	}
}

func TestReplacePreview_HasNoComparison(t *testing.T) {
	t.Parallel()
	srv, path, preview := previewPage(t, audioSwapPlan().ReplacePlan)
	for _, body := range []string{preview, getBody(srv, path)} {
		mustContain(t, body, "Target file is readable", audioFile)
		if strings.Contains(body, "release-comparison") {
			t.Errorf("plain replace plan drew a comparison:\n%s", body)
		}
	}
}
