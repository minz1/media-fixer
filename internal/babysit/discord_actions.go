package babysit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

const (
	gibBytes            = 1 << 30
	mibBytes            = 1 << 20
	maxSummaryClipRunes = 240
)

type discordHelper struct {
	svc *Service
	sch *stuckqueue.Scheduler
}

func NewDiscordHelper(svc *Service, sch *stuckqueue.Scheduler) stuckqueue.DiscordHelper {
	return &discordHelper{svc: svc, sch: sch}
}

func (h *discordHelper) ProposeDiscordImport(
	ctx context.Context, app stuckqueue.App, downloadID, targetsFP string,
) (stuckqueue.DiscordProposal, error) {
	switch app {
	case stuckqueue.AppSonarr:
		return h.proposeSonarrDiscord(ctx, downloadID, targetsFP)
	case stuckqueue.AppRadarr:
		return h.proposeRadarrDiscord(ctx, downloadID, targetsFP)
	default:
		return stuckqueue.DiscordProposal{}, fmt.Errorf("unsupported app %q", app)
	}
}

func (h *discordHelper) proposeSonarrDiscord(
	ctx context.Context, downloadID, targetsFP string,
) (stuckqueue.DiscordProposal, error) {
	if h.svc.Sonarr == nil || !h.svc.Sonarr.Configured() {
		return stuckqueue.DiscordProposal{}, errors.New("sonarr is not configured")
	}
	entries, err := h.svc.Sonarr.QueueEntries(ctx)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	d, seriesID, err := singleSeriesDownload(entries, downloadID, targetsFP)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	prop, err := h.svc.ProposeImport(ctx, seriesID, d.DownloadID)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	var mapped []stuckqueue.MappedFile
	var codes []string
	for _, r := range prop.Rows {
		if !r.Ticked || len(r.Episodes) == 0 {
			continue
		}
		ids := make([]int, len(r.Episodes))
		for i, ep := range r.Episodes {
			ids[i] = ep.ID
			codes = append(codes, fmt.Sprintf("S%02dE%02d", ep.SeasonNumber, ep.EpisodeNumber))
		}
		mapped = append(mapped, stuckqueue.MappedFile{Path: r.Path, EpisodeIDs: ids})
	}
	if len(mapped) == 0 {
		return stuckqueue.DiscordProposal{}, errors.New("no files could be mapped automatically; use Monitoring tab")
	}
	summary := clipDiscordSummary(fmt.Sprintf(
		"Proposed (%s): %d/%d file(s) → %s",
		prop.Source, len(mapped), len(prop.Rows), strings.Join(codes, ", "),
	))
	return stuckqueue.DiscordProposal{
		Summary: summary,
		Confirm: func(cctx context.Context) (string, error) {
			return h.sch.ImportMapped(cctx, seriesID, prop.DownloadID, prop.TargetsFP, mapped)
		},
	}, nil
}

func (h *discordHelper) proposeRadarrDiscord(
	ctx context.Context, downloadID, targetsFP string,
) (stuckqueue.DiscordProposal, error) {
	if h.svc.Radarr == nil || !h.svc.Radarr.Configured() {
		return stuckqueue.DiscordProposal{}, errors.New(errRadarrOff)
	}
	entries, err := h.svc.Radarr.QueueEntries(ctx)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	d, movieID, err := singleMovieDownload(entries, downloadID, targetsFP)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	prop, err := h.svc.ProposeMovieImport(ctx, movieID, d.DownloadID)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	var paths []string
	var labels []string
	for _, r := range prop.Rows {
		if !r.Ticked {
			continue
		}
		paths = append(paths, r.Path)
		labels = append(labels, fmt.Sprintf("%s (%s)", r.Rel, humanBytes(r.Size)))
	}
	if len(paths) == 0 {
		return stuckqueue.DiscordProposal{}, errors.New("no importable movie file found; use Monitoring tab")
	}
	summary := clipDiscordSummary("Proposed movie import: " + strings.Join(labels, ", "))
	return stuckqueue.DiscordProposal{
		Summary: summary,
		Confirm: func(cctx context.Context) (string, error) {
			return h.sch.ImportMappedMovie(cctx, movieID, prop.DownloadID, prop.TargetsFP, paths)
		},
	}, nil
}

func (h *discordHelper) FindDiscordGrab(
	ctx context.Context, app stuckqueue.App, downloadID, targetsFP string,
) (stuckqueue.DiscordProposal, error) {
	switch app {
	case stuckqueue.AppSonarr:
		return h.findSonarrGrabDiscord(ctx, downloadID, targetsFP)
	case stuckqueue.AppRadarr:
		return h.findRadarrGrabDiscord(ctx, downloadID, targetsFP)
	default:
		return stuckqueue.DiscordProposal{}, fmt.Errorf("unsupported app %q", app)
	}
}

