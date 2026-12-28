package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	slowHTTPTimeout  = 15 * time.Minute
	statusBodyLimit  = 200
	statusScanLimit  = 64 << 10
	pathRelease      = "/api/v3/release"
	paramSeasonQuery = "seasonNumber"
)

type Release struct {
	GUID              string   `json:"guid"`
	InfoHash          string   `json:"infoHash"`
	IndexerID         int      `json:"indexerId"`
	Title             string   `json:"title"`
	Indexer           string   `json:"indexer"`
	Protocol          string   `json:"protocol"`
	FullSeason        bool     `json:"fullSeason"`
	Rejections        []string `json:"rejections"`
	ReleaseWeight     int      `json:"releaseWeight"`
	CustomFormatScore int      `json:"customFormatScore"`
	SeasonNumber      int      `json:"seasonNumber"`
	Size              int64    `json:"size"`
	Quality           struct {
		Quality struct {
			Name string `json:"name"`
		} `json:"quality"`
	} `json:"quality"`
	QualityJSON       json.RawMessage `json:"-"`
	Languages         json.RawMessage `json:"languages"`
	MappedEpisodeInfo []struct {
		ID int `json:"id"`
	} `json:"mappedEpisodeInfo"`
}

func (r *Release) UnmarshalJSON(b []byte) error {
	type plain Release
	if err := json.Unmarshal(b, (*plain)(r)); err != nil {
		return err
	}
	var raw struct {
		Quality json.RawMessage `json:"quality"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	r.QualityJSON = raw.Quality
	return nil
}

type QueueDetail struct {
	ID                   int    `json:"id"`
	DownloadID           string `json:"downloadId"`
	SeriesID             int    `json:"seriesId"`
	EpisodeID            int    `json:"episodeId"`
	SeasonNumber         int    `json:"seasonNumber"`
	TrackedDownloadState string `json:"trackedDownloadState"`
	StatusMessages       []struct {
		Messages []string `json:"messages"`
	} `json:"statusMessages"`
}

type DownloadClientConfig struct {
	AutoRedownloadFailed                      bool `json:"autoRedownloadFailed"`
	AutoRedownloadFailedFromInteractiveSearch bool `json:"autoRedownloadFailedFromInteractiveSearch"`
}

const (
	CodeTorrentBlocked = "torrent_blocked"
	CodeProviderError  = "provider_error"
)

type HTTPStatusError struct {
	Status int
	Body   string
	Code   string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("status %d: %s", e.Status, e.Body)
}

func (c *ArrClient) SetSlowTimeout(d time.Duration) {
	c.slow.Timeout = d
}

func (c *ArrClient) SetSlowTransport(rt http.RoundTripper) {
	c.slow.Transport = rt
}

func (c *ArrClient) Releases(ctx context.Context, seriesID, season int) ([]Release, error) {
	q := url.Values{paramSeriesID: {strconv.Itoa(seriesID)}, paramSeasonQuery: {strconv.Itoa(season)}}
	var rels []Release
	err := c.do(ctx, c.slow, http.MethodGet, pathRelease, q, nil, &rels)
	return rels, err
}

func (c *ArrClient) EpisodeReleases(ctx context.Context, episodeID int) ([]Release, error) {
	q := url.Values{"episodeId": {strconv.Itoa(episodeID)}}
	var rels []Release
	err := c.do(ctx, c.slow, http.MethodGet, pathRelease, q, nil, &rels)
	return rels, err
}

const (
	paramMovieID   = "movieId"
	paramGUID      = "guid"
	paramIndexerID = "indexerId"
	paramQuality   = "quality"
	paramLanguages = "languages"
)

func (c *ArrClient) MovieReleases(ctx context.Context, movieID int) ([]Release, error) {
	q := url.Values{paramMovieID: {strconv.Itoa(movieID)}}
	var rels []Release
	err := c.do(ctx, c.slow, http.MethodGet, pathRelease, q, nil, &rels)
	return rels, err
}

func (c *ArrClient) EpisodeFileScores(ctx context.Context, seriesID int) (map[int]int, error) {
	return c.fileScores(ctx, "/api/v3/episodefile", url.Values{paramSeriesID: {strconv.Itoa(seriesID)}})
}

func (c *ArrClient) MovieFileScores(ctx context.Context, movieID int) (map[int]int, error) {
	return c.fileScores(ctx, "/api/v3/moviefile", url.Values{paramMovieID: {strconv.Itoa(movieID)}})
}

func (c *ArrClient) fileScores(ctx context.Context, path string, q url.Values) (map[int]int, error) {
	var files []struct {
		ID    int  `json:"id"`
		Score *int `json:"customFormatScore"`
	}
	if err := c.do(ctx, c.http, http.MethodGet, path, q, nil, &files); err != nil {
		return nil, err
	}
	scores := make(map[int]int, len(files))
	for _, f := range files {
		if f.Score != nil {
			scores[f.ID] = *f.Score
		}
	}
	return scores, nil
}

func (c *ArrClient) GrabRelease(ctx context.Context, guid string, indexerID int) error {
	body := map[string]any{paramGUID: guid, paramIndexerID: indexerID}
	return c.do(ctx, c.slow, http.MethodPost, pathRelease, nil, body, nil)
}

func (c *ArrClient) GrabReleaseOverride(
	ctx context.Context,
	guid string,
	indexerID, seriesID int,
	episodeIDs []int,
	quality, languages json.RawMessage,
) error {
	body := map[string]any{
		paramGUID: guid, paramIndexerID: indexerID, "shouldOverride": true, "seriesId": seriesID,
		"episodeIds": episodeIDs, paramQuality: quality, paramLanguages: languages,
	}
	return c.do(ctx, c.slow, http.MethodPost, pathRelease, nil, body, nil)
}

func (c *ArrClient) GrabMovieReleaseOverride(
	ctx context.Context,
	guid string,
	indexerID, movieID int,
	quality, languages json.RawMessage,
) error {
	body := map[string]any{
		paramGUID: guid, paramIndexerID: indexerID, "shouldOverride": true, paramMovieID: movieID,
		paramQuality: quality, paramLanguages: languages,
	}
	return c.do(ctx, c.slow, http.MethodPost, pathRelease, nil, body, nil)
}

func ReleaseExpired(err error) bool {
	se, ok := errors.AsType[*HTTPStatusError](err)
	return ok && se.Status == http.StatusNotFound && strings.Contains(se.Body, "in cache")
}

func (c *ArrClient) HistorySince(ctx context.Context, since time.Time) ([]HistoryRecord, error) {
	return c.historySince(ctx, url.Values{"date": {since.UTC().Format(time.RFC3339)}})
}

func (c *ArrClient) FailuresSince(ctx context.Context, since time.Time) ([]HistoryRecord, error) {
	return c.historySince(ctx, url.Values{
		"date":              {since.UTC().Format(time.RFC3339)},
		"eventType":         {FailedEventType},
		paramIncludeEpisode: {queryTrue},
	})
}

func (c *ArrClient) historySince(ctx context.Context, q url.Values) ([]HistoryRecord, error) {
	var recs []HistoryRecord
	err := c.do(ctx, c.http, http.MethodGet, "/api/v3/history/since", q, nil, &recs)
	return recs, err
}

func (c *ArrClient) QueueDetails(ctx context.Context) ([]QueueDetail, error) {
	q := url.Values{paramIncludeEpisode: {queryTrue}}
	var recs []QueueDetail
	err := c.do(ctx, c.http, http.MethodGet, "/api/v3/queue/details", q, nil, &recs)
	return recs, err
}

func (c *ArrClient) RemoveQueueItem(
	ctx context.Context,
	id int,
	removeFromClient, blocklist, skipRedownload bool,
) error {
	q := url.Values{
		"removeFromClient": {strconv.FormatBool(removeFromClient)},
		"blocklist":        {strconv.FormatBool(blocklist)},
		"skipRedownload":   {strconv.FormatBool(skipRedownload)},
	}
	err := c.do(ctx, c.http, http.MethodDelete, fmt.Sprintf("/api/v3/queue/%d", id), q, nil, nil)
	if se, ok := errors.AsType[*HTTPStatusError](err); ok && se.Status == http.StatusNotFound {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

func (c *ArrClient) Command(ctx context.Context, id int) (string, error) {
	var cmd struct {
		Status string `json:"status"`
	}
	err := c.do(ctx, c.http, http.MethodGet, fmt.Sprintf("/api/v3/command/%d", id), nil, nil, &cmd)
	if se, ok := errors.AsType[*HTTPStatusError](err); ok && se.Status == http.StatusNotFound {
		return "", fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return cmd.Status, err
}

func (c *ArrClient) DownloadClientConfig(ctx context.Context) (DownloadClientConfig, error) {
	var cfg DownloadClientConfig
	err := c.do(ctx, c.http, http.MethodGet, "/api/v3/config/downloadclient", nil, nil, &cfg)
	return cfg, err
}

func (c *ArrClient) do(ctx context.Context, hc *http.Client, method, path string, q url.Values, body, out any) error {
	label := "arr " + method + " " + path
	u := c.base + path
	if q != nil {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, statusScanLimit))
		se := &HTTPStatusError{Status: resp.StatusCode, Body: string(b[:min(len(b), statusBodyLimit)])}
		for _, code := range []string{CodeTorrentBlocked, CodeProviderError} {
			if bytes.Contains(b, []byte(code)) {
				se.Code = code
				break
			}
		}
		return fmt.Errorf("%s: %w", label, se)
	}
	if out == nil {
		return nil
	}
	if derr := json.NewDecoder(resp.Body).Decode(out); derr != nil {
		return fmt.Errorf("%s: %w", label, derr)
	}
	return nil
}

func (c *ArrClient) GetSeries(ctx context.Context, id int) (Series, error) {
	var s Series
	err := c.get(ctx, fmt.Sprintf("/api/v3/series/%d", id), nil, &s)
	if se, ok := errors.AsType[*HTTPStatusError](err); ok && se.Status == http.StatusNotFound {
		return Series{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return s, err
}

func (c *ArrClient) GetMovie(ctx context.Context, id int) (Movie, error) {
	var m Movie
	err := c.get(ctx, fmt.Sprintf("/api/v3/movie/%d", id), nil, &m)
	if se, ok := errors.AsType[*HTTPStatusError](err); ok && se.Status == http.StatusNotFound {
		return Movie{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return m, err
}
