package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/journal"
	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

const (
	syncedRow = `{"action":5,"subtitles_path":"/tv/Show.S01E02.en.srt",` +
		`"description":"English subtitles synchronization ended with an offset of 2.31 seconds and a framerate scale factor of 1."}`
	enSrt   = `{"code2":"en","path":"/tv/Show.S01E02.en.srt","file_size":100}`
	enHISrt = `{"code2":"en","path":"/tv/Show.S01E02.en.hi.srt","hi":true,"file_size":100}`
)

type resyncFake struct {
	mu        sync.Mutex
	events    []string
	patches   []url.Values
	history   int
	subs      string
	patchCode int
	fileCode  int
	files     string
	epFileID  int
	movies    string
	hist      func(read int) (int, string)
}

func (f *resyncFake) log(e string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *resyncFake) patchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.patches)
}

func (f *resyncFake) eventList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *resyncFake) bazarr(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPatch && r.URL.Path == "/api/subtitles":
		f.patches = append(f.patches, r.URL.Query())
		f.events = append(f.events, "patch")
		w.WriteHeader(f.patchCode)
	case r.URL.Path == "/api/episodes" || r.URL.Path == "/api/movies":
		_, _ = w.Write([]byte(subsBody(f.subs)))
	case r.URL.Path == "/api/episodes/history" || r.URL.Path == "/api/movies/history":
		f.history++
		status, body := f.hist(f.history)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	default:
		http.NotFound(w, r)
	}
}

func (f *resyncFake) arr(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/v3/series":
		_, _ = w.Write([]byte(`[{"id":1,"title":"Show"}]`))
	case "/api/v3/episode":
		_, _ = w.Write([]byte(`[{"id":42,"seriesId":1,"seasonNumber":1,"episodeNumber":2,"episodeFileId":` +
			strconv.Itoa(f.epFileID) + `}]`))
	case "/api/v3/episodefile", "/api/v3/moviefile":
		w.WriteHeader(f.fileCode)
		_, _ = w.Write([]byte(f.files))
	case "/api/v3/movie":
		_, _ = w.Write([]byte(f.movies))
	default:
		http.NotFound(w, r)
	}
}

func historyBody(rows ...string) string { return `{"data":[` + strings.Join(rows, ",") + `]}` }

func historyGrowsAt(n int) func(int) (int, string) {
	return func(read int) (int, string) {
		if read >= n {
			return http.StatusOK, historyBody(syncedRow)
		}
		return http.StatusOK, historyBody()
	}
}

func newResyncFake() *resyncFake {
	return &resyncFake{
		subs: enSrt, patchCode: http.StatusNoContent, fileCode: http.StatusOK,
		files: `[{"id":7,"seriesId":1,"size":1000}]`, epFileID: 7,
		movies: `[{"id":9,"title":"Film"}]`, hist: historyGrowsAt(2),
	}
}

type fakeAttempts struct{ list []journal.Attempt }

func (f *fakeAttempts) AttemptsSince(_ context.Context, tool string, since time.Time) ([]journal.Attempt, error) {
	var out []journal.Attempt
	for _, a := range f.list {
		if a.Tool == tool && !a.At.Before(since) {
			out = append(out, a)
		}
	}
	return out, nil
}

type holdGate struct {
	f     *resyncFake
	holds []int
}

func (g *holdGate) Claim(context.Context) error { return nil }
func (g *holdGate) Act(context.Context, string, map[string]any) (agent.Verdict, error) {
	g.f.log("act")
	return agent.GateAllowed, nil
}
func (g *holdGate) Gen() int64 { return 1 }
func (g *holdGate) HoldStale(minutes int) {
	g.holds = append(g.holds, minutes)
	g.f.log("hold")
}
func (g *holdGate) ActionLogged(context.Context)       {}
func (g *holdGate) Live(context.Context) agent.Verdict { return agent.GateAllowed }
func (g *holdGate) Calls() []agent.CallRecord          { return nil }
func (g *holdGate) Record(agent.CallRecord)            {}

