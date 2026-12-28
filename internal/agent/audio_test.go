package agent_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/mediaagentapi"
	"github.com/minz1/mendarr/internal/operation"
)

const (
	currentHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cachedHash  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	freshHash   = "cccccccccccccccccccccccccccccccccccccccc"
)

type swapServer struct {
	noScore      bool
	searchFails  bool
	probeMissing bool
	extraOldGrab bool
}

func swapReleases() []map[string]any {
	lang := func(names ...string) []map[string]any {
		out := []map[string]any{}
		for i, n := range names {
			out = append(out, map[string]any{"id": i + 1, "name": n})
		}
		return out
	}
	return []map[string]any{
		{"title": "Boys.S01E01.JPN.Best", "indexer": "A", "size": 900, "customFormatScore": 500,
			"languages": lang("Japanese"), "infoHash": freshHash},
		{"title": "Boys.S01E01.Dual", "indexer": "B", "size": 800, "customFormatScore": 60,
			"languages": lang("Japanese", "English"), "infoHash": strings.ToUpper(cachedHash)},
		{"title": "Boys.S01E01.ENG.Rejected", "indexer": "B", "size": 700, "customFormatScore": 90,
			"languages": lang("English"), "rejections": []string{"a", "b", "c", "d"}},
		{"title": "Boys.S01.Current", "indexer": "A", "size": 100, "customFormatScore": 999,
			"fullSeason": true, "languages": lang("English")},
	}
}

func (s swapServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v3/series":
		writeJSON(w, []client.Series{{ID: 7, Title: "The Boys"}})
	case "/api/v3/movie":
		writeJSON(w, []client.Movie{{ID: 5, Title: "Arrival", HasFile: true, MovieFileID: 900}})
	case "/api/v3/episode":
		writeJSON(w, []client.Episode{
			{ID: 501, SeriesID: 7, SeasonNumber: 1, EpisodeNumber: 1, EpisodeFileID: 900, HasFile: true},
		})
	case "/api/v3/episodefile", "/api/v3/moviefile":
		file := map[string]any{"id": 900, "path": "/data/library/tv/Boys.S01E01.mkv", "size": 100}
		if !s.noScore {
			file["customFormatScore"] = 20
		}
		writeJSON(w, []map[string]any{file})
	case "/api/v3/history/series", "/api/v3/history/movie":
		grabs := []client.HistoryRecord{
			{ID: 2, EpisodeID: 501, SeriesID: 7, SourceTitle: "Boys.S01.Current", DownloadID: currentHash},
		}
		if s.extraOldGrab {
			grabs = append(grabs, client.HistoryRecord{
				ID: 1, EpisodeID: 501, SeriesID: 7, SourceTitle: "Boys.S01E01.Dual", DownloadID: cachedHash,
			})
		}
		writeJSON(w, grabs)
	case "/api/v3/release":
		if s.searchFails {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		writeJSON(w, swapReleases())
	case "/probe":
		if s.probeMissing {
			writeJSON(w, mediaagentapi.ProbeResult{NotFound: true})
			return
		}
		writeJSON(w, mediaagentapi.ProbeResult{Streams: []mediaagentapi.ProbeStream{
			{Index: 0, CodecType: "video", CodecName: "hevc"},
			{Index: 1, CodecType: "audio", CodecName: "aac", Language: "jpn", Default: true},
			{Index: 2, CodecType: "subtitle", CodecName: "ass", Language: "eng"},
		}})
	case "/dd-test":
		writeJSON(w, mediaagentapi.DDTestResult{BytesRead: 100})
	default:
		if strings.Contains(r.URL.RawQuery, cachedHash) {
			writeJSON(w, map[string]any{"total": 1, "torrents": []map[string]any{{"info_hash": cachedHash}}})
			return
		}
		writeJSON(w, map[string]any{})
	}
}

func swapAgent(t *testing.T, s swapServer) *agent.Agent {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	ag, _, _ := newRig(t, srv.URL, nil, rigOpts{})
	return ag
}

func swapDiagnosis() *agent.DiagnosticResult {
	return &agent.DiagnosticResult{
		EscalateAction: agent.EscalateRemoveAndSearch,
		EscalateParams: map[string]any{
			"media_type": "tv", "title": "The Boys", "scope": "episode", "season": 1, "episode": 1,
			"reason": "wrong_content", "language": "en",
		},
	}
}

func audioPlan(t *testing.T, ag *agent.Agent, d *agent.DiagnosticResult) *agent.AudioSwapPlan {
	t.Helper()
	got, err := ag.PlanEscalation(t.Context(), d, agent.WhatAudio)
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := got.(*agent.AudioSwapPlan)
	if !ok {
		t.Fatalf("plan is %T, want an audio swap plan", got)
	}
	return plan
}

