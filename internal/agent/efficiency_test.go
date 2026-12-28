package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

func TestToolDefs_CachedAndImmutableAcrossCalls(t *testing.T) {
	t.Parallel()
	ag := agent.New(nil, "m", fullDispatcher("http://127.0.0.1:1"), nil, nil, slog.New(slog.DiscardHandler))

	first := ag.ToolDefsForTest(agent.WhatCantPlay)
	if len(first) == 0 {
		t.Fatal("expected non-empty tool defs")
	}
	origName := first[0].Function.Name
	origDesc := first[0].Function.Description
	raw, ok := first[0].Function.Parameters.(json.RawMessage)
	if !ok || len(raw) == 0 {
		t.Fatalf("Parameters = %T, want non-empty json.RawMessage", first[0].Function.Parameters)
	}
	origParams := string(raw)

	first[0].Function.Description = "mutated"
	raw[0] = 'X'

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got := ag.ToolDefsForTest(agent.WhatCantPlay)
			if got[0].Function.Name != origName || got[0].Function.Description != origDesc {
				t.Errorf("mutated def leaked: got %q / %q", got[0].Function.Name, got[0].Function.Description)
			}
			gotRaw, isRaw := got[0].Function.Parameters.(json.RawMessage)
			if !isRaw || string(gotRaw) != origParams {
				t.Errorf("mutated parameters leaked: got %q", string(gotRaw))
			}
		})
	}
	wg.Wait()
}

func TestScopedStaticPayload_ByteReduction(t *testing.T) {
	t.Parallel()
	disp := fullDispatcher("http://127.0.0.1:1")
	fullPrompt := agent.SystemPromptForTest()
	fullDefsBytes, err := json.Marshal(agent.ToolDefsForTest())
	if err != nil {
		t.Fatal(err)
	}
	fullTotal := len(fullPrompt) + len(fullDefsBytes)

	titledOther := agent.RouteForTest(&db.Incident{What: agent.WhatOther, Title: "Arrival"})
	whats := []string{
		titledOther,
		agent.WhatAudio,
		agent.WhatCantPlay,
		agent.WhatBuffering,
		agent.WhatMissingMedia,
		agent.WhatSubtitles,
		agent.WhatStuckRead,
		agent.WhatLoginFailed,
		agent.WhatOther,
	}
	ceilings := map[string]int{
		titledOther:            34500,
		agent.WhatAudio:        17000,
		agent.WhatCantPlay:     33500,
		agent.WhatBuffering:    35000,
		agent.WhatMissingMedia: 32000,
		agent.WhatSubtitles:    19500,
		agent.WhatStuckRead:    11000,
		agent.WhatLoginFailed:  9500,
		agent.WhatOther:        9500,
	}
	for _, what := range whats {
		prompt := agent.SystemPromptForWhatTest(what, disp)
		defsBytes, marshalErr := json.Marshal(agent.ToolDefsForWhatTest(what, disp))
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		total := len(prompt) + len(defsBytes)
		t.Logf("what=%-14s prompt=%5dB tools=%5dB total=%5dB (full=%5dB, saved=%.1f%%)",
			what, len(prompt), len(defsBytes), total, fullTotal,
			float64(fullTotal-total)/float64(fullTotal)*100)
		if total >= fullTotal {
			t.Errorf("what=%s static payload %dB is not smaller than full %dB", what, total, fullTotal)
		}
		if ceiling := ceilings[what]; total > ceiling {
			t.Errorf("what=%s static payload %dB exceeds ceiling %dB", what, total, ceiling)
		}
	}
}

func TestScopedPrompt_OmitsUnavailableMediaAgentTools(t *testing.T) {
	t.Parallel()
	disp := &agent.Dispatcher{Jellyfin: client.NewJellyfin("http://jf", "k")}
	prompt := agent.SystemPromptForWhatTest(agent.WhatCantPlay, disp)
	for _, omit := range []string{"dd_readability_test", "get_disk_info", "list_directory", "loki_query"} {
		if strings.Contains(prompt, omit) {
			t.Errorf("cant_play prompt without MediaAgent/Loki still mentions %q", omit)
		}
	}
	for _, keep := range []string{"jellyfin_playback_info", "jellyfin_list_episodes", "clear_jellyfin_cache"} {
		if !strings.Contains(prompt, keep) {
			t.Errorf("cant_play prompt with Jellyfin missing %q", keep)
		}
	}

	subPrompt := agent.SystemPromptForWhatTest(agent.WhatSubtitles, disp)
	for _, omit := range []string{"dd_readability_test", "probe_streams", "stream_alignment"} {
		if strings.Contains(subPrompt, omit) {
			t.Errorf("subtitles prompt without MediaAgent still mentions %q", omit)
		}
	}
}

