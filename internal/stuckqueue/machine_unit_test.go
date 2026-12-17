package stuckqueue_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/db"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

const smMinAge = 6 * time.Hour

func smBase() time.Time { return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) }

func smAt(d time.Duration) time.Time { return smBase().Add(d) }

func smKey() stuckqueue.Key { return stuckqueue.Key{App: stuckqueue.AppSonarr, DownloadID: "D"} }

func smRefresh() []stuckqueue.Effect {
	return []stuckqueue.Effect{stuckqueue.EffRefreshCard{Key: smKey()}}
}

func smUntracked() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{Key: smKey(), State: stuckqueue.StateUntracked}
}

func smWaiting() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateWaiting, FirstSeen: smBase(), TargetsFP: "fp",
		Offered: stuckqueue.OfferRemove,
	}
}

func smDue() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateDue, FirstSeen: smBase(), TargetsFP: "fp",
		Offered: stuckqueue.OfferAll,
	}
}

func smHeld() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateHeld, FirstSeen: smBase(), TargetsFP: "fp",
		Offered: stuckqueue.OfferRemove,
	}
}

func smNotified() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateNotified, FirstSeen: smBase(), NotifiedAt: smAt(7 * time.Hour),
		TargetsFP: "fp", Offered: stuckqueue.OfferAll,
	}
}

func smCleared() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateCleared, FirstSeen: smBase(), TargetsFP: "fp",
		Offered: stuckqueue.OfferRemove,
	}
}

func smInflight() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateImportInflight, FirstSeen: smBase(), TargetsFP: "fp",
		Import: &stuckqueue.ImportCmd{
			CommandID: 7, StartedAt: smAt(8 * time.Hour), Files: stuckqueue.Files{N: 2, M: 2},
		},
	}
}

func smActedRemove() stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateActed, FirstSeen: smBase(), TargetsFP: "fp",
		Acted: &stuckqueue.Acted{Action: stuckqueue.ActionRemove, At: smAt(8 * time.Hour), Result: stuckqueue.ResultOK},
	}
}

func smActedRegrab(res stuckqueue.ActResult, op int64) stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateActed, FirstSeen: smBase(), TargetsFP: "fp",
		Acted: &stuckqueue.Acted{
			Action: stuckqueue.ActionRegrab, At: smAt(8 * time.Hour), Result: res, OpID: op,
		},
	}
}

func smActedImport(n, m int) stuckqueue.Snapshot {
	return stuckqueue.Snapshot{
		Key: smKey(), State: stuckqueue.StateActed, FirstSeen: smBase(), TargetsFP: "fp",
		Acted: &stuckqueue.Acted{
			Action: stuckqueue.ActionImport, At: smAt(8 * time.Hour), Result: stuckqueue.ResultOK,
			Files: stuckqueue.Files{N: n, M: m},
		},
	}
}

func smSeen(at time.Time, v stuckqueue.Verdict) stuckqueue.Event {
	return stuckqueue.Event{
		Kind: stuckqueue.EvSeen, At: at, MinAge: smMinAge,
		Obs: stuckqueue.Observation{FP: "fp", Verdict: v, Offered: stuckqueue.OfferAll},
	}
}

func smObserved(at time.Time, cmd stuckqueue.CmdStatus) stuckqueue.Event {
	return stuckqueue.Event{
		Kind: stuckqueue.EvCommandObserved, At: at, Cmd: cmd, Timeout: 10 * time.Minute,
	}
}

func requireReject(t *testing.T, err error, want stuckqueue.Code) {
	t.Helper()
	var rej *stuckqueue.RejectError
	if !errors.As(err, &rej) || rej.Code != want {
		t.Errorf("err = %v, want reject %s", err, want)
	}
}

