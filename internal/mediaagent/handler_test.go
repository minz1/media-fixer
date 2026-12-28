package mediaagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minz1/mendarr/internal/mediaagent"
	"github.com/minz1/mendarr/internal/mediaagentapi"
)

func TestRealOps_DiskUsage_AbsentPath(t *testing.T) {
	t.Parallel()
	ops := mediaagent.NewRealOps([]string{"/nonexistent/path/that/cannot/exist"})
	result, err := ops.DiskUsage()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Mounts) != 1 {
		t.Fatalf("expected 1 mount entry, got %d", len(result.Mounts))
	}
	m := result.Mounts[0]
	if m.Accessible {
		t.Error("expected Accessible=false for non-existent path")
	}
	if m.IsMountPoint {
		t.Error("expected IsMountPoint=false for non-existent path")
	}
	if m.TotalBytes != 0 || m.UsedBytes != 0 || m.AvailableBytes != 0 {
		t.Errorf("expected zero bytes for non-existent path, got total=%d", m.TotalBytes)
	}
}

func TestRealOps_DiskUsage_PlainDirAccessibleButNotMountPoint(t *testing.T) {
	t.Parallel()
	// A plain directory on the root FS is the /data case that bug 4 got wrong:
	// it is Accessible with real byte counts, but it is NOT a mount point. Both
	// signals must reflect that independently.
	dir := t.TempDir()
	ops := mediaagent.NewRealOps([]string{dir})
	result, err := ops.DiskUsage()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Mounts) != 1 {
		t.Fatalf("expected 1 mount entry, got %d", len(result.Mounts))
	}
	m := result.Mounts[0]
	if !m.Accessible {
		t.Error("expected Accessible=true for a real directory")
	}
	if m.IsMountPoint {
		t.Error("expected IsMountPoint=false for a plain dir that is not a mount target")
	}
	if m.TotalBytes == 0 {
		t.Error("expected non-zero TotalBytes for a real filesystem path")
	}
}

func TestRealOps_DiskUsage_KnownKernelMountIsMountPoint(t *testing.T) {
	t.Parallel()
	// /proc is always a mount point on Linux — pins the IsMountPoint signal itself.
	ops := mediaagent.NewRealOps([]string{"/proc"})
	result, err := ops.DiskUsage()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Mounts) != 1 {
		t.Fatalf("expected 1 mount entry, got %d", len(result.Mounts))
	}
	m := result.Mounts[0]
	if !m.Accessible {
		t.Error("expected Accessible=true for /proc")
	}
	if !m.IsMountPoint {
		t.Error("expected IsMountPoint=true for /proc")
	}
}

// listDirByName runs ListDir on root and returns its entries keyed by name.
func listDirByName(t *testing.T, root string) map[string]mediaagentapi.ListDirEntry {
	t.Helper()
	ops := mediaagent.NewRealOps([]string{root})
	result, err := ops.ListDir(root)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]mediaagentapi.ListDirEntry, len(result.Entries))
	for _, e := range result.Entries {
		byName[e.Name] = e
	}
	return byName
}

func TestRealOps_ListDir_ReportsSymlinkTarget(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := "/mnt/decypharr/__all__/Some.Torrent/video.mkv"
	if err := os.Symlink(target, filepath.Join(root, "episode.mkv")); err != nil {
		t.Fatal(err)
	}

	link := listDirByName(t, root)["episode.mkv"]
	if !link.IsSymlink {
		t.Error("expected episode.mkv to be a symlink")
	}
	if link.Target != target {
		t.Errorf("target: got %q want %q", link.Target, target)
	}
}

func TestRealOps_ListDir_RegularFileNotSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "regular.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := listDirByName(t, root)["regular.txt"]
	if reg.IsSymlink {
		t.Error("regular.txt should not be a symlink")
	}
	if reg.Target != "" {
		t.Errorf("regular file should have no target, got %q", reg.Target)
	}
}

