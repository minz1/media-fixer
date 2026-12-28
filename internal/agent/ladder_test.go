package agent_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/journal"
)

const desyncDetails = "the subs are out of sync by 2s"

func newLadderAgent(t *testing.T, attempts agent.AttemptHistory) *agent.Agent {
	t.Helper()
	items := map[string]client.ItemInfo{
		"ep1": {ID: "ep1", Type: "Episode", SeriesID: "s1", SeriesName: "Show", Season: 1, Episode: 2},
		"s1":  {ID: "s1", Type: "Series"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users" {
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
			return
		}
		it, ok := items[r.URL.Query().Get("ids")]
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []client.ItemInfo{it}})
	}))
	t.Cleanup(srv.Close)
	ag, _ := newRunTestAgent(t, &scriptedLLM{responses: []string{"{}"}}, func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(srv.URL, "k")
		d.Attempts = attempts
	})
	return ag
}

func foundSearch() *agent.BazarrSearchResult {
	return &agent.BazarrSearchResult{
		Found: true, Summary: "Downloaded en subtitles: Show.S01E02.en.srt", Path: "/tv/Show.S01E02.en.srt",
		Language: "en", Title: "Show", Season: 1, Episode: 2, Target: "ep:42",
	}
}

func missedSearch() *agent.BazarrSearchResult {
	return &agent.BazarrSearchResult{Summary: "No en subtitles found automatically", Language: "en", Title: "Show",
		Season: 1, Episode: 2}
}

func syncedResync() *agent.BazarrResyncResult {
	return &agent.BazarrResyncResult{
		Synced: true, Summary: "Resynced en subtitles to the audio (offset +2.3 s)", Language: "en",
		Path: "/tv/Show.S01E02.en.srt", Offset: "+2.3 s", Title: "Show", Season: 1, Episode: 2,
	}
}

func submittedResync() *agent.BazarrResyncResult {
	return &agent.BazarrResyncResult{
		Submitted: true, Status: "started",
		Summary:  "Started en subtitle resync for Show.S01E02.en.srt; verification will check completion",
		Language: "en", Path: "/tv/Show.S01E02.en.srt", Target: "ep:42", Baseline: 0,
		SeriesID: 1, EpisodeID: 42, Title: "Show", Season: 1, Episode: 2,
	}
}

func ladderObs(search *agent.BazarrSearchResult, resync *agent.BazarrResyncResult) (*agent.RunObservations, []string) {
	al := desyncAlignment()
	obs := &agent.RunObservations{
		AlignedItems: map[string]bool{"ep1": true},
		Alignment:    &al,
		BazarrSearch: search,
		BazarrResync: resync,
	}
	var applied []string
	if search != nil {
		applied = append(applied, "bazarr_search_subtitles")
	}
	if resync != nil {
		applied = append(applied, "bazarr_resync_subtitle")
	}
	return obs, applied
}

type callsGate struct {
	stubGate

	calls []agent.CallRecord
}

func (g *callsGate) Calls() []agent.CallRecord { return g.calls }

func concludeLadder(
	t *testing.T, ag *agent.Agent, inc *db.Incident, obs *agent.RunObservations, applied []string, extra map[string]any,
) *agent.DiagnosticResult {
	t.Helper()
	args := map[string]any{"verify_item_id": "ep1"}
	maps.Copy(args, extra)
	gate := &callsGate{calls: agent.FixCalls(applied...)}
	var msgs []openai.ChatCompletionMessage
	res, err := ag.ConcludeForTest(t.Context(), inc, obs, completeCall(args), gate, &msgs)
	if err != nil || res == nil {
		t.Fatalf("conclude: %v %v", res, err)
	}
	return res
}

func desyncIncident() *db.Incident {
	return &db.Incident{ID: "inc", What: agent.WhatSubtitles, Title: "Show", Details: desyncDetails}
}

func TestRS5_DesyncSearchFoundStands(t *testing.T) {
	t.Parallel()
	ag := newLadderAgent(t, &fakeAttempts{})
	obs, applied := ladderObs(foundSearch(), nil)
	res := concludeLadder(t, ag, desyncIncident(), obs, applied, nil)
	if res.SubtitleDesync || res.Outcome.Kind != agent.DiagnosisDeferredVerify || res.RequiresApproval {
		t.Fatalf("found search did not stand: desync %v outcome %+v", res.SubtitleDesync, res.Outcome)
	}
	if res.SubtitleSearch == nil || res.SubtitleSearch.Language != "en" {
		t.Errorf("SubtitleSearch = %+v", res.SubtitleSearch)
	}
}