func newResyncDisp(t *testing.T, f *resyncFake, attempts agent.AttemptHistory) *agent.Dispatcher {
	t.Helper()
	bz := httptest.NewServer(http.HandlerFunc(f.bazarr))
	t.Cleanup(bz.Close)
	arr := httptest.NewServer(http.HandlerFunc(f.arr))
	t.Cleanup(arr.Close)
	return &agent.Dispatcher{
		Sonarr: client.NewArr(arr.URL, "k"), Radarr: client.NewArr(arr.URL, "k"),
		Bazarr: client.NewBazarr(bz.URL, "k"), BazarrWaits: &agent.BazarrWaits{},
		Attempts: attempts, ResyncMaxBytes: 20 << 30,
	}
}

func resyncArgs() map[string]any {
	return map[string]any{"media_type": "tv", "title": "Show", "season": 1, "episode": 2, "language": "en"}
}

func runResync(
	ctx context.Context, t *testing.T, disp *agent.Dispatcher, g agent.Gate, what string, args map[string]any,
	total time.Duration,
) (*agent.BazarrResyncResult, error) {
	t.Helper()
	out, err := disp.CallScopedPolledForTest(ctx, what, g, 5*time.Millisecond, total, "bazarr_resync_subtitle", args)
	if err != nil {
		return nil, err
	}
	res, ok := out.(*agent.BazarrResyncResult)
	if !ok {
		t.Fatalf("result type %T", out)
	}
	return res, nil
}