// TestRealOps_DDTest_MissingFile_SetsNotFound is the direct regression test
// for the ENOENT/EIO conflation: a file that simply doesn't exist must set
// NotFound:true, structurally distinguishing "content was never downloaded"
// from an I/O error on a file that does exist — the Rick and Morty S09E09
// incident got exactly this error and, with no structured signal, concluded
// "FUSE serving stale paths" instead of checking Sonarr.
func TestRealOps_DDTest_MissingFile_SetsNotFound(t *testing.T) {
	t.Parallel()
	ops := mediaagent.NewRealOps([]string{"/nonexistent"})

	result, err := ops.DDTest(t.Context(), "/nonexistent/path/that/cannot/exist.mkv")
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if !result.NotFound {
		t.Errorf("expected NotFound=true for a missing file, got %+v", result)
	}
	if result.Error == "" {
		t.Error("expected a non-empty error message")
	}
}

// TestRealOps_DDTest_MissingParentDirectory_SetsNotFound covers the other
// half of the bug: a file whose PARENT directory doesn't exist (the season
// folder itself is gone) must also set NotFound:true — [os.Stat] reports this
// identically to a missing file, and this is the shape list_directory
// returning "no such file or directory" on a whole torrent folder took in
// production.
func TestRealOps_DDTest_MissingParentDirectory_SetsNotFound(t *testing.T) {
	t.Parallel()
	ops := mediaagent.NewRealOps([]string{"/nonexistent"})

	result, err := ops.DDTest(t.Context(), "/nonexistent/season/folder/episode.mkv")
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if !result.NotFound {
		t.Errorf("expected NotFound=true when the parent directory doesn't exist, got %+v", result)
	}
}

// TestRealOps_DDTest_Directory_NotFoundFalse confirms a path that DOES exist
// but is a directory (not a file) is a distinct case from ENOENT — it must
// not be reported as NotFound.
func TestRealOps_DDTest_Directory_NotFoundFalse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ops := mediaagent.NewRealOps([]string{root})

	result, err := ops.DDTest(t.Context(), root)
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if result.NotFound {
		t.Error("a directory that exists should not be reported as NotFound")
	}
	if result.Error == "" {
		t.Error("expected an error explaining the path is a directory")
	}
}

// TestRealOps_DDTest_ReadableFile_NoErrorNoNotFound confirms the healthy
// path reports neither an error nor NotFound.
func TestRealOps_DDTest_ReadableFile_NoErrorNoNotFound(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ops := mediaagent.NewRealOps([]string{root})
	path := filepath.Join(root, "video.mkv")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := ops.DDTest(t.Context(), path)
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if result.NotFound || result.Error != "" {
		t.Errorf("expected a clean read, got %+v", result)
	}
	if result.BytesRead == 0 {
		t.Error("expected BytesRead > 0")
	}
}

// TestRealOps_PathAllowlistRejectsTraversal is the regression test for the
// media-agent traversal hole: the allowlist ran [strings.HasPrefix] against the
// raw request string, so a path merely *starting* with an allowed root passed
// and was then resolved by [os.ReadDir]. Paths reach these calls from LLM
// output, so this was directly model-steerable.
func TestRealOps_PathAllowlistRejectsTraversal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ops := mediaagent.NewRealOps([]string{root})

	escapes := []string{
		root + "/../../etc",
		root + "/..",
		filepath.Join(root, "..", filepath.Base(root)+"-sibling"),
	}
	for _, p := range escapes {
		if _, err := ops.ListDir(p); err == nil {
			t.Errorf("ListDir(%q) was allowed; it resolves outside the mount roots", p)
		}
		if _, err := ops.DDTest(t.Context(), p+"/file.mkv"); err == nil {
			t.Errorf("DDTest(%q) was allowed; it resolves outside the mount roots", p)
		}
	}

	// A legitimate path containing ".." that still lands inside the root is
	// fine — the guard is about where it resolves, not the literal characters.
	inside := filepath.Join(root, "sub", "..")
	if _, err := ops.ListDir(inside); err != nil {
		t.Errorf("ListDir(%q) rejected a path that resolves inside the root: %v", inside, err)
	}
}

// TestBearerAuth_RequiresTheBearerScheme pins the CutPrefix ok check: the
// discarded result meant a bare "Authorization: <token>" authenticated
// identically to a correctly-formed bearer header.
func TestBearerAuth_RequiresTheBearerScheme(t *testing.T) {
	t.Parallel()
	h := mediaagent.NewHandler(&allowAllOps{}, "sekrit", slog.New(slog.DiscardHandler))

	cases := map[string]int{
		"Bearer sekrit": http.StatusOK,
		"sekrit":        http.StatusUnauthorized,
		"Bearer wrong":  http.StatusUnauthorized,
		"":              http.StatusUnauthorized,
	}
	for header, want := range cases {
		req := httptest.NewRequest(http.MethodGet, "/disk", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Authorization %q: status = %d, want %d", header, rec.Code, want)
		}
	}
}

