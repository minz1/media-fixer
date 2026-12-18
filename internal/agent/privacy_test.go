package agent_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycletest"
	"github.com/minz1/mendarr/internal/journal"
)

func TestPseudonymizer_TokenizeDetokenizeAndIPClasses(t *testing.T) {
	t.Parallel()
	p := agent.NewPseudonymizer("Elian")
	p.LinkUserAlias("Elian", "987654321098765432")

	input := strings.Join([]string{
		`Reported by: Elian`,
		`  - Maria via seerr (2026-12-17T20:00:00Z): Elian and Maria saw buffering`,
		`[INF] Authentication request for "Elian" has succeeded. Device: "Elian's AppleTV", DeviceId: "dev-123"`,
		`[INF] User policy for Dave. RemoteIP: "127.0.0.1" IsInLocalNetwork: True`,
		`[INF] User Dave started playback DeviceName: Dave Pixel 9, Hostname: media-box.lan`,
		`cgnat=100.64.0.1 cgnat2=100.127.255.254 priv=10.10.0.2 pub=203.0.113.42 pub2=100.63.255.255 v6=::1`,
		`contact alice@example.com or <@987654321098765432>`,
		`Jellyfin 10.11.3.0 version: "10.11.3.0" v 10.11.3.0 dotted=1.2.3.4.5`,
		`ffmpeg time=00:01:40.00 bitrate=89144535 1920x1080 speed=18.9x 2026-12-17T21:00:00Z`,
	}, "\n")

	tok := p.Tokenize(input)
	for _, secret := range []string{
		"Elian", "Maria", "Dave", "987654321098765432",
		"Elian's AppleTV", "Dave Pixel 9", "dev-123", "media-box.lan",
		"127.0.0.1", "100.64.0.1", "100.127.255.254", "10.10.0.2", "203.0.113.42", "100.63.255.255", "::1",
		"alice@example.com",
	} {
		if strings.Contains(strings.ToLower(tok), strings.ToLower(secret)) {
			t.Errorf("Tokenize leaked %q in:\n%s", secret, tok)
		}
	}
	for _, want := range []string{
		"Reported by: user-1",
		"user-2 via seerr",
		"user-1 and user-2 saw buffering",
		`Authentication request for "user-1" has succeeded`,
		"User policy for user-3.",
		"ip-1 (loopback)",
		"(cgnat)",
		"(private)",
		"(public)",
		"device-1",
		"email-1",
		"host-1",
		`Jellyfin 10.11.3.0 version: "10.11.3.0" v 10.11.3.0 dotted=1.2.3.4.5`,
		"ffmpeg time=00:01:40.00 bitrate=89144535 1920x1080 speed=18.9x 2026-12-17T21:00:00Z",
	} {
		if !strings.Contains(tok, want) {
			t.Errorf("Tokenize missing %q in:\n%s", want, tok)
		}
	}
	if again := p.Tokenize(tok); again != tok {
		t.Errorf("Tokenize not idempotent:\nfirst:  %s\nsecond: %s", tok, again)
	}

	reloaded := agent.LoadPseudonymizer(p.Entries())
	detok := reloaded.Detokenize(
		"user-1 on device-1 from ip-1 (loopback) and bare ip-1 plus user-3 on host-1 emailed email-1",
	)
	for _, want := range []string{
		"Elian on Elian's AppleTV from 127.0.0.1 and bare 127.0.0.1 plus Dave on media-box.lan emailed alice@example.com",
	} {
		if detok != want {
			t.Errorf("Detokenize = %q, want %q", detok, want)
		}
	}
}

