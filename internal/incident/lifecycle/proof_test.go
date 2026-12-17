package lifecycle_test

import (
	"testing"

	"github.com/minz1/mediafixer/internal/incident/lifecycle"
)

func checkIdempotence(t *testing.T, g incidentGraph, kinds []lifecycle.EventKind) {
	t.Helper()
	if !g.complete {
		t.Fatalf("more than %d snapshots reachable; the search stopped", maxSnapshots)
	}
	for _, k := range kinds {
		checked := 0
		for _, sk := range g.order {
			checked += idempotentFrom(t, k, sk, g.nodes[sk])
		}
		if checked == 0 {
			t.Errorf("kind %s never applies from a reachable snapshot; nothing was checked", k)
		}
	}
}

func idempotentFrom(t *testing.T, k lifecycle.EventKind, sk string, sn lifecycle.Snapshot) int {
	t.Helper()
	checked := 0
	for _, ev := range events(k) {
		ev = deliver(sn, ev)
		once, err := apply(sn, ev)
		if err != nil {
			continue
		}
		checked++
		twice, err := apply(once.Next, ev)
		if err == nil && exactKey(twice.Next) != exactKey(once.Next) {
			t.Errorf("kind %s, event %v from %s is not idempotent: %s then %s",
				k, ev, sk, exactKey(once.Next), exactKey(twice.Next))
		}
	}
	return checked
}

func applyPair(sn lifecycle.Snapshot, first, second tev) (string, bool) {
	mid, err := apply(sn, first)
	if err != nil {
		return "", false
	}
	end, err := apply(mid.Next, second)
	if err != nil {
		return "", false
	}
	return key(end.Next), true
}

func commuteFrom(t *testing.T, p [2]lifecycle.EventKind, sk string, sn lifecycle.Snapshot) int {
	t.Helper()
	checked := 0
	for _, first := range events(p[0]) {
		for _, second := range events(p[1]) {
			a, b := deliver(sn, first), deliver(sn, second)
			ab, okAB := applyPair(sn, a, b)
			ba, okBA := applyPair(sn, b, a)
			if !okAB || !okBA {
				continue
			}
			checked++
			if ab != ba {
				t.Errorf("kinds %s and %s, events %v and %v from %s do not commute: %s vs %s",
					p[0], p[1], a, b, sk, ab, ba)
			}
		}
	}
	return checked
}

func checkCommutes(t *testing.T, g incidentGraph, pairs [][2]lifecycle.EventKind) {
	t.Helper()
	if !g.complete {
		t.Fatalf("more than %d snapshots reachable; the search stopped", maxSnapshots)
	}
	for _, p := range pairs {
		checked := 0
		for _, sk := range g.order {
			checked += commuteFrom(t, p, sk, g.nodes[sk])
		}
		if checked == 0 {
			t.Errorf("kinds %s and %s never apply in both orders from a reachable snapshot", p[0], p[1])
		}
	}
}

func TestIncidentMachine_Proofs(t *testing.T) {
	t.Parallel()
	g := exploreIncidents()
	t.Run("Idempotence", func(t *testing.T) {
		t.Parallel()
		checkIdempotence(t, g, []lifecycle.EventKind{
			lifecycle.OwnerResolve, lifecycle.OwnerUnlock, lifecycle.OwnerApprove, lifecycle.OwnerPreview,
			lifecycle.OwnerKeepSearching, lifecycle.OwnerResumeOp, lifecycle.DownloadObserved, lifecycle.RunFinished,
			lifecycle.StaleRun, lifecycle.Tick,
		})
	})
	t.Run("IdempotenceOwnerRerun", func(t *testing.T) {
		t.Parallel()
		checkIdempotence(t, g, []lifecycle.EventKind{lifecycle.OwnerRerun})
	})
	t.Run("IdempotenceVerifyObserved", func(t *testing.T) {
		t.Parallel()
		checkIdempotence(t, g, []lifecycle.EventKind{lifecycle.VerifyObserved})
	})
	t.Run("Commutes", func(t *testing.T) {
		t.Parallel()
		checkCommutes(t, g, [][2]lifecycle.EventKind{
			{lifecycle.OwnerUnlock, lifecycle.AttemptFinished},
			{lifecycle.DownloadObserved, lifecycle.OwnerUnlock},
		})
	})
}
