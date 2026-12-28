package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

func TestSystemPrompt_BufferingSectionLeadsWithReadSpeed(t *testing.T) {
	t.Parallel()
	const playbackHeader = "--- Playback problems (what=cant_play, buffering, missing_media, subtitles) ---"
	for _, prompt := range []string{
		agent.SystemPromptForTest(),
		agent.SystemPromptForWhatTest(agent.WhatBuffering, nil),
	} {
		if !strings.Contains(prompt, playbackHeader) {
			t.Error("playback protocol does not cover what=buffering")
		}
		const header = "--- Buffering / low quality (what=buffering) ---"
		_, after, found := strings.Cut(prompt, header)
		if !found {
			t.Fatalf("system prompt has no %q section", header)
		}
		section, _, _ := strings.Cut(after, "\n---")
		wants := []string{
			"speed_mb_s",
			"dd_readability_test",
			"refresh_decypharr_links",
			"remove_and_search",
		}
		for _, want := range wants {
			if !strings.Contains(section, want) {
				t.Errorf("buffering section missing %q:\n%s", want, section)
			}
		}
	}
}

const (
	refreshSlowLinkNow = `{"root_cause":"slow debrid link","confidence":"high",` +
		`"primary_action":"refresh_decypharr_links","primary_reason":"refreshed slow link",` +
		`"requires_approval":false}`
	refreshSlowLinkDeferred = `{"root_cause":"slow debrid link","confidence":"high",` +
		`"primary_action":"refresh_decypharr_links","primary_reason":"refreshed slow link",` +
		`"requires_approval":false,"verify_after_seconds":120}`
)

type speedRun struct {
	agent         *agent.Agent
	inc           *db.Incident
	finding       *agent.DiagnosticResult
	playbackCalls atomic.Int32
	ddCalls       atomic.Int32
}

func runSlowLinkFix(t *testing.T, diag string, bitrate int, speeds ...float64) *speedRun {
	t.Helper()
	run := &speedRun{}
	_, srv := newCallServer(t)
	jf := newSlowPlaybackJellyfin(t, &run.playbackCalls, bitrate)
	ma := newSpeedMediaAgent(t, &run.ddCalls, speeds...)

	ag, database, inc := newRig(t, srv.URL, []string{
		toolCallResponse("refresh_decypharr_links", `{}`),
		toolCallResponse("complete_diagnosis", diag),
	}, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
		d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
	}})
	inc.What = agent.WhatBuffering
	inc.JellyfinItemID = "item-slow"

	exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	run.agent, run.inc, run.finding = ag, inc, exit.Finding
	return run
}

func TestBuffering_SpeedOnlyFixIsVerifiedByReadSpeed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		bitrate  int
		before   float64
		after    float64
		verified bool
	}{
		{name: "much faster and above playback need", before: 0.5, after: 40, verified: true},
		{name: "barely faster", before: 2.5, after: 3},
		{name: "faster but still below playback need", before: 0.5, after: 1.2},
		{name: "high bitrate item still too slow", bitrate: 40_000_000, before: 0.5, after: 5},
		{name: "high bitrate item fast enough", bitrate: 40_000_000, before: 0.5, after: 8, verified: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := runSlowLinkFix(t, refreshSlowLinkNow, tc.bitrate, tc.before, tc.after)
			if tc.verified {
				if run.finding.Outcome.Kind != agent.DiagnosisFixNow || run.finding.RequiresApproval {
					t.Errorf("finding = %+v, want verified DiagnosisFixNow", run.finding)
				}
			} else {
				assertSpeedOnlyManualOutcome(t, run.finding)
			}
			if got := run.ddCalls.Load(); got != 2 {
				t.Errorf("DDReadabilityTest calls = %d, want 2 (before and after the fix)", got)
			}
		})
	}
}

func TestBuffering_SpeedOnlyFixWithoutBaselineSpeedIsNotReprobed(t *testing.T) {
	t.Parallel()
	for _, diag := range []string{refreshSlowLinkNow, refreshSlowLinkDeferred} {
		run := runSlowLinkFix(t, diag, 0, 0, 40)
		assertSpeedOnlyManualOutcome(t, run.finding)
		if got := run.playbackCalls.Load(); got != 1 {
			t.Errorf("PlaybackInfo calls = %d, want 1", got)
		}
		if got := run.ddCalls.Load(); got != 1 {
			t.Errorf("DDReadabilityTest calls = %d, want 1", got)
		}
	}
}

