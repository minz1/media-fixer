package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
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

func TestRerunLokiQuery_AppendsReportHistoryAndRejectsWrongTranscodeLoad(t *testing.T) {
	t.Parallel()
	reportAt := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)

	lokiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startNS, _ := strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
		startT := time.Unix(0, startNS).UTC()
		if startT.After(reportAt.Add(time.Hour)) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"resultType": "streams", "result": []any{}},
			})
			return
		}
		values := [][]string{
			{strconv.FormatInt(reportAt.UnixNano(), 10),
				`User policy for "alex". EnablePlaybackRemuxing: True RemoteClientBitrateLimit: 20000000`},
			{strconv.FormatInt(reportAt.Add(time.Second).UnixNano(), 10),
				`RemoteIP: 127.0.0.1 IsInLocalNetwork: True -b:v 89144535 frame=100 fps=80 speed=3.5x`},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "streams",
				"result": []map[string]any{{
					"stream": map[string]string{"unit": "jellyfin.service"},
					"values": values,
				}},
			},
		})
	}))
	t.Cleanup(lokiSrv.Close)

	lokiClient, err := client.NewLoki(lokiSrv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}

	const wrongLoadDiag = `{
		"root_cause": "Buffering caused by server-side transcoding load during 4K HDR transcode.",
		"confidence": "medium",
		"primary_action": "manual_investigation",
		"primary_reason": "Check server CPU/GPU capacity.",
		"escalate_action": "manual_investigation"
	}`
	const rightDiag = `{
		"root_cause": "Jellyfin treated remote client (127.0.0.1) as IsInLocalNetwork=true, bypassing the 20 Mbps RemoteClientBitrateLimit and sending an uncapped 89.1 Mbps stream.",
		"confidence": "high",
		"primary_action": "manual_investigation",
		"primary_reason": "Fix Jellyfin KnownProxies / LocalNetworkSubnets.",
		"escalate_action": "manual_investigation"
	}`

	ag, database := newRunTestAgent(t, &scriptedLLM{
		responses: []string{
			toolCallResponse("loki_query", `{"units":"{unit=\"jellyfin.service\"}","filter":"Knightfall"}`),
			toolCallResponse("complete_diagnosis", wrongLoadDiag),
			toolCallResponse("complete_diagnosis", rightDiag),
		},
	}, func(d *agent.Dispatcher) {
		d.Loki = lokiClient
	})
	inc := seedRunIncident(t, database)
	inc.What = "buffering"
	inc.Title = "Batman Knightfall Part 1"
	inc.CreatedAt = reportAt
	lifecycletest.Force(t, database, inc.ID, func(s *lifecycle.Snapshot) { s.Generation = 2 })
	inc.Generation = 2

	g := newRecGate(database, inc)
	exit := ag.Run(t.Context(), inc, nil, g)
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	replies := toolReplies(exit.Conversation)
	if len(replies) < 3 {
		t.Fatalf("expected loki reply + rejected diagnosis + accepted diagnosis, got %d replies: %v",
			len(replies), replies)
	}
	if !strings.Contains(replies[0], `"anchor":"now"`) ||
		!strings.Contains(replies[0], `"history_transcode"`) ||
		!strings.Contains(replies[0], `"remote_limit_bypassed":true`) {
		t.Errorf("rerun loki_query reply missing history_transcode: %s", replies[0])
	}
	if !strings.Contains(replies[1], "IsInLocalNetwork=true") {
		t.Errorf("wrong transcode-load diagnosis was not rejected: %s", replies[1])
	}
	if !strings.Contains(exit.Finding.RootCause, "IsInLocalNetwork") {
		t.Errorf("final RootCause = %q, want local-network bypass", exit.Finding.RootCause)
	}
}

