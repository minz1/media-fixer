package operation_test

import (
	"testing"

	"github.com/minz1/mediafixer/internal/operation"
)

func TestOperationMachine_Totality(t *testing.T) {
	t.Parallel()
	for _, s := range allStatuses() {
		for _, k := range operation.EventKinds() {
			if n := operation.Matches(s, k); n != 1 {
				t.Errorf("status %s, kind %s: %d rows match, want 1", s, k, n)
			}
		}
	}
}

type opGraph struct {
	nodes map[string]operation.Op
	order []string
	edges map[string][]string
}

func exploreOps() opGraph {
	g := opGraph{nodes: map[string]operation.Op{}, edges: map[string][]string{}}
	start := key(operation.Op{})
	g.nodes[start] = operation.Op{}
	g.order = append(g.order, start)
	evs := allEvents()
	for i := 0; i < len(g.order); i++ {
		k := g.order[i]
		for _, ev := range evs {
			next, err := apply(g.nodes[k], ev)
			if err != nil {
				continue
			}
			nk := key(next)
			g.edges[k] = append(g.edges[k], nk)
			if _, seen := g.nodes[nk]; seen {
				continue
			}
			g.nodes[nk] = next
			g.order = append(g.order, nk)
		}
	}
	return g
}

func isTerminalOp(s operation.Status) bool {
	return s == operation.Done || s == operation.FailedAtStep
}

func markOpExits(g opGraph) map[string]bool {
	exits := map[string]bool{}
	for _, k := range g.order {
		exits[k] = isTerminalOp(g.nodes[k].Status)
	}
	for changed := true; changed; {
		changed = false
		for _, k := range g.order {
			if exits[k] {
				continue
			}
			for _, to := range g.edges[k] {
				if exits[to] {
					exits[k], changed = true, true
					break
				}
			}
		}
	}
	return exits
}

func TestOperationMachine_Reachability(t *testing.T) {
	t.Parallel()
	g := exploreOps()
	reached := make(map[operation.Status]bool)
	for _, k := range g.order {
		reached[g.nodes[k].Status] = true
	}
	for _, s := range allStatuses() {
		if !reached[s] {
			t.Errorf("status %s is unreachable from initial op", s)
		}
	}
	exits := markOpExits(g)
	for _, k := range g.order {
		if !exits[k] {
			t.Errorf("op %s (%s) has no path to a terminal status", k, g.nodes[k].Status)
		}
	}
}

func checkOpInvariantsFrom(t *testing.T, op operation.Op, evs []tev) {
	t.Helper()
	for _, ev := range evs {
		next, err := apply(op, ev)
		if err != nil {
			continue
		}
		if cerr := operation.Check(next); cerr != nil {
			t.Errorf("status %s, event %+v: %s -> %s breaks invariant: %v",
				op.Status, ev, key(op), key(next), cerr)
		}
		if oerr := acceptedObligations(op, next, ev); oerr != nil {
			t.Errorf("status %s, event %+v: %v", op.Status, ev, oerr)
		}
	}
}

func TestOperationMachine_Invariants(t *testing.T) {
	t.Parallel()
	evs := allEvents()
	for _, s := range allStatuses() {
		for _, op := range samples(s) {
			if s != operation.None {
				if err := operation.Check(op); err != nil {
					t.Errorf("sample %s is illegal: %v", key(op), err)
					continue
				}
			}
			checkOpInvariantsFrom(t, op, evs)
		}
	}
}

func TestOperationMachine_OnlyOwnerLeavesFailed(t *testing.T) {
	t.Parallel()
	for _, op := range samples(operation.FailedAtStep) {
		for _, k := range operation.EventKinds() {
			for _, e := range eventsFor(k) {
				next, err := apply(op, e)
				if err != nil {
					continue
				}
				if k != operation.OwnerContinued || next.Status == operation.FailedAtStep {
					t.Errorf("%s: %s accepted into %s", key(op), k, next.Status)
				}
			}
		}
		if operation.Resumable(op) {
			if _, err := apply(op, tev{ev: resumed(0), probes: "todo"}); err != nil {
				t.Errorf("%s: resumable but the owner is refused: %v", key(op), err)
			}
		}
	}
}

func checkRejections(t *testing.T, op operation.Op, k operation.EventKind) {
	t.Helper()
	for _, e := range eventsFor(k) {
		next, err := apply(op, e)
		if err == nil {
			continue
		}
		if key(next) != key(op) {
			t.Errorf("%s: %s rejected but changed the op", key(op), k)
		}
		if operation.CodeOf(err) == "" {
			t.Errorf("%s: %s rejected without a code: %v", key(op), k, err)
		}
	}
}

func TestOperationMachine_RejectionsLeaveTheOpUntouched(t *testing.T) {
	t.Parallel()
	for _, s := range operation.Statuses() {
		for _, op := range samples(s) {
			for _, k := range operation.EventKinds() {
				checkRejections(t, op, k)
			}
		}
	}
}