func TestRS4_SubmitsAsyncWithoutBlocking(t *testing.T) {
	t.Parallel()
	f := newResyncFake()
	f.hist = func(int) (int, string) { return http.StatusOK, historyBody(syncedRow) }
	g := &holdGate{f: f}
	disp := newResyncDisp(t, f, &fakeAttempts{})
	res, err := runResync(t.Context(), t, disp, g, agent.WhatSubtitles, resyncArgs(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Submitted || res.Status != "started" || res.Synced || res.Language != "en" ||
		res.Path != "/tv/Show.S01E02.en.srt" || res.Target != "ep:42" || res.Baseline != 1 ||
		res.SeriesID != 1 || res.EpisodeID != 42 {
		t.Fatalf("res %+v", res)
	}
	if res.Title != "Show" || res.Season != 1 || res.Episode != 2 || res.Movie {
		t.Errorf("target %+v", res)
	}
	if f.history != 1 {
		t.Errorf("history reads = %d, want 1 (baseline only)", f.history)
	}
	if ev := f.eventList(); !slices.Equal(ev, []string{"act", "patch"}) {
		t.Errorf("events %v, want act then patch (no hold)", ev)
	}
	q := f.patches[0]
	if q.Get("action") != "sync" || q.Get("path") != "/tv/Show.S01E02.en.srt" || q.Get("type") != "episode" ||
		q.Get("id") != "42" || q.Get("hi") != "false" {
		t.Errorf("patch %v", q)
	}
}

func TestRS4_PicksNonHI(t *testing.T) {
	t.Parallel()
	f := newResyncFake()
	f.subs = enHISrt + "," + enSrt
	disp := newResyncDisp(t, f, &fakeAttempts{})
	res, err := runResync(t.Context(), t, disp, &holdGate{f: f}, agent.WhatSubtitles, resyncArgs(), 2*time.Second)
	if err != nil || !res.Submitted || res.Path != "/tv/Show.S01E02.en.srt" || f.patches[0].Get("hi") != "false" {
		t.Fatalf("res %+v err %v", res, err)
	}
}

func checkRefusal(t *testing.T, name, what, lang string, setup func(*resyncFake, *agent.Dispatcher)) {
	t.Helper()
	f := newResyncFake()
	g := &holdGate{f: f}
	disp := newResyncDisp(t, f, &fakeAttempts{})
	args := resyncArgs()
	if name == "two movie files" {
		args = map[string]any{"media_type": "movie", "title": "Film", "language": "en"}
	}
	if lang != "" {
		args["language"] = lang
	}
	scope := agent.WhatSubtitles
	if what != "" {
		scope = what
	}
	if setup != nil {
		setup(f, disp)
	}
	_, err := runResync(t.Context(), t, disp, g, scope, args, 50*time.Millisecond)
	if err == nil {
		t.Fatal("not refused")
	}
	if lang == "zz" && !errors.Is(err, agent.ErrUnknownLanguage) {
		t.Errorf("err = %v, want ErrUnknownLanguage", err)
	}
	if f.patchCount() != 0 || len(g.holds) != 0 {
		t.Errorf("patches %d holds %v", f.patchCount(), g.holds)
	}
	if (lang == "zz" || what != "") && f.history != 0 {
		t.Errorf("bazarr history read before the refusal")
	}
}

func TestRS4_Refusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		what  string
		lang  string
		setup func(*resyncFake, *agent.Dispatcher)
	}{
		{name: "unknown language", lang: "zz"},
		{name: "playback scope", what: "cant_play"},
		{name: "embedded only", setup: func(f *resyncFake, _ *agent.Dispatcher) { f.subs = `{"code2":"en","path":null}` }},
		{name: "forced only", setup: func(f *resyncFake, _ *agent.Dispatcher) {
			f.subs = `{"code2":"en","path":"/tv/Show.S01E02.en.forced.srt","forced":true}`
		}},
		{name: "sub only", setup: func(f *resyncFake, _ *agent.Dispatcher) {
			f.subs = `{"code2":"en","path":"/tv/Show.S01E02.en.sub"}`
		}},
		{name: "two non-HI", setup: func(f *resyncFake, _ *agent.Dispatcher) {
			f.subs = enSrt + `,{"code2":"en","path":"/tv/Show.S01E02.en.ass"}`
		}},
		{name: "other language only", setup: func(f *resyncFake, _ *agent.Dispatcher) {
			f.subs = `{"code2":"fr","path":"/tv/Show.S01E02.fr.srt"}`
		}},
		{name: "over the cap", setup: func(_ *resyncFake, d *agent.Dispatcher) { d.ResyncMaxBytes = 999 }},
		{name: "two movie files", setup: func(f *resyncFake, _ *agent.Dispatcher) {
			f.files = `[{"id":1,"movieId":9,"size":10},{"id":2,"movieId":9,"size":10}]`
		}},
		{name: "attempts nil", setup: func(_ *resyncFake, d *agent.Dispatcher) { d.Attempts = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkRefusal(t, tc.name, tc.what, tc.lang, tc.setup)
		})
	}
}

func TestRS4_UnknownSizeRefused(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(*resyncFake){
		"file lookup 500": func(f *resyncFake) { f.fileCode = http.StatusInternalServerError },
		"no episode file": func(f *resyncFake) { f.epFileID = 0 },
		"file id missing": func(f *resyncFake) { f.files = `[{"id":8,"seriesId":1,"size":1000}]` },
		"size zero":       func(f *resyncFake) { f.files = `[{"id":7,"seriesId":1,"size":0}]` },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newResyncFake()
			setup(f)
			disp := newResyncDisp(t, f, &fakeAttempts{})
			if _, err := runResync(t.Context(), t, disp, &holdGate{f: f}, agent.WhatSubtitles, resyncArgs(),
				50*time.Millisecond); err == nil || f.patchCount() != 0 {
				t.Fatalf("err %v patches %d", err, f.patchCount())
			}
		})
	}
}