func TestAudioPlan_ComparesCurrentWithCandidates(t *testing.T) {
	t.Parallel()
	ag := swapAgent(t, swapServer{})
	plan := audioPlan(t, ag, swapDiagnosis())
	cur := plan.Comparison.Current
	if cur.Filename != "Boys.S01E01.mkv" || cur.Size != 100 || cur.CustomFormatScore == nil ||
		*cur.CustomFormatScore != 20 || len(cur.Audio) != 1 || cur.Audio[0].Language != "jpn" ||
		len(cur.Subtitles) != 1 || cur.SubtitleCount != 1 || cur.Problem != "" {
		t.Errorf("current = %+v", cur)
	}
	want := []struct {
		title  string
		delta  int
		cached string
		wanted bool
	}{
		{"Boys.S01E01.Dual", 40, "yes", true},
		{"Boys.S01E01.ENG.Rejected", 70, "unknown", true},
		{"Boys.S01E01.JPN.Best", 480, "no", false},
		{"Boys.S01.Current", 979, "no", true},
	}
	if len(plan.Comparison.Candidates) != len(want) || plan.Comparison.TotalCandidates != len(want) {
		t.Fatalf("candidates = %+v", plan.Comparison.Candidates)
	}
	for i, w := range want {
		c := plan.Comparison.Candidates[i]
		if c.Title != w.title || c.ScoreDelta == nil || *c.ScoreDelta != w.delta || c.Cached != w.cached ||
			c.HasWantedLanguage == nil || *c.HasWantedLanguage != w.wanted || c.CurrentRelease != (i == 3) {
			t.Errorf("candidate %d = %+v, want %+v", i, c, w)
		}
	}
	if got := len(plan.Comparison.Candidates[1].Rejections); got != 3 {
		t.Errorf("%d rejections listed, want 3", got)
	}
	if got := strings.Join(plan.Comparison.Candidates[0].Languages, ","); got != "Japanese,English" {
		t.Errorf("languages = %q", got)
	}

	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var stored client.ReplacePlan
	if err = json.Unmarshal(raw, &stored); err != nil || stored.EpisodeID != 501 || len(stored.Files) != 1 {
		t.Fatalf("stored plan = %+v, %v", stored, err)
	}
	subject := operation.Subject{Kind: operation.SubjectIncident, ID: "inc"}
	if _, err = ag.OperationFor(subject, swapDiagnosis(), raw); err != nil {
		t.Fatalf("the approved plan builds no operation: %v", err)
	}
}

func TestAudioPlan_StandsWithoutTheComparison(t *testing.T) {
	t.Parallel()
	bare := swapAgent(t, swapServer{noScore: true, searchFails: true, probeMissing: true})
	plan := audioPlan(t, bare, swapDiagnosis())
	cmp := plan.Comparison
	if len(plan.Files) != 1 || !strings.Contains(cmp.Problem, "release search failed") ||
		!strings.Contains(cmp.Current.Problem, "tracks unknown") || cmp.Current.CustomFormatScore != nil {
		t.Errorf("plan = %+v current = %+v", cmp, cmp.Current)
	}
	series := swapDiagnosis()
	series.EscalateParams["scope"] = "series"
	if p := audioPlan(t, swapAgent(t, swapServer{}), series); p.Comparison.Problem == "" {
		t.Error("a whole-series comparison reported no problem")
	}
	plain, err := swapAgent(t, swapServer{}).PlanEscalation(t.Context(), swapDiagnosis(), agent.WhatCantPlay)
	if _, ok := plain.(*client.ReplacePlan); err != nil || !ok {
		t.Errorf("cant_play plan = %T, %v; want the plain replace plan", plain, err)
	}
}

func TestCompareReleases_ScopesAndMovies(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(swapServer{noScore: true})
	t.Cleanup(srv.Close)
	d := fullDispatcher(srv.URL)
	for name, tc := range map[string]struct {
		args      map[string]any
		wantCount int
	}{
		"episode": {map[string]any{"media_type": "tv", "title": "The Boys", "season": 1, "episode": 1}, 4},
		"season":  {map[string]any{"media_type": "tv", "title": "The Boys", "season": 1}, 1},
		"movie":   {map[string]any{"media_type": "movie", "title": "Arrival"}, 4},
	} {
		res, err := d.Call(t.Context(), "compare_releases", tc.args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, ok := res.(*agent.ReleaseComparison)
		if !ok || len(got.Candidates) != tc.wantCount || got.Current.Filename == "" {
			t.Fatalf("%s: result %+v", name, res)
		}
		if c := got.Candidates[0]; c.ScoreDelta != nil || c.HasWantedLanguage != nil {
			t.Errorf("%s: candidate %+v claims a delta or language it cannot know", name, c)
		}
	}
	args := map[string]any{"media_type": "tv", "title": "The Boys"}
	if _, err := d.Call(t.Context(), "compare_releases", args); err == nil {
		t.Error("a whole-series comparison was accepted")
	}
}

func TestAudioPlan_SkipBlocklistNoteAndLatestGrabOnly(t *testing.T) {
	t.Parallel()
	ag := swapAgent(t, swapServer{extraOldGrab: true})
	diag := swapDiagnosis()
	diag.EscalateParams["blocklist"] = false
	plan := audioPlan(t, ag, diag)
	if !strings.Contains(plan.Note, "without blocklisting") {
		t.Errorf("note = %q, want non-blocklisting wording", plan.Note)
	}
	for _, c := range plan.Comparison.Candidates {
		if c.Title == "Boys.S01E01.Dual" && c.CurrentRelease {
			t.Errorf("historical grab %q was marked CurrentRelease", c.Title)
		}
	}
}
