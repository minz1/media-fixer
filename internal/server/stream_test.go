package server_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/incident"
	"github.com/minz1/mediafixer/internal/incident/lifecycle"
	"github.com/minz1/mediafixer/internal/incident/lifecycletest"
	"github.com/minz1/mediafixer/internal/journal"
	"github.com/minz1/mediafixer/internal/server"
)

// TestDashboardTemplates_HxSSEAttributesHaveTheirExtensionLoaded is the
// regression test for the live-update outage: htmx 4 implements
// hx-sse:connect / hx-sse:close / <hx-partial> in dist/ext/hx-sse.js, NOT in
// htmx core. The dashboard shipped for weeks with the attributes present and
// the extension absent, so every hx-sse attribute was inert, no browser ever
// opened the stream, and the whole of stream.go was unreachable in production
// — while every server-side SSE test kept passing, because the gap was
// entirely on the client.
//
// Asserted as an implication (uses hx-sse ⇒ loads the extension) rather than
// a flat "this script tag exists" so it keeps holding if the attributes move
// to another template or are dropped altogether.
func TestDashboardTemplates_HxSSEAttributesHaveTheirExtensionLoaded(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)

	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "tester",
		What: "cant_play", Title: "Stream Fixture",
	}
	lifecycletest.Incident(t, database, inc)

	for _, path := range []string{
		"/media/",
		"/media/incidents/" + inc.ID,
		"/media/incidents/" + inc.ID + "/transcript",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		body := rec.Body.String()
		if !strings.Contains(body, "hx-sse:") {
			continue
		}
		if !strings.Contains(body, "ext/hx-sse.js") {
			t.Errorf("%s uses hx-sse attributes but never loads the hx-sse extension: "+
				"every hx-sse attribute on the page is inert", path)
		}
	}
}

// TestServerStart_ShutdownDoesNotHangOnOpenSSEConnection pins the shutdown
// fix. [http.Server.Shutdown] does not cancel in-flight request contexts, and
// the SSE handlers block until their request context is done — so before
// Server.shutdown existed, one open dashboard tab made Shutdown block
// forever and systemd SIGKILLed the unit at TimeoutStopSec on every deploy.
//
// The assertion is deliberately well under shutdownGrace: passing on the
// timeout alone would mean the handlers rode out the full grace period rather
// than observing the shutdown signal.
func TestServerStart_ShutdownDoesNotHangOnOpenSSEConnection(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	srv := newDashboardTestServerOnAddr(t, addr)
	srv.UseListenerForTest(listener)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	base := "http://" + addr
	hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	waitForServer(t, hc, base+"/media/")

	// Open a real SSE connection and leave it open. The handler is now parked
	// in its select loop, which is exactly the state that used to wedge
	// Shutdown.
	streamCtx, streamCancel := context.WithCancel(t.Context())
	defer streamCancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, base+"/media/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE stream status = %d, want 200", resp.StatusCode)
	}
	// Read the first event so we know the handler is past startSSE and
	// actually sitting in the select loop, not still setting up.
	buf := make([]byte, 1)
	if _, err = resp.Body.Read(buf); err != nil {
		t.Fatalf("read first SSE byte: %v", err)
	}

	cancel()

	select {
	case err = <-done:
		if err != nil {
			t.Errorf("Start returned %v, want nil after clean shutdown", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return within 3s with an SSE connection open: " +
			"shutdown is blocked on the streaming handler")
	}
}

// waitForServer blocks until the server answers, so the test never races
// ListenAndServe's bind.
func waitForServer(t *testing.T, hc *http.Client, url string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		resp, err := hc.Do(req)
		if err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server at %s never became ready", url)
}

// newDashboardTestServerOnAddr is newDashboardTestServer bound to a concrete
// address, so a test can drive Start/Shutdown against a real listener rather
// than only the in-memory Handler.
func newDashboardTestServerOnAddr(t *testing.T, addr string) *server.Server {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "test-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	discard := slog.New(slog.DiscardHandler)
	jrnl := journal.New(database)
	svc := incident.NewService(context.Background(), database, jrnl, nil, nil, nil, &stubNotifier{}, discard)
	t.Cleanup(func() { stopService(t, svc) })
	srv, err := server.New(addr, "/media", database, jrnl, svc, discard)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

type gatedSSEWriter struct {
	header     http.Header
	once       sync.Once
	firstWrite chan struct{}
	proceed    chan struct{}
	flushes    chan struct{}
}

func newGatedSSEWriter() *gatedSSEWriter {
	return &gatedSSEWriter{
		header:     http.Header{},
		firstWrite: make(chan struct{}),
		proceed:    make(chan struct{}),
		flushes:    make(chan struct{}, 64),
	}
}

func (g *gatedSSEWriter) Header() http.Header { return g.header }

func (g *gatedSSEWriter) WriteHeader(int) {}

func (g *gatedSSEWriter) Write(p []byte) (int, error) {
	g.once.Do(func() {
		close(g.firstWrite)
		<-g.proceed
	})
	return len(p), nil
}

func (g *gatedSSEWriter) Flush() { g.flushes <- struct{}{} }

func (g *gatedSSEWriter) waitFlushes(n int) bool {
	timeout := time.After(2 * time.Second)
	for range n {
		select {
		case <-g.flushes:
		case <-timeout:
			return false
		}
	}
	return true
}

func eventDuringFirstRender(t *testing.T, path string) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "test-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	database, err := db.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	discard := slog.New(slog.DiscardHandler)
	jrnl := journal.New(database)
	svc := incident.NewService(context.Background(), database, jrnl, nil, nil, nil, &stubNotifier{}, discard)
	t.Cleanup(func() { stopService(t, svc) })
	srv, err := server.New(":0", "/media", database, jrnl, svc, discard)
	if err != nil {
		t.Fatal(err)
	}

	inc := &db.Incident{
		Status: db.StatusOpen, Source: "discord", ReportedBy: "tester", What: "cant_play", Title: "Race",
	}
	lifecycletest.Incident(t, database, inc)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newGatedSSEWriter()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, strings.ReplaceAll(path, "{id}", inc.ID), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(w, req)
	}()

	select {
	case <-w.firstWrite:
	case <-time.After(2 * time.Second):
		close(w.proceed)
		t.Fatal("first render never wrote")
	}
	ev := &db.Event{IncidentID: inc.ID, Kind: string(journal.KindStatusChanged), Payload: json.RawMessage(`{}`)}
	if err = jrnl.Append(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	close(w.proceed)

	if !w.waitFlushes(3) {
		t.Errorf("an event published during the first render never reached the stream")
	}
	cancel()
	<-done
}