func TestPseudonymizer_IPv4PunctuationAndVersionBoundaries(t *testing.T) {
	t.Parallel()
	p := agent.NewPseudonymizer()
	cases := []struct {
		in   string
		want string
	}{
		{in: "from 73.12.4.9.", want: "from ip-1 (public)."},
		{in: "(10.0.0.5).", want: "(ip-2 (private))."},
		{in: "RemoteIP: 192.168.0.12.", want: "RemoteIP: ip-3 (private)."},
		{in: "1.2.3.4.5", want: "1.2.3.4.5"},
		{in: "Jellyfin 10.11.3.0", want: "Jellyfin 10.11.3.0"},
	}
	for _, tc := range cases {
		if got := p.Tokenize(tc.in); got != tc.want {
			t.Errorf("Tokenize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func newPrivacyJellyfinServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"Id": "u-1", "Name": "Elian"},
				{"Id": "u-2", "Name": "Dave"},
			})
		case r.URL.Path == "/Sessions":
			_ = json.NewEncoder(w).Encode([]client.Session{
				{
					ID:             "sess-elian",
					UserName:       "Elian",
					Client:         "Jellyfin Web",
					DeviceName:     "Elian's AppleTV",
					RemoteEndPoint: "127.0.0.1",
					NowPlayingItem: &client.SessionItem{ID: "item-k", Name: "Knightfall"},
					PlayState:      &client.SessionPlayState{PlayMethod: "Transcode"},
				},
				{
					ID:             "sess-dave",
					UserName:       "Dave",
					Client:         "Android TV",
					DeviceName:     "Dave's Pixel 9",
					RemoteEndPoint: "100.77.2.3",
					NowPlayingItem: &client.SessionItem{ID: "item-a", Name: "Andor"},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(client.PlaybackInfoResult{
				MediaSources: []client.MediaSource{{
					ID: "src-1", Path: "/data/movies/Knightfall.mkv", Bitrate: 89144535,
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newPrivacyLokiServer(t *testing.T, t0 time.Time, mu *sync.Mutex, seen *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		mu.Lock()
		*seen = append(*seen, query)
		mu.Unlock()
		var values [][]string
		if strings.Contains(query, `job!="jellyfin-transcode"`) {
			values = [][]string{
				{
					strconv.FormatInt(t0.Add(-5*time.Second).UnixNano(), 10),
					`[INF] Authentication request for "Elian" has succeeded. Device: "Elian's AppleTV", DeviceId: "dev-abc-999"`,
				},
				{
					strconv.FormatInt(t0.Add(-2*time.Second).UnixNano(), 10),
					`[INF] User policy for Elian. RemoteClientBitrateLimit: 20000000 RemoteIP: "127.0.0.1" IsInLocalNetwork: True`,
				},
				{
					strconv.FormatInt(t0.Add(-1*time.Second).UnixNano(), 10),
					`[INF] User Dave started playback DeviceName: "Dave's Pixel 9" RemoteEndPoint: 100.77.2.3`,
				},
			}
		} else {
			values = [][]string{
				{
					strconv.FormatInt(t0.UnixNano(), 10),
					`[INF] /usr/lib/jellyfin-ffmpeg/ffmpeg -i file:"/data/movies/Knightfall.mkv" -b:v 89144535 out.m3u8`,
				},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "streams",
				"result": []map[string]any{{
					"stream": map[string]string{"unit": "jellyfin.service", "job": "systemd-journal"},
					"values": values,
				}},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAgentRun_ReversiblePseudonymizationEndToEnd(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-3 * time.Minute)

	jfSrv := newPrivacyJellyfinServer(t)
	var lokiMu sync.Mutex
	var seenLokiQueries []string
	lokiSrv := newPrivacyLokiServer(t, t0, &lokiMu, &seenLokiQueries)

	var mu sync.Mutex
	var capturedBodies []string
	round := 0
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, string(rawBody))
		cur := round
		round++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch cur {
		case 0:
			const round0 = `{"id":"1","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant",` +
				`"tool_calls":[` +
				`{"id":"c1","type":"function","function":{"name":"jellyfin_sessions","arguments":"{}"}},` +
				`{"id":"c2","type":"function","function":{"name":"loki_query",` +
				`"arguments":"{\"units\":\"{unit=\\\"jellyfin.service\\\"}\",\"minutes_back\":30,` +
				`\"filters\":[\"Knightfall\",\"user-1\"]}"}}` +
				`]}}]}`
			_, _ = w.Write([]byte(round0))
		default:
			const diagArgs = `{` +
				`"root_cause":"Jellyfin reverse proxy local-network misconfiguration: user-1 on device-1 ` +
				`appeared as ip-1 (loopback) with IsInLocalNetwork=true, bypassing RemoteClientBitrateLimit",` +
				`"confidence":"high","primary_action":"manual_investigation","escalate_action":"manual_investigation",` +
				`"primary_reason":"Session for user-1 on device-1 hit ip-1 (loopback) instead of real client IP",` +
				`"requires_approval":true}`
			_, _ = w.Write([]byte(toolCallResponse("complete_diagnosis", diagArgs)))
		}
	}))
	t.Cleanup(llmSrv.Close)

	lokiClient, err := client.NewLoki(lokiSrv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(filepath.Join(t.TempDir(), "privacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	jrnl := journal.New(database)
	inc := seedPrivacyIncident(t, database, jrnl, t0)

	cfg := openai.DefaultConfig("test-key")
	cfg.BaseURL = llmSrv.URL
	disp := &agent.Dispatcher{
		Jellyfin: client.NewJellyfin(jfSrv.URL, "k"),
		Loki:     lokiClient,
	}
	ag := agent.New(openai.NewClientWithConfig(cfg), "test-model", disp, database, jrnl, slog.New(slog.DiscardHandler))

	exit := ag.Run(context.Background(), inc, nil, newRecGate(database, inc))
	if exit.State != agent.RunConcluded || exit.Finding == nil {
		t.Fatalf("exit state = %s, finding = %+v, err = %v; want RunConcluded", exit.State, exit.Finding, exit.Err)
	}
	assertPrivacyRunOutputs(t, database, jrnl, inc.ID, exit, capturedBodies, &lokiMu, &seenLokiQueries)
}

func seedPrivacyIncident(t *testing.T, database *db.DB, jrnl *journal.Journal, t0 time.Time) *db.Incident {
	t.Helper()
	inc := &db.Incident{
		Status:         db.StatusOpen,
		Source:         "discord",
		ReportedBy:     "Elian",
		What:           agent.WhatBuffering,
		Title:          "Knightfall",
		JellyfinItemID: "item-k",
		Details:        "Hi, Elian here on Elian's AppleTV, ip 203.0.113.42, tailscale 100.88.1.4",
		CreatedAt:      t0,
	}
	lifecycletest.Incident(t, database, inc)
	if err := database.AddReporter(t.Context(), inc.ID, "Maria", "seerr", "987654321098765432"); err != nil {
		t.Fatal(err)
	}
	foldedPayload, _ := json.Marshal(db.FoldedReport{
		Reporter: "Maria", Source: "seerr", DiscordUserID: "987654321098765432",
		What: agent.WhatBuffering, Title: "Knightfall",
		Details: "Maria also buffering from 203.0.113.42", At: t0.Add(time.Minute),
	})
	if err := jrnl.Append(t.Context(), &db.Event{
		IncidentID: inc.ID,
		Kind:       "reporter_added",
		Payload:    foldedPayload,
	}); err != nil {
		t.Fatal(err)
	}
	return inc
}

func assertPrivacyRunOutputs(
	t *testing.T, database *db.DB, jrnl *journal.Journal, incID string,
	exit agent.RunExit, capturedBodies []string, lokiMu *sync.Mutex, seenLokiQueries *[]string,
) {
	t.Helper()
	if len(capturedBodies) < 2 {
		t.Fatalf("captured %d LLM requests, want >= 2", len(capturedBodies))
	}
	allSent := strings.Join(capturedBodies, "\n")
	for _, secret := range []string{
		"Elian", "Maria", "Dave", "987654321098765432",
		"Elian's AppleTV", "Dave's Pixel 9", "dev-abc-999",
		"127.0.0.1", "203.0.113.42", "100.88.1.4", "100.77.2.3",
		"sess-elian", "sess-dave",
	} {
		if strings.Contains(strings.ToLower(allSent), strings.ToLower(secret)) {
			t.Errorf("outgoing LLM request leaked %q", secret)
		}
	}
	for _, want := range []string{
		"user-1", "device-1", "ip-1 (loopback)", `\"is_reporter\":true`, `\"remote_limit_bypassed\":true`,
	} {
		if !strings.Contains(allSent, want) {
			t.Errorf("outgoing LLM request missing preserved signal %q", want)
		}
	}
	lokiMu.Lock()
	joinedLoki := strings.Join(*seenLokiQueries, "\n")
	lokiMu.Unlock()
	if !strings.Contains(joinedLoki, "Elian") || strings.Contains(joinedLoki, "user-1") {
		t.Errorf("tool call did not detokenize user-1 -> Elian before calling loki_query; queries:\n%s", joinedLoki)
	}
	assertPrivacyFindingAndTranscript(t, database, jrnl, incID, exit)
}

func assertPrivacyFindingAndTranscript(
	t *testing.T, database *db.DB, jrnl *journal.Journal, incID string, exit agent.RunExit,
) {
	t.Helper()
	for _, field := range []string{exit.Finding.RootCause, exit.Finding.PrimaryReason} {
		if !strings.Contains(field, "Elian") || !strings.Contains(field, "Elian's AppleTV") ||
			!strings.Contains(field, "127.0.0.1") {
			t.Errorf("finding field not detokenized: %q", field)
		}
	}
	storedConv, _, convErr := jrnl.ConversationRun(t.Context(), incID)
	if convErr != nil || len(storedConv) == 0 {
		t.Fatalf("ConversationRun = %d, err = %v", len(storedConv), convErr)
	}
	storedJSON, _ := json.Marshal(storedConv)
	if strings.Contains(string(storedJSON), "Elian") || strings.Contains(string(storedJSON), "203.0.113.42") {
		t.Errorf("stored transcript should stay tokenized, got raw PII in: %s", storedJSON)
	}
	persisted, pErr := database.ListIncidentPseudonyms(t.Context(), incID)
	if pErr != nil || len(persisted) == 0 {
		t.Fatalf("ListIncidentPseudonyms = %+v, err = %v", persisted, pErr)
	}
	reloaded := agent.LoadPseudonymizer(persisted)
	if got := reloaded.TokenForUser("Elian"); got != "user-1" {
		t.Errorf("reloaded pseudonym for Elian = %q, want user-1 (stable across reruns)", got)
	}
	detokJSON, _ := json.Marshal(reloaded.DetokenizeMessages(storedConv))
	if !strings.Contains(string(detokJSON), "Elian") || !strings.Contains(string(detokJSON), "203.0.113.42") {
		t.Errorf("detokenized transcript missing real values: %s", detokJSON)
	}
}

func TestControlReviewerAndSummarizer_ReversiblePseudonymization(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		const reply = `{"id":"1","choices":[{"finish_reason":"stop","message":{"role":"assistant",` +
			`"content":"{\"verdict\":\"approve\",\"reason\":\"Confirmed for user-1 on device-1 ` +
			`from ip-1 (public)\"}"}}]}`
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)

	cfg := openai.DefaultConfig("k")
	cfg.BaseURL = srv.URL
	llm := openai.NewClientWithConfig(cfg)

	ctrl := agent.NewControlReviewer(llm, "m", slog.New(slog.DiscardHandler))
	verdict, err := ctrl.Review(t.Context(), agent.ControlReviewInput{
		Title:           "Knightfall",
		UserDescription: "Elian buffering from 203.0.113.42 on DeviceName: Elian's AppleTV",
		Proposal:        "escalate",
		Reporters:       []string{"Elian"},
	})
	if err != nil {
		t.Fatalf("control review: %v", err)
	}
	if !strings.Contains(verdict.Reason, "Elian") ||
		!strings.Contains(verdict.Reason, "Elian's AppleTV") ||
		!strings.Contains(verdict.Reason, "203.0.113.42") {
		t.Errorf("control verdict reason not detokenized: %q", verdict.Reason)
	}

	sum := agent.NewSummarizer(llm, "m")
	out, err := sum.Complete(t.Context(), "system",
		`User policy for Dave. RemoteIP: "100.88.1.4" Device: "Dave's Pixel 9"`)
	if err != nil {
		t.Fatalf("summarizer: %v", err)
	}
	if !strings.Contains(out, "Dave") || !strings.Contains(out, "Dave's Pixel 9") {
		t.Errorf("summarizer output not detokenized: %q", out)
	}

	all := strings.Join(bodies, "\n")
	for _, secret := range []string{"Elian", "Dave", "203.0.113.42", "100.88.1.4", "Elian's AppleTV", "Dave's Pixel 9"} {
		if strings.Contains(strings.ToLower(all), strings.ToLower(secret)) {
			t.Errorf("control/summarizer leaked %q in:\n%s", secret, all)
		}
	}
}
