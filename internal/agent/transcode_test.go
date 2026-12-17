package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/agent"
	"github.com/minz1/mediafixer/internal/client"
)

func TestDiagnosis_ManualInvestigationWithoutRequiresApprovalSkipsVerify(t *testing.T) {
	t.Parallel()
	var playbackCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			playbackCalls.Add(1)
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{ID: "s1", Path: "/mnt/decypharr/knightfall.mkv"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	const knightfallCall = `{
		"root_cause": "Server-side transcoding overhead and hardware capability limitations",
		"escalate_action": "manual_investigation",
		"primary_action": "manual_investigation",
		"confidence": "high",
		"primary_reason": "Needs owner review"
	}`

	ag, database := newRunTestAgent(t, &scriptedLLM{
		responses: []string{toolCallResponse("complete_diagnosis", knightfallCall)},
	}, func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(srv.URL, "k")
	})
	inc := seedRunIncident(t, database)
	inc.JellyfinItemID = "item-knightfall"

	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	recordAttempt(t, database, g, exit)
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	f := exit.Finding
	if f.Outcome.Kind != agent.DiagnosisManual {
		t.Fatalf("outcome = %+v, want DiagnosisManual", f.Outcome)
	}
	if f.Outcome.Reason != "Needs owner review" || f.PrimaryReason != "Needs owner review" {
		t.Errorf("reason = %q / %q, want model reason without prefix", f.Outcome.Reason, f.PrimaryReason)
	}
	if strings.Contains(f.PrimaryReason, "autonomous fix applied") {
		t.Errorf("unexpected failed-fix prefix in PrimaryReason: %q", f.PrimaryReason)
	}
	if !f.RequiresApproval {
		t.Errorf("RequiresApproval = false, want true for manual outcome")
	}
	if err := agent.CheckDiagnosis(f); err != nil {
		t.Errorf("CheckDiagnosis: %v", err)
	}
	if got := playbackCalls.Load(); got != 1 {
		t.Errorf("PlaybackInfo calls = %d, want 1 (only preFix capture, no post-fix VerifyResolved)", got)
	}
}

func TestDiagnosis_AppliedFixWithRequiresApprovalFalseRunsVerify(t *testing.T) {
	t.Parallel()
	var verifyCalls atomic.Int32
	_, srv := newCallServer(t)
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			verifyCalls.Add(1)
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{ID: "s1", Path: "/mnt/decypharr/file.mkv"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	const fixCall = `{"root_cause":"stale link","confidence":"high","primary_action":"refresh_decypharr_links",` +
		`"primary_reason":"refreshed broken link","requires_approval":false}`
	ag, database, inc := newRig(t, srv.URL, []string{
		toolCallResponse("refresh_decypharr_links", `{}`),
		toolCallResponse("complete_diagnosis", fixCall),
	}, rigOpts{disp: func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jf.URL, "k")
	}})
	inc.JellyfinItemID = "item-1"

	exit := runGated(context.Background(), t, ag, database, inc, newRecGate(database, inc))
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	if got := verifyCalls.Load(); got < 2 {
		t.Errorf("PlaybackInfo calls = %d, want >= 2 (preFix + post-fix VerifyResolved)", got)
	}
	if !strings.HasPrefix(exit.Finding.PrimaryReason, "autonomous fix applied but playback verification failed;") {
		t.Errorf("PrimaryReason = %q, want verification failure after real applied fix", exit.Finding.PrimaryReason)
	}
}