func TestUntrackedRejectsNonSeenEvents(t *testing.T) {
	t.Parallel()
	for _, k := range []stuckqueue.EventKind{
		stuckqueue.EvMissed, stuckqueue.EvClaimed, stuckqueue.EvNotifyFailed, stuckqueue.EvClearDone,
		stuckqueue.EvClearFailed, stuckqueue.EvImportPosted, stuckqueue.EvCommandObserved, stuckqueue.EvExpire,
	} {
		_, _, err := stuckqueue.Next(smUntracked(), stuckqueue.Event{Kind: k, At: smAt(7 * time.Hour)})
		requireReject(t, err, stuckqueue.CodeUntracked)
	}
	_, _, err := stuckqueue.Next(smUntracked(), stuckqueue.Event{
		Kind: stuckqueue.EvActed, At: smAt(7 * time.Hour), Action: stuckqueue.ActionImport,
	})
	requireReject(t, err, stuckqueue.CodeUntracked)
	next, effs, err := stuckqueue.Next(smUntracked(), stuckqueue.Event{
		Kind: stuckqueue.EvActed, At: smAt(7 * time.Hour), Action: stuckqueue.ActionRemove,
	})
	if err != nil || next.State != stuckqueue.StateActed || !slices.Equal(effs, smRefresh()) {
		t.Errorf("untracked remove = %+v %v %v", next, effs, err)
	}
}

func TestQ1_11_OneMissKeepsRowAndSecondPrunes(t *testing.T) {
	t.Parallel()
	at := smAt(7 * time.Hour)
	for _, s := range []stuckqueue.Snapshot{smWaiting(), smDue(), smHeld(), smNotified(), smCleared()} {
		once, effs, err := stuckqueue.Next(s, stuckqueue.Event{Kind: stuckqueue.EvMissed, At: at})
		if err != nil || once.State != s.State || once.Misses != 1 || len(effs) != 0 {
			t.Fatalf("%s one miss: %+v %v %v", s.State, once, effs, err)
		}
		back, _, err := stuckqueue.Next(once, smSeen(at, stuckqueue.VerdictGap))
		if err != nil || back.Misses != 0 {
			t.Fatalf("%s sighting after miss: %+v %v", s.State, back, err)
		}
		pruned, peffs, err := stuckqueue.Next(once, stuckqueue.Event{Kind: stuckqueue.EvMissed, At: at})
		if err != nil || pruned.State != stuckqueue.StateUntracked || !slices.Equal(peffs, smRefresh()) {
			t.Errorf("%s second miss: %+v %v %v", s.State, pruned, peffs, err)
		}
	}
	for _, s := range []stuckqueue.Snapshot{smInflight(), smActedRemove()} {
		next, effs, err := stuckqueue.Next(s, stuckqueue.Event{Kind: stuckqueue.EvMissed, At: at})
		if err != nil || next.State != s.State || next.Misses != 0 || len(effs) != 0 {
			t.Errorf("%s miss: %+v %v %v", s.State, next, effs, err)
		}
	}
}

func TestF24_GoneCommandIsUnconfirmed(t *testing.T) {
	t.Parallel()
	next, _, err := stuckqueue.Next(smInflight(), smObserved(smAt(8*time.Hour+11*time.Minute), stuckqueue.CmdGone))
	if err != nil || next.State != stuckqueue.StateNotified || next.Acted == nil ||
		next.Acted.Result != stuckqueue.ResultImportUnconfirmed {
		t.Errorf("gone gave %+v, %v", next, err)
	}
}

func TestCompletedImportStillStuckIsFailed(t *testing.T) {
	t.Parallel()
	tg, tw := smAt(8*time.Hour+time.Minute), smAt(9*time.Hour)
	acted, _, err := stuckqueue.Next(smInflight(), smObserved(tg, stuckqueue.CmdCompleted))
	if err != nil || acted.State != stuckqueue.StateActed {
		t.Fatalf("completed gave %s, %v", acted.State, err)
	}
	next, effs, err := stuckqueue.Next(acted, smSeen(tw, stuckqueue.VerdictGap))
	if err != nil || next.State != stuckqueue.StateNotified || next.Acted == nil ||
		next.Acted.Result != stuckqueue.ResultImportFailed || next.Offered != stuckqueue.OfferAll ||
		next.NotifiedAt.IsZero() || !slices.Equal(effs, smRefresh()) {
		t.Errorf("still stuck gave %+v %v %v", next, effs, err)
	}
}

