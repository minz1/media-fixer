package incident

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/db"
	"github.com/minz1/mendarr/internal/incident/lifecycle"
)

func (s *Service) startPendingOutcomeTracking(ctx context.Context, id string, gen int64, target *agent.SearchTarget) {
	ev := lifecycle.Event{Kind: lifecycle.RunFinished, Gen: gen, Outcome: lifecycle.Outcome{
		Kind: lifecycle.OutcomeAwaitDownload,
		Target: &lifecycle.Download{
			MediaType: target.MediaType, Title: target.Title, Season: target.Season, Episode: target.Episode,
		},
	}}
	s.applyOutcome(ctx, id, ev)
}

func pendingOutcomeOf(d *lifecycle.Download) *db.PendingOutcome {
	return &db.PendingOutcome{
		MediaType: d.MediaType, Title: d.Title, Season: d.Season, Episode: d.Episode, StartedAt: d.StartedAt,
		LastStage: string(d.Stage), QueueStatus: d.QueueStatus, LastProgressAt: d.LastProgressAt,
		LastProgressPct: d.LastProgressPct, GrabNotified: d.GrabNotified, KeepSearching: d.KeepSearching,
		KeepSearchingUntil: d.KeepSearchingUntil,
	}
}

func (s *Service) downloadCheck(ctx context.Context, id string, gen int64, seq int) {
	snap, _, ok := s.checkTarget(ctx, id, gen, lifecycle.AwaitingDownload)
	obs := s.observer()
	if !ok || snap.Download == nil || obs == nil {
		return
	}
	ev := lifecycle.Event{Kind: lifecycle.DownloadObserved, Gen: gen, Seq: seq}
	o, err := obs.CheckPendingOutcome(ctx, pendingOutcomeOf(snap.Download))
	if err != nil {
		s.log.WarnContext(ctx, "pending outcome check failed, will retry", "incident", id, "error", err)
		ev.Err = err.Error()
	} else {
		ev.Obs = &lifecycle.Observation{
			HasFile: o.HasFile, InQueue: o.QueueStage != "", QueueStatus: o.QueueStage, ProgressPct: o.ProgressPct,
		}
	}
	if _, err = s.apply(ctx, id, ev, nil); err != nil {
		s.logCheckErr(ctx, id, err)
	}
}

func KeepSearchingSpan(days int) string {
	if days == 1 {
		return "a day"
	}
	return fmt.Sprintf("%d days", days)
}

type EpisodeRef struct {
	Season  int
	Episode int
}

func (s *Service) ArmSonarrDownloadWake(ctx context.Context, mediaType, title string, season, episode int) error {
	return s.ArmSonarrDownloadWakeBatch(ctx, mediaType, title, []EpisodeRef{{Season: season, Episode: episode}})
}

func (s *Service) ArmSonarrDownloadWakeBatch(
	ctx context.Context, mediaType, title string, episodes []EpisodeRef,
) error {
	if len(episodes) == 0 {
		return nil
	}
	return s.armDownloadWake(ctx, "sonarr", func(_ *db.Incident, d *lifecycle.Download) bool {
		return downloadMatchesAny(d, mediaType, title, episodes)
	})
}

func (s *Service) ArmRadarrDownloadWake(ctx context.Context, title string, tmdbID int) error {
	return s.armDownloadWake(ctx, "radarr", func(inc *db.Incident, d *lifecycle.Download) bool {
		return movieDownloadMatches(d, inc.Media, title, tmdbID)
	})
}

func (s *Service) armDownloadWake(
	ctx context.Context, app string, matches func(*db.Incident, *lifecycle.Download) bool,
) error {
	incs, err := s.db.FindByStatus(ctx, lifecycle.AwaitingDownload)
	if err != nil {
		return err
	}
	for _, inc := range incs {
		snap, loadErr := s.db.GetIncidentSnapshot(ctx, inc.ID)
		if loadErr != nil {
			s.log.ErrorContext(ctx, app+" wake: load incident", "incident", inc.ID, "error", loadErr)
			continue
		}
		if !matches(inc, snap.Download) {
			continue
		}
		s.scheduleCheckEarlier(inc.ID, lifecycle.Effect{
			Kind:  lifecycle.ScheduleCheck,
			Gen:   snap.Generation,
			Seq:   snap.CheckSeq(),
			At:    time.Now(),
			Check: lifecycle.CheckDownload,
		})
	}
	return nil
}

func movieDownloadMatches(d *lifecycle.Download, media *db.MediaInfo, title string, tmdbID int) bool {
	if d == nil || d.MediaType != db.MediaMovie {
		return false
	}
	if tmdbID > 0 && media != nil && media.MediaType == db.MediaMovie && media.TmdbID > 0 {
		return media.TmdbID == tmdbID
	}
	return title != "" && strings.EqualFold(d.Title, title)
}

func downloadMatchesAny(d *lifecycle.Download, mediaType, title string, episodes []EpisodeRef) bool {
	if d == nil || d.MediaType != mediaType || !strings.EqualFold(d.Title, title) {
		return false
	}
	for _, ep := range episodes {
		if (d.Season < 0 || d.Season == ep.Season) && (d.Episode < 0 || d.Episode == ep.Episode) {
			return true
		}
	}
	return false
}