func TestBaselineObs_PreservesPlaybackErrorCodeAndSeededRetries(t *testing.T) {
	t.Parallel()
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				ErrorCode: "NoCompatibleStream",
			})
		case strings.HasSuffix(r.URL.Path, "/Episodes"):
			_ = json.NewEncoder(w).Encode(client.ItemsResponse{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	var capturedReq openai.ChatCompletionRequest
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&capturedReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(toolCallResponse("complete_diagnosis",
			`{"root_cause":"incompatible codec","confidence":"high","primary_action":"manual_investigation",`+
				`"primary_reason":"NoCompatibleStream","escalate_action":"manual_investigation"}`)))
	}))
	t.Cleanup(llm.Close)

	database := newTestAgentDB(t)
	cfg := openai.DefaultConfig("k")
	cfg.BaseURL = llm.URL + "/v1"
	disp := &agent.Dispatcher{Jellyfin: client.NewJellyfin(jf.URL, "k")}
	ag := agent.New(openai.NewClientWithConfig(cfg), "test", disp, database, nil, slog.New(slog.DiscardHandler))
	inc := seedRunIncident(t, database)
	inc.What = agent.WhatCantPlay
	inc.JellyfinItemID = "item-errcode"

	seed := []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: "prior system"},
		{Role: openai.ChatMessageRoleUser, Content: "prior user"},
		{Role: openai.ChatMessageRoleUser, Content: "control reviewer feedback"},
	}
	origSeedLen := len(seed)
	exit := ag.Run(context.Background(), inc, seed, newRecGate(database, inc))
	if exit.State != agent.RunConcluded {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	if len(seed) != origSeedLen {
		t.Errorf("caller seed slice mutated: len = %d, want %d", len(seed), origSeedLen)
	}
	if len(capturedReq.Messages) != origSeedLen+1 {
		t.Fatalf("messages sent = %d, want %d (seed + fresh baseline)", len(capturedReq.Messages), origSeedLen+1)
	}
	baselineMsg := capturedReq.Messages[origSeedLen]
	if baselineMsg.Role != openai.ChatMessageRoleUser {
		t.Errorf("baseline role = %q, want user", baselineMsg.Role)
	}
	for _, want := range []string{"Pre-fix baseline", `error_code="NoCompatibleStream"`, "media_sources=0"} {
		if !strings.Contains(baselineMsg.Content, want) {
			t.Errorf("seeded baseline missing %q:\n%s", want, baselineMsg.Content)
		}
	}
}