func TestRS4_GuardCountsEveryAttempt(t *testing.T) {
	t.Parallel()
	path := "/tv/Show.S01E02.en.srt"
	for _, tc := range []struct {
		name string
		at   time.Duration
		path string
		sent bool
	}{
		{"same path 3h ago", 3 * time.Hour, path, false},
		{"other path", 3 * time.Hour, "/tv/Other.en.srt", true},
		{"same path 25h ago", 25 * time.Hour, path, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newResyncFake()
			hist := &fakeAttempts{list: []journal.Attempt{{
				Tool: "bazarr_resync_subtitle", Params: map[string]any{"path": tc.path}, At: time.Now().Add(-tc.at),
			}}}
			disp := newResyncDisp(t, f, hist)
			_, err := runResync(t.Context(), t, disp, &holdGate{f: f}, agent.WhatSubtitles, resyncArgs(), 2*time.Second)
			if sent := f.patchCount() == 1; sent != tc.sent || (err == nil) != tc.sent {
				t.Fatalf("sent %v err %v, want sent %v", sent, err, tc.sent)
			}
		})
	}
}

func TestRS4_PatchError(t *testing.T) {
	t.Parallel()
	f := newResyncFake()
	f.patchCode = http.StatusInternalServerError
	disp := newResyncDisp(t, f, &fakeAttempts{})
	_, err := runResync(t.Context(), t, disp, &holdGate{f: f}, agent.WhatSubtitles, resyncArgs(), 2*time.Second)
	if err == nil || f.history != 1 {
		t.Fatalf("err %v history reads %d, want the baseline read only", err, f.history)
	}
}

func TestRS4_Movie(t *testing.T) {
	t.Parallel()
	f := newResyncFake()
	f.files = `[{"id":1,"movieId":9,"size":10}]`
	f.subs = `{"code2":"en","path":"/tv/Show.S01E02.en.srt"}`
	disp := newResyncDisp(t, f, &fakeAttempts{})
	args := map[string]any{"media_type": "movie", "title": "Film", "language": "en"}
	res, err := runResync(t.Context(), t, disp, &holdGate{f: f}, agent.WhatSubtitles, args, 2*time.Second)
	if err != nil || !res.Submitted || !res.Movie || res.Title != "Film" ||
		res.Target != "movie:9" || res.MovieID != 9 {
		t.Fatalf("res %+v err %v", res, err)
	}
	if q := f.patches[0]; q.Get("type") != "movie" || q.Get("id") != "9" {
		t.Errorf("patch %v", q)
	}
}

func newVerifyResyncAgent(
	t *testing.T, histStatus int, histRows []string, srt string,
) (*agent.Agent, *atomic.Value, *atomic.Int32) {
	t.Helper()
	var histPath atomic.Value
	bz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		histPath.Store(r.URL.Path)
		w.WriteHeader(histStatus)
		_, _ = w.Write([]byte(historyBody(histRows...)))
	}))
	t.Cleanup(bz.Close)
	var jfHits atomic.Int32
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			jfHits.Add(1)
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{MediaSources: []client.MediaSource{{
				ID: "src1", Size: 1 << 30, MediaStreams: []client.MediaStream{
					{Index: 5, Type: "Subtitle", Language: "eng", IsExternal: true},
				},
			}}})
		default:
			_, _ = w.Write([]byte(srt))
		}
	}))
	t.Cleanup(jf.Close)
	disp := &agent.Dispatcher{
		Bazarr:   client.NewBazarr(bz.URL, "k"),
		Jellyfin: client.NewJellyfin(jf.URL, "k"),
	}
	return agent.New(nil, "", disp, nil, nil, slog.New(slog.DiscardHandler)), &histPath, &jfHits
}