func TestRS5_DesyncResyncedStands(t *testing.T) {
	t.Parallel()
	ag := newLadderAgent(t, &fakeAttempts{})
	obs, applied := ladderObs(missedSearch(), syncedResync())
	res := concludeLadder(t, ag, desyncIncident(), obs, applied, map[string]any{"verify_after_seconds": 0})
	if res.SubtitleDesync || strings.HasPrefix(res.PrimaryReason, "Subtitles reported out of sync") {
		t.Fatalf("synced resync did not stand: %+v", res)
	}
	if res.SubtitleResync == nil || !res.SubtitleResync.Synced {
		t.Errorf("SubtitleResync = %+v", res.SubtitleResync)
	}
}

func TestRS5_DesyncSubmittedResyncDefersVerify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		afterSecs int
		wantAfter int
	}{
		{"model omits verify_after_seconds", 0, 120},
		{"model sets verify_after_seconds", 180, 180},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag := newLadderAgent(t, &fakeAttempts{})
			obs, applied := ladderObs(missedSearch(), submittedResync())
			res := concludeLadder(t, ag, desyncIncident(), obs, applied,
				map[string]any{"verify_after_seconds": tc.afterSecs})
			if res.SubtitleDesync || res.RequiresApproval {
				t.Fatalf("submitted resync did not stand: %+v", res)
			}
			if res.Outcome.Kind != agent.DiagnosisDeferredVerify || res.VerifyAfterSeconds != tc.wantAfter {
				t.Fatalf("outcome=%+v verify_after=%d, want deferred %d",
					res.Outcome, res.VerifyAfterSeconds, tc.wantAfter)
			}
			if res.SubtitleResync == nil || !res.SubtitleResync.Submitted || res.SubtitleResync.Target != "ep:42" {
				t.Errorf("SubtitleResync = %+v", res.SubtitleResync)
			}
		})
	}
}

func TestRS5_FixNowWithoutRungEscalates(t *testing.T) {
	t.Parallel()
	otherEp := foundSearch()
	otherEp.Episode = 9
	french := syncedResync()
	french.Language = "fr"
	failed := syncedResync()
	failed.Synced = false
	for _, c := range []struct {
		name   string
		search *agent.BazarrSearchResult
		resync *agent.BazarrResyncResult
		extra  map[string]any
	}{
		{name: "no rung reply"},
		{name: "search not found only", search: missedSearch()},
		{name: "resync not synced", search: missedSearch(), resync: failed},
		{name: "found search for another episode", search: otherEp},
		{name: "synced resync in another language", search: missedSearch(), resync: french},
		{name: "forged resync in the conclusion", extra: map[string]any{
			"subtitle_resync": map[string]any{"synced": true, "language": "en", "title": "Show", "season": 1,
				"episode": 2},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ag := newLadderAgent(t, &fakeAttempts{})
			obs, applied := ladderObs(c.search, c.resync)
			res := concludeLadder(t, ag, desyncIncident(), obs, applied, c.extra)
			checkDesync(t, res, true)
			if c.extra != nil && res.SubtitleResync != nil {
				t.Errorf("forged SubtitleResync kept: %+v", res.SubtitleResync)
			}
			if !strings.HasPrefix(res.PrimaryReason, "Subtitles reported out of sync; not fixed by Bazarr. ") {
				t.Errorf("reason %q", res.PrimaryReason)
			}
		})
	}
}

func TestRS5_DesyncRungMustBeTheReportedEpisode(t *testing.T) {
	t.Parallel()
	season, reported, other := 1, 2, 5
	for _, c := range []struct {
		name      string
		itemID    string
		details   string
		media     *db.MediaInfo
		escalated bool
	}{
		{name: "report names the episode", details: "S01E02 " + desyncDetails},
		{name: "report names another episode", details: "S01E05 " + desyncDetails, escalated: true},
		{name: "report names another season", details: "S02E02 " + desyncDetails, escalated: true},
		{name: "series report names another episode", itemID: "s1", details: "1x05 " + desyncDetails, escalated: true},
		{name: "media is the episode", media: &db.MediaInfo{MediaType: "tv", Season: &season, Episode: &reported}},
		{name: "media is another episode", media: &db.MediaInfo{MediaType: "tv", Season: &season, Episode: &other},
			escalated: true},
		{name: "media is another season", media: &db.MediaInfo{MediaType: "tv", Season: &other}, escalated: true},
		{name: "the reported item outranks the text", itemID: "ep1", details: "S01E05 " + desyncDetails},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ag := newLadderAgent(t, &fakeAttempts{})
			inc := desyncIncident()
			inc.JellyfinItemID, inc.Media = c.itemID, c.media
			if c.details != "" {
				inc.Details = c.details
			}
			obs, applied := ladderObs(missedSearch(), syncedResync())
			res := concludeLadder(t, ag, inc, obs, applied, map[string]any{"verify_after_seconds": 0})
			if res.SubtitleItemID != "ep1" {
				t.Fatalf("SubtitleItemID = %q, want ep1", res.SubtitleItemID)
			}
			if res.SubtitleDesync != c.escalated {
				t.Fatalf("SubtitleDesync = %v, want %v", res.SubtitleDesync, c.escalated)
			}
		})
	}
}

