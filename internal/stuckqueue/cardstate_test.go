package stuckqueue_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/minz1/mediafixer/internal/card"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

func TestCardRenderer_PointLookupIsolationAndCaseInsensitive(t *testing.T) {
	t.Parallel()
	e, s := newSched(t)
	now := e.clock.Now()

	for i := range 25 {
		row := notifiedRow(e, stuckqueue.OfferRemove, fmt.Sprintf("fp-s-%d", i))
		row.Key = sonarrKey(fmt.Sprintf("DL-%02d", i))
		seedSnap(t, e, row)
	}

	target := notifiedRow(e, stuckqueue.OfferAll, "fp-target")
	target.Key = sonarrKey("TARGET-ID")
	seedSnap(t, e, target)

	radarrSame := stuckqueue.Snapshot{
		Key:        stuckqueue.Key{App: stuckqueue.AppRadarr, DownloadID: "TARGET-ID"},
		State:      stuckqueue.StateActed,
		FirstSeen:  now.Add(-8 * time.Hour),
		NotifiedAt: now.Add(-2 * time.Hour),
		Acted: &stuckqueue.Acted{
			Action: stuckqueue.ActionRemove,
			At:     now.Add(-time.Minute),
			Result: stuckqueue.ResultOK,
		},
	}
	seedSnap(t, e, radarrSame)

	up, ok := render(t, s, card.StuckSubject("s", "target-id"))
	if !ok || up.Status != "" {
		t.Fatalf("sonarr update = %+v, ok = %v", up, ok)
	}
	if got := buttonVerbs(t, up.Buttons); !slices.Equal(got, []string{"import", "regrab", "remove"}) {
		t.Fatalf("sonarr verbs = %v, want import/regrab/remove", got)
	}
	a, err := card.Decode(up.Buttons[0].ID)
	if err != nil || !slices.Equal(a.Args, []string{"s", "TARGET-ID", "fp-target"}) {
		t.Fatalf("sonarr button args = %v, err = %v", a.Args, err)
	}

	rup, rok := render(t, s, card.StuckSubject("r", "target-id"))
	wantRadarr := fmt.Sprintf("✅ Removed · <t:%d:t>", radarrSame.Acted.At.Unix())
	if !rok || rup.Status != wantRadarr || len(rup.Buttons) != 0 {
		t.Fatalf("radarr update = %+v, ok = %v; want %q with no buttons", rup, rok, wantRadarr)
	}

	missing, mok := render(t, s, card.StuckSubject("s", "absent"))
	if !mok || missing.Status != "left the queue" || len(missing.Buttons) != 0 {
		t.Fatalf("absent update = %+v, ok = %v", missing, mok)
	}
}
