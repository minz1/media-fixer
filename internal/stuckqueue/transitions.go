package stuckqueue

import (
	"fmt"
	"time"
)

func inWait(s Snapshot, e Event) bool {
	return s.State == StateWaiting && e.At.Before(s.FirstSeen.Add(e.MinAge))
}

func actedOp(s Snapshot) int64 {
	if s.Acted == nil {
		return 0
	}
	return s.Acted.OpID
}

func actedAction(s Snapshot, a Action) bool { return s.Acted != nil && s.Acted.Action == a }

func unfinished(s Snapshot) bool { return s.Acted != nil && s.Acted.Result == ResultUnfinished }

func graceOver(s Snapshot, e Event) bool { return s.Acted != nil && e.At.Sub(s.Acted.At) >= Grace }

func timedOut(s Snapshot, e Event) bool {
	return s.Import != nil && e.At.Sub(s.Import.StartedAt) >= e.Timeout
}

func Next(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch e.Kind {
	case EvSeen:
		return nextSeen(s, e)
	case EvMissed:
		return nextMissed(s)
	case EvClaimed:
		return nextClaimed(s, e)
	case EvNotifyFailed:
		return nextNotifyFailed(s, e)
	case EvClearDone, EvClearFailed:
		return nextClear(s, e)
	case EvActed:
		return nextActed(s, e)
	case EvImportPosted:
		return nextImportPosted(s, e)
	case EvCommandObserved:
		return nextCommandObserved(s, e)
	case EvExpire:
		return nextExpire(s, e)
	case EvAdopted:
		return nextAdopted(s, e)
	case EvResumed:
		return nextResumed(s, e)
	}
	return s, nil, fmt.Errorf("stuckqueue: unknown event %q", e.Kind)
}

func nextSeen(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		s.FirstSeen = e.At
		next, effs := settle(s, e)
		return next, effs, nil
	case StateWaiting, StateDue, StateHeld, StateNotified, StateCleared:
		next, effs := settle(s, e)
		if cardChanged(s, next) {
			effs = append(effs, refresh(next)...)
		}
		return next, effs, nil
	case StateImportInflight:
		s.Misses, s.TargetsFP = 0, e.Obs.FP
		return s, nil, nil
	case StateActed:
		return nextActedSeen(s, e)
	}
	return unknownState(s)
}

func nextActedSeen(s Snapshot, e Event) (Snapshot, []Effect, error) {
	if !graceOver(s, e) {
		s.Misses = 0
		return s, nil, nil
	}
	if unfinished(s) {
		s.Misses, s.TargetsFP = 0, e.Obs.FP
		return s, nil, nil
	}
	if actedAction(s, ActionRemove) || (actedAction(s, ActionRegrab) && s.Acted.Result == ResultOK) {
		s.NotifiedAt, s.Acted = coalesce(s, e.At), nil
		next, effs := settle(s, e)
		return next, append(effs, refresh(next)...), nil
	}
	if actedAction(s, ActionImport) {
		res := ResultPartial
		if s.Acted.Files.N >= s.Acted.Files.M {
			res = ResultImportFailed
		}
		kept := *s.Acted
		kept.Result = res
		settled, _ := settle(s, e)
		settled.State, settled.NotifiedAt, settled.Acted = StateNotified, coalesce(s, e.At), &kept
		return settled, refresh(settled), nil
	}
	return s, nil, fmt.Errorf("stuckqueue: unexpected acted state %+v", s.Acted)
}

func nextMissed(s Snapshot) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		return s, nil, reject(CodeUntracked, "")
	case StateWaiting, StateDue, StateHeld, StateNotified, StateCleared:
		if s.Misses < 1 {
			s.Misses = 1
			return s, nil, nil
		}
		return gone(s), refresh(s), nil
	case StateImportInflight, StateActed:
		return s, nil, nil
	}
	return unknownState(s)
}

func nextClaimed(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		return s, nil, reject(CodeUntracked, "")
	case StateDue:
		s.State, s.NotifiedAt = StateNotified, stamp(s, e.At)
		return s, nil, nil
	case StateWaiting, StateHeld, StateNotified, StateCleared:
		return s, nil, reject(CodeNotDue, "")
	case StateImportInflight:
		return s, nil, reject(CodeImportRunning, "")
	case StateActed:
		return s, nil, reject(CodeAlreadyDone, "")
	}
	return unknownState(s)
}

func nextNotifyFailed(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		return s, nil, reject(CodeUntracked, "")
	case StateNotified:
		if !s.NotifiedAt.Equal(e.ClaimAt) {
			return s, nil, reject(CodeStaleClaim, "")
		}
		s.State, s.NotifiedAt, s.Acted = StateDue, time.Time{}, nil
		return s, nil, nil
	case StateWaiting, StateDue, StateHeld, StateCleared:
		return s, nil, reject(CodeNotNotified, "")
	case StateImportInflight:
		return s, nil, reject(CodeImportRunning, "")
	case StateActed:
		return s, nil, reject(CodeAlreadyDone, "")
	}
	return unknownState(s)
}