func TestRS5_ReReportSkipsSearch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		ago       time.Duration
		incident  string
		params    map[string]any
		escalated bool
	}{
		{"another incident 3h ago", 3 * time.Hour, "older", nil, true},
		{"another incident, same target, other title", 3 * time.Hour, "older",
			map[string]any{"title": "the show (us)", "target": "ep:42", "language": "en"}, true},
		{"another incident, other target", 3 * time.Hour, "older",
			map[string]any{"title": "Show", "target": "ep:43", "language": "en"}, false},
		{"another incident 25h ago", 25 * time.Hour, "older", nil, false},
		{"this incident 3h ago", 3 * time.Hour, "inc", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			params := c.params
			if params == nil {
				params = map[string]any{"media_type": "tv", "title": "show", "season": float64(1),
					"episode": float64(2), "language": "english"}
			}
			hist := &fakeAttempts{list: []journal.Attempt{{
				IncidentID: c.incident, Tool: "bazarr_search_subtitles", At: time.Now().Add(-c.ago), Params: params,
			}}}
			ag := newLadderAgent(t, hist)
			obs, applied := ladderObs(foundSearch(), nil)
			res := concludeLadder(t, ag, desyncIncident(), obs, applied, nil)
			if res.SubtitleDesync != c.escalated {
				t.Fatalf("SubtitleDesync = %v, want %v", res.SubtitleDesync, c.escalated)
			}
		})
	}
}

func TestRS5_ModelEscalationStands(t *testing.T) {
	t.Parallel()
	ag := newLadderAgent(t, &fakeAttempts{})
	failed := syncedResync()
	failed.Synced = false
	obs, applied := ladderObs(missedSearch(), failed)
	res := concludeLadder(t, ag, desyncIncident(), obs, applied, map[string]any{
		"requires_approval": true, "escalate_action": "manual_investigation", "verify_after_seconds": 0,
	})
	checkDesync(t, res, true)
	if res.SubtitleSearch == nil || res.SubtitleResync == nil {
		t.Errorf("rung outcomes missing: search %+v resync %+v", res.SubtitleSearch, res.SubtitleResync)
	}
}

func TestRS5_ResyncVouchesItem(t *testing.T) {
	t.Parallel()
	ag := newLadderAgent(t, &fakeAttempts{})
	inc := &db.Incident{ID: "inc", What: agent.WhatSubtitles, Title: "Show", JellyfinItemID: "s1",
		Details: "no english subs"}
	obs := &agent.RunObservations{BazarrResync: submittedResync()}
	res := concludeLadder(t, ag, inc, obs, []string{"bazarr_resync_subtitle"}, nil)
	if res.SubtitleItemID != "ep1" {
		t.Errorf("SubtitleItemID = %q, want ep1", res.SubtitleItemID)
	}
}

func TestRS5_PromptLadder(t *testing.T) {
	t.Parallel()
	prompt := agent.SystemPromptForTest()
	_, rule, ok := strings.Cut(prompt, "  6. A desync report")
	if !ok {
		t.Fatal("no rule 6")
	}
	rule, _, _ = strings.Cut(rule, "\n  The autonomous actions")
	search := strings.Index(rule, "bazarr_search_subtitles")
	resync := strings.Index(rule, "bazarr_resync_subtitle")
	if search < 0 || resync < search {
		t.Errorf("rule 6 does not climb from the search to the resync: %q", rule)
	}
	for _, want := range []string{"both fail", "manual_investigation", "verify_item_id"} {
		if !strings.Contains(rule, want) {
			t.Errorf("rule 6 lacks %q", want)
		}
	}
	if strings.Contains(prompt, "take no action") {
		t.Error("prompt still tells the model to take no action on a desync report")
	}
}

func TestRS5_UnknownHistoryEscalates(t *testing.T) {
	t.Parallel()
	ag := newLadderAgent(t, nil)
	obs, applied := ladderObs(foundSearch(), nil)
	res := concludeLadder(t, ag, desyncIncident(), obs, applied, nil)
	checkDesync(t, res, true)
}
