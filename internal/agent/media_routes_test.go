package agent_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

func offeredTools(what string) []string {
	var out []string
	for _, d := range agent.ToolDefsForWhatTest(what, nil) {
		out = append(out, d.Function.Name)
	}
	return out
}

func TestRoute_TitledOtherGetsPlaybackTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		inc   db.Incident
		media bool
	}{
		{"titled", db.Incident{What: agent.WhatOther, Title: "The Boys S01E02"}, true},
		{"item only", db.Incident{What: agent.WhatOther, JellyfinItemID: "ep1"}, true},
		{"blank title", db.Incident{What: agent.WhatOther, Title: "  "}, false},
		{"login with a title", db.Incident{What: agent.WhatLoginFailed, Title: "The Boys"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			route := agent.RouteForTest(&tc.inc)
			tools, prompt := offeredTools(route), agent.SystemPromptForWhatTest(route, nil)
			for _, tool := range []string{"jellyfin_search", "arr_media_status", "dd_readability_test"} {
				if slices.Contains(tools, tool) != tc.media {
					t.Errorf("%s offered = %v, want %v", tool, !tc.media, tc.media)
				}
			}
			if !slices.Contains(tools, "restart_jellyfin") {
				t.Error("restart_jellyfin is not offered")
			}
			if got := strings.Contains(prompt, "--- Playback problems"); got != tc.media {
				t.Errorf("playback prompt = %v, want %v", got, tc.media)
			}
		})
	}
}

func TestPrompt_SubtitleHangOnlyWithItsTools(t *testing.T) {
	t.Parallel()
	const section = "--- Subtitle extraction hangs"
	if !strings.Contains(agent.SystemPromptForWhatTest(agent.WhatCantPlay, nil), section) {
		t.Error("cant_play prompt has no subtitle hang section")
	}
	noArr := &agent.Dispatcher{MediaAgent: client.NewMediaAgent("http://ma", "k")}
	for what, d := range map[string]*agent.Dispatcher{agent.WhatCantPlay: noArr, agent.WhatMissingMedia: nil} {
		if strings.Contains(agent.SystemPromptForWhatTest(what, d), section) {
			t.Errorf("%s prompt has the subtitle hang section", what)
		}
	}
}

func TestInfraVerification_Decision(t *testing.T) {
	t.Parallel()
	both := []string{"decypharr", "jellyfin"}
	for _, tc := range []struct {
		name  string
		inc   db.Incident
		res   agent.DiagnosticResult
		want  []string
		infra bool
	}{
		{"login", db.Incident{What: agent.WhatLoginFailed, Title: "x"}, agent.DiagnosticResult{}, nil, true},
		{
			"login after a decypharr restart",
			db.Incident{What: agent.WhatLoginFailed},
			agent.DiagnosticResult{RestartedServices: []string{"decypharr"}}, both, true,
		},
		{"untitled other", db.Incident{What: agent.WhatOther}, agent.DiagnosticResult{}, nil, true},
		{
			"titled other, restart, no item",
			db.Incident{What: agent.WhatOther, Title: "Jellyfin is down"},
			agent.DiagnosticResult{RestartedServices: []string{"jellyfin"}}, []string{"jellyfin"}, true,
		},
		{
			"titled other, restart, item resolved",
			db.Incident{What: agent.WhatOther, Title: "Arrival"},
			agent.DiagnosticResult{RestartedServices: []string{"jellyfin"}, VerifyItemID: "m1"},
			[]string{"jellyfin"}, false,
		},
		{
			"titled other, no restart",
			db.Incident{What: agent.WhatOther, Title: "Arrival"}, agent.DiagnosticResult{}, nil, false,
		},
		{
			"playback with a restart",
			db.Incident{What: agent.WhatCantPlay, Title: "Arrival"},
			agent.DiagnosticResult{RestartedServices: []string{"jellyfin"}}, nil, false,
		},
	} {
		got, infra := agent.InfraVerification(&tc.inc, &tc.res)
		if infra != tc.infra || !slices.Equal(got, tc.want) {
			t.Errorf("%s: services %v infra %v, want %v %v", tc.name, got, infra, tc.want, tc.infra)
		}
	}
}