func nextClear(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		return s, nil, reject(CodeUntracked, "")
	case StateHeld:
		if e.Kind == EvClearDone {
			s.State = StateCleared
		}
		return s, nil, nil
	case StateWaiting, StateDue, StateNotified, StateCleared:
		return s, nil, reject(CodeNotClearing, "")
	case StateImportInflight:
		return s, nil, reject(CodeImportRunning, "")
	case StateActed:
		return s, nil, reject(CodeAlreadyDone, "")
	}
	return unknownState(s)
}

func nextActed(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		if e.Action == ActionRemove {
			s.FirstSeen = e.At
			return stepActedRemove(s, e)
		}
		return s, nil, reject(CodeUntracked, "")
	case StateWaiting, StateDue, StateHeld, StateNotified, StateCleared:
		return nextTrackedActed(s, e)
	case StateImportInflight:
		return s, nil, reject(CodeImportRunning, "")
	case StateActed:
		if e.Mapped && e.Action == ActionImport && actedAction(s, ActionImport) {
			return stepActedImport(s, e)
		}
		return s, nil, reject(CodeAlreadyDone, "")
	}
	return unknownState(s)
}

func nextTrackedActed(s Snapshot, e Event) (Snapshot, []Effect, error) {
	if e.Action == ActionRemove {
		return stepActedRemove(s, e)
	}
	if inWait(s, e) {
		return s, nil, reject(CodeInsideWait, "")
	}
	switch e.Action {
	case ActionRegrab:
		if e.OpID <= 0 {
			return s, nil, reject(CodeNoOp, "")
		}
		res := ResultOK
		if e.Resumable {
			res = ResultUnfinished
		}
		next := toActed(s, Acted{Action: ActionRegrab, At: stamp(s, e.At), Result: res, OpID: e.OpID})
		return next, refresh(next), nil
	case ActionImport:
		return stepActedImport(s, e)
	case ActionRemove:
		return stepActedRemove(s, e)
	}
	return s, nil, fmt.Errorf("stuckqueue: unknown action %q", e.Action)
}

func nextImportPosted(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		return s, nil, reject(CodeUntracked, "")
	case StateWaiting, StateDue, StateHeld, StateNotified, StateCleared:
		if inWait(s, e) {
			return s, nil, reject(CodeInsideWait, "")
		}
		if e.CommandID <= 0 {
			return s, nil, reject(CodeNoCommand, "")
		}
		return stepImportPosted(s, e)
	case StateImportInflight:
		return s, nil, reject(CodeImportRunning, "")
	case StateActed:
		if actedAction(s, ActionImport) && e.Mapped && e.CommandID > 0 {
			return stepImportPosted(s, e)
		}
		return s, nil, reject(CodeAlreadyDone, "")
	}
	return unknownState(s)
}

func nextCommandObserved(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		return s, nil, reject(CodeUntracked, "")
	case StateWaiting, StateDue, StateHeld, StateNotified, StateCleared:
		return s, nil, reject(CodeNoImport, "")
	case StateImportInflight:
		return nextInflightObserved(s, e)
	case StateActed:
		return s, nil, reject(CodeAlreadyDone, "")
	}
	return unknownState(s)
}

func nextInflightObserved(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch e.Cmd {
	case CmdCompleted:
		next := toActed(s, Acted{Action: ActionImport, At: stamp(s, e.At), Result: ResultOK, Files: s.Import.Files})
		return next, refresh(next), nil
	case CmdGone:
		return stepNoted(s, e, ResultImportUnconfirmed)
	case CmdFailed:
		return stepNoted(s, e, ResultImportFailed)
	case CmdRunning:
		if timedOut(s, e) {
			return stepNoted(s, e, ResultImportTimeout)
		}
		return s, nil, nil
	case CmdUnreadable:
		if timedOut(s, e) {
			return stepNoted(s, e, ResultImportUnconfirmed)
		}
		return s, nil, nil
	}
	return s, nil, fmt.Errorf("stuckqueue: unknown command status %q", e.Cmd)
}

func nextExpire(s Snapshot, e Event) (Snapshot, []Effect, error) {
	switch s.State {
	case StateUntracked:
		return s, nil, reject(CodeUntracked, "")
	case StateWaiting, StateDue, StateHeld, StateNotified, StateCleared:
		return s, nil, reject(CodeNotActed, "")
	case StateImportInflight:
		return s, nil, reject(CodeImportRunning, "")
	case StateActed:
		if s.Acted != nil && e.At.Sub(s.Acted.At) >= Keep {
			return gone(s), nil, nil
		}
		return s, nil, reject(CodeNotExpired, "")
	}
	return unknownState(s)
}