func TestRS4_VerifyResync(t *testing.T) {
	t.Parallel()
	const noOffsetRow = `{"action":5,"subtitles_path":"/tv/Show.S01E02.en.srt","description":"Synchronized"}`
	for _, tc := range []struct {
		name        string
		histStatus  int
		histRows    []string
		baseline    int
		srt         string
		movie       bool
		wantStatus  agent.ResyncProbe
		wantSynced  bool
		wantOffset  string
		wantSummary string
		wantJF      bool
	}{
		{
			name:        "history advanced and subtitle extracts with offset",
			histStatus:  http.StatusOK,
			histRows:    []string{syncedRow},
			baseline:    0,
			srt:         srtBody(4),
			wantStatus:  agent.ResyncFixed,
			wantSynced:  true,
			wantOffset:  "+2.3 s",
			wantSummary: "Resynced en subtitles to the audio (offset +2.3 s)",
			wantJF:      true,
		},
		{
			name:        "history advanced without offset in description",
			histStatus:  http.StatusOK,
			histRows:    []string{noOffsetRow},
			baseline:    0,
			srt:         srtBody(4),
			wantStatus:  agent.ResyncFixed,
			wantSynced:  true,
			wantSummary: "Resynced en subtitles to the audio",
			wantJF:      true,
		},
		{
			name:        "old row does not count",
			histStatus:  http.StatusOK,
			histRows:    []string{syncedRow},
			baseline:    1,
			srt:         srtBody(4),
			wantStatus:  agent.ResyncNotYet,
			wantSummary: "Bazarr did not report a finished sync of Show.S01E02.en.srt before verification timed out",
			wantJF:      false,
		},
		{
			name:       "history advanced but subtitle extraction fails",
			histStatus: http.StatusOK,
			histRows:   []string{syncedRow},
			baseline:   0,
			srt:        srtBody(1),
			wantStatus: agent.ResyncNotYet,
			wantOffset: "+2.3 s",
			wantSummary: "Subtitle resync finished in Bazarr for Show.S01E02.en.srt, " +
				"but subtitle extraction verification failed",
			wantJF: true,
		},
		{
			name:        "history read error returns unknown",
			histStatus:  http.StatusInternalServerError,
			baseline:    0,
			srt:         srtBody(4),
			wantStatus:  agent.ResyncUnknown,
			wantSummary: "Could not read Bazarr sync state for Show.S01E02.en.srt",
			wantJF:      false,
		},
		{
			name:        "movie history advanced and subtitle extracts",
			histStatus:  http.StatusOK,
			histRows:    []string{syncedRow},
			baseline:    0,
			srt:         srtBody(4),
			movie:       true,
			wantStatus:  agent.ResyncFixed,
			wantSynced:  true,
			wantOffset:  "+2.3 s",
			wantSummary: "Resynced en subtitles to the audio (offset +2.3 s)",
			wantJF:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag, histPath, jfHits := newVerifyResyncAgent(t, tc.histStatus, tc.histRows, tc.srt)
			target := client.BazarrTarget{SeriesID: 1, EpisodeID: 42}
			wantPath := "/api/episodes/history"
			if tc.movie {
				target = client.BazarrTarget{Movie: true, MovieID: 9}
				wantPath = "/api/movies/history"
			}
			got := ag.VerifyResync(t.Context(), agent.ResyncCheck{
				Target:   target,
				Path:     "/tv/Show.S01E02.en.srt",
				Baseline: tc.baseline,
				ItemID:   "ep1",
				Language: "en",
			})
			if got.Status != tc.wantStatus || got.Synced != tc.wantSynced ||
				got.Offset != tc.wantOffset || got.Summary != tc.wantSummary {
				t.Fatalf("VerifyResync = %+v, want status=%q synced=%v offset=%q summary=%q",
					got, tc.wantStatus, tc.wantSynced, tc.wantOffset, tc.wantSummary)
			}
			if p, _ := histPath.Load().(string); p != wantPath {
				t.Errorf("history path = %q, want %q", p, wantPath)
			}
			if (jfHits.Load() > 0) != tc.wantJF {
				t.Errorf("jf hits = %d, wantJF = %v", jfHits.Load(), tc.wantJF)
			}
		})
	}
}