func TestVerifyInfra_ProbesTheServices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		ping     int
		services []string
		want     bool
	}{
		{"healthy jellyfin", 0, []string{"jellyfin"}, true},
		{"jellyfin down", http.StatusServiceUnavailable, []string{"jellyfin"}, false},
		{"decypharr only ignores jellyfin", http.StatusServiceUnavailable, []string{"decypharr"}, true},
		{"nothing named probes everything", http.StatusServiceUnavailable, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, srv := newCallServer(t)
			s.pingStatus = tc.ping
			ag, _, _ := newRig(t, srv.URL, nil, rigOpts{})
			if got := ag.VerifyInfra(t.Context(), tc.services); got != tc.want {
				t.Errorf("VerifyInfra(%v) = %v, want %v", tc.services, got, tc.want)
			}
		})
	}
	ag, _, _ := newRig(t, "http://127.0.0.1:1", nil, rigOpts{disp: func(d *agent.Dispatcher) {
		*d = agent.Dispatcher{}
	}})
	if ag.VerifyInfra(t.Context(), nil) || ag.VerifyInfra(t.Context(), []string{"jellyfin"}) {
		t.Error("an unconfigured service verified")
	}
}

func TestRun_LoginFailedRestartVerifiesServiceHealth(t *testing.T) {
	t.Parallel()
	for name, down := range map[string]bool{"healthy": false, "down again": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, srv := newCallServer(t)
			if down {
				var pings atomic.Int32
				s.onPing = func() {
					if pings.Add(1) > 1 {
						panic(http.ErrAbortHandler)
					}
				}
			}
			ag, database, inc := newRig(t, srv.URL, []string{
				toolCallResponse("restart_jellyfin", `{}`),
				toolCallResponse("complete_diagnosis", `{"root_cause":"Jellyfin hung","confidence":"high",`+
					`"primary_action":"restart_jellyfin","primary_reason":"restarted","requires_approval":false,`+
					`"restarted_services":["made up"]}`),
			}, rigOpts{})
			inc.What, inc.JellyfinItemID, inc.Title = agent.WhatLoginFailed, "", ""
			exit := runGated(t.Context(), t, ag, database, inc, newRecGate(database, inc))
			if exit.Finding == nil {
				t.Fatalf("exit %s: %v", exit.State, exit.Err)
			}
			want := agent.DiagnosisFixNow
			if down {
				want = agent.DiagnosisManual
			}
			kind, services := exit.Finding.Outcome.Kind, exit.Finding.RestartedServices
			if kind != want || !slices.Equal(services, []string{"jellyfin"}) {
				t.Errorf("outcome %s services %v, want %s", kind, services, want)
			}
		})
	}
}

type itemServer struct {
	fixed   atomic.Bool
	flips   bool
	streams []client.MediaStream
	after   []client.MediaStream
}

func (s *itemServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/Users":
		writeJSON(w, []map[string]string{{"Id": "admin-1"}})
	case strings.HasSuffix(r.URL.Path, "/Refresh"):
		s.fixed.Store(s.flips)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
		streams := s.streams
		if s.fixed.Load() && s.after != nil {
			streams = s.after
		}
		if streams == nil && !s.fixed.Load() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeJSON(w, client.PlaybackInfoResult{MediaSources: []client.MediaSource{
			{ID: "s1", Path: "/data/library/tv/show.mkv", MediaStreams: streams},
		}})
	case strings.HasSuffix(r.URL.Path, "/Episodes"):
		w.WriteHeader(http.StatusNotFound)
	case r.URL.Path == "/Items" && r.URL.Query().Get("ids") != "gone":
		writeJSON(w, map[string]any{"Items": []client.ItemInfo{
			{ID: r.URL.Query().Get("ids"), Type: "Episode", SeriesID: "series-1"},
		}})
	case r.URL.Path == "/dd-test":
		writeJSON(w, mediaagentapi.DDTestResult{BytesRead: 104_857_600, SpeedMBs: 40})
	default:
		writeJSON(w, map[string]any{})
	}
}