func TestPartialImportReturnsWithCount(t *testing.T) {
	t.Parallel()
	next, _, err := stuckqueue.Next(
		smActedImport(1, 3),
		smSeen(smAt(9*time.Hour), stuckqueue.VerdictGap),
	)
	if err != nil || next.State != stuckqueue.StateNotified || next.Acted == nil ||
		next.Acted.Result != stuckqueue.ResultPartial || next.Acted.Files != (stuckqueue.Files{N: 1, M: 3}) {
		t.Errorf("partial import gave %+v %v", next, err)
	}
}

func TestRow32_UnfinishedSurvivesGrace(t *testing.T) {
	t.Parallel()
	s := smActedRegrab(stuckqueue.ResultUnfinished, 3)
	for _, at := range []time.Time{smAt(8*time.Hour + time.Minute), smAt(10 * time.Hour), smAt(17 * 24 * time.Hour)} {
		for _, v := range []stuckqueue.Verdict{stuckqueue.VerdictGap, stuckqueue.VerdictClear} {
			next, effs, err := stuckqueue.Next(s, smSeen(at, v))
			if err != nil || next.State != stuckqueue.StateActed || next.Acted.Result != stuckqueue.ResultUnfinished ||
				next.Acted.OpID != 3 || len(effs) != 0 {
				t.Errorf("at %s %s: %+v %v %v", at, v, next, effs, err)
			}
		}
	}
}

func TestEvAdopted_Transitions(t *testing.T) {
	t.Parallel()
	ev := stuckqueue.Event{Kind: stuckqueue.EvAdopted, At: smAt(9 * time.Hour), OpID: 4}
	want := map[string]stuckqueue.Code{
		"untracked": "", "waiting": "", "due": "", "held": "", "notified": "", "cleared": "",
		"inflight": stuckqueue.CodeImportRunning, "unfinished same": stuckqueue.CodeAdopted,
		"remove": stuckqueue.CodeAlreadyDone,
	}
	snaps := map[string]stuckqueue.Snapshot{
		"untracked":       smUntracked(),
		"waiting":         smWaiting(),
		"due":             smDue(),
		"held":            smHeld(),
		"notified":        smNotified(),
		"cleared":         smCleared(),
		"inflight":        smInflight(),
		"unfinished same": smActedRegrab(stuckqueue.ResultUnfinished, 4),
		"remove":          smActedRemove(),
	}
	for name, s := range snaps {
		_, _, err := stuckqueue.Next(s, ev)
		if want[name] == "" {
			if err != nil {
				t.Errorf("%s: adopted rejected: %v", name, err)
			}
			continue
		}
		requireReject(t, err, want[name])
	}
	_, _, err := stuckqueue.Next(
		smActedRegrab(stuckqueue.ResultUnfinished, 4),
		stuckqueue.Event{Kind: stuckqueue.EvAdopted, At: smAt(9 * time.Hour), OpID: 5},
	)
	var rej *stuckqueue.RejectError
	if !errors.As(err, &rej) || rej.Code != stuckqueue.CodeAlreadyDone || !strings.Contains(rej.Note, "5") {
		t.Errorf("other op: err = %v, want already_done naming op 5", err)
	}
}