func nextAdopted(s Snapshot, e Event) (Snapshot, []Effect, error) {
	if e.OpID <= 0 {
		return s, nil, reject(CodeNoOp, "")
	}
	switch s.State {
	case StateUntracked:
		s.FirstSeen = e.At
		return stepAdopted(s, e)
	case StateWaiting, StateDue, StateHeld, StateNotified, StateCleared:
		return stepAdopted(s, e)
	case StateActed:
		if e.OpID == actedOp(s) {
			return s, nil, reject(CodeAdopted, "")
		}
		return s, nil, reject(CodeAlreadyDone, fmt.Sprintf("op %d", e.OpID))
	case StateImportInflight:
		return s, nil, reject(CodeImportRunning, fmt.Sprintf("op %d", e.OpID))
	}
	return unknownState(s)
}

func nextResumed(s Snapshot, e Event) (Snapshot, []Effect, error) {
	if e.OpID <= 0 {
		return s, nil, reject(CodeNoOp, "")
	}
	if s.State != StateActed || !unfinished(s) {
		return s, nil, reject(CodeNotResumable, "")
	}
	if e.OpID != actedOp(s) {
		return s, nil, reject(CodeOpChanged, "")
	}
	res := ResultUnfinished
	if e.Done {
		res = ResultOK
	}
	next := toActed(s, Acted{Action: ActionRegrab, At: stamp(s, e.At), Result: res, OpID: e.OpID})
	return next, refresh(next), nil
}

func unknownState(s Snapshot) (Snapshot, []Effect, error) {
	return s, nil, fmt.Errorf("stuckqueue: unknown state %q", s.State)
}

func refresh(s Snapshot) []Effect { return []Effect{EffRefreshCard{Key: s.Key}} }

func stamp(s Snapshot, at time.Time) time.Time {
	if at.Before(s.FirstSeen) {
		return s.FirstSeen
	}
	return at
}

func coalesce(s Snapshot, at time.Time) time.Time {
	if s.NotifiedAt.IsZero() {
		return stamp(s, at)
	}
	return s.NotifiedAt
}

func gone(s Snapshot) Snapshot { return Snapshot{Key: s.Key, State: StateUntracked} }

func settle(cur Snapshot, e Event) (Snapshot, []Effect) {
	next := cur
	next.Misses, next.TargetsFP, next.Import, next.Offered = 0, e.Obs.FP, nil, e.Obs.Offered
	switch {
	case e.At.Before(cur.FirstSeen.Add(e.MinAge)):
		next.State, next.Offered, next.Acted = StateWaiting, OfferRemove, nil
		return next, nil
	case e.Obs.Verdict == VerdictClear:
		next.State, next.Offered, next.Acted = StateHeld, OfferRemove, nil
		if e.Hold {
			return next, nil
		}
		return next, []Effect{EffClearDownload{Key: cur.Key}}
	case cur.NotifiedAt.IsZero():
		next.State, next.Acted = StateDue, nil
	default:
		next.State = StateNotified
	}
	return next, nil
}

func cardChanged(a, b Snapshot) bool {
	if a.State != b.State || a.Offered != b.Offered || a.TargetsFP != b.TargetsFP {
		return true
	}
	if a.Acted == nil || b.Acted == nil {
		return a.Acted != b.Acted
	}
	return *a.Acted != *b.Acted
}

func toActed(cur Snapshot, a Acted) Snapshot {
	cur.State, cur.Misses, cur.Offered, cur.Import, cur.Acted = StateActed, 0, OfferNone, nil, &a
	return cur
}

func stepActedRemove(cur Snapshot, e Event) (Snapshot, []Effect, error) {
	next := toActed(cur, Acted{Action: ActionRemove, At: stamp(cur, e.At), Result: ResultOK})
	return next, refresh(next), nil
}

func stepActedImport(cur Snapshot, e Event) (Snapshot, []Effect, error) {
	next := toActed(cur, Acted{Action: ActionImport, At: stamp(cur, e.At), Result: ResultOK, Files: e.Files})
	return next, refresh(next), nil
}

func stepImportPosted(cur Snapshot, e Event) (Snapshot, []Effect, error) {
	cur.State, cur.Misses, cur.Offered, cur.Acted = StateImportInflight, 0, OfferNone, nil
	cur.Import = &ImportCmd{CommandID: e.CommandID, StartedAt: stamp(cur, e.At), Files: e.Files}
	return cur, refresh(cur), nil
}

func stepNoted(cur Snapshot, e Event, res ActResult) (Snapshot, []Effect, error) {
	at := stamp(cur, e.At)
	next := cur
	next.State, next.Misses, next.Offered, next.NotifiedAt = StateNotified, 0, OfferRemove, coalesce(cur, e.At)
	next.Acted = &Acted{Action: ActionImport, At: at, Result: res, Files: cur.Import.Files}
	next.Import = nil
	return next, refresh(next), nil
}

func stepAdopted(cur Snapshot, e Event) (Snapshot, []Effect, error) {
	next := toActed(cur, Acted{Action: ActionRegrab, At: stamp(cur, e.At), Result: ResultUnfinished, OpID: e.OpID})
	return next, refresh(next), nil
}
