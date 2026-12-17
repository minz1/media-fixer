package sweepstate_test

import (
	"slices"
	"testing"

	"github.com/minz1/mediafixer/internal/sweep/sweepstate"
)

func TestFinishRun(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		out        sweepstate.Outcome
		reason     string
		wantStatus sweepstate.RunStatus
		wantReason string
		wantErr    bool
	}{
		{"ok strips reason", sweepstate.OutcomeOK, "late", sweepstate.Done, "", false},
		{"paused strips reason", sweepstate.OutcomePaused, "late", sweepstate.Paused, "", false},
		{"redownload needs reason", sweepstate.OutcomeRedownload, "", "", "", true},
		{"redownload ok", sweepstate.OutcomeRedownload, "flag", sweepstate.Refused, "flag", false},
		{"cancelled needs reason", sweepstate.OutcomeCancelled, "", "", "", true},
		{"cancelled ok", sweepstate.OutcomeCancelled, "stop", sweepstate.Interrupted, "stop", false},
		{"error needs reason", sweepstate.OutcomeError, "", "", "", true},
		{"error ok", sweepstate.OutcomeError, "boom", sweepstate.Failed, "boom", false},
	}
	for _, tc := range cases {
		status, reason, err := sweepstate.FinishRun(tc.out, tc.reason)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr = %v", tc.name, err, tc.wantErr)
			continue
		}
		if status != tc.wantStatus || reason != tc.wantReason {
			t.Errorf("%s: got (%s, %q), want (%s, %q)", tc.name, status, reason, tc.wantStatus, tc.wantReason)
		}
	}
}

func TestRunDeriveAndMeta(t *testing.T) {
	t.Parallel()
	if got := sweepstate.Derive(sweepstate.Interrupted, false); got != sweepstate.Crashed {
		t.Errorf("Derive(interrupted, false) = %s, want crashed", got)
	}
	if got := sweepstate.Derive(sweepstate.Interrupted, true); got != sweepstate.Interrupted {
		t.Errorf("Derive(interrupted, true) = %s, want interrupted", got)
	}
	free := sweepstate.StatusesWhere(func(m sweepstate.RunMeta) bool { return m.Stored && !m.AnchorsSlot })
	slices.Sort(free)
	if !slices.Equal(free, []sweepstate.RunStatus{sweepstate.Failed, sweepstate.Interrupted, sweepstate.Paused}) {
		t.Errorf("non-anchoring stored statuses = %v", free)
	}
	retry := sweepstate.StatusesWhere(func(m sweepstate.RunMeta) bool { return m.Stored && m.Retryable })
	slices.Sort(retry)
	if !slices.Equal(retry, []sweepstate.RunStatus{sweepstate.Failed, sweepstate.Interrupted}) {
		t.Errorf("retryable stored statuses = %v", retry)
	}
}

func TestItemMoveAndInsert(t *testing.T) {
	t.Parallel()
	for _, to := range []sweepstate.ItemResult{
		sweepstate.Imported, sweepstate.ItemFailed, sweepstate.Downloading, sweepstate.Archive, sweepstate.ItemRefused,
	} {
		if err := sweepstate.Move(sweepstate.Grabbing, to); err != nil {
			t.Errorf("Move(grabbing -> %s) = %v", to, err)
		}
	}
	if err := sweepstate.Move(sweepstate.Searched, sweepstate.ItemFailed); err != nil {
		t.Errorf("Move(searched -> failed) = %v", err)
	}
	for _, bad := range [][2]sweepstate.ItemResult{
		{sweepstate.ItemNone, sweepstate.Imported},
		{sweepstate.Grabbing, sweepstate.Searched},
		{sweepstate.Searched, sweepstate.Imported},
		{sweepstate.Imported, sweepstate.ItemFailed},
		{sweepstate.NoPack, sweepstate.ItemFailed},
	} {
		if err := sweepstate.Move(bad[0], bad[1]); err == nil {
			t.Errorf("Move(%s -> %s) accepted", bad[0], bad[1])
		}
	}
	if err := sweepstate.CheckInsert(sweepstate.Imported, false, "Show.S01", ""); err == nil {
		t.Error("CheckInsert accepted non-initial imported")
	}
	if err := sweepstate.CheckInsert(sweepstate.Grabbing, false, "Show.S01", ""); err != nil {
		t.Errorf("CheckInsert(grabbing) = %v", err)
	}
}