func (h *discordHelper) findSonarrGrabDiscord(
	ctx context.Context, downloadID, targetsFP string,
) (stuckqueue.DiscordProposal, error) {
	if h.svc.Sonarr == nil || !h.svc.Sonarr.Configured() {
		return stuckqueue.DiscordProposal{}, errors.New("sonarr is not configured")
	}
	entries, err := h.svc.Sonarr.QueueEntries(ctx)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	d, seriesID, err := singleSeriesDownload(entries, downloadID, targetsFP)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	season := downloadSeason(d)
	if season <= 0 {
		return stuckqueue.DiscordProposal{}, errors.New("could not determine season for release search")
	}
	found, err := h.svc.FindReleases(ctx, seriesID, season)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	best, ok := pickBestRelease(found.Releases)
	if !ok {
		return stuckqueue.DiscordProposal{}, fmt.Errorf("no releases found for season %d", season)
	}
	override := len(best.MappedEpisodeInfo) == 0
	if override && len(found.Missing) == 0 {
		return stuckqueue.DiscordProposal{}, fmt.Errorf("nothing missing in season %d to override-grab", season)
	}
	req := GrabRequest{
		Season:    season,
		GUID:      best.GUID,
		Title:     best.Title,
		IndexerID: best.IndexerID,
		Override:  override,
		Quality:   best.QualityJSON,
		Languages: best.Languages,
	}
	summary := formatGrabSummary(fmt.Sprintf("S%02d", season), best)
	return stuckqueue.DiscordProposal{
		Summary: summary,
		Confirm: func(cctx context.Context) (string, error) {
			return h.svc.Grab(cctx, seriesID, req)
		},
	}, nil
}

func (h *discordHelper) findRadarrGrabDiscord(
	ctx context.Context, downloadID, targetsFP string,
) (stuckqueue.DiscordProposal, error) {
	if h.svc.Radarr == nil || !h.svc.Radarr.Configured() {
		return stuckqueue.DiscordProposal{}, errors.New(errRadarrOff)
	}
	entries, err := h.svc.Radarr.QueueEntries(ctx)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	_, movieID, err := singleMovieDownload(entries, downloadID, targetsFP)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	found, err := h.svc.FindMovieReleases(ctx, movieID)
	if err != nil {
		return stuckqueue.DiscordProposal{}, err
	}
	best, ok := pickBestRelease(found.Releases)
	if !ok {
		return stuckqueue.DiscordProposal{}, errors.New("no releases found for this movie")
	}
	req := GrabRequest{
		GUID:      best.GUID,
		Title:     best.Title,
		IndexerID: best.IndexerID,
		Override:  len(best.Rejections) > 0,
		Quality:   best.QualityJSON,
		Languages: best.Languages,
	}
	summary := formatGrabSummary("movie", best)
	return stuckqueue.DiscordProposal{
		Summary: summary,
		Confirm: func(cctx context.Context) (string, error) {
			return h.svc.GrabMovie(cctx, movieID, req)
		},
	}, nil
}

func singleSeriesDownload(entries []client.QueueEntry, downloadID, targetsFP string) (stuckqueue.Download, int, error) {
	return singleOwnerDownload(
		stuckqueue.AppSonarr, entries, downloadID, targetsFP,
		func(r client.QueueEntry) int { return r.SeriesID }, "show", "shows",
	)
}

func singleMovieDownload(entries []client.QueueEntry, downloadID, targetsFP string) (stuckqueue.Download, int, error) {
	return singleOwnerDownload(
		stuckqueue.AppRadarr, entries, downloadID, targetsFP,
		func(r client.QueueEntry) int { return r.MovieID }, "movie", "movies",
	)
}

func singleOwnerDownload(
	app stuckqueue.App,
	entries []client.QueueEntry,
	downloadID, targetsFP string,
	idOf func(client.QueueEntry) int,
	singular, plural string,
) (stuckqueue.Download, int, error) {
	downloads := stuckqueue.Group(app, entries)
	i := slices.IndexFunc(downloads, func(d stuckqueue.Download) bool {
		return strings.EqualFold(d.DownloadID, downloadID)
	})
	if i < 0 {
		return stuckqueue.Download{}, 0, fmt.Errorf("this download is no longer in the %s queue", app.Name())
	}
	d := downloads[i]
	if targetsFP != "" && d.TargetsFP() != targetsFP {
		return stuckqueue.Download{}, 0, errors.New("this download changed since the card was rendered")
	}
	ownerID := 0
	for _, r := range d.Records {
		if id := idOf(r); id > 0 {
			if ownerID > 0 && ownerID != id {
				return stuckqueue.Download{}, 0, fmt.Errorf("download spans multiple %s; use Monitoring tab", plural)
			}
			ownerID = id
		}
	}
	if ownerID == 0 {
		return stuckqueue.Download{}, 0, fmt.Errorf("download is not linked to a %s", singular)
	}
	return d, ownerID, nil
}

func downloadSeason(d stuckqueue.Download) int {
	for _, r := range d.Records {
		if r.SeasonNumber > 0 {
			return r.SeasonNumber
		}
	}
	return 0
}

func pickBestRelease(rels []client.Release) (client.Release, bool) {
	if len(rels) == 0 {
		return client.Release{}, false
	}
	for _, r := range rels {
		if len(r.Rejections) == 0 {
			return r, true
		}
	}
	return rels[0], true
}

func formatGrabSummary(scope string, r client.Release) string {
	extra := ""
	if len(r.Rejections) > 0 {
		extra = " (rejected: " + r.Rejections[0] + ")"
	}
	return clipDiscordSummary(fmt.Sprintf(
		"Top release for %s: %s (%s, %s)%s",
		scope, r.Title, r.Indexer, humanBytes(r.Size), extra,
	))
}

func humanBytes(n int64) string {
	if n >= gibBytes {
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(gibBytes))
	}
	return fmt.Sprintf("%.0f MiB", float64(n)/float64(mibBytes))
}

func clipDiscordSummary(s string) string {
	r := []rune(s)
	if len(r) <= maxSummaryClipRunes {
		return s
	}
	return string(r[:maxSummaryClipRunes]) + "…"
}
