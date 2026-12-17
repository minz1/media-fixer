package operation_test

import (
	"reflect"
	"testing"

	"github.com/minz1/mediafixer/internal/operation"
)

func safeApplyOp(op operation.Op, ev tev) (operation.Op, any, error) {
	var next operation.Op
	var panicked any
	var err error
	func() {
		defer func() { panicked = recover() }()
		next, err = apply(op, ev)
	}()
	return next, panicked, err
}

func FuzzOperationMachine(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{0, 5, 8, 9, 12, 20, 21, 40, 41, 42, 50, 60})
	f.Add([]byte{1, 5, 14, 20, 40, 44, 5, 14, 20, 40, 45, 46, 47})
	f.Add([]byte{2, 255, 0, 3, 77, 130, 200, 31, 5, 6})
	evs := allEvents()
	f.Fuzz(func(t *testing.T, data []byte) {
		op := operation.Op{}
		for i, b := range data {
			ev := evs[int(b)%len(evs)]
			next, panicked, err := safeApplyOp(op, ev)
			if panicked != nil {
				t.Fatalf("step %d, event %+v from %s: panic: %v", i, ev, key(op), panicked)
			}
			if err != nil {
				if !reflect.DeepEqual(next, op) {
					t.Fatalf("step %d, event %+v: rejected but changed %s to %s", i, ev, key(op), key(next))
				}
				continue
			}
			if cerr := operation.Check(next); cerr != nil {
				t.Fatalf("step %d, event %+v: %s -> %s breaks invariant: %v", i, ev, key(op), key(next), cerr)
			}
			if oerr := acceptedObligations(op, next, ev); oerr != nil {
				t.Fatalf("step %d, event %+v: %v", i, ev, oerr)
			}
			op = next
		}
	})
}