func TestBuffering_DeferredVerifyKeepsTheReadSpeedFloor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		after float64
		want  bool
	}{
		{name: "faster", after: 40, want: true},
		{name: "unchanged", after: 0.5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := runSlowLinkFix(t, refreshSlowLinkDeferred, 0, 0.5, tc.after)
			if run.finding.Outcome.Kind != agent.DiagnosisDeferredVerify {
				t.Fatalf("outcome = %+v, want DiagnosisDeferredVerify", run.finding.Outcome)
			}
			if pre := run.finding.PreFix; pre == nil || pre.MinSpeedMBs <= pre.DDSpeedMBs {
				t.Fatalf("PreFix = %+v, want a read speed floor above the baseline", run.finding.PreFix)
			}
			got := run.agent.VerifyResolved(t.Context(), "item-slow", run.inc.Title, run.finding.PreFix)
			if got != tc.want {
				t.Errorf("VerifyResolved = %t, want %t", got, tc.want)
			}
		})
	}
}

const testSlowFileSize = 500 << 20

func newSlowPlaybackJellyfin(t *testing.T, calls *atomic.Int32, bitrate int) *httptest.Server {
	t.Helper()
	return newSlowPlaybackJellyfinSource(t, calls, client.MediaSource{
		ID:      "s1",
		Path:    "/mnt/decypharr/__all__/slow.mkv",
		Size:    testSlowFileSize,
		Bitrate: bitrate,
	})
}

func newSlowPlaybackJellyfinSource(t *testing.T, calls *atomic.Int32, src client.MediaSource) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{src},
			})
		case strings.HasSuffix(r.URL.Path, "/Episodes"):
			_ = json.NewEncoder(w).Encode(client.ItemsResponse{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newSpeedMediaAgent(t *testing.T, calls *atomic.Int32, speeds ...float64) *httptest.Server {
	t.Helper()
	return newSpeedMediaAgentOpts(t, calls, true, testSlowFileSize, speeds...)
}

func newSpeedMediaAgentOpts(
	t *testing.T, calls *atomic.Int32, honorOffset bool, fileSize int64, speeds ...float64,
) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dd-test" {
			var req mediaagentapi.DDTestRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := min(int(calls.Add(1)), len(speeds))
			res := mediaagentapi.DDTestResult{
				BytesRead: 104_857_600,
				SpeedMBs:  speeds[n-1],
				FileSize:  fileSize,
			}
			if honorOffset {
				res.OffsetBytes = req.OffsetBytes
			}
			_ = json.NewEncoder(w).Encode(res)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBuffering_SmallFileOrOldSidecarEscalatesInsteadOfCacheHit(t *testing.T) {
	t.Parallel()
	t.Run("file smaller than two read windows", func(t *testing.T) {
		t.Parallel()
		var playbackCalls, ddCalls atomic.Int32
		_, srv := newCallServer(t)
		jf := newSlowPlaybackJellyfinSource(t, &playbackCalls, client.MediaSource{
			ID:   "s1",
			Path: "/mnt/decypharr/__all__/short.mkv",
			Size: 150 << 20,
		})
		ma := newSpeedMediaAgentOpts(t, &ddCalls, true, 150<<20, 0.5, 40)
		ag, database, inc := newRig(t, srv.URL, []string{
			toolCallResponse("refresh_decypharr_links", `{}`),
			toolCallResponse("complete_diagnosis", refreshSlowLinkNow),
		}, rigOpts{disp: func(d *agent.Dispatcher) {
			d.Jellyfin = client.NewJellyfin(jf.URL, "k")
			d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
		}})
		inc.What = agent.WhatBuffering
		inc.JellyfinItemID = "item-short"

		exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
		if exit.State != agent.RunConcluded || exit.Finding == nil {
			t.Fatalf("exit %s: %v", exit.State, exit.Err)
		}
		assertSpeedOnlyManualOutcome(t, exit.Finding)
		if got := ddCalls.Load(); got != 1 {
			t.Errorf("DDReadabilityTest calls = %d, want 1 (should not re-read overlapping range)", got)
		}
	})
	t.Run("old sidecar ignoring offset_bytes", func(t *testing.T) {
		t.Parallel()
		var playbackCalls, ddCalls atomic.Int32
		_, srv := newCallServer(t)
		jf := newSlowPlaybackJellyfin(t, &playbackCalls, 0)
		ma := newSpeedMediaAgentOpts(t, &ddCalls, false, testSlowFileSize, 0.5, 40)
		ag, database, inc := newRig(t, srv.URL, []string{
			toolCallResponse("refresh_decypharr_links", `{}`),
			toolCallResponse("complete_diagnosis", refreshSlowLinkNow),
		}, rigOpts{disp: func(d *agent.Dispatcher) {
			d.Jellyfin = client.NewJellyfin(jf.URL, "k")
			d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
		}})
		inc.What = agent.WhatBuffering
		inc.JellyfinItemID = "item-old-agent"

		exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
		if exit.State != agent.RunConcluded || exit.Finding == nil {
			t.Fatalf("exit %s: %v", exit.State, exit.Err)
		}
		assertSpeedOnlyManualOutcome(t, exit.Finding)
	})
}

func TestBuffering_StreamBitrateAndHeightFloorUsedWhenAggregateBitrateMissing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		streams  []client.MediaStream
		after    float64
		verified bool
	}{
		{
			name: "video plus audio stream bitrate rejects 5 MB/s",
			streams: []client.MediaStream{
				{Type: "Video", BitRate: 40_000_000, Height: 2160},
				{Type: "Audio", BitRate: 1_500_000},
			},
			after:    5,
			verified: false,
		},
		{
			name: "video height 2160p rejects 3 MB/s",
			streams: []client.MediaStream{
				{Type: "Video", Height: 2160},
			},
			after:    3,
			verified: false,
		},
		{
			name: "video height 2160p accepts 8 MB/s",
			streams: []client.MediaStream{
				{Type: "Video", Height: 2160},
			},
			after:    8,
			verified: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var playbackCalls, ddCalls atomic.Int32
			_, srv := newCallServer(t)
			jf := newSlowPlaybackJellyfinSource(t, &playbackCalls, client.MediaSource{
				ID:           "s1",
				Path:         "/mnt/decypharr/__all__/movie.mkv",
				Size:         testSlowFileSize,
				MediaStreams: tc.streams,
			})
			ma := newSpeedMediaAgent(t, &ddCalls, 0.5, tc.after)
			ag, database, inc := newRig(t, srv.URL, []string{
				toolCallResponse("refresh_decypharr_links", `{}`),
				toolCallResponse("complete_diagnosis", refreshSlowLinkNow),
			}, rigOpts{disp: func(d *agent.Dispatcher) {
				d.Jellyfin = client.NewJellyfin(jf.URL, "k")
				d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
			}})
			inc.What = agent.WhatBuffering
			inc.JellyfinItemID = "item-stream-meta"

			exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
			if exit.State != agent.RunConcluded || exit.Finding == nil {
				t.Fatalf("exit %s: %v", exit.State, exit.Err)
			}
			if tc.verified {
				if exit.Finding.Outcome.Kind != agent.DiagnosisFixNow || exit.Finding.RequiresApproval {
					t.Errorf("finding = %+v, want verified DiagnosisFixNow", exit.Finding)
				}
			} else {
				assertSpeedOnlyManualOutcome(t, exit.Finding)
			}
		})
	}
}