func TestCompleteDiagnosis_RejectsUnsupportedTranscodeLoadWithoutLogs(t *testing.T) {
	t.Parallel()
	const wrongLoadDiag = `{
		"root_cause": "Buffering due to server-side transcoding load.",
		"confidence": "low",
		"primary_action": "manual_investigation",
		"primary_reason": "Investigate server load.",
		"escalate_action": "manual_investigation"
	}`
	const cleanDiag = `{
		"root_cause": "Mount read speed is healthy and no transcode logs exist in the current window; viewer network or client issue cannot be ruled out.",
		"confidence": "medium",
		"primary_action": "manual_investigation",
		"primary_reason": "Have the viewer retest playback.",
		"escalate_action": "manual_investigation"
	}`
	emptyLokiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "streams", "result": []any{}},
		})
	}))
	t.Cleanup(emptyLokiSrv.Close)
	lokiClient, err := client.NewLoki(emptyLokiSrv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ag, database := newRunTestAgent(t, &scriptedLLM{
		responses: []string{
			toolCallResponse("complete_diagnosis", wrongLoadDiag),
			toolCallResponse("complete_diagnosis", cleanDiag),
		},
	}, func(d *agent.Dispatcher) {
		d.Loki = lokiClient
	})
	inc := seedRunIncident(t, database)
	inc.What = "buffering"

	g := newRecGate(database, inc)
	exit := ag.Run(t.Context(), inc, nil, g)
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	replies := toolReplies(exit.Conversation)
	if len(replies) < 2 || !strings.Contains(replies[0], "speed below 1.0x") {
		t.Errorf("expected unsupported transcode load rejection, replies = %v", replies)
	}
}

func TestGetTorrentState_NormalizesSpacesAndPunctuation(t *testing.T) {
	t.Parallel()
	var seenQueries []string
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("search")
		seenQueries = append(seenQueries, q)
		var out []*client.TorrentEntry
		if q == "Batman.Knightfall.Part.1" {
			out = []*client.TorrentEntry{{Name: "Batman.Knightfall.Part.1.2026.2160p"}}
		}
		_ = json.NewEncoder(w).Encode(client.TorrentListResponse{Torrents: out})
	}))
	t.Cleanup(decSrv.Close)

	disp := &agent.Dispatcher{Decypharr: client.NewDecypharr(decSrv.URL, "k")}
	res, err := disp.Call(t.Context(), "get_torrent_state", map[string]any{"search": "Batman: Knightfall Part 1"})
	if err != nil {
		t.Fatalf("get_torrent_state: %v", err)
	}
	entries, ok := res.([]*client.TorrentEntry)
	if !ok || len(entries) != 1 || entries[0].Name != "Batman.Knightfall.Part.1.2026.2160p" {
		t.Fatalf("entries = %+v (seen=%v), want dot-normalized match", res, seenQueries)
	}
}

func TestLokiQuery_AutoEnrichesTranscodeContextWithoutContextAfter(t *testing.T) {
	t.Parallel()
	reportAt := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)

	lokiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		startNS, _ := strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
		startT := time.Unix(0, startNS).UTC()
		if startT.After(reportAt.Add(time.Hour)) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"resultType": "streams", "result": []any{}},
			})
			return
		}
		var values [][]string
		if strings.Contains(query, `job!="jellyfin-transcode"`) {
			values = [][]string{
				{strconv.FormatInt(reportAt.Add(-5*time.Second).UnixNano(), 10),
					`User policy for "alex". EnablePlaybackRemuxing: True RemoteClientBitrateLimit: 20000000`},
				{strconv.FormatInt(reportAt.Add(-2*time.Second).UnixNano(), 10),
					`PlaybackInfo RemoteIP: 127.0.0.1 IsInLocalNetwork: True`},
				{strconv.FormatInt(reportAt.Add(10*time.Second).UnixNano(), 10),
					`frame=200 fps=90 speed=3.6x`},
				{strconv.FormatInt(reportAt.Add(11*time.Second).UnixNano(), 10),
					`Unrelated show log line that should be filtered out`},
			}
		} else {
			values = [][]string{
				{strconv.FormatInt(reportAt.UnixNano(), 10),
					`/usr/lib/jellyfin-ffmpeg/ffmpeg -i /data/movies/Batman.Knightfall.mkv -b:v 89144535 out.m3u8`},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "streams",
				"result": []map[string]any{{
					"stream": map[string]string{"unit": "jellyfin.service"},
					"values": values,
				}},
			},
		})
	}))
	t.Cleanup(lokiSrv.Close)

	lokiClient, err := client.NewLoki(lokiSrv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	disp := &agent.Dispatcher{Loki: lokiClient}
	res, err := disp.CallScoped(t.Context(), agent.Scope{ReportedAt: reportAt, Generation: 2}, "loki_query",
		map[string]any{"units": `{unit="jellyfin.service"}`, "filter": "Knightfall"})
	if err != nil {
		t.Fatalf("loki_query: %v", err)
	}
	out, ok := res.(*agent.LokiQueryOutput)
	if !ok || out.HistoryTranscode == nil {
		t.Fatalf("output = %+v, want HistoryTranscode populated via auto-context", res)
	}
	if !out.HistoryTranscode.RemoteLimitBypassed || out.HistoryTranscode.SpeedMaxX != 3.6 {
		t.Errorf("HistoryTranscode = %+v, want RemoteLimitBypassed=true SpeedMaxX=3.6", out.HistoryTranscode)
	}
	for _, l := range out.HistoryLines {
		if strings.Contains(l.Message, "Unrelated show") {
			t.Errorf("unrelated line leaked into history_lines: %q", l.Message)
		}
	}
}