func TestD4_5_IncidentStreamKeepsEventDuringFirstRender(t *testing.T) {
	t.Parallel()
	eventDuringFirstRender(t, "/media/incidents/{id}/events")
}

func TestD4_13_IndexStreamKeepsEventDuringFirstRender(t *testing.T) {
	t.Parallel()
	eventDuringFirstRender(t, "/media/events")
}

func TestStream_CoalescesAdjacentQueuedEvents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
	}{
		{"incident", "/media/incidents/{id}/events"},
		{"index", "/media/events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, err := os.CreateTemp(t.TempDir(), "test-*.db")
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
			database, err := db.Open(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { database.Close() })
			discard := slog.New(slog.DiscardHandler)
			jrnl := journal.New(database)
			svc := incident.NewService(context.Background(), database, jrnl, nil, nil, nil, &stubNotifier{}, discard)
			t.Cleanup(func() { stopService(t, svc) })
			srv, err := server.New(":0", "/media", database, jrnl, svc, discard)
			if err != nil {
				t.Fatal(err)
			}

			inc := &db.Incident{
				Status: db.StatusOpen, Source: "discord", ReportedBy: "tester", What: "cant_play", Title: "Burst",
			}
			lifecycletest.Incident(t, database, inc)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := newGatedSSEWriter()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, strings.ReplaceAll(tc.path, "{id}", inc.ID), nil)
			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.Handler().ServeHTTP(w, req)
			}()

			select {
			case <-w.firstWrite:
			case <-time.After(2 * time.Second):
				close(w.proceed)
				t.Fatal("first render never wrote")
			}
			for range 8 {
				ev := &db.Event{
					IncidentID: inc.ID, Kind: string(journal.KindStatusChanged), Payload: json.RawMessage(`{}`),
				}
				if err = jrnl.Append(context.Background(), ev); err != nil {
					t.Fatal(err)
				}
			}
			close(w.proceed)

			if !w.waitFlushes(3) {
				t.Fatal("coalesced burst never triggered a re-render")
			}
			select {
			case <-w.flushes:
				t.Fatal("queued burst events were not coalesced into a single re-render")
			case <-time.After(sseQuietWindow):
			}
			cancel()
			<-done
		})
	}
}

func TestD4_11_TranscriptPageKeepsStream(t *testing.T) {
	t.Parallel()
	srv, database := newDashboardTestServer(t)
	s := lifecycletest.Seed(t, database, lifecycletest.Spec{Title: "Done", State: lifecycle.Resolved})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), sseEventDeadline)
	defer cancel()
	events := openSSEContext(ctx, t, ts, "/media/incidents/"+s.ID+"/events?full=1")
	first, ok := nextSSE(t, events, sseEventDeadline)
	if !ok || strings.Contains(first, "event: settled") || !strings.Contains(first, "incident-transcript") {
		t.Fatalf("first transcript render of a settled incident: %q", first)
	}
	if rec := do(
		t,
		srv,
		http.MethodPost,
		"/media/incidents/"+s.ID+"/rerun",
		versionForm(t, database, s.ID),
	); rec.Code != http.StatusSeeOther {
		t.Fatalf("rerun: %d %s", rec.Code, rec.Body.String())
	}
	next, ok := nextSSE(t, events, sseEventDeadline)
	if !ok || strings.Contains(next, "event: settled") || !strings.Contains(next, "incident-transcript") {
		t.Fatalf("the transcript page did not re-render on status_changed: %q", next)
	}
	for drained := false; !drained; {
		select {
		case ev, open := <-events:
			if !open {
				t.Fatal("the transcript stream closed before its ctx was done")
			}
			if strings.Contains(ev, "event: settled") {
				t.Fatalf("the transcript stream sent settled: %q", ev)
			}
		case <-time.After(sseQuietWindow):
			drained = true
		}
	}
	cancel()
	closed := time.After(sseEventDeadline)
	for {
		select {
		case _, open := <-events:
			if !open {
				return
			}
		case <-closed:
			t.Fatal("the transcript stream did not end on ctx done")
		}
	}
}