func knightfallLokiFixture(t0 time.Time) *contextLoki {
	match := fakeLine{
		unit: "jellyfin.service",
		at:   t0,
		msg: `[INF] Jellyfin.Api.Helpers.MediaInfoHelper: User policy for Elian. ` +
			`EnablePlaybackRemuxing: True EnableVideoPlaybackTranscoding: True ` +
			`RemoteClientBitrateLimit: 20000000 RemoteIP: "127.0.0.1" IsInLocalNetwork: True ` +
			`Batman Knightfall Part 1`,
	}
	stream := []fakeLine{
		match,
		{
			unit: "jellyfin.service",
			at:   t0.Add(time.Second),
			msg: `[INF] MediaBrowser.MediaEncoding.Transcoding.TranscodeManager: ` +
				`/usr/lib/jellyfin-ffmpeg/ffmpeg -hwaccel vaapi ` +
				`-i file:"/mnt/decypharr/__all__/Batman.Knightfall.Part.1.2160p.DV.mkv" ` +
				`-c:v h264_qsv -b:v 89144535 -c:a aac /var/cache/jellyfin/transcodes/abc.m3u8`,
		},
		{
			unit: "jellyfin.service",
			at:   t0.Add(2 * time.Second),
			msg:  `frame= 1200 fps=60 q=18.0 size=N/A time=00:00:50.00 bitrate=N/A speed=2.5x`,
		},
		{
			unit: "jellyfin.service",
			at:   t0.Add(3 * time.Second),
			msg:  `frame= 2400 fps=92 q=18.0 size=N/A time=00:01:40.00 bitrate=N/A speed=3.8x`,
		},
		{
			unit: "jellyfin.service",
			at:   t0.Add(20 * time.Second),
			msg: `[INF] MediaBrowser.MediaEncoding.Transcoding.TranscodeManager: ` +
				`Stopping ffmpeg process with q for seek restart`,
		},
	}
	return &contextLoki{matches: []fakeLine{match}, stream: stream}
}

func TestLokiQuery_ExtractsTranscodeSummaryFromKnightfallFixture(t *testing.T) {
	t.Parallel()
	t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Millisecond)
	out := runLokiContext(t, knightfallLokiFixture(t0), t0, map[string]any{
		"filter":        "Batman Knightfall",
		"context_after": float64(20),
	})
	if out.Transcode == nil {
		t.Fatal("Transcode summary is nil, want parsed transcode metadata")
	}
	tr := out.Transcode
	if !slices.Equal(tr.RemoteIPs, []string{"127.0.0.1"}) {
		t.Errorf("RemoteIPs = %v, want [127.0.0.1]", tr.RemoteIPs)
	}
	if tr.IsInLocalNetwork == nil || !*tr.IsInLocalNetwork {
		t.Errorf("IsInLocalNetwork = %v, want true", tr.IsInLocalNetwork)
	}
	if tr.TargetBitrateBps != 89144535 || tr.TargetBitrateMbps != 89.1 {
		t.Errorf("TargetBitrate = %d bps (%.1f Mbps), want 89144535 (89.1)", tr.TargetBitrateBps, tr.TargetBitrateMbps)
	}
	if tr.RemoteLimitBps != 20000000 || tr.RemoteLimitMbps != 20.0 {
		t.Errorf("RemoteLimit = %d bps (%.1f Mbps), want 20000000 (20.0)", tr.RemoteLimitBps, tr.RemoteLimitMbps)
	}
	if !tr.RemoteLimitBypassed || !strings.Contains(tr.Finding, "IsInLocalNetwork=true") {
		t.Errorf("RemoteLimitBypassed=%v Finding=%q, want bypassed finding", tr.RemoteLimitBypassed, tr.Finding)
	}
	if tr.SpeedMinX != 2.5 || tr.SpeedMaxX != 3.8 {
		t.Errorf("Speed = %.1fx..%.1fx, want 2.5x..3.8x", tr.SpeedMinX, tr.SpeedMaxX)
	}
}

func TestLokiQuery_NonTranscodeLinesHaveNilTranscodeSummary(t *testing.T) {
	t.Parallel()
	t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Millisecond)
	f := &contextLoki{
		matches: []fakeLine{{unit: "jellyfin.service", at: t0, msg: "[INF] Library scan completed"}},
	}
	out := runLokiContext(t, f, t0, map[string]any{"filter": "Library"})
	if out.Transcode != nil {
		t.Errorf("Transcode = %+v, want nil for non-transcode logs", out.Transcode)
	}
}

