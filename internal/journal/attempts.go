package journal

import (
	"context"
	"encoding/json"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
)

type actionAttemptedPayload struct {
	Generation int64          `json:"generation"`
	Tool       string         `json:"tool"`
	Params     map[string]any `json:"params,omitempty"`
}

type ownerRerunPayload struct {
	Generation   int64 `json:"generation"`
	Silent       bool  `json:"silent,omitempty"`
	DiagnoseOnly bool  `json:"diagnose_only,omitempty"`
}

type OwnerRerunOptions struct {
	Silent       bool
	DiagnoseOnly bool
}

type Attempt struct {
	IncidentID string
	Generation int64
	Tool       string
	Params     map[string]any
	At         time.Time
}

type AppliedAction struct {
	Generation int64
	Action     string
	Params     map[string]any
	Status     string
}

type AttemptLog struct {
	Attempts   []Attempt
	Applied    []AppliedAction
	OwnerRerun int64
}

func ActionAttemptedEvent(incidentID string, generation int64, tool string, params map[string]any) (*db.Event, error) {
	payload, err := json.Marshal(actionAttemptedPayload{Generation: generation, Tool: tool, Params: params})
	if err != nil {
		return nil, err
	}
	return &db.Event{IncidentID: incidentID, At: time.Now(), Kind: string(KindActionAttempted), Payload: payload}, nil
}

func OwnerRerunEvent(incidentID string, generation int64) (*db.Event, error) {
	return OwnerRerunEventWithOptions(incidentID, generation, OwnerRerunOptions{})
}

func OwnerRerunEventWithOptions(incidentID string, generation int64, opts OwnerRerunOptions) (*db.Event, error) {
	payload, err := json.Marshal(ownerRerunPayload{
		Generation:   generation,
		Silent:       opts.Silent,
		DiagnoseOnly: opts.DiagnoseOnly,
	})
	if err != nil {
		return nil, err
	}
	return &db.Event{IncidentID: incidentID, At: time.Now(), Kind: string(KindOwnerRerun), Payload: payload}, nil
}

type runStartedGenPayload struct {
	Seed       []openai.ChatCompletionMessage `json:"seed"`
	Generation int64                          `json:"generation"`
}

func (j *Journal) RunStartedGen(
	ctx context.Context, incidentID string, generation int64, seed []openai.ChatCompletionMessage,
) error {
	payload, err := json.Marshal(runStartedGenPayload{Seed: seed, Generation: generation})
	if err != nil {
		return err
	}
	return j.Append(ctx, &db.Event{IncidentID: incidentID, Kind: string(KindRunStarted), Payload: payload})
}

type rerunLift struct {
	marker     ownerRerunPayload
	relaunches int64
	ended      bool
	ranAt      int64
}

func rerunKinds() []string {
	return []string{string(KindOwnerRerun), string(KindRunStarted), string(KindStatusChanged)}
}

func (l *rerunLift) see(e *db.Event) {
	var p struct {
		ownerRerunPayload

		Status string `json:"status"`
	}
	if json.Unmarshal(e.Payload, &p) != nil {
		return
	}
	switch {
	case e.Kind == string(KindOwnerRerun):
		if p.Generation >= l.marker.Generation {
			*l = rerunLift{marker: p.ownerRerunPayload, relaunches: -1}
		}
	case l.marker.Generation == 0 || l.ended:
	case e.Kind == string(KindRunStarted):
		if p.Generation > 0 && p.Generation < l.marker.Generation {
			return
		}
		l.ended, l.ranAt = true, p.Generation
	case e.Kind == string(KindStatusChanged):
		l.move(lifecycle.State(p.Status))
	}
}

func (l *rerunLift) move(st lifecycle.State) {
	if st == lifecycle.Reopened {
		l.relaunches++
		return
	}
	l.ended = st != lifecycle.Investigating
}