func TestLokiQuery_EnrichesTranscodeByFilenameAndIgnoresConcurrentSession(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-2 * time.Minute)
	const (
		knightfallFile = "/var/lib/jellyfin/log/FFmpeg.Transcode-2026-12-17_21-00-00_abc123_1.log"
		otherFile      = "/var/lib/jellyfin/log/FFmpeg.Transcode-2026-12-17_21-00-01_def456_1.log"
	)

	lokiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		var streams []map[string]any
		switch {
		case strings.Contains(query, `job!="jellyfin-transcode"`):
			streams = []map[string]any{{
				"stream": map[string]string{"unit": "jellyfin.service", "job": "systemd-journal"},
				"values": [][]string{
					{
						strconv.FormatInt(t0.Add(-2*time.Second).UnixNano(), 10),
						`User policy for "alex". RemoteClientBitrateLimit: 20000000 ` +
							`RemoteIP: 127.0.0.1 IsInLocalNetwork: True`,
					},
				},
			}}
		case strings.Contains(query, `filename="`+knightfallFile+`"`):
			streams = []map[string]any{{
				"stream": map[string]string{
					"unit": "jellyfin.service", "job": "jellyfin-transcode", "filename": knightfallFile,
				},
				"values": [][]string{
					{strconv.FormatInt(t0.Add(5*time.Second).UnixNano(), 10), `frame=400 fps=120 speed=18.9x`},
				},
			}}
		case strings.Contains(query, "|~"):
			streams = []map[string]any{
				{
					"stream": map[string]string{
						"unit": "jellyfin.service", "job": "systemd-journal",
					},
					"values": [][]string{{
						strconv.FormatInt(t0.UnixNano(), 10),
						`/usr/lib/jellyfin-ffmpeg/ffmpeg -i /data/movies/Knightfall.mkv -b:v 89144535 out.m3u8`,
					}},
				},
				{
					"stream": map[string]string{
						"unit": "jellyfin.service", "job": "jellyfin-transcode", "filename": knightfallFile,
					},
					"values": [][]string{{
						strconv.FormatInt(t0.Add(time.Second).UnixNano(), 10),
						`{"Id":"item-k","Path":"/data/movies/Knightfall.mkv"}`,
					}},
				},
			}
		default:
			streams = []map[string]any{{
				"stream": map[string]string{
					"unit": "jellyfin.service", "job": "jellyfin-transcode", "filename": otherFile,
				},
				"values": [][]string{
					{strconv.FormatInt(t0.Add(5*time.Second).UnixNano(), 10), `frame=10 fps=10 speed=0.4x`},
				},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "streams", "result": streams},
		})
	}))
	t.Cleanup(lokiSrv.Close)

	lokiClient, err := client.NewLoki(lokiSrv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	disp := &agent.Dispatcher{Loki: lokiClient}
	res, err := disp.CallScoped(t.Context(), agent.Scope{ReportedAt: t0, Generation: 1}, "loki_query",
		map[string]any{"units": `{unit="jellyfin.service"}`, "filter": "Knightfall"})
	if err != nil {
		t.Fatalf("loki_query: %v", err)
	}
	out, ok := res.(*agent.LokiQueryOutput)
	if !ok || out.Transcode == nil {
		t.Fatalf("output = %+v, want Transcode summary", res)
	}
	if !out.Transcode.RemoteLimitBypassed {
		t.Errorf("Transcode = %+v, want RemoteLimitBypassed=true", out.Transcode)
	}
	if out.Transcode.SpeedMinX != 18.9 || out.Transcode.SpeedMaxX != 18.9 {
		t.Errorf("Speed = %.1fx..%.1fx, want 18.9x..18.9x (concurrent 0.4x must not leak)",
			out.Transcode.SpeedMinX, out.Transcode.SpeedMaxX)
	}
}