func TestEvResumed_Transitions(t *testing.T) {
	t.Parallel()
	at := smAt(9 * time.Hour)
	unfinished := smActedRegrab(stuckqueue.ResultUnfinished, 4)
	for _, done := range []bool{true, false} {
		next, _, err := stuckqueue.Next(unfinished, stuckqueue.Event{
			Kind: stuckqueue.EvResumed, At: at, OpID: 4, Done: done,
		})
		want := stuckqueue.ResultUnfinished
		if done {
			want = stuckqueue.ResultOK
		}
		if err != nil || next.Acted.Result != want || !next.Acted.At.Equal(at) || next.Acted.OpID != 4 {
			t.Errorf("done=%v: %+v %v", done, next.Acted, err)
		}
	}
	_, _, err := stuckqueue.Next(unfinished, stuckqueue.Event{Kind: stuckqueue.EvResumed, At: at, OpID: 5, Done: true})
	requireReject(t, err, stuckqueue.CodeOpChanged)
	_, _, err = stuckqueue.Next(unfinished, stuckqueue.Event{Kind: stuckqueue.EvResumed, At: at, OpID: 0, Done: true})
	requireReject(t, err, stuckqueue.CodeNoOp)
	_, _, err = stuckqueue.Next(smActedRemove(), stuckqueue.Event{
		Kind: stuckqueue.EvResumed, At: at, OpID: 4, Done: true,
	})
	requireReject(t, err, stuckqueue.CodeNotResumable)
}

func TestActed_RegrabCarriesOpID(t *testing.T) {
	t.Parallel()
	at := smAt(9 * time.Hour)
	for _, resumable := range []bool{true, false} {
		next, _, err := stuckqueue.Next(smNotified(), stuckqueue.Event{
			Kind: stuckqueue.EvActed, At: at, Action: stuckqueue.ActionRegrab, OpID: 9, Resumable: resumable,
		})
		want := stuckqueue.ResultOK
		if resumable {
			want = stuckqueue.ResultUnfinished
		}
		if err != nil || next.Acted == nil || next.Acted.OpID != 9 || next.Acted.Result != want {
			t.Errorf("resumable=%v: %+v %v", resumable, next.Acted, err)
		}
		_, _, err = stuckqueue.Next(smNotified(), stuckqueue.Event{
			Kind: stuckqueue.EvActed, At: at, Action: stuckqueue.ActionRegrab, OpID: 0, Resumable: resumable,
		})
		requireReject(t, err, stuckqueue.CodeNoOp)
	}
}

func TestCheck_C10OneWay(t *testing.T) {
	t.Parallel()
	if err := stuckqueue.Check(smActedRegrab(stuckqueue.ResultUnfinished, 0)); err == nil {
		t.Error("unfinished without an op id passed")
	}
	rm := smActedRemove()
	rm.Acted.OpID = 3
	if err := stuckqueue.Check(rm); err == nil {
		t.Error("an op id on remove passed")
	}
	if err := stuckqueue.Check(smActedRegrab(stuckqueue.ResultOK, 3)); err != nil {
		t.Errorf("acted regrab ok with an op id: %v", err)
	}
	if err := stuckqueue.Check(smActedRegrab(stuckqueue.ResultOK, 0)); err != nil {
		t.Errorf("acted regrab ok without an op id: %v", err)
	}
}

func smAllSamples() []stuckqueue.Snapshot {
	miss := func(s stuckqueue.Snapshot) stuckqueue.Snapshot { s.Misses = 1; return s }
	noted := func(res stuckqueue.ActResult, f stuckqueue.Files) stuckqueue.Snapshot {
		s := smNotified()
		s.Acted = &stuckqueue.Acted{Action: stuckqueue.ActionImport, At: smAt(8 * time.Hour), Result: res, Files: f}
		return s
	}
	return []stuckqueue.Snapshot{
		smUntracked(),
		smWaiting(), miss(smWaiting()),
		smDue(), miss(smDue()),
		smHeld(), miss(smHeld()),
		smNotified(), miss(smNotified()),
		noted(stuckqueue.ResultImportFailed, stuckqueue.Files{N: 2, M: 2}),
		noted(stuckqueue.ResultPartial, stuckqueue.Files{N: 1, M: 2}),
		smInflight(),
		smActedRemove(), smActedImport(2, 2), smActedImport(1, 2),
		smActedRegrab(stuckqueue.ResultOK, 1), smActedRegrab(stuckqueue.ResultUnfinished, 1),
		smCleared(), miss(smCleared()),
	}
}