func TestBuffering_UnappliedRefreshLinksCannotSpeedVerify(t *testing.T) {
	t.Parallel()
	var playbackCalls, ddCalls atomic.Int32
	_, srv := newCallServer(t)
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			playbackCalls.Add(1)
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{
					{ID: "s1", Path: "/mnt/decypharr/__all__/slow.mkv", Size: testSlowFileSize},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/Episodes"):
			_ = json.NewEncoder(w).Encode(client.ItemsResponse{})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Refresh"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)
	ma := newSpeedMediaAgent(t, &ddCalls, 0.5, 40)
	ag, database, inc := newRig(t, srv.URL, []string{
		toolCallResponse("jellyfin_refresh_item", `{"item_id":"item-no-refresh"}`),
		toolCallResponse("complete_diagnosis", refreshSlowLinkNow),
	}, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
		d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
	}})
	inc.What = agent.WhatBuffering
	inc.JellyfinItemID = "item-no-refresh"

	exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	assertSpeedOnlyManualOutcome(t, exit.Finding)
	if got := ddCalls.Load(); got != 1 {
		t.Errorf("DDReadabilityTest calls = %d, want 1", got)
	}
}

func assertSpeedOnlyManualOutcome(t *testing.T, f *agent.DiagnosticResult) {
	t.Helper()
	if f.Outcome.Kind != agent.DiagnosisManual {
		t.Errorf("outcome = %+v, want DiagnosisManual", f.Outcome)
	}
	if !f.RequiresApproval || f.EscalateAction != agent.EscalateManualInvestigation {
		t.Errorf("requires_approval=%v escalate=%q, want true / manual_investigation",
			f.RequiresApproval, f.EscalateAction)
	}
	if f.VerifyAfterSeconds != 0 {
		t.Errorf("VerifyAfterSeconds = %d, want 0", f.VerifyAfterSeconds)
	}
	if err := agent.CheckDiagnosis(f); err != nil {
		t.Errorf("CheckDiagnosis: %v", err)
	}
}

