package babysit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minz1/mediafixer/internal/client"
	"github.com/minz1/mediafixer/internal/stuckqueue"
)

const (
	movieGrabNotice = "Grabbed. Once it finishes downloading, Radarr imports it; " +
		"if it can't, it appears under Stuck downloads here."
	errRadarrOff = "radarr is not configured"
)

type MovieRow struct {
	MovieID    int
	Title      string
	HasFile    bool
	QueueItems int
}

type MovieShow struct {
	Movie     *client.Movie
	RadarrErr string
	Queue     []stuckqueue.Item
	Live      []LiveStuck
	Stuck     bool
}

type MovieProposalRow struct {
	Path       string
	Rel        string
	Size       int64
	Rejections []string
	Skip       string
	Ticked     bool
}

type MovieProposal struct {
	DownloadID string
	Title      string
	TargetsFP  string
	Rows       []MovieProposalRow
}

func (p MovieProposal) Importable() bool {
	return slices.ContainsFunc(p.Rows, func(r MovieProposalRow) bool { return r.Skip == "" })
}

type MovieFound struct {
	Releases []client.Release
}

func radarrItems(res stuckqueue.Result) []stuckqueue.Item {
	var out []stuckqueue.Item
	for _, a := range res.Apps {
		if a.App == stuckqueue.AppRadarr {
			out = append(out, a.Items...)
		}
	}
	return out
}

func (s *Service) radarrQueueItems() []stuckqueue.Item {
	if s.State == nil {
		return nil
	}
	res, _, _ := s.State()
	return radarrItems(res)
}

func itemMovies(it stuckqueue.Item) map[int]bool {
	ids := map[int]bool{}
	for _, r := range it.Records {
		if r.MovieID > 0 {
			ids[r.MovieID] = true
		}
	}
	return ids
}

func (s *Service) fillMovieList(ctx context.Context, l *List) {
	if s.Radarr == nil || !s.Radarr.Configured() {
		return
	}
	qCount := map[int]int{}
	for _, it := range s.radarrQueueItems() {
		for id := range itemMovies(it) {
			qCount[id]++
		}
	}
	movies, err := s.Radarr.ListMovies(ctx)
	if err != nil {
		l.RadarrErr = err.Error()
		for id, n := range qCount {
			l.Movies = append(l.Movies, MovieRow{
				MovieID: id, Title: fmt.Sprintf("Movie %d", id), QueueItems: n,
			})
		}
		sortMovieRows(l.Movies)
		return
	}
	seen := map[int]bool{}
	for _, m := range movies {
		n := qCount[m.ID]
		if n == 0 && (m.HasFile || !m.Monitored) {
			continue
		}
		seen[m.ID] = true
		l.Movies = append(l.Movies, MovieRow{
			MovieID: m.ID, Title: m.Title, HasFile: m.HasFile, QueueItems: n,
		})
	}
	for id, n := range qCount {
		if !seen[id] {
			l.Movies = append(l.Movies, MovieRow{
				MovieID: id, Title: fmt.Sprintf("Movie %d", id), QueueItems: n,
			})
		}
	}
	sortMovieRows(l.Movies)
}

func sortMovieRows(rows []MovieRow) {
	slices.SortFunc(rows, func(a, b MovieRow) int {
		return cmp.Or(
			cmp.Compare(boolInt(a.QueueItems == 0), boolInt(b.QueueItems == 0)),
			cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)),
			cmp.Compare(a.MovieID, b.MovieID),
		)
	})
}

func (s *Service) ShowMovie(ctx context.Context, movieID int) (MovieShow, error) {
	if s.Radarr == nil || !s.Radarr.Configured() {
		return MovieShow{}, errors.New(errRadarrOff)
	}
	var sh MovieShow
	for _, it := range s.radarrQueueItems() {
		if itemMovies(it)[movieID] {
			sh.Queue = append(sh.Queue, it)
		}
	}
	sh.Stuck = len(sh.Queue) > 0
	switch err := s.fillRadarr(ctx, &sh, movieID); {
	case errors.Is(err, client.ErrNotFound):
		return MovieShow{}, err
	case err != nil:
		sh.RadarrErr = err.Error()
	}
	return sh, nil
}

func (s *Service) fillRadarr(ctx context.Context, sh *MovieShow, movieID int) error {
	movie, err := s.Radarr.GetMovie(ctx, movieID)
	if err != nil {
		return err
	}
	sh.Movie = &movie
	entries, err := s.Radarr.QueueEntries(ctx)
	if err != nil {
		return err
	}
	sh.Live = liveStuckMovie(entries, movieID, sh.Queue)
	sh.Stuck = sh.Stuck || len(sh.Live) > 0
	return nil
}

