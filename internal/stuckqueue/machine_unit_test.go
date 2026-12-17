package stuckqueue_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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

func smSeen(at time.Time, v stuckqueue.Verdict, hold bool, offer stuckqueue.Offer) stuckqueue.Event {
	return stuckqueue.Event{
		Kind: stuckqueue.EvSeen, At: at, MinAge: smMinAge, Hold: hold,
		Obs: stuckqueue.Observation{FP: "fp", Verdict: v, Offered: offer},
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
		back, _, err := stuckqueue.Next(once, smSeen(at, stuckqueue.VerdictGap, false, stuckqueue.OfferAll))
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
	next, effs, err := stuckqueue.Next(acted, smSeen(tw, stuckqueue.VerdictGap, false, stuckqueue.OfferAll))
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
		smSeen(smAt(9*time.Hour), stuckqueue.VerdictGap, false, stuckqueue.OfferAll),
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
			next, effs, err := stuckqueue.Next(s, smSeen(at, v, false, stuckqueue.OfferAll))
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

func TestAllowedAndActions(t *testing.T) {
	t.Parallel()
	inside := smAt(time.Hour)
	past := smAt(7 * time.Hour)
	if err := stuckqueue.Allowed(smUntracked(), stuckqueue.OwnerRemove, past, smMinAge); err != nil {
		t.Errorf("untracked remove refused: %v", err)
	}
	if err := stuckqueue.Allowed(smUntracked(), stuckqueue.OwnerImport, past, smMinAge); err == nil {
		t.Error("untracked import allowed")
	}
	if err := stuckqueue.Allowed(smWaiting(), stuckqueue.OwnerImport, inside, smMinAge); err == nil {
		t.Error("inside-wait import allowed")
	}
	if err := stuckqueue.Allowed(smWaiting(), stuckqueue.OwnerImport, past, smMinAge); err != nil {
		t.Errorf("past-wait import refused: %v", err)
	}
	if err := stuckqueue.Allowed(smInflight(), stuckqueue.OwnerRemove, past, smMinAge); err == nil {
		t.Error("inflight remove allowed")
	}
	if err := stuckqueue.Allowed(smActedImport(1, 3), stuckqueue.OwnerMappedImport, past, smMinAge); err != nil {
		t.Errorf("acted import mapped_import refused: %v", err)
	}
	unfin := smActedRegrab(stuckqueue.ResultUnfinished, 4)
	if err := stuckqueue.Allowed(unfin, stuckqueue.OwnerResume, past, smMinAge); err != nil {
		t.Errorf("unfinished regrab resume refused: %v", err)
	}
	wantRemove := []stuckqueue.Action{stuckqueue.ActionRemove}
	if got := stuckqueue.Actions(smWaiting(), inside, smMinAge); !slices.Equal(got, wantRemove) {
		t.Errorf("waiting actions = %v", got)
	}
	wantResume := []stuckqueue.Action{stuckqueue.Action(stuckqueue.OwnerResume)}
	if got := stuckqueue.Actions(unfin, past, smMinAge); !slices.Equal(got, wantResume) {
		t.Errorf("unfinished actions = %v", got)
	}
	if m := stuckqueue.Meta(unfin); m.Label != "Unfinished" || m.Tone != stuckqueue.ToneWarn {
		t.Errorf("unfinished meta = %+v", m)
	}
}