func smResultEvents(s stuckqueue.Snapshot, a stuckqueue.OwnerAction, at time.Time) []stuckqueue.Event {
	files := stuckqueue.Files{N: 2, M: 2}
	switch a {
	case stuckqueue.OwnerRemove:
		return []stuckqueue.Event{{Kind: stuckqueue.EvActed, At: at, MinAge: smMinAge, Action: stuckqueue.ActionRemove}}
	case stuckqueue.OwnerRegrab:
		return []stuckqueue.Event{{
			Kind: stuckqueue.EvActed, At: at, MinAge: smMinAge, Action: stuckqueue.ActionRegrab, OpID: 3,
		}}
	case stuckqueue.OwnerImport:
		return []stuckqueue.Event{
			{Kind: stuckqueue.EvImportPosted, At: at, MinAge: smMinAge, CommandID: 7, Files: files},
			{Kind: stuckqueue.EvActed, At: at, MinAge: smMinAge, Action: stuckqueue.ActionImport, Files: files},
		}
	case stuckqueue.OwnerMappedImport:
		return []stuckqueue.Event{{
			Kind: stuckqueue.EvImportPosted, At: at, MinAge: smMinAge, CommandID: 7, Mapped: true, Files: files,
		}}
	case stuckqueue.OwnerResume:
		op := int64(1)
		if s.Acted != nil && s.Acted.OpID > 0 {
			op = s.Acted.OpID
		}
		return []stuckqueue.Event{
			{Kind: stuckqueue.EvResumed, At: at, MinAge: smMinAge, OpID: op, Done: true},
			{Kind: stuckqueue.EvResumed, At: at, MinAge: smMinAge, OpID: op, Done: false},
		}
	}
	return nil
}

func TestAllowed_MatchesNext(t *testing.T) {
	t.Parallel()
	owners := []stuckqueue.OwnerAction{
		stuckqueue.OwnerRemove, stuckqueue.OwnerRegrab, stuckqueue.OwnerImport,
		stuckqueue.OwnerMappedImport, stuckqueue.OwnerResume,
	}
	nows := []time.Time{smAt(0), smAt(3 * time.Hour), smAt(7 * time.Hour), smAt(17 * 24 * time.Hour)}
	for _, s := range smAllSamples() {
		for _, now := range nows {
			checkAllowedMatchesNext(t, s, now, owners)
		}
	}
}

func checkAllowedMatchesNext(t *testing.T, s stuckqueue.Snapshot, now time.Time, owners []stuckqueue.OwnerAction) {
	t.Helper()
	for _, a := range owners {
		allowed := stuckqueue.Allowed(s, a, now, smMinAge) == nil
		for _, e := range smResultEvents(s, a, now) {
			_, _, err := stuckqueue.Next(s, e)
			if (err == nil) != allowed {
				t.Errorf("%s now %s %s: Allowed = %v, Next(%s) = %v", s.State, now, a, allowed, e.Kind, err)
			}
		}
	}
	for _, act := range stuckqueue.Actions(s, now, smMinAge) {
		if err := stuckqueue.Allowed(s, stuckqueue.OwnerAction(act), now, smMinAge); err != nil {
			t.Errorf("%s now %s: Actions offered %s but Allowed refused: %v", s.State, now, act, err)
		}
	}
}

