package db

import (
	"context"
	"encoding/json"
	"time"

	"github.com/minz1/mediafixer/internal/incident/lifecycle"
)

type SearchHistory struct {
	Searches       int
	FirstAt        time.Time
	LastAt         time.Time
	NoReleaseDates []time.Time
}

const toolNameArrSearchMissing = "arr_search_missing"

func (d *DB) SearchHistory(ctx context.Context, incidentID string) (SearchHistory, error) {
	actions, err := d.ListActions(ctx, incidentID)
	if err != nil {
		return SearchHistory{}, err
	}
	out := summarizeSearchActions(actions)
	events, err := d.EventsByKinds(ctx, incidentID, kindStatusChanged)
	if err != nil {
		return out, err
	}
	inc, getErr := d.GetIncident(ctx, incidentID)
	currentlyNoRelease := getErr == nil && inc.Reason == string(lifecycle.ReasonNoRelease)
	out.NoReleaseDates = collectNoReleaseDates(events, currentlyNoRelease)
	if len(out.NoReleaseDates) == 0 && currentlyNoRelease {
		out.NoReleaseDates = append(out.NoReleaseDates, inc.UpdatedAt.UTC())
	}
	return out, nil
}

func summarizeSearchActions(actions []*ActionLog) SearchHistory {
	var out SearchHistory
	for _, act := range actions {
		if act.Action != toolNameArrSearchMissing || act.Status != ActionApplied {
			continue
		}
		out.Searches++
		if act.AppliedAt == nil {
			continue
		}
		at := act.AppliedAt.UTC()
		if out.FirstAt.IsZero() || at.Before(out.FirstAt) {
			out.FirstAt = at
		}
		if out.LastAt.IsZero() || at.After(out.LastAt) {
			out.LastAt = at
		}
	}
	return out
}

func collectNoReleaseDates(events []*Event, allowLegacy bool) []time.Time {
	var dates []time.Time
	var prevStatus string
	for _, ev := range events {
		var p struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(ev.Payload, &p) != nil {
			continue
		}
		isLegacy := allowLegacy && prevStatus == string(lifecycle.AwaitingDownload) &&
			p.Status == string(lifecycle.ManualTestNeeded) && p.Reason == ""
		if p.Reason == string(lifecycle.ReasonNoRelease) || isLegacy {
			dates = append(dates, ev.At.UTC())
		}
		prevStatus = p.Status
	}
	return dates
}