func runItemFix(t *testing.T, s *itemServer, what, item string, responses ...string) *agent.DiagnosticResult {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	_, other := newCallServer(t)
	ag, database, inc := newRig(t, other.URL, responses, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(srv.URL, "k")
		d.MediaAgent = client.NewMediaAgent(srv.URL, "k")
	}})
	ag.SetReadinessForTest(1, 1)
	inc.What, inc.JellyfinItemID, inc.Title = what, item, "Unlisted show"
	exit := runGated(t.Context(), t, ag, database, inc, newRecGate(database, inc))
	if exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	return exit.Finding
}

const (
	probeEp1   = `{"item_id":"ep1"}`
	refreshEp1 = `{"root_cause":"stale item","confidence":"high","primary_action":"jellyfin_refresh_item",` +
		`"primary_reason":"refreshed","requires_approval":false}`
)

func refreshRun() []string {
	return []string{
		toolCallResponse("jellyfin_playback_info", probeEp1),
		toolCallResponse("jellyfin_refresh_item", probeEp1),
		toolCallResponse("complete_diagnosis", refreshEp1),
	}
}

func TestBaseline_CapturedBeforeTheFirstChange(t *testing.T) {
	t.Parallel()
	for _, item := range []string{"", "ep1"} {
		fixed := runItemFix(t, &itemServer{flips: true}, agent.WhatCantPlay, item, refreshRun()...)
		if fixed.Outcome.Kind != agent.DiagnosisFixNow {
			t.Errorf("item %q: a stale item that plays again = %+v, want fix_now", item, fixed.Outcome)
		}
		if pre := fixed.PreFix; pre == nil || pre.ItemID != "ep1" || pre.Unprobed || pre.ProbeFailed {
			t.Errorf("item %q: baseline = %+v, want a probe of ep1", item, fixed.PreFix)
		}
		if item == "" && fixed.VerifyItemID != "ep1" {
			t.Errorf("verify item = %q, want the resolved ep1", fixed.VerifyItemID)
		}
	}
	healthy := []client.MediaStream{{Type: "Audio", Language: "eng"}}
	same := runItemFix(t, &itemServer{streams: healthy}, agent.WhatCantPlay, "", refreshRun()...)
	if same.Outcome.Kind != agent.DiagnosisManual {
		t.Errorf("an item that never changed = %+v, want manual", same.Outcome)
	}
}

func TestBaseline_UnseenItemIsNotAFix(t *testing.T) {
	t.Parallel()
	healthy := []client.MediaStream{{Type: "Audio", Language: "eng"}}
	diagnosis := strings.Replace(refreshEp1, `"requires`, `"verify_item_id":"ep1","requires`, 1)
	got := runItemFix(t, &itemServer{streams: healthy}, agent.WhatCantPlay, "",
		toolCallResponse("refresh_decypharr_links", `{}`),
		toolCallResponse("complete_diagnosis", diagnosis))
	if got.Outcome.Kind != agent.DiagnosisManual || got.PreFix == nil || !got.PreFix.Unprobed {
		t.Errorf("outcome %+v baseline %+v, want manual without a probe", got.Outcome, got.PreFix)
	}
}

func TestAudio_RefreshVerifiesOnNewTracks(t *testing.T) {
	t.Parallel()
	jpn := []client.MediaStream{{Type: "Audio", Language: "jpn"}}
	both := append(slices.Clone(jpn), client.MediaStream{Type: "Audio", Language: "eng"})
	for _, item := range []string{"", "ep1"} {
		server := &itemServer{flips: true, streams: jpn, after: both}
		got := runItemFix(t, server, agent.WhatAudio, item, refreshRun()...)
		if got.Outcome.Kind != agent.DiagnosisFixNow {
			t.Errorf("item %q: a refresh that adds the track = %+v, want fix_now", item, got.Outcome)
		}
		got = runItemFix(t, &itemServer{flips: true, streams: jpn}, agent.WhatAudio, item, refreshRun()...)
		if got.Outcome.Kind != agent.DiagnosisManual {
			t.Errorf("item %q: a refresh that changes nothing = %+v, want manual", item, got.Outcome)
		}
	}
}