func (l *rerunLift) carried(generation int64) bool {
	moved := generation - l.marker.Generation
	return moved > 0 && moved <= l.relaunches
}

func (l *rerunLift) generation() int64 {
	if l.carried(l.ranAt) {
		return l.ranAt
	}
	return l.marker.Generation
}

func (l *rerunLift) covers(generation int64) bool {
	return generation == l.generation() || (!l.ended && l.carried(generation))
}

func (j *Journal) DiagnosisOnlyGeneration(ctx context.Context, incidentID string, generation int64) (bool, error) {
	if j == nil || generation <= 0 {
		return false, nil
	}
	events, err := j.db.EventsByKinds(ctx, incidentID, rerunKinds()...)
	if err != nil {
		return false, err
	}
	var lift rerunLift
	for _, ev := range events {
		lift.see(ev)
	}
	return lift.marker.DiagnoseOnly && lift.covers(generation), nil
}

func (j *Journal) IsDiagnosisOnlyGeneration(ctx context.Context, incidentID string, generation int64) bool {
	diag, err := j.DiagnosisOnlyGeneration(ctx, incidentID, generation)
	if err != nil {
		return true
	}
	return diag
}

func (j *Journal) LatestRunIsDiagnosisOnly(ctx context.Context, incidentID string) bool {
	if j == nil {
		return false
	}
	events, err := j.db.EventsByKinds(ctx, incidentID, rerunKinds()...)
	if err != nil || len(events) == 0 {
		return false
	}
	var (
		lift          rerunLift
		sawLaterStart bool
	)
	for _, ev := range events {
		if ev.Kind == string(KindOwnerRerun) {
			sawLaterStart = false
		} else if ev.Kind == string(KindRunStarted) && lift.ended {
			var p ownerRerunPayload
			if json.Unmarshal(ev.Payload, &p) == nil && (p.Generation == 0 || p.Generation >= lift.marker.Generation) {
				sawLaterStart = true
			}
		}
		lift.see(ev)
	}
	return lift.marker.DiagnoseOnly && !sawLaterStart
}

func (j *Journal) ActionAttempts(ctx context.Context, incidentID string) (AttemptLog, error) {
	events, err := j.db.EventsByKinds(ctx, incidentID,
		append(rerunKinds(), string(KindActionAttempted), string(KindActionApplied))...)
	if err != nil {
		return AttemptLog{}, err
	}
	var out AttemptLog
	var lift rerunLift
	for _, e := range events {
		switch e.Kind {
		case string(KindActionAttempted):
			var p actionAttemptedPayload
			if json.Unmarshal(e.Payload, &p) == nil {
				out.Attempts = append(out.Attempts, Attempt{
					IncidentID: e.IncidentID, Generation: p.Generation, Tool: p.Tool, Params: p.Params, At: e.At,
				})
			}
		case string(KindActionApplied):
			var p struct {
				Action     string         `json:"action"`
				Params     map[string]any `json:"params"`
				Status     string         `json:"status"`
				Generation int64          `json:"generation"`
			}
			if json.Unmarshal(e.Payload, &p) == nil {
				out.Applied = append(out.Applied, AppliedAction{
					Generation: p.Generation, Action: p.Action, Params: p.Params, Status: p.Status,
				})
			}
		default:
			lift.see(e)
		}
	}
	out.OwnerRerun = lift.generation()
	return out, nil
}

func (j *Journal) AttemptsSince(ctx context.Context, tool string, since time.Time) ([]Attempt, error) {
	events, err := j.db.EventsOfKindSince(ctx, string(KindActionAttempted), since)
	if err != nil {
		return nil, err
	}
	var out []Attempt
	for _, e := range events {
		var p actionAttemptedPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.Tool != tool {
			continue
		}
		out = append(out, Attempt{
			IncidentID: e.IncidentID, Generation: p.Generation, Tool: p.Tool, Params: p.Params, At: e.At,
		})
	}
	return out, nil
}