func liveStuckMovie(entries []client.QueueEntry, movieID int, last []stuckqueue.Item) []LiveStuck {
	var out []LiveStuck
	for _, d := range stuckqueue.Group(stuckqueue.AppRadarr, entries) {
		if !d.Stuck() || !d.OwnedByMovie(movieID) {
			continue
		}
		l := LiveStuck{Download: d}
		for i := range last {
			if strings.EqualFold(last[i].DownloadID, d.DownloadID) {
				l.Last = &last[i]
				break
			}
		}
		out = append(out, l)
	}
	return out
}

func findMovieDownload(entries []client.QueueEntry, movieID int, downloadID string) (stuckqueue.Download, bool) {
	for _, d := range stuckqueue.Group(stuckqueue.AppRadarr, entries) {
		if strings.EqualFold(d.DownloadID, downloadID) && d.Stuck() && d.OwnedByMovie(movieID) {
			return d, true
		}
	}
	return stuckqueue.Download{}, false
}

func (s *Service) ProposeMovieImport(ctx context.Context, movieID int, downloadID string) (MovieProposal, error) {
	if s.Radarr == nil || !s.Radarr.Configured() {
		return MovieProposal{}, errors.New(errRadarrOff)
	}
	release, ok := claim(&s.mu, &s.proposing, "movie:"+strings.ToLower(downloadID))
	if !ok {
		return MovieProposal{}, ErrProposeRunning
	}
	defer release()

	entries, err := s.Radarr.QueueEntries(ctx)
	if err != nil {
		return MovieProposal{}, err
	}
	d, found := findMovieDownload(entries, movieID, downloadID)
	if !found {
		return MovieProposal{}, errors.New("this download is no longer stuck in Radarr's queue for this movie")
	}
	cands, err := s.Radarr.ManualImportCandidates(ctx, d.DownloadID)
	if err != nil {
		return MovieProposal{}, err
	}
	if len(cands) == 0 {
		return MovieProposal{}, fmt.Errorf("%w: Radarr found no files to import", stuckqueue.ErrRefused)
	}
	rels := candidateRels(d, cands)
	largestIdx := -1
	var largestSize int64
	rows := make([]MovieProposalRow, len(cands))
	for i, c := range cands {
		skip := ""
		low := strings.ToLower(filepath.Base(c.Path))
		if strings.Contains(low, "sample") || strings.Contains(low, "trailer") {
			skip = "sample/extra"
		}
		rows[i] = MovieProposalRow{
			Path: c.Path, Rel: rels[i], Size: c.Size, Rejections: c.Rejections, Skip: skip,
		}
		if skip == "" && c.Size >= largestSize {
			largestSize = c.Size
			largestIdx = i
		}
	}
	if largestIdx >= 0 {
		rows[largestIdx].Ticked = true
	}
	return MovieProposal{
		DownloadID: d.DownloadID,
		Title:      d.Title,
		TargetsFP:  d.TargetsFP(),
		Rows:       rows,
	}, nil
}

func (s *Service) FindMovieReleases(ctx context.Context, movieID int) (MovieFound, error) {
	if s.Radarr == nil || !s.Radarr.Configured() {
		return MovieFound{}, errors.New(errRadarrOff)
	}
	release, ok := claim(&s.mu, &s.finding, -movieID)
	if !ok {
		return MovieFound{}, ErrFindRunning
	}
	defer release()
	rels, err := s.Radarr.MovieReleases(ctx, movieID)
	if err != nil {
		return MovieFound{}, err
	}
	return MovieFound{Releases: rels}, nil
}

func (s *Service) GrabMovie(ctx context.Context, movieID int, g GrabRequest) (string, error) {
	if s.Radarr == nil || !s.Radarr.Configured() {
		return "", errors.New(errRadarrOff)
	}
	var err error
	if g.Override {
		if !validShape[map[string]any](g.Quality) || !validShape[[]any](g.Languages) {
			return "", errors.New(errInvalidData)
		}
		s.logger().InfoContext(ctx, "monitoring: movie grab",
			"movie", movieID, "title", g.Title, "indexer", g.IndexerID, "override", true)
		err = s.Radarr.GrabMovieReleaseOverride(ctx, g.GUID, g.IndexerID, movieID, g.Quality, g.Languages)
	} else {
		s.logger().InfoContext(ctx, "monitoring: movie grab",
			"movie", movieID, "title", g.Title, "indexer", g.IndexerID, "override", false)
		err = s.Radarr.GrabRelease(ctx, g.GUID, g.IndexerID)
	}
	if client.ReleaseExpired(err) {
		return "", errors.New("the search expired; find releases again")
	}
	if err != nil {
		return "", err
	}
	return movieGrabNotice, nil
}