func TestAudio_OnlyRefreshesRunAutonomously(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"arr_search_missing", "restart_jellyfin", "sonarr_rescan"} {
		s, srv := newCallServer(t)
		ag, database, inc := newRig(t, srv.URL, script(tool, searchEpisode7), rigOpts{})
		inc.What = agent.WhatAudio
		g := newRecGate(database, inc)
		exit := ag.Run(t.Context(), inc, nil, g)
		if got := g.acted(); len(got) != 0 {
			t.Errorf("%s: Act ran %v on an audio report", tool, got)
		}
		if replies := toolReplies(exit.Conversation); !strings.Contains(replies[0], "not run: an audio report") {
			t.Errorf("%s: reply %q", tool, replies[0])
		}
		for _, ev := range s.log() {
			if strings.HasPrefix(ev, "POST /restart") || ev == "POST /api/v3/command" {
				t.Errorf("%s: side effect %q", tool, ev)
			}
		}
	}
}

func TestRefreshItem_ReportsPlayback(t *testing.T) {
	t.Parallel()
	call := func(s *itemServer, args map[string]any) (map[string]any, error) {
		srv := httptest.NewServer(s)
		defer srv.Close()
		d := &agent.Dispatcher{Jellyfin: client.NewJellyfin(srv.URL, "k")}
		res, err := d.CallPolledForTest(t.Context(), 1, 1, "jellyfin_refresh_item", args)
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(res)
		var out map[string]any
		return out, json.Unmarshal(b, &out)
	}
	for _, ready := range []bool{true, false} {
		res, err := call(&itemServer{flips: ready}, map[string]any{"item_id": "ep1"})
		if err != nil {
			t.Fatal(err)
		}
		if res["playback_ready"] != ready || res["series_id"] != "series-1" || res["item_type"] != "Episode" {
			t.Errorf("ready %v: result %v", ready, res)
		}
	}
	for _, id := range []string{"gone", " "} {
		if _, err := call(&itemServer{}, map[string]any{"item_id": id}); err == nil {
			t.Errorf("item %q was refreshed", id)
		}
	}
}

func TestVerifyResolved_ItemWithoutItsOwnBaseline(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(&itemServer{streams: []client.MediaStream{{Type: "Audio", Language: "eng"}}})
	t.Cleanup(srv.Close)
	arr, arrSrv := newCallServer(t)
	arr.episodeHasFile = true
	ag, _, _ := newRig(t, arrSrv.URL, nil, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(srv.URL, "k")
		d.MediaAgent = client.NewMediaAgent(srv.URL, "k")
	}})
	arrMissing := agent.FixSignature{
		Unprobed: true, ArrTitle: "Rick and Morty", ArrChecked: true, ArrPerEpisode: true, ArrSeason: 9, ArrEpisode: 7,
	}
	arrPresent := arrMissing
	arrPresent.ArrHasFile = true
	for _, tc := range []struct {
		name string
		pre  agent.FixSignature
		want bool
	}{
		{"nothing was probed", agent.FixSignature{Unprobed: true}, false},
		{"arr had no file and has one now", arrMissing, true},
		{"arr had the file all along", arrPresent, false},
		{
			"the file read before failed and reads now",
			agent.FixSignature{Unprobed: true, Path: "/mnt/decypharr/__all__/r/e07.mkv", DDError: "unreadable"}, true,
		},
		{"another item was broken and plays now", agent.FixSignature{ItemID: "ep0"}, true},
		{
			"another item was already fine",
			agent.FixSignature{ItemID: "ep0", SourceCount: 1, Path: "/data/library/tv/show.mkv", DDBytesRead: 1}, false,
		},
		{"another item could not be probed", agent.FixSignature{ItemID: "ep0", ProbeFailed: true}, false},
		{"a signature stored by an older version", agent.FixSignature{}, true},
	} {
		if got := ag.VerifyResolved(t.Context(), "ep1", "Unlisted show", &tc.pre); got != tc.want {
			t.Errorf("%s: verified = %v, want %v", tc.name, got, tc.want)
		}
	}
}
