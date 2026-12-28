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

func TestBuffering_SpeedOnlyFixSkipsVerifyResolved(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		diag string
	}{
		{
			name: "fix_now",
			diag: `{"root_cause":"slow debrid link (2.5 MB/s)","confidence":"high",` +
				`"primary_action":"refresh_decypharr_links","primary_reason":"refreshed slow link",` +
				`"requires_approval":false}`,
		},
		{
			name: "deferred_verify",
			diag: `{"root_cause":"slow debrid link (2.5 MB/s)","confidence":"high",` +
				`"primary_action":"refresh_decypharr_links","primary_reason":"refreshed slow link",` +
				`"requires_approval":false,"verify_after_seconds":120}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runSpeedOnlyBufferingCase(t, tc.diag)
		})
	}
}

func runSpeedOnlyBufferingCase(t *testing.T, diag string) {
	t.Helper()
	var playbackCalls, ddCalls atomic.Int32
	_, srv := newCallServer(t)
	jf := newSlowPlaybackJellyfin(t, &playbackCalls)
	ma := newSlowDDMediaAgent(t, &ddCalls)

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
	assertSpeedOnlyManualOutcome(t, exit.Finding)
	if got := playbackCalls.Load(); got != 1 {
		t.Errorf("PlaybackInfo calls = %d, want 1 (preFix only, no VerifyResolved)", got)
	}
	if got := ddCalls.Load(); got != 1 {
		t.Errorf("DDReadabilityTest calls = %d, want 1 (preFix only, no VerifyResolved)", got)
	}
}

func newSlowPlaybackJellyfin(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{ID: "s1", Path: "/mnt/decypharr/__all__/slow.mkv"}},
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

func newSlowDDMediaAgent(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dd-test" {
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(mediaagentapi.DDTestResult{
				BytesRead: 104_857_600,
				SpeedMBs:  2.5,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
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

func TestBuffering_DiscordWithoutUpfrontItemID_SpeedOnlySkipsVerify(t *testing.T) {
	t.Parallel()
	var playbackCalls, ddCalls atomic.Int32
	_, srv := newCallServer(t)
	jf := newSlowPlaybackJellyfin(t, &playbackCalls)
	ma := newSlowDDMediaAgent(t, &ddCalls)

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
	if got := playbackCalls.Load(); got != 2 {
		t.Errorf("PlaybackInfo calls = %d, want 2 (tool call + baseline before the fix, no VerifyResolved)", got)
	}
	if got := ddCalls.Load(); got != 2 {
		t.Errorf("DDReadabilityTest calls = %d, want 2 (tool call + baseline before the fix, no VerifyResolved)", got)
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