func TestRS4_RunTracksTypedSubtitleObservations(t *testing.T) {
	t.Parallel()
	const failProbeCall = 2
	f := newResyncFake()
	f.hist = func(int) (int, string) { return http.StatusOK, historyBody() }
	bz := httptest.NewServer(http.HandlerFunc(f.bazarr))
	t.Cleanup(bz.Close)
	arr := httptest.NewServer(http.HandlerFunc(f.arr))
	t.Cleanup(arr.Close)

	var probeCalls atomic.Int32
	ma := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/probe-streams" {
			if probeCalls.Add(1) == failProbeCall {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(mediaagentapi.ProbeResult{
				Streams: []mediaagentapi.ProbeStream{
					{Index: 0, CodecType: "video", CodecName: "h264"},
					{Index: 1, CodecType: "subtitle", CodecName: "subrip", Language: "eng"},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ma.Close)

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case r.URL.Path == "/Items":
			it := client.ItemInfo{ID: "ep1", Type: "Episode", SeriesID: "s1", SeriesName: "Show", Season: 1, Episode: 2}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []client.ItemInfo{it}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{MediaSources: []client.MediaSource{{
				ID: "src1", Path: "/data/library/Show/S01E02.mkv", Size: 1 << 30,
				MediaStreams: []client.MediaStream{
					{Index: 0, Type: "Video"},
					{Index: 1, Type: "Subtitle", Language: "eng"},
				},
			}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	const resyncCallArgs = `{"media_type":"tv","title":"Show","season":1,"episode":2,"language":"en"}`
	ag, database := newRunTestAgent(t, &scriptedLLM{responses: []string{
		toolCallResponse("stream_alignment", `{"item_id":"ep1","language":"en"}`),
		toolCallResponse("stream_alignment", `{"item_id":"ep2","language":"en"}`),
		toolCallResponse("bazarr_resync_subtitle", resyncCallArgs),
		toolCallResponse("complete_diagnosis", `{"root_cause":"subs out of sync","confidence":"high",`+
			`"primary_action":"bazarr_resync_subtitle","primary_reason":"submitted resync",`+
			`"requires_approval":false,"verify_subtitle_language":"en","verify_item_id":"ep1"}`),
	}}, func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
		d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
		d.Sonarr = client.NewArr(arr.URL, "k")
		d.Radarr = client.NewArr(arr.URL, "k")
		d.Bazarr = client.NewBazarr(bz.URL, "k")
		d.BazarrWaits = &agent.BazarrWaits{}
		d.Attempts = &fakeAttempts{}
		d.ResyncMaxBytes = 20 << 30
	})
	inc := seedRunIncident(t, database)
	inc.What = agent.WhatSubtitles
	inc.Title = "Show"
	inc.Details = "the subs are out of sync by 2s"
	inc.JellyfinItemID = ""
	res, _, err := runOnce(t.Context(), t, ag, inc)
	if err != nil || res == nil {
		t.Fatalf("runOnce: %v %v", res, err)
	}
	if res.SubtitleDesync || res.SubtitleItemID != "ep1" {
		t.Fatalf("desync=%v item=%q res=%+v", res.SubtitleDesync, res.SubtitleItemID, res)
	}
	if res.Outcome.Kind != agent.DiagnosisDeferredVerify || res.VerifyAfterSeconds <= 0 {
		t.Fatalf("outcome = %+v verify_after = %d, want deferred verify", res.Outcome, res.VerifyAfterSeconds)
	}
	if res.SubtitleResync == nil || !res.SubtitleResync.Submitted || res.SubtitleResync.Target != "ep:42" {
		t.Fatalf("SubtitleResync = %+v", res.SubtitleResync)
	}
}

func TestRS4_SeededRetryPreservesObservations(t *testing.T) {
	t.Parallel()
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case r.URL.Path == "/Items":
			it := client.ItemInfo{ID: "ep1", Type: "Episode", SeriesID: "s1", SeriesName: "Show", Season: 1, Episode: 2}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []client.ItemInfo{it}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	resyncBody, _ := json.Marshal(agent.BazarrResyncResult{
		Submitted: true, Status: "started",
		Summary:  "Started en subtitle resync for Show.S01E02.en.srt; verification will check completion",
		Language: "en", Path: "/tv/Show.S01E02.en.srt", Target: "ep:42", Baseline: 1,
		SeriesID: 1, EpisodeID: 42, Title: "Show", Season: 1, Episode: 2,
	})
	alignBody, _ := json.Marshal(desyncAlignment())
	const resyncCallArgs = `{"media_type":"tv","title":"Show","season":1,"episode":2,"language":"en"}`
	seed := []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: "sys"},
		{Role: openai.ChatMessageRoleUser, Content: "inc"},
		{Role: openai.ChatMessageRoleAssistant, ToolCalls: []openai.ToolCall{
			{ID: "a1", Type: openai.ToolTypeFunction, Function: openai.FunctionCall{
				Name: "stream_alignment", Arguments: `{"item_id":"ep1","language":"en"}`,
			}},
			{ID: "r1", Type: openai.ToolTypeFunction, Function: openai.FunctionCall{
				Name: "bazarr_resync_subtitle", Arguments: resyncCallArgs,
			}},
		}},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "a1", Content: string(alignBody)},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "r1", Content: string(resyncBody)},
		{Role: openai.ChatMessageRoleUser, Content: "Control review suggests re-evaluating."},
	}

	ag, database := newRunTestAgent(t, &scriptedLLM{responses: []string{
		toolCallResponse("complete_diagnosis", `{"root_cause":"subs out of sync","confidence":"high",`+
			`"primary_action":"bazarr_resync_subtitle","primary_reason":"submitted resync on attempt 1",`+
			`"requires_approval":false,"verify_subtitle_language":"en","verify_item_id":"ep1"}`),
	}}, func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
		d.Attempts = &fakeAttempts{}
	})
	inc := seedRunIncident(t, database)
	inc.What = agent.WhatSubtitles
	inc.Title = "Show"
	inc.Details = "the subs are out of sync by 2s"
	inc.JellyfinItemID = ""
	gate := &callsGate{calls: agent.FixCalls("bazarr_resync_subtitle")}
	exit := ag.Run(t.Context(), inc, seed, gate)
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s err %v", exit.State, exit.Err)
	}
	res := exit.Finding
	if res.SubtitleDesync || res.RequiresApproval {
		t.Fatalf("seeded retry escalated: %+v", res)
	}
	if res.SubtitleItemID != "ep1" || res.Outcome.Kind != agent.DiagnosisDeferredVerify || res.VerifyAfterSeconds <= 0 {
		t.Fatalf("item=%q outcome=%+v after=%d", res.SubtitleItemID, res.Outcome, res.VerifyAfterSeconds)
	}
	if res.SubtitleResync == nil || !res.SubtitleResync.Submitted || res.SubtitleResync.Target != "ep:42" {
		t.Fatalf("SubtitleResync = %+v", res.SubtitleResync)
	}
}

func TestRS4_Registry(t *testing.T) {
	t.Parallel()
	spec, ok := agent.SpecByNameForTest("bazarr_resync_subtitle")
	if !ok || spec.Risk != agent.RiskWrite || agent.DisruptiveForTest(spec) {
		t.Fatalf("spec %v risk %v disruptive %v", ok, spec.Risk, agent.DisruptiveForTest(spec))
	}
	if tier, _ := agent.LiveTierOf("bazarr_resync_subtitle"); tier != agent.LiveTierWrite {
		t.Errorf("tier %q", tier)
	}
	search, _ := agent.SpecByNameForTest("bazarr_search_subtitles")
	for _, d := range []*agent.Dispatcher{
		{Bazarr: client.NewBazarr("http://b", "k")},
		{Sonarr: client.NewArr("http://s", "k")},
		{Bazarr: client.NewBazarr("http://b", "k"), Sonarr: client.NewArr("http://s", "k")},
	} {
		gotReason, gotMet := spec.Needs(d)
		wantReason, wantMet := search.Needs(d)
		if gotReason != wantReason || gotMet != wantMet {
			t.Errorf("needs = %q %v, want the search's %q %v", gotReason, gotMet, wantReason, wantMet)
		}
	}
}