func TestJellyfinSessionsTool(t *testing.T) {
	t.Parallel()
	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Sessions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]client.Session{
			{ID: "idle-1", UserName: "alice", DeviceName: "Alice Laptop", RemoteEndPoint: "10.0.0.5"},
			{
				ID:             "active-1",
				UserName:       "bob",
				Client:         "Jellyfin Web",
				DeviceName:     "Bob iPhone",
				RemoteEndPoint: "127.0.0.1",
				NowPlayingItem: &client.SessionItem{ID: "item-1", Name: "Knightfall"},
				PlayState:      &client.SessionPlayState{PlayMethod: "Transcode"},
				TranscodingInfo: &client.SessionTranscodingInfo{
					Bitrate:          89_100_000,
					Framerate:        65.2,
					IsVideoDirect:    false,
					IsAudioDirect:    true,
					TranscodeReasons: []string{"VideoRangeTypeNotSupported"},
				},
			},
			{
				ID:             "active-2",
				UserName:       "carol",
				Client:         "Android TV",
				DeviceName:     "Living Room Shield",
				RemoteEndPoint: "203.0.113.42",
				NowPlayingItem: &client.SessionItem{ID: "item-2", Name: "Andor"},
				PlayState:      &client.SessionPlayState{PlayMethod: "DirectPlay"},
			},
		})
	}))
	t.Cleanup(jfSrv.Close)

	disp := &agent.Dispatcher{
		Jellyfin: client.NewJellyfin(jfSrv.URL, "k"),
	}
	sessRes, err := disp.Call(t.Context(), "jellyfin_sessions", map[string]any{})
	if err != nil {
		t.Fatalf("jellyfin_sessions: %v", err)
	}
	rawSess, _ := json.Marshal(sessRes)
	got := string(rawSess)
	for _, want := range []string{
		`"active_count":2`,
		`"total_sessions":3`,
		`"user":"user-1"`,
		`"device":"device-1"`,
		`"remote_endpoint":"ip-1 (loopback)"`,
		`"remote_endpoint":"ip-2 (public)"`,
		`"VideoRangeTypeNotSupported"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("jellyfin_sessions missing %q in %s", want, got)
		}
	}
	for _, secret := range []string{
		"alice", "bob", "carol",
		"Alice Laptop", "Bob iPhone", "Living Room Shield",
		"10.0.0.5", "127.0.0.1", "203.0.113.42",
		"active-1", "active-2",
	} {
		if strings.Contains(got, secret) {
			t.Errorf("jellyfin_sessions leaked PII/IP %q in %s", secret, got)
		}
	}
}

func TestLokiQuery_NormalizesInlineTitleFilterAndMatchesItemIDAndReleaseHint(t *testing.T) {
	t.Parallel()
	var seenQueries []string
	lokiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.Query().Get("query"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "streams", "result": []any{}},
		})
	}))
	t.Cleanup(lokiSrv.Close)
	lokiClient, err := client.NewLoki(lokiSrv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	disp := &agent.Dispatcher{Loki: lokiClient}
	scope := agent.Scope{
		ReportedAt:     time.Now().Add(-5 * time.Minute),
		Generation:     2,
		JellyfinItemID: "8882022a1b2c3d4e5f6a7b8c9d0e1f2a",
		ReleaseHint:    "Batman.Knightfall.Part.1.2026.2160p",
	}
	_, err = disp.CallScoped(t.Context(), scope, "loki_query", map[string]any{
		"units": `{unit=~"jellyfin.service|decypharr.service"} |= "Batman Knightfall Part 1"`,
	})
	if err != nil {
		t.Fatalf("loki_query: %v", err)
	}
	if len(seenQueries) == 0 {
		t.Fatal("expected Loki query")
	}
	q := seenQueries[0]
	if strings.Contains(q, "|=") {
		t.Errorf("inline literal |= was not normalized to regex filter: %s", q)
	}
	_, after, ok := strings.Cut(q, `|~ "`)
	if !ok {
		t.Fatalf("query missing regex filter: %s", q)
	}
	pat := strings.TrimSuffix(after, `"`)
	re, err := regexp.Compile(pat)
	if err != nil {
		t.Fatalf("invalid regex %q: %v", pat, err)
	}
	for _, sample := range []string{
		"Playing Batman: Knightfall Part 1: Knightfall",
		"/mnt/decypharr/__all__/Batman.Knightfall.Part.1.2026.2160p.WEB-DL.mkv",
		"Batman: Knightfall (2026) - Part 1",
		"GET /Videos/8882022a-1b2c-3d4e-5f6a-7b8c9d0e1f2a/master.m3u8",
		`{"Id":"8882022a1b2c3d4e5f6a7b8c9d0e1f2a"}`,
	} {
		if !re.MatchString(sample) {
			t.Errorf("normalized filter %q did not match %q", pat, sample)
		}
	}
}

