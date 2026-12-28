package mediaagent

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/minz1/mendarr/internal/mediaagentapi"
)

const (
	skippedComm      = "decypharr"
	statStateIdx     = 0
	statStartIdx     = 19
	schedSwitchesIdx = 2
	firstArgField    = 1
	secondArgField   = 2
)

func readFDField(nr string) (int, bool) {
	return readFDFieldForArch(runtime.GOARCH, nr)
}

func readFDFieldForArch(arch, nr string) (int, bool) {
	switch arch {
	case "amd64":
		switch nr {
		case "0", "17", "19", "187", "275", "295", "327":
			return firstArgField, true
		case "40":
			return secondArgField, true
		}
	case "arm64":
		switch nr {
		case "63", "65", "67", "69", "76", "213", "286":
			return firstArgField, true
		case "71":
			return secondArgField, true
		}
	}
	return 0, false
}

func knownSyscallArch(arch string) bool {
	return arch == "amd64" || arch == "arm64"
}

func (o *RealOps) StuckReads() (*mediaagentapi.StuckReadsResult, error) {
	if _, err := os.ReadFile(filepath.Join(o.procRoot, "self", "schedstat")); err != nil {
		return nil, fmt.Errorf("schedstat unavailable: %w", err)
	}

	res := &mediaagentapi.StuckReadsResult{Readers: []mediaagentapi.StuckReader{}}
	for _, pid := range numericDirs(o.procRoot) {
		for _, tid := range numericDirs(filepath.Join(o.procRoot, strconv.Itoa(pid), "task")) {
			if r, ok := o.scanTask(pid, tid); ok {
				res.Readers = append(res.Readers, r)
			}
		}
	}
	return res, nil
}

func numericDirs(dir string) []int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var ids []int
	for _, e := range entries {
		if n, convErr := strconv.Atoi(e.Name()); convErr == nil && n >= 0 {
			ids = append(ids, n)
		}
	}
	return ids
}

func (o *RealOps) scanTask(pid, tid int) (mediaagentapi.StuckReader, bool) {
	dir := filepath.Join(o.procRoot, strconv.Itoa(pid), "task", strconv.Itoa(tid))
	statRaw, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return mediaagentapi.StuckReader{}, false
	}
	comm, state, start, ok := parseStat(string(statRaw))
	if !ok || state != "D" || comm == skippedComm {
		return mediaagentapi.StuckReader{}, false
	}
	schedRaw, err := os.ReadFile(filepath.Join(dir, "schedstat"))
	if err != nil {
		return mediaagentapi.StuckReader{}, false
	}
	sched := strings.Fields(string(schedRaw))
	if len(sched) <= schedSwitchesIdx {
		return mediaagentapi.StuckReader{}, false
	}
	switches, err := strconv.ParseUint(sched[schedSwitchesIdx], 10, 64)
	if err != nil {
		return mediaagentapi.StuckReader{}, false
	}
	path, via := o.taskFile(pid, dir)
	if path == "" {
		return mediaagentapi.StuckReader{}, false
	}
	return mediaagentapi.StuckReader{
		PID: pid, TID: tid, Start: start, Comm: comm, Switches: switches, Path: path, Via: via,
	}, true
}

func parseStat(s string) (string, string, uint64, bool) {
	open, closeIdx := strings.Index(s, "("), strings.LastIndex(s, ")")
	if open < 0 || closeIdx < open {
		return "", "", 0, false
	}
	fields := strings.Fields(s[closeIdx+1:])
	if len(fields) <= statStartIdx {
		return "", "", 0, false
	}
	start, err := strconv.ParseUint(fields[statStartIdx], 10, 64)
	if err != nil {
		return "", "", 0, false
	}
	return s[open+1 : closeIdx], fields[statStateIdx], start, true
}

func blockedSyscall(taskDir string) ([]string, bool) {
	raw, err := os.ReadFile(filepath.Join(taskDir, "syscall"))
	if err != nil {
		return nil, false
	}
	f := strings.Fields(string(raw))
	if len(f) == 0 || f[0] == "running" || f[0] == "-1" {
		return nil, false
	}
	return f, true
}

func readFD(call []string) (string, bool) {
	field, ok := readFDField(call[0])
	if !ok || len(call) <= field {
		return "", false
	}
	n, err := strconv.ParseInt(call[field], 0, 64)
	if err != nil || n < 0 {
		return "", false
	}
	return strconv.FormatInt(n, 10), true
}

func (o *RealOps) taskFile(pid int, taskDir string) (string, string) {
	fdDir := filepath.Join(o.procRoot, strconv.Itoa(pid), "fd")
	if call, blocked := blockedSyscall(taskDir); blocked && knownSyscallArch(runtime.GOARCH) {
		if n, reads := readFD(call); reads {
			if p := o.mediaLink(filepath.Join(fdDir, n)); p != "" {
				return p, "syscall"
			}
		}
		return "", ""
	}
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return "", ""
	}
	var found []string
	for _, e := range entries {
		if p := o.mediaLink(filepath.Join(fdDir, e.Name())); p != "" && !slices.Contains(found, p) {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return "", ""
	}
	return found[0], "fd"
}

func (o *RealOps) mediaLink(link string) string {
	target, err := os.Readlink(link)
	if err != nil || !strings.HasPrefix(target, "/") || strings.HasSuffix(target, " (deleted)") {
		return ""
	}
	clean, err := o.resolveUnderMounts(target)
	if err != nil {
		return ""
	}
	return clean
}