func TestBaselineObs_InjectedIntoInitialUserMessageAndVerifyReProbes(t *testing.T) {
	t.Parallel()
	var playbackHits, episodeHits, ddHits atomic.Int32
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"Id": "admin-1"}})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			playbackHits.Add(1)
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{
					ID:      "src-1",
					Path:    "/mnt/decypharr/__all__/Show.S01/ep01.mkv",
					Bitrate: 12_500_000,
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/Episodes"):
			episodeHits.Add(1)
			_ = json.NewEncoder(w).Encode(client.ItemsResponse{
				Items: []client.JellyfinItem{{ID: "ep-1", Name: "Pilot"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	ma := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dd-test" {
			ddHits.Add(1)
			_ = json.NewEncoder(w).Encode(mediaagentapi.DDTestResult{
				BytesRead: 104_857_600,
				SpeedMBs:  42.5,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ma.Close)

	var capturedReq openai.ChatCompletionRequest
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&capturedReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(toolCallResponse("complete_diagnosis",
			`{"root_cause":"ok","confidence":"high","primary_action":"manual_investigation",`+
				`"primary_reason":"checked baseline","escalate_action":"manual_investigation"}`)))
	}))
	t.Cleanup(llm.Close)

	database := newTestAgentDB(t)
	cfg := openai.DefaultConfig("k")
	cfg.BaseURL = llm.URL + "/v1"
	disp := &agent.Dispatcher{
		Jellyfin:   client.NewJellyfin(jf.URL, "k"),
		MediaAgent: client.NewMediaAgent(ma.URL, "k"),
	}
	ag := agent.New(openai.NewClientWithConfig(cfg), "test", disp, database, nil, slog.New(slog.DiscardHandler))
	inc := seedRunIncident(t, database)
	inc.What = agent.WhatCantPlay
	inc.JellyfinItemID = "item-base"

	g := newRecGate(database, inc)
	exit := ag.Run(context.Background(), inc, nil, g)
	if exit.State != agent.RunConcluded {
		t.Fatalf("exit %s: %v", exit.State, exit.Err)
	}
	if len(capturedReq.Messages) < 2 {
		t.Fatalf("messages = %d, want >= 2", len(capturedReq.Messages))
	}
	userMsg := capturedReq.Messages[1].Content
	for _, want := range []string{
		"Pre-fix baseline",
		"/mnt/decypharr/__all__/Show.S01/ep01.mkv",
		"bitrate=12500000",
		"episode_count=1",
		"bytes_read=104857600",
		"speed_mb_s=42.50",
		"not_found=false",
	} {
		if !strings.Contains(userMsg, want) {
			t.Errorf("initial user message missing %q:\n%s", want, userMsg)
		}
	}
	for _, tool := range capturedReq.Tools {
		if tool.Function.Name == "bazarr_search_subtitles" || tool.Function.Name == "arr_media_status" {
			t.Errorf("request offered unconfigured/out-of-scope tool %q", tool.Function.Name)
		}
	}

	if playbackHits.Load() != 1 || ddHits.Load() != 1 {
		t.Fatalf("hits before verify: playback=%d dd=%d, want 1/1", playbackHits.Load(), ddHits.Load())
	}
	_ = ag.VerifyResolved(context.Background(), inc.JellyfinItemID, inc.Title, nil)
	if playbackHits.Load() != 2 || ddHits.Load() != 2 {
		t.Errorf("VerifyResolved did not re-probe live: playback=%d dd=%d, want 2/2",
			playbackHits.Load(), ddHits.Load())
	}
}

func TestArrPresencePaths_SkipFileMetadataAndReuseEpisodeID(t *testing.T) {
	t.Parallel()
	var epHits, epFileHits, movieFileHits atomic.Int32
	var lastCmd map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 42, Title: "Rick and Morty"}})
	})
	mux.HandleFunc("/api/v3/episode", func(w http.ResponseWriter, _ *http.Request) {
		epHits.Add(1)
		_ = json.NewEncoder(w).Encode([]client.Episode{
			{ID: 901, SeriesID: 42, SeasonNumber: 9, EpisodeNumber: 7, EpisodeFileID: 7001, HasFile: true},
			{ID: 903, SeriesID: 42, SeasonNumber: 9, EpisodeNumber: 9, HasFile: false},
		})
	})
	mux.HandleFunc("/api/v3/episodefile", func(w http.ResponseWriter, _ *http.Request) {
		epFileHits.Add(1)
		_ = json.NewEncoder(w).Encode([]client.EpisodeFile{
			{ID: 7001, SeriesID: 42, Path: "/mnt/decypharr/e07.mkv", Size: 100},
		})
	})
	mux.HandleFunc("/api/v3/movie", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Movie{{ID: 5, Title: "Arrival", HasFile: true, MovieFileID: 500}})
	})
	mux.HandleFunc("/api/v3/moviefile", func(w http.ResponseWriter, _ *http.Request) {
		movieFileHits.Add(1)
		_ = json.NewEncoder(w).Encode([]client.MovieFile{{ID: 500, MovieID: 5, Path: "/data/Arrival.mkv", Size: 999}})
	})
	mux.HandleFunc("/api/v3/queue", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"records": []any{}})
	})
	mux.HandleFunc("/api/v3/command", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&lastCmd)
		_, _ = w.Write([]byte(`{"id":1}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	disp := &agent.Dispatcher{
		Sonarr: client.NewArr(srv.URL, "k"),
		Radarr: client.NewArr(srv.URL, "k"),
	}
	ag := agent.New(nil, "m", disp, nil, nil, slog.New(slog.DiscardHandler))

	if _, err := disp.Call(context.Background(), "arr_search_missing", map[string]any{
		"media_type": "tv", "title": "Rick and Morty", "season": float64(9), "episode": float64(9),
	}); err != nil {
		t.Fatal(err)
	}
	if epHits.Load() != 1 {
		t.Errorf("episode GETs = %d, want 1 (reused episode ID)", epHits.Load())
	}
	if epFileHits.Load() != 0 {
		t.Errorf("episodefile GETs = %d, want 0", epFileHits.Load())
	}
	ids, _ := lastCmd["episodeIds"].([]any)
	if len(ids) != 1 || ids[0] != float64(903) {
		t.Errorf("episodeIds = %v, want [903]", lastCmd["episodeIds"])
	}

	_, err := disp.Call(context.Background(), "arr_search_missing", map[string]any{
		"media_type": "tv", "title": "Rick and Morty", "season": float64(9), "episode": float64(7),
	})
	if !errors.Is(err, agent.ErrArrTargetHasFile) {
		t.Errorf("existing file err = %v, want ErrArrTargetHasFile", err)
	}

	sig := ag.CaptureSignatureForTest(context.Background(), "", "Arrival")
	if !sig.ArrChecked || !sig.ArrHasFile {
		t.Errorf("sig = %+v, want ArrChecked=true ArrHasFile=true", sig)
	}
	if _, err = ag.CheckPendingOutcome(context.Background(), &db.PendingOutcome{
		MediaType: "tv", Title: "Rick and Morty", Season: 9, Episode: 9,
	}); err != nil {
		t.Fatal(err)
	}
	if epFileHits.Load() != 0 || movieFileHits.Load() != 0 {
		t.Errorf("file metadata GETs = episodefile:%d moviefile:%d, want 0/0",
			epFileHits.Load(), movieFileHits.Load())
	}
}

func TestBoundedReadOutputs_ArrMediaStatus(t *testing.T) {
	t.Parallel()
	const totalEps = 80
	episodes := make([]client.Episode, 0, totalEps)
	files := make([]client.EpisodeFile, 0, totalEps)
	missing := map[int]bool{12: true, 47: true, 65: true}
	for i := 1; i <= totalEps; i++ {
		hasFile := !missing[i]
		fileID := 0
		if hasFile {
			fileID = 1000 + i
			files = append(files, client.EpisodeFile{
				ID: fileID, SeriesID: 7, Path: fmt.Sprintf("/mnt/decypharr/ep%02d.mkv", i), Size: int64(i * 100),
			})
		}
		episodes = append(episodes, client.Episode{
			ID: 2000 + i, SeriesID: 7, SeasonNumber: 1, EpisodeNumber: i, EpisodeFileID: fileID, HasFile: hasFile,
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/series", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]client.Series{{ID: 7, Title: "Long Show"}})
	})
	mux.HandleFunc("/api/v3/episode", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(episodes)
	})
	mux.HandleFunc("/api/v3/episodefile", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(files)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	disp := &agent.Dispatcher{Sonarr: client.NewArr(srv.URL, "k")}
	raw, err := disp.Call(context.Background(), "arr_media_status", map[string]any{
		"media_type": "tv", "title": "Long Show", "season": float64(1), "episode": float64(65),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, ok := raw.(*agent.MediaStatusResult)
	if !ok {
		t.Fatalf("result = %T, want *MediaStatusResult", raw)
	}
	if !res.Truncated || res.TotalEpisodes != totalEps || res.MissingEpisodes != 3 {
		t.Errorf("summary = truncated:%v total:%d missing:%d", res.Truncated, res.TotalEpisodes, res.MissingEpisodes)
	}
	if len(res.Episodes) != 40 {
		t.Fatalf("len(Episodes) = %d, want 40", len(res.Episodes))
	}
	if res.HasFile {
		t.Error("HasFile = true, want false for missing target episode 65")
	}
	foundMissing := map[int]bool{}
	for _, ep := range res.Episodes {
		if !ep.HasFile {
			foundMissing[ep.Episode] = true
		}
	}
	for epNum := range missing {
		if !foundMissing[epNum] {
			t.Errorf("missing episode %d dropped from bounded response", epNum)
		}
	}
}

func TestBoundedReadOutputs_ListDirectory(t *testing.T) {
	t.Parallel()
	const totalEntries = 120
	entries := make([]mediaagentapi.ListDirEntry, 0, totalEntries)
	for i := range totalEntries {
		entries = append(entries, mediaagentapi.ListDirEntry{
			Name:      fmt.Sprintf("Release.%03d.mkv", i),
			IsSymlink: i == 99,
			Target:    fmt.Sprintf("/mnt/decypharr/__all__/Target.%03d/file.mkv", i),
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(mediaagentapi.ListDirResult{
			Path:    "/mnt/decypharr/__all__",
			Entries: entries,
		})
	}))
	t.Cleanup(srv.Close)

	disp := &agent.Dispatcher{MediaAgent: client.NewMediaAgent(srv.URL, "k")}
	raw, err := disp.Call(context.Background(), "list_directory", map[string]any{"path": "/mnt/decypharr/__all__"})
	if err != nil {
		t.Fatal(err)
	}
	res, ok := raw.(*agent.BoundedListDirResult)
	if !ok {
		t.Fatalf("result = %T, want *BoundedListDirResult", raw)
	}
	if res.Path != "/mnt/decypharr/__all__" || res.TotalEntries != totalEntries ||
		!res.Truncated || len(res.Entries) != 50 {
		t.Errorf("bounded list = %+v", res)
	}

	filteredRaw, err := disp.Call(context.Background(), "list_directory", map[string]any{
		"path": "/mnt/decypharr/__all__", "filter": "Target.099",
	})
	if err != nil {
		t.Fatal(err)
	}
	filtered, ok := filteredRaw.(*agent.BoundedListDirResult)
	if !ok {
		t.Fatalf("filtered = %T, want *BoundedListDirResult", filteredRaw)
	}
	if filtered.MatchedEntries != 1 || len(filtered.Entries) != 1 ||
		!filtered.Entries[0].IsSymlink || filtered.Entries[0].Target != "/mnt/decypharr/__all__/Target.099/file.mkv" {
		t.Errorf("filtered = %+v", filtered)
	}
}

func TestBoundedReadOutputs_JellyfinListEpisodes(t *testing.T) {
	t.Parallel()
	const totalEps = 90
	items := make([]client.JellyfinItem, 0, totalEps)
	for i := range totalEps {
		s := (i / 30) + 1
		e := (i % 30) + 1
		items = append(items, client.JellyfinItem{
			ID:                fmt.Sprintf("ep-%d-%d", s, e),
			Name:              fmt.Sprintf("Episode %d", e),
			Path:              fmt.Sprintf("/data/library/tv/Show/S%02dE%02d.mkv", s, e),
			ParentIndexNumber: &s,
			IndexNumber:       &e,
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.ItemsResponse{Items: items, TotalRecordCount: len(items)})
	}))
	t.Cleanup(srv.Close)

	disp := &agent.Dispatcher{Jellyfin: client.NewJellyfin(srv.URL, "k")}
	raw, err := disp.Call(context.Background(), "jellyfin_list_episodes", map[string]any{"item_id": "series-1"})
	if err != nil {
		t.Fatal(err)
	}
	res, ok := raw.(*agent.BoundedEpisodesResult)
	if !ok {
		t.Fatalf("result = %T, want *BoundedEpisodesResult", raw)
	}
	if res.TotalEpisodes != totalEps || !res.Truncated || len(res.Episodes) != 40 {
		t.Errorf("bounded episodes = total:%d truncated:%v len:%d", res.TotalEpisodes, res.Truncated, len(res.Episodes))
	}
	if res.SeasonCounts[1] != 30 || res.SeasonCounts[2] != 30 || res.SeasonCounts[3] != 30 {
		t.Errorf("SeasonCounts = %v, want 30 per season", res.SeasonCounts)
	}

	targetRaw, err := disp.Call(context.Background(), "jellyfin_list_episodes", map[string]any{
		"item_id": "series-1", "season": float64(2), "episode": float64(17),
	})
	if err != nil {
		t.Fatal(err)
	}
	target := targetRaw.(*agent.BoundedEpisodesResult)
	if len(target.Episodes) != 1 || target.Episodes[0].ID != "ep-2-17" ||
		target.Episodes[0].Path != "/data/library/tv/Show/S02E17.mkv" {
		t.Errorf("target = %+v", target.Episodes)
	}
}

func TestBoundedReadOutputs_RepairStatusAndHealth(t *testing.T) {
	t.Parallel()
	srv := newRepairTestServer(t)
	disp := &agent.Dispatcher{Decypharr: client.NewDecypharr(srv.URL, "tok")}

	assertBoundedRepairStatus(t, disp)
	assertBoundedRepairHealth(t, disp)
}

func newRepairTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	runs := make([]map[string]any, 0, 60)
	for i := range 60 {
		entry := map[string]any{
			"id":     fmt.Sprintf("run-%03d", i),
			"status": "completed",
			"detail": strings.Repeat("ok-", 40),
		}
		if i == 55 {
			entry["status"] = "failed"
			entry["error"] = "debrid upstream timeout"
		}
		runs = append(runs, entry)
	}
	health := make([]map[string]any, 0, 100)
	for i := range 100 {
		entry := map[string]any{
			"id":     fmt.Sprintf("h-%03d", i),
			"name":   fmt.Sprintf("Show.Release.%03d", i),
			"path":   fmt.Sprintf("/mnt/decypharr/__all__/Show.Release.%03d", i),
			"status": "healthy",
			"detail": strings.Repeat("x", 80),
		}
		if i == 10 || i == 77 || i == 91 {
			entry["status"] = "broken"
			entry["error"] = fmt.Sprintf("link dead %d", i)
		}
		health = append(health, entry)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/repair/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled":    true,
			"active_run": map[string]any{"id": "active-1", "stage": "probing"},
			"runs":       runs,
		})
	})
	mux.HandleFunc("/api/repair/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(health)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func assertBoundedRepairStatus(t *testing.T, disp *agent.Dispatcher) {
	t.Helper()
	statusRaw, err := disp.Call(context.Background(), "get_repair_status", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	statusObj, ok := statusRaw.(map[string]any)
	if !ok {
		t.Fatalf("status = %T, want map[string]any", statusRaw)
	}
	if statusObj["runs_total"] != 60 || statusObj["truncated"] != true {
		t.Errorf("status summary = total:%v truncated:%v", statusObj["runs_total"], statusObj["truncated"])
	}
	if _, hasActive := statusObj["active_run"]; !hasActive {
		t.Error("status lost active_run")
	}
	boundedRuns, _ := statusObj["runs"].([]any)
	if len(boundedRuns) != 25 {
		t.Fatalf("len(runs) = %d, want 25", len(boundedRuns))
	}
	hasFailedRun := slices.ContainsFunc(boundedRuns, func(v any) bool {
		m, isMap := v.(map[string]any)
		return isMap && m["error"] == "debrid upstream timeout"
	})
	if !hasFailedRun {
		t.Error("bounded runs dropped failed run error")
	}
}

func assertBoundedRepairHealth(t *testing.T, disp *agent.Dispatcher) {
	t.Helper()
	healthRaw, err := disp.Call(context.Background(), "get_repair_health", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	healthObj, ok := healthRaw.(map[string]any)
	if !ok {
		t.Fatalf("health = %T, want map[string]any", healthRaw)
	}
	if healthObj["total"] != 100 || healthObj["broken_count"] != 3 || healthObj["truncated"] != true {
		t.Errorf("health summary = %v / %v / %v", healthObj["total"], healthObj["broken_count"], healthObj["truncated"])
	}
	entries, _ := healthObj["entries"].([]any)
	if len(entries) != 25 {
		t.Fatalf("len(entries) = %d, want 25", len(entries))
	}
	brokenSeen := 0
	for _, e := range entries {
		if m, isMap := e.(map[string]any); isMap && m["status"] == "broken" && m["error"] != "" {
			brokenSeen++
		}
	}
	if brokenSeen != 3 {
		t.Errorf("brokenSeen = %d, want all 3 broken entries preserved", brokenSeen)
	}

	searchedRaw, err := disp.Call(context.Background(), "get_repair_health", map[string]any{"search": "Release.077"})
	if err != nil {
		t.Fatal(err)
	}
	searchedObj := searchedRaw.(map[string]any)
	if searchedObj["matched_count"] != 1 {
		t.Errorf("matched_count = %v, want 1", searchedObj["matched_count"])
	}
	if searchedObj["broken_count"] != 3 {
		t.Errorf("broken_count = %v, want 3 even when search matches a broken entry", searchedObj["broken_count"])
	}
}