func newPlaybackCompactionLokiServer(
	t *testing.T, t0 time.Time, tf string, sawFilter *atomic.Bool,
) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		var streams []map[string]any
		switch {
		case strings.Contains(q, `job!="jellyfin-transcode"`):
			if strings.Contains(q, "RemoteClientBitrateLimit") && strings.Contains(q, "IsInLocalNetwork") {
				sawFilter.Store(true)
			}
			streams = []map[string]any{{
				"stream": map[string]string{"unit": "jellyfin.service", "job": "systemd-journal"},
				"values": [][]string{{
					strconv.FormatInt(t0.Add(-1*time.Second).UnixNano(), 10),
					`User policy for "viewer". RemoteClientBitrateLimit: 20000000 ` +
						`RemoteIP: 73.12.4.9 IsInLocalNetwork: False`,
				}},
			}}
		case strings.Contains(q, `filename="`+tf+`"`):
			vals := make([][]string, 0, 50)
			for i := range 50 {
				spd := 1.2 + float64(i)*0.4
				vals = append(vals, []string{
					strconv.FormatInt(t0.Add(time.Duration(i+2)*time.Second).UnixNano(), 10),
					`frame=1000 fps=90 q=22.0 size=1024kB time=00:01:00.00 bitrate=18000kbits/s speed=` +
						strconv.FormatFloat(spd, 'f', 1, 64) + `x`,
				})
			}
			streams = []map[string]any{{
				"stream": map[string]string{
					"unit": "jellyfin.service", "job": "jellyfin-transcode", "filename": tf,
				},
				"values": vals,
			}}
		default:
			streams = []map[string]any{
				{
					"stream": map[string]string{"unit": "jellyfin.service", "job": "systemd-journal"},
					"values": [][]string{{
						strconv.FormatInt(t0.UnixNano(), 10),
						`Playing Batman: Knightfall Part 1: Knightfall`,
					}},
				},
				{
					"stream": map[string]string{
						"unit": "jellyfin.service", "job": "jellyfin-transcode", "filename": tf,
					},
					"values": [][]string{{
						strconv.FormatInt(t0.Add(time.Second).UnixNano(), 10),
						`{"Id":"item-k","Path":"/mnt/decypharr/__all__/Batman.Knightfall.Part.1.2026.2160p.mkv"} ` +
							`-b:v 20000000`,
					}},
				},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "streams", "result": streams},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLokiQuery_EnrichesPlaybackStartAndCompactsFFmpegSpeedLines(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-3 * time.Minute)
	const tf = "/var/lib/jellyfin/log/FFmpeg.Transcode-2026-12-17_23-55-00_sess99_1.log"

	var sawJournalContextFilter atomic.Bool
	lokiSrv := newPlaybackCompactionLokiServer(t, t0, tf, &sawJournalContextFilter)

	lokiClient, err := client.NewLoki(lokiSrv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	disp := &agent.Dispatcher{Loki: lokiClient}
	res, err := disp.CallScoped(t.Context(), agent.Scope{ReportedAt: t0, Generation: 2}, "loki_query", map[string]any{
		"units":  `{unit=~"jellyfin.service|decypharr.service"}`,
		"filter": "Batman Knightfall Part 1",
	})
	if err != nil {
		t.Fatalf("loki_query: %v", err)
	}
	out, ok := res.(*agent.LokiQueryOutput)
	if !ok || out.Transcode == nil {
		t.Fatalf("output = %+v, want Transcode summary", res)
	}
	if !sawJournalContextFilter.Load() {
		t.Error("journal context enrichment query did not use server-side session context filter")
	}
	if out.Transcode.IsInLocalNetwork == nil || *out.Transcode.IsInLocalNetwork {
		t.Errorf("IsInLocalNetwork = %v, want false", out.Transcode.IsInLocalNetwork)
	}
	if out.Transcode.RemoteLimitBypassed {
		t.Errorf("RemoteLimitBypassed = true, want false for remote client")
	}
	if out.Transcode.RemoteLimitMbps != 20.0 || out.Transcode.SpeedMinX != 1.2 || out.Transcode.SpeedMaxX != 20.8 {
		t.Errorf("Transcode = %+v, want RemoteLimitMbps=20 SpeedMinX=1.2 SpeedMaxX=20.8", out.Transcode)
	}
	speedLines := 0
	for _, l := range out.Lines {
		if strings.Contains(l.Message, "speed=") {
			speedLines++
		}
	}
	if speedLines > 2 {
		t.Errorf("got %d repetitive ffmpeg speed= lines in output, want <= 2 compacted lines", speedLines)
	}
}