func TestKnightfallFixture_PromptAndPlaybackInfoAndManualDiagnosis(t *testing.T) {
	t.Parallel()
	prompt := agent.SystemPromptForTest()
	for _, want := range []string{
		"transcode.speed_min_x",
		"target_bitrate_mbps",
		"IsInLocalNetwork",
		"127.0.0.1",
		"RemoteClientBitrateLimit",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("systemPrompt missing %q", want)
		}
	}

	cantPlayPrompt := agent.SystemPromptForWhatTest(agent.WhatCantPlay, nil)
	for _, want := range []string{
		"remote_limit_bypassed",
		"IsInLocalNetwork",
		"RemoteClientBitrateLimit",
		"PRIMARY conclusion",
	} {
		if !strings.Contains(cantPlayPrompt, want) {
			t.Errorf("cant_play systemPrompt missing %q", want)
		}
	}

	t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Millisecond)
	lokiClient := knightfallLokiFixture(t0).serve(t)

	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{
					ID:      "knightfall-src",
					Path:    "/mnt/decypharr/__all__/Batman.Knightfall.Part.1.2160p.DV.mkv",
					Bitrate: 89144535,
					MediaStreams: []client.MediaStream{
						{
							Type: "Video", Codec: "hevc", Width: 3840, Height: 2160,
							BitRate: 85000000, VideoRange: "HDR", VideoRangeType: "DOVI",
						},
						{Type: "Audio", Codec: "dts", BitRate: 4144535},
					},
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jfSrv.Close)

	const expectedDiagnosis = `{
		"root_cause": "Jellyfin treated the remote Chrome client as local (RemoteIP 127.0.0.1, IsInLocalNetwork: True) ` +
		`and sent an uncapped 89.1 Mbps H.264 transcode instead of applying the 20 Mbps RemoteClientBitrateLimit; ` +
		`QSV transcoding kept up at 2.5x-3.8x so hardware is not the bottleneck.",
		"confidence": "high",
		"primary_action": "manual_investigation",
		"primary_reason": "Configure Jellyfin KnownProxies and LocalNetworkSubnets so remote clients behind the ` +
		`reverse proxy receive the 20 Mbps remote bitrate limit.",
		"escalate_action": "manual_investigation"
	}`

	const lokiArgs = `{"units":"{unit=\"jellyfin.service\"}","filter":"Batman Knightfall","context_after":20}`
	ag, database := newRunTestAgent(t, &scriptedLLM{
		responses: []string{
			toolCallResponse("jellyfin_playback_info", `{"item_id":"item-knightfall"}`),
			toolCallResponse("loki_query", lokiArgs),
			toolCallResponse("complete_diagnosis", expectedDiagnosis),
		},
	}, func(d *agent.Dispatcher) {
		d.Jellyfin = client.NewJellyfin(jfSrv.URL, "k")
		d.Loki = lokiClient
	})
	inc := seedRunIncident(t, database)
	inc.What = "buffering"
	inc.Title = "Batman Knightfall Part 1"
	inc.JellyfinItemID = "item-knightfall"
	inc.CreatedAt = t0

	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	recordAttempt(t, database, g, exit)
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	f := exit.Finding
	if f.Outcome.Kind != agent.DiagnosisManual {
		t.Fatalf("outcome = %+v, want DiagnosisManual", f.Outcome)
	}
	if strings.Contains(f.PrimaryReason, "autonomous fix applied") {
		t.Errorf("unexpected failed-fix prefix: %q", f.PrimaryReason)
	}
	if !strings.Contains(f.RootCause, "89.1 Mbps") || !strings.Contains(f.RootCause, "IsInLocalNetwork") {
		t.Errorf("RootCause = %q, want bitrate + local-network misdetection", f.RootCause)
	}

	replies := toolReplies(exit.Conversation)
	if len(replies) < 2 {
		t.Fatalf("expected playback_info and loki_query replies, got %d", len(replies))
	}
	if !strings.Contains(replies[0], `"Bitrate":89144535`) || !strings.Contains(replies[0], `"VideoRangeType":"DOVI"`) {
		t.Errorf("playback_info reply missing bitrate/DV fields: %s", replies[0])
	}
	if !strings.Contains(replies[1], `"target_bitrate_mbps":89.1`) ||
		!strings.Contains(replies[1], `"is_in_local_network":true`) ||
		!strings.Contains(replies[1], `"speed_max_x":3.8`) {
		t.Errorf("loki_query reply missing transcode summary: %s", replies[1])
	}
}