func TestAllowed_Texts(t *testing.T) {
	t.Parallel()
	const changed = "this changed, look again"
	const actedStamp = "2026-11-01 08:00 UTC"
	cases := []struct {
		name string
		s    stuckqueue.Snapshot
		a    stuckqueue.OwnerAction
		now  time.Time
		want string
	}{
		{
			"untracked regrab", smUntracked(), stuckqueue.OwnerRegrab, smAt(0),
			"no run has checked this download yet; only Remove is allowed until one does",
		},
		{
			"untracked mapped", smUntracked(), stuckqueue.OwnerMappedImport, smAt(0),
			"no run has checked this download yet; only Remove is allowed until one does",
		},
		{"untracked resume", smUntracked(), stuckqueue.OwnerResume, smAt(0), changed},
		{
			"in wait import", smWaiting(), stuckqueue.OwnerImport, smAt(30 * time.Minute),
			"this download is inside the 6 h wait until 2026-11-01 06:00 UTC; only Remove is allowed",
		},
		{"in wait resume", smWaiting(), stuckqueue.OwnerResume, smAt(0), changed},
		{"open resume", smNotified(), stuckqueue.OwnerResume, smAt(7 * time.Hour), changed},
		{"inflight remove", smInflight(), stuckqueue.OwnerRemove, smAt(0), "an import for this download is running"},
		{
			"inflight mapped", smInflight(), stuckqueue.OwnerMappedImport, smAt(0),
			"an import for this download is running",
		},
		{"inflight resume", smInflight(), stuckqueue.OwnerResume, smAt(0), changed},
		{
			"unfinished remove", smActedRegrab(stuckqueue.ResultUnfinished, 1), stuckqueue.OwnerRemove, smAt(0),
			"already re-grabbed at " + actedStamp,
		},
		{
			"unfinished mapped", smActedRegrab(stuckqueue.ResultUnfinished, 1), stuckqueue.OwnerMappedImport, smAt(0),
			"already re-grabbed at " + actedStamp,
		},
		{
			"removed regrab", smActedRemove(), stuckqueue.OwnerRegrab, smAt(7 * time.Hour),
			"already removed at " + actedStamp,
		},
		{
			"imported import", smActedImport(2, 2), stuckqueue.OwnerImport, smAt(7 * time.Hour),
			"already imported at " + actedStamp,
		},
		{"regrab ok resume", smActedRegrab(stuckqueue.ResultOK, 1), stuckqueue.OwnerResume, smAt(0), changed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			err := stuckqueue.Allowed(c.s, c.a, c.now, smMinAge)
			if !errors.Is(err, stuckqueue.ErrRefused) || !strings.HasSuffix(err.Error(), c.want) {
				t.Errorf("err = %v, want refusal %q", err, c.want)
			}
		})
	}
	ok := []struct {
		s stuckqueue.Snapshot
		a stuckqueue.OwnerAction
		n time.Time
	}{
		{smUntracked(), stuckqueue.OwnerRemove, smAt(0)},
		{smWaiting(), stuckqueue.OwnerRemove, smAt(0)},
		{smWaiting(), stuckqueue.OwnerImport, smAt(7 * time.Hour)},
		{smActedImport(1, 2), stuckqueue.OwnerMappedImport, smAt(7 * time.Hour)},
		{smActedRegrab(stuckqueue.ResultUnfinished, 1), stuckqueue.OwnerResume, smAt(7 * time.Hour)},
		{smNotified(), stuckqueue.OwnerRegrab, smAt(7 * time.Hour)},
	}
	for _, c := range ok {
		if err := stuckqueue.Allowed(c.s, c.a, c.n, smMinAge); err != nil {
			t.Errorf("%s %s: %v", c.s.State, c.a, err)
		}
	}
}

