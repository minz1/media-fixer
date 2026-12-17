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
	LastTarget     *lifecycle.Download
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
	currentlyDownloadProblem := getErr == nil && inc.Reason == string(lifecycle.ReasonDownloadProblem)
	allowLegacy := currentlyNoRelease ||
		(out.Searches > 0 && !currentlyDownloadProblem && !hasDownloadProblemEvent(events))
	out.NoReleaseDates = collectNoReleaseDates(events, allowLegacy)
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
		if target := parseSearchTarget(act.Params); target != nil {
			out.LastTarget = target
		}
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

func parseSearchTarget(raw any) *lifecycle.Download {
	if raw == nil {
		return nil
	}
	var data []byte
	if s, ok := raw.(string); ok {
		if s == "" {
			return nil
		}
		data = []byte(s)
	} else {
		var err error
		data, err = json.Marshal(raw)
		if err != nil {
			return nil
		}
	}
	var p struct {
		MediaType string `json:"media_type"`
		Title     string `json:"title"`
		Season    *int   `json:"season"`
		Episode   *int   `json:"episode"`
	}
	if json.Unmarshal(data, &p) != nil || p.Title == "" {
		return nil
	}
	season, episode := -1, -1
	if p.Season != nil {
		season = *p.Season
	}
	if p.Episode != nil {
		episode = *p.Episode
	}
	return &lifecycle.Download{
		MediaType: p.MediaType,
		Title:     p.Title,
		Season:    season,
		Episode:   episode,
		Stage:     lifecycle.StageSearching,
	}
}

func hasDownloadProblemEvent(events []*Event) bool {
	for _, ev := range events {
		var p struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Reason == string(lifecycle.ReasonDownloadProblem) {
			return true
		}
	}
	return false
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
