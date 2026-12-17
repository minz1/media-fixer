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

func TestCheckRun_Table(t *testing.T) {
	t.Parallel()
	full := func(s sweepstate.RunStatus, reason string) sweepstate.RunSnap {
		return sweepstate.RunSnap{Status: s, HasCounts: true, HasFinished: true, Reason: reason}
	}
	cases := []struct {
		name string
		snap sweepstate.RunSnap
		ok   bool
	}{
		{"running", sweepstate.RunSnap{Status: sweepstate.Running}, true},
		{"running with counts", sweepstate.RunSnap{Status: sweepstate.Running, HasCounts: true}, false},
		{"running with reason", sweepstate.RunSnap{Status: sweepstate.Running, Reason: "x"}, false},
		{"done", full(sweepstate.Done, ""), true},
		{"done with reason", full(sweepstate.Done, "x"), false},
		{"paused without finish", sweepstate.RunSnap{Status: sweepstate.Paused, HasCounts: true}, false},
		{"failed", full(sweepstate.Failed, "x"), true},
		{"failed without reason", full(sweepstate.Failed, ""), false},
		{"refused without reason", full(sweepstate.Refused, ""), false},
		{"interrupted", full(sweepstate.Interrupted, "x"), true},
		{
			"interrupted without counts",
			sweepstate.RunSnap{Status: sweepstate.Interrupted, HasFinished: true, Reason: "x"},
			false,
		},
		{"crashed", sweepstate.RunSnap{Status: sweepstate.Crashed}, true},
		{"crashed with counts", sweepstate.RunSnap{Status: sweepstate.Crashed, HasCounts: true}, false},
		{"crashed with finish", sweepstate.RunSnap{Status: sweepstate.Crashed, HasFinished: true}, false},
		{"unknown", sweepstate.RunSnap{Status: "bogus"}, false},
	}
	for _, c := range cases {
		if err := sweepstate.CheckRun(c.snap); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok = %v", c.name, err, c.ok)
		}
	}
}

func TestS1_Copies_MetaCoversEveryStatus(t *testing.T) {
	t.Parallel()
	for _, s := range sweepstate.RunStatuses() {
		m := sweepstate.Meta(s)
		if m.Tone == "" || m.Label == "" {
			t.Errorf("%s: tone %q, label %q", s, m.Tone, m.Label)
		}
		if s != sweepstate.Crashed && (m.Label != string(s) || m.Info != "") {
			t.Errorf("%s: label %q, info %q", s, m.Label, m.Info)
		}
	}
	stored := slices.Clone(sweepstate.StatusesWhere(func(m sweepstate.RunMeta) bool { return m.Stored }))
	slices.Sort(stored)
	want := []sweepstate.RunStatus{"running", "done", "paused", "refused", "failed", "interrupted"}
	slices.Sort(want)
	if !slices.Equal(stored, want) {
		t.Errorf("stored = %v, want %v", stored, want)
	}
	c := sweepstate.Meta(sweepstate.Crashed)
	if c.Stored || c.Label != "interrupted" || c.Info == "" {
		t.Errorf("crashed meta = %+v", c)
	}
}

func TestS3_Copies_GrabSetUnchanged(t *testing.T) {
	t.Parallel()
	got := slices.Clone(sweepstate.ItemsWhere(func(m sweepstate.ItemMeta) bool { return m.Grab }))
	slices.Sort(got)
	want := []sweepstate.ItemResult{"grabbing", "imported", "failed", "refused", "archive", "downloading"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Grab = %v, want %v", got, want)
	}
	if n := len(sweepstate.ItemResults()); n != 10 {
		t.Errorf("%d stored results, want 10", n)
	}
	for _, r := range sweepstate.ItemResults() {
		if r == sweepstate.ItemNone {
			t.Error("ItemNone listed as stored")
		}
	}
}

func TestCheckItem_Table(t *testing.T) {
	t.Parallel()
	type c struct {
		r        sweepstate.ItemResult
		dry      bool
		rel, eps string
		ok       bool
	}
	cases := []c{
		{sweepstate.Grabbing, false, "r", "", true},
		{sweepstate.Grabbing, false, "", "", false},
		{sweepstate.Grabbing, true, "r", "", false},
		{sweepstate.Imported, false, "r", "e", true},
		{sweepstate.Imported, false, "", "", false},
		{sweepstate.Downloading, false, "r", "", true},
		{sweepstate.Archive, true, "r", "", false},
		{sweepstate.ItemRefused, false, "r", "", true},
		{sweepstate.ItemRefused, false, "", "", false},
		{sweepstate.ItemFailed, false, "", "", true},
		{sweepstate.ItemFailed, true, "", "", true},
		{sweepstate.ItemFailed, false, "r", "", true},
		{sweepstate.NoPack, false, "", "", true},
		{sweepstate.NoPack, true, "", "", true},
		{sweepstate.NoPack, false, "r", "", false},
		{sweepstate.WouldGrab, true, "r", "", true},
		{sweepstate.WouldGrab, false, "r", "", false},
		{sweepstate.WouldGrab, true, "", "", false},
		{sweepstate.Searched, false, "", "e", true},
		{sweepstate.Searched, false, "", "", false},
		{sweepstate.Searched, true, "", "e", false},
		{sweepstate.Searched, false, "r", "e", false},
		{sweepstate.WouldSearch, true, "", "e", true},
		{sweepstate.WouldSearch, true, "", "", false},
		{sweepstate.WouldSearch, false, "", "e", false},
		{sweepstate.WouldSearch, true, "r", "e", false},
		{sweepstate.ItemNone, false, "", "", false},
		{"bogus", false, "", "", false},
	}
	for _, x := range cases {
		if err := sweepstate.CheckItem(x.r, x.dry, x.rel, x.eps); (err == nil) != x.ok {
			t.Errorf("CheckItem(%q, dry=%v, %q, %q) = %v, want ok = %v", x.r, x.dry, x.rel, x.eps, err, x.ok)
		}
	}
}