// allowAllOps is a do-nothing Ops so the auth middleware can be exercised
// without touching the filesystem.
type allowAllOps struct{}

func (allowAllOps) DDTest(context.Context, string) (*mediaagentapi.DDTestResult, error) {
	return &mediaagentapi.DDTestResult{}, nil
}
func (allowAllOps) ProbeStreams(context.Context, string) (*mediaagentapi.ProbeResult, error) {
	return &mediaagentapi.ProbeResult{}, nil
}
func (allowAllOps) Restart(context.Context, string) error { return nil }
func (allowAllOps) DiskUsage() (*mediaagentapi.DiskResult, error) {
	return &mediaagentapi.DiskResult{}, nil
}
func (allowAllOps) ListDir(string) (*mediaagentapi.ListDirResult, error) {
	return &mediaagentapi.ListDirResult{}, nil
}
func (allowAllOps) StuckReads() (*mediaagentapi.StuckReadsResult, error) {
	return &mediaagentapi.StuckReadsResult{Readers: []mediaagentapi.StuckReader{}}, nil
}

type stuckReadsOps struct {
	allowAllOps

	result *mediaagentapi.StuckReadsResult
	err    error
}

func (s stuckReadsOps) StuckReads() (*mediaagentapi.StuckReadsResult, error) {
	return s.result, s.err
}

func TestStuckReadsRoute(t *testing.T) {
	t.Parallel()
	want := mediaagentapi.StuckReadsResult{Readers: []mediaagentapi.StuckReader{
		{PID: 10, TID: 11, Start: 12, Comm: "ffprobe", Switches: 3, Path: "/mnt/x.mkv", Via: "fd"},
	}}
	do := func(ops mediaagent.Ops, auth string) *httptest.ResponseRecorder {
		h := mediaagent.NewHandler(ops, "sekrit", slog.New(slog.DiscardHandler))
		req := httptest.NewRequest(http.MethodGet, "/stuck-reads", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := do(stuckReadsOps{result: &want}, "Bearer sekrit")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got mediaagentapi.StuckReadsResult
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Readers) != 1 || got.Readers[0] != want.Readers[0] {
		t.Errorf("readers = %+v, want %+v", got.Readers, want.Readers)
	}

	rec = do(stuckReadsOps{result: &want}, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no bearer: status = %d, want 401", rec.Code)
	}

	rec = do(stuckReadsOps{err: errors.New("proc unreadable")}, "Bearer sekrit")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("error: status = %d, want 500", rec.Code)
	}
	var e mediaagentapi.ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&e); err != nil {
		t.Fatal(err)
	}
	if e.Error != "proc unreadable" {
		t.Errorf("error = %q", e.Error)
	}
}

func TestRealOps_DDTestAt_SeeksAndReportsSize(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ops := mediaagent.NewRealOps([]string{root})
	path := filepath.Join(root, "video.mkv")
	payload := make([]byte, 8192)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := ops.DDTestAt(t.Context(), path, 2048)
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if result.Error != "" || result.NotFound {
		t.Fatalf("unexpected error result: %+v", result)
	}
	if result.OffsetBytes != 2048 {
		t.Errorf("OffsetBytes = %d, want 2048", result.OffsetBytes)
	}
	if result.FileSize != 8192 {
		t.Errorf("FileSize = %d, want 8192", result.FileSize)
	}
	if result.BytesRead != 6144 {
		t.Errorf("BytesRead = %d, want 6144", result.BytesRead)
	}
}

func TestHandler_DDTest_NegativeOffsetRejected(t *testing.T) {
	t.Parallel()
	h := mediaagent.NewHandler(allowAllOps{}, "sekrit", slog.New(slog.DiscardHandler))
	req := httptest.NewRequest(
		http.MethodPost,
		"/dd-test",
		strings.NewReader(`{"path":"/mnt/a.mkv","offset_bytes":-1}`),
	)
	req.Header.Set("Authorization", "Bearer sekrit")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("negative offset status = %d, want 400", rec.Code)
	}
}
