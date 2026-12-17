package mediaagent_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/mediaagent"
	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

func TestRealOps_TranscodeLog_MatchesNewestAndParsesProgress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	oldLog := filepath.Join(dir, "FFmpeg.Transcode-2026-12-17_18-00-00_old.log")
	newLog := filepath.Join(dir, "FFmpeg.Transcode-2026-12-17_20-00-00_new.log")
	otherFile := filepath.Join(dir, "jellyfin.log")
	if err := os.WriteFile(oldLog, []byte(
		"/usr/lib/jellyfin-ffmpeg/ffmpeg -i /data/movies/Knightfall.mkv out.m3u8\n"+
			"frame=100 fps=50 speed=2.1x\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newLog, []byte(
		"{\"Protocol\":0}\n"+
			"/nix/store/abc-ffmpeg/bin/ffmpeg -i /data/movies/Knightfall.mkv -b:v 89144535 out.m3u8\n"+
			"frame=120 fps=60 q=-0.0 size=N/A time=00:00:05.00 bitrate=N/A speed=2.5x\r"+
			"frame=240 fps=92 q=-0.0 size=N/A time=00:00:10.00 bitrate=N/A speed=3.8x\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherFile, []byte("Knightfall secret line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(oldLog, now.Add(-10*time.Minute), now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newLog, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("Knightfall secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(dir, "FFmpeg.Transcode-2026-12-17_23-59-59_sym.log")
	if err := os.Symlink(outside, sym); err != nil {
		t.Fatal(err)
	}

	ops := mediaagent.NewRealOps([]string{dir})
	ops.JellyfinLogDir = dir

	res, err := ops.TranscodeLog("Knightfall", 120)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Found {
		t.Fatal("expected matching transcode log")
	}
	if res.File != filepath.Base(newLog) {
		t.Errorf("file = %q, want %q (must skip symlink and pick newest regular file)", res.File, filepath.Base(newLog))
	}
	if !strings.Contains(res.CommandLine, "-b:v 89144535") {
		t.Errorf("command_line = %q, want ffmpeg command", res.CommandLine)
	}
	if res.LastSpeed != "3.8x" {
		t.Errorf("last_speed = %q, want 3.8x", res.LastSpeed)
	}
	if len(res.ProgressTail) != 2 {
		t.Errorf("progress_tail = %+v, want 2 lines", res.ProgressTail)
	}

	miss, err := ops.TranscodeLog("NoSuchMovie", 120)
	if err != nil {
		t.Fatal(err)
	}
	if miss.Found {
		t.Errorf("expected Found=false for non-matching query, got %+v", miss)
	}

	h := mediaagent.NewHandler(ops, "sekrit", slog.New(slog.DiscardHandler))
	req := httptest.NewRequest(http.MethodGet, "/transcode-log?query=Knightfall&since_minutes=30", nil)
	req.Header.Set("Authorization", "Bearer sekrit")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var got mediaagentapi.TranscodeLogResult
	if decErr := json.NewDecoder(rec.Body).Decode(&got); decErr != nil {
		t.Fatal(decErr)
	}
	if !got.Found || got.LastSpeed != "3.8x" {
		t.Errorf("http result = %+v, want Found=true LastSpeed=3.8x", got)
	}
}
