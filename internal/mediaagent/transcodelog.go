package mediaagent

import (
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

const (
	defaultJellyfinLogDir   = "/var/log/jellyfin"
	transcodeLogPrefix      = "FFmpeg.Transcode-"
	transcodeLogSuffix      = ".log"
	defaultTranscodeMinutes = 120
	maxTranscodeMinutes     = 1440
	transcodeHeadBytes      = 16 * 1024
	transcodeTailBytes      = 32 * 1024
	maxTranscodeCmdRunes    = 1000
	maxProgressTailLines    = 15
	maxCandidateFiles       = 50
)

type transcodeCandidate struct {
	name    string
	modTime time.Time
	size    int64
}

func (o *RealOps) jellyfinLogDir() string {
	if o.JellyfinLogDir != "" {
		return o.JellyfinLogDir
	}
	return defaultJellyfinLogDir
}

func (o *RealOps) TranscodeLog(query string, sinceMinutes int) (*mediaagentapi.TranscodeLogResult, error) {
	if sinceMinutes <= 0 {
		sinceMinutes = defaultTranscodeMinutes
	}
	if sinceMinutes > maxTranscodeMinutes {
		sinceMinutes = maxTranscodeMinutes
	}
	dir := o.jellyfinLogDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &mediaagentapi.TranscodeLogResult{Found: false}, nil
		}
		return nil, err
	}
	defer root.Close()

	cutoff := time.Now().Add(-time.Duration(sinceMinutes) * time.Minute)
	candidates, err := listTranscodeCandidates(dir, root, cutoff)
	if err != nil {
		return nil, err
	}
	want := strings.ToLower(strings.TrimSpace(query))
	for _, cand := range candidates {
		res, matched, readErr := inspectTranscodeCandidate(root, cand, want)
		if readErr != nil {
			continue
		}
		if matched {
			return res, nil
		}
	}
	return &mediaagentapi.TranscodeLogResult{Found: false}, nil
}

func listTranscodeCandidates(dir string, root *os.Root, cutoff time.Time) ([]transcodeCandidate, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []transcodeCandidate
	for _, e := range entries {
		name := e.Name()
		if !isTranscodeLogName(name) {
			continue
		}
		info, statErr := root.Lstat(name)
		if statErr != nil || !info.Mode().IsRegular() || info.ModTime().Before(cutoff) {
			continue
		}
		out = append(out, transcodeCandidate{name: name, modTime: info.ModTime(), size: info.Size()})
	}
	slices.SortFunc(out, func(a, b transcodeCandidate) int {
		return b.modTime.Compare(a.modTime)
	})
	if len(out) > maxCandidateFiles {
		out = out[:maxCandidateFiles]
	}
	return out, nil
}

func isTranscodeLogName(name string) bool {
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return strings.HasPrefix(name, transcodeLogPrefix) && strings.HasSuffix(name, transcodeLogSuffix)
}

func inspectTranscodeCandidate(
	root *os.Root, cand transcodeCandidate, wantLower string,
) (*mediaagentapi.TranscodeLogResult, bool, error) {
	f, err := root.Open(cand.name)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	headBuf := make([]byte, min(cand.size, transcodeHeadBytes))
	hn, _ := io.ReadFull(f, headBuf)
	head := string(headBuf[:hn])
	if wantLower != "" &&
		!strings.Contains(strings.ToLower(cand.name), wantLower) &&
		!strings.Contains(strings.ToLower(head), wantLower) {
		return nil, false, nil
	}

	tail := head
	if cand.size > transcodeHeadBytes {
		offset := max(int64(0), cand.size-transcodeTailBytes)
		if _, seekErr := f.Seek(offset, io.SeekStart); seekErr == nil {
			tailBuf, readErr := io.ReadAll(io.LimitReader(f, transcodeTailBytes))
			if readErr == nil {
				tail = string(tailBuf)
			}
		}
	}

	cmdLine := extractFFmpegCommand(head)
	progress := extractProgressTail(tail)
	lastSpeed := ""
	for _, line := range slices.Backward(progress) {
		if sp := extractSpeedToken(line); sp != "" {
			lastSpeed = sp
			break
		}
	}
	return &mediaagentapi.TranscodeLogResult{
		Found:        true,
		File:         cand.name,
		ModTime:      cand.modTime.UTC(),
		CommandLine:  cmdLine,
		ProgressTail: progress,
		LastSpeed:    lastSpeed,
	}, true, nil
}

func extractFFmpegCommand(head string) string {
	for line := range strings.SplitSeq(head, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "ffmpeg") && strings.Contains(trimmed, " -i ") {
			return clipLogRunes(trimmed, maxTranscodeCmdRunes)
		}
	}
	for line := range strings.SplitSeq(head, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "/usr/") || strings.HasPrefix(trimmed, "/nix/store/") {
			if strings.Contains(trimmed, "ffmpeg") {
				return clipLogRunes(trimmed, maxTranscodeCmdRunes)
			}
		}
	}
	return ""
}

func extractProgressTail(tail string) []string {
	norm := string(bytes.ReplaceAll([]byte(tail), []byte("\r"), []byte("\n")))
	var lines []string
	for line := range strings.SplitSeq(norm, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "speed=") ||
			(strings.Contains(trimmed, "frame=") && strings.Contains(trimmed, "fps=")) {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) > maxProgressTailLines {
		lines = lines[len(lines)-maxProgressTailLines:]
	}
	return lines
}

func extractSpeedToken(line string) string {
	_, rest, ok := strings.Cut(line, "speed=")
	if !ok {
		return ""
	}
	fields := strings.Fields(strings.TrimLeft(rest, " "))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func clipLogRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
