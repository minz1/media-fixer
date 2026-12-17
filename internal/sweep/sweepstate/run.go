package sweepstate

import (
	"errors"
	"fmt"
)

type RunStatus string

const (
	Running     RunStatus = "running"
	Done        RunStatus = "done"
	Paused      RunStatus = "paused"
	Refused     RunStatus = "refused"
	Failed      RunStatus = "failed"
	Interrupted RunStatus = "interrupted"
	Crashed     RunStatus = "crashed"
)

type RunMeta struct {
	Stored      bool
	Settled     bool
	OK          bool
	AnchorsSlot bool
	Retryable   bool
	Tone        string
	Label       string
	Info        string
}

const (
	toneYellow  = "yellow"
	crashedInfo = "media-fixer stopped during this run; its counts weren't saved"
)

func RunStatuses() []RunStatus {
	return []RunStatus{Running, Done, Paused, Refused, Failed, Interrupted, Crashed}
}

func Meta(s RunStatus) RunMeta {
	label := string(s)
	switch s {
	case Running:
		return RunMeta{Stored: true, AnchorsSlot: true, Tone: "blue", Label: label}
	case Done:
		return RunMeta{Stored: true, Settled: true, OK: true, AnchorsSlot: true, Tone: "green", Label: label}
	case Paused:
		return RunMeta{Stored: true, Settled: true, Tone: toneYellow, Label: label}
	case Refused:
		return RunMeta{Stored: true, Settled: true, AnchorsSlot: true, Tone: "red", Label: label}
	case Failed:
		return RunMeta{Stored: true, Settled: true, Retryable: true, Tone: "red", Label: label}
	case Interrupted:
		return RunMeta{Stored: true, Settled: true, Retryable: true, Tone: toneYellow, Label: label}
	case Crashed:
		return RunMeta{Settled: true, Retryable: true, Tone: toneYellow, Label: string(Interrupted), Info: crashedInfo}
	}
	return RunMeta{}
}

func StatusesWhere(pred func(RunMeta) bool) []RunStatus {
	var out []RunStatus
	for _, s := range RunStatuses() {
		if pred(Meta(s)) {
			out = append(out, s)
		}
	}
	return out
}

func Derive(stored RunStatus, hasCounts bool) RunStatus {
	if stored == Interrupted && !hasCounts {
		return Crashed
	}
	return stored
}

type Outcome int

const (
	OutcomeOK Outcome = iota
	OutcomePaused
	OutcomeRedownload
	OutcomeCancelled
	OutcomeError
)

type RunSnap struct {
	Status      RunStatus
	HasCounts   bool
	HasFinished bool
	Reason      string
}

func FinishRun(out Outcome, reason string) (RunStatus, string, error) {
	var status RunStatus
	switch out {
	case OutcomeOK:
		status, reason = Done, ""
	case OutcomePaused:
		status, reason = Paused, ""
	case OutcomeRedownload:
		status = Refused
	case OutcomeCancelled:
		status = Interrupted
	case OutcomeError:
		status = Failed
	default:
		return "", "", fmt.Errorf("unknown sweep outcome %d", out)
	}
	if err := CheckRun(RunSnap{Status: status, HasCounts: true, HasFinished: true, Reason: reason}); err != nil {
		return "", "", err
	}
	return status, reason, nil
}

func CheckRun(s RunSnap) error {
	switch s.Status {
	case Running:
		if s.HasCounts || s.HasFinished || s.Reason != "" {
			return errors.New("running sweep run has counts, a finish time or a reason")
		}
	case Done, Paused:
		if !s.HasCounts || !s.HasFinished || s.Reason != "" {
			return fmt.Errorf("%s sweep run needs counts and a finish time and no reason", s.Status)
		}
	case Refused, Failed, Interrupted:
		if !s.HasCounts || !s.HasFinished || s.Reason == "" {
			return fmt.Errorf("%s sweep run needs counts, a finish time and a reason", s.Status)
		}
	case Crashed:
		if s.HasCounts || s.HasFinished {
			return errors.New("crashed sweep run has counts or a finish time")
		}
	default:
		return fmt.Errorf("unknown sweep run status %q", s.Status)
	}
	return nil
}