func TestBuffering_UnreadableFileStillRunsVerifyResolved(t *testing.T) {
	t.Parallel()
	var ddCalls atomic.Int32
	_, srv := newCallServer(t)
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{ID: "s1", Path: "/mnt/decypharr/__all__/eio.mkv"}},
			})
		case strings.HasSuffix(r.URL.Path, "/Episodes"):
			_ = json.NewEncoder(w).Encode(client.ItemsResponse{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	ma := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dd-test" {
			if ddCalls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(mediaagentapi.DDTestResult{
					BytesRead: 0,
					Error:     "input/output error",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(mediaagentapi.DDTestResult{
				BytesRead: 104_857_600,
				SpeedMBs:  40.0,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ma.Close)

	const fixCall = `{"root_cause":"EIO on debrid link","confidence":"high",` +
		`"primary_action":"refresh_decypharr_links","primary_reason":"refreshed dead link",` +
		`"requires_approval":false}`
	ag, database, inc := newRig(t, srv.URL, []string{
		toolCallResponse("refresh_decypharr_links", `{}`),
		toolCallResponse("complete_diagnosis", fixCall),
	}, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
		d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
	}})
	inc.What = agent.WhatBuffering
	inc.JellyfinItemID = "item-eio"

	exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	if exit.Finding.Outcome.Kind != agent.DiagnosisFixNow || exit.Finding.RequiresApproval {
		t.Errorf("finding = %+v, want verified DiagnosisFixNow", exit.Finding)
	}
	if got := ddCalls.Load(); got != 2 {
		t.Errorf("DDReadabilityTest calls = %d, want 2 (preFix + post-fix VerifyResolved)", got)
	}
}

func TestBuffering_DiscordWithoutUpfrontItemID_UnchangedSpeedNeedsPlayback(t *testing.T) {
	t.Parallel()
	var playbackCalls, ddCalls atomic.Int32
	_, srv := newCallServer(t)
	jf := newSlowPlaybackJellyfin(t, &playbackCalls, 0)
	ma := newSpeedMediaAgent(t, &ddCalls, 2.5)

	const diag = `{"root_cause":"slow debrid link (2.5 MB/s)","confidence":"high",` +
		`"primary_action":"refresh_decypharr_links","primary_reason":"refreshed slow link",` +
		`"requires_approval":false,"verify_item_id":"item-resolved"}`
	ag, database, inc := newRig(t, srv.URL, []string{
		toolCallResponse("jellyfin_playback_info", `{"item_id":"item-resolved"}`),
		toolCallResponse("dd_readability_test", `{"file_path":"/mnt/decypharr/__all__/slow.mkv"}`),
		toolCallResponse("refresh_decypharr_links", `{}`),
		toolCallResponse("complete_diagnosis", diag),
	}, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
		d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
	}})
	inc.What = agent.WhatBuffering
	inc.JellyfinItemID = ""

	exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	assertSpeedOnlyManualOutcome(t, exit.Finding)
	if got := playbackCalls.Load(); got != 3 {
		t.Errorf("PlaybackInfo calls = %d, want 3 (tool call, baseline, check after the fix)", got)
	}
	if got := ddCalls.Load(); got != 3 {
		t.Errorf("DDReadabilityTest calls = %d, want 3 (tool call, baseline, check after the fix)", got)
	}
}

func TestBuffering_DiscordWithoutUpfrontItemID_UnreadableStillVerifies(t *testing.T) {
	t.Parallel()
	var ddCalls atomic.Int32
	_, srv := newCallServer(t)
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{ID: "s1", Path: "/mnt/decypharr/__all__/eio.mkv"}},
			})
		case strings.HasSuffix(r.URL.Path, "/Episodes"):
			_ = json.NewEncoder(w).Encode(client.ItemsResponse{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	ma := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dd-test" {
			if ddCalls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(mediaagentapi.DDTestResult{
					BytesRead: 0,
					Error:     "input/output error",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(mediaagentapi.DDTestResult{
				BytesRead: 104_857_600,
				SpeedMBs:  40.0,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ma.Close)

	const fixCall = `{"root_cause":"EIO on debrid link","confidence":"high",` +
		`"primary_action":"refresh_decypharr_links","primary_reason":"refreshed dead link",` +
		`"requires_approval":false,"verify_item_id":"item-resolved"}`
	ag, database, inc := newRig(t, srv.URL, []string{
		toolCallResponse("dd_readability_test", `{"file_path":"/mnt/decypharr/__all__/eio.mkv"}`),
		toolCallResponse("refresh_decypharr_links", `{}`),
		toolCallResponse("complete_diagnosis", fixCall),
	}, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
		d.MediaAgent = client.NewMediaAgent(ma.URL, "k")
	}})
	inc.What = agent.WhatBuffering
	inc.JellyfinItemID = ""

	exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	if exit.Finding.Outcome.Kind != agent.DiagnosisFixNow || exit.Finding.RequiresApproval {
		t.Errorf("finding = %+v, want verified DiagnosisFixNow", exit.Finding)
	}
	if got := ddCalls.Load(); got != 2 {
		t.Errorf("DDReadabilityTest calls = %d, want 2 (tool read + post-fix VerifyResolved)", got)
	}
}