func TestActions_PerState(t *testing.T) {
	t.Parallel()
	now := smAt(7 * time.Hour)
	remove := []stuckqueue.Action{stuckqueue.ActionRemove}
	cases := []struct {
		name string
		s    stuckqueue.Snapshot
		now  time.Time
		want []stuckqueue.Action
	}{
		{"untracked", smUntracked(), now, remove},
		{"in wait", smWaiting(), smAt(0), remove},
		{"waiting past the wait", smWaiting(), now, remove},
		{"due", smDue(), now, stuckqueue.OfferAll.Actions()},
		{"held", smHeld(), now, remove},
		{"notified", smNotified(), now, stuckqueue.OfferAll.Actions()},
		{"cleared", smCleared(), now, remove},
		{"inflight", smInflight(), now, nil},
		{"remove", smActedRemove(), now, nil},
		{"import", smActedImport(2, 2), now, nil},
		{"regrab ok", smActedRegrab(stuckqueue.ResultOK, 1), now, nil},
		{"unfinished", smActedRegrab(stuckqueue.ResultUnfinished, 1), now, []stuckqueue.Action{"resume"}},
	}
	for _, c := range cases {
		if got := stuckqueue.Actions(c.s, c.now, smMinAge); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := stuckqueue.OfferAll.Actions(); !slices.Equal(got, []stuckqueue.Action{"import", "regrab", "remove"}) {
		t.Errorf("OfferAll = %v", got)
	}
	if got := stuckqueue.OfferNone.Actions(); len(got) != 0 {
		t.Errorf("OfferNone = %v", got)
	}
}

func TestStuckMeta_EveryState(t *testing.T) {
	t.Parallel()
	for _, st := range stuckqueue.States() {
		m := stuckqueue.Meta(stuckqueue.Snapshot{State: st})
		if m.Label == "" && st != stuckqueue.StateUntracked && st != stuckqueue.StateActed {
			t.Errorf("%s: no label", st)
		}
		if m.Stored != (st != stuckqueue.StateUntracked) || m.Terminal != (st == stuckqueue.StateUntracked) {
			t.Errorf("%s: stored %v terminal %v", st, m.Stored, m.Terminal)
		}
		if m.Tone == "" || len(m.Drivers) == 0 {
			t.Errorf("%s: tone %q drivers %v", st, m.Tone, m.Drivers)
		}
	}
	labels := map[string]stuckqueue.Snapshot{
		"Waiting": smWaiting(), "New": smDue(), "Held": smHeld(), "Stuck": smNotified(), "Importing": smInflight(),
		"Cleared": smCleared(), "Imported": smActedImport(2, 2), "Re-grabbed": smActedRegrab(stuckqueue.ResultOK, 1),
		"Removed": smActedRemove(), "Unfinished": smActedRegrab(stuckqueue.ResultUnfinished, 1),
	}
	for want, s := range labels {
		if got := stuckqueue.Meta(s); got.Label != want {
			t.Errorf("%s: label %q, want %q", s.State, got.Label, want)
		}
	}
	if got := stuckqueue.Meta(labels["Unfinished"]); got.Tone != stuckqueue.ToneWarn ||
		!slices.Contains(got.Drivers, stuckqueue.DriverOwner) {
		t.Errorf("unfinished meta = %+v", got)
	}
	if got := stuckqueue.Meta(smInflight()).Drivers; !slices.Equal(
		got, []stuckqueue.Driver{stuckqueue.DriverHousekeeping},
	) {
		t.Errorf("inflight drivers = %v", got)
	}
	if got := stuckqueue.Meta(smActedRemove()).Drivers; !slices.Equal(
		got, []stuckqueue.Driver{stuckqueue.DriverRun, stuckqueue.DriverHousekeeping},
	) {
		t.Errorf("acted drivers = %v", got)
	}
	if got := stuckqueue.Meta(smHeld()).Drivers; !slices.Equal(got, []stuckqueue.Driver{stuckqueue.DriverRun}) {
		t.Errorf("held drivers = %v", got)
	}
}

func TestStates_StoredMatchesDB(t *testing.T) {
	t.Parallel()
	var stored []string
	for _, s := range stuckqueue.States() {
		if stuckqueue.Meta(stuckqueue.Snapshot{State: s}).Stored {
			stored = append(stored, string(s))
		}
	}
	got, want := slices.Sorted(slices.Values(stored)), slices.Sorted(slices.Values(db.StuckStates()))
	if !slices.Equal(got, want) {
		t.Errorf("stored states %v, db.StuckStates() %v", got, want)
	}
}
