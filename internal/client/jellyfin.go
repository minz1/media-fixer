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
	"sync"
	"time"
)

type JellyfinClient struct {
	base   string
	apiKey string
	http   *http.Client

	subtitleHTTP    *http.Client
	subtitleTimeout time.Duration

	// userID caches the resolved user ID used for user-scoped calls like
	// PlaybackInfo (see resolveUserID). Guarded by userIDMu since the client
	// is shared across concurrent incident/live-check goroutines.
	userIDMu sync.Mutex
	userID   string
}

func NewJellyfin(base, apiKey string) *JellyfinClient {
	return &JellyfinClient{
		base:   base,
		apiKey: apiKey,
		http:   newHTTPClient(defaultHTTPTimeout),

		subtitleHTTP:    newHTTPClient(0),
		subtitleTimeout: subtitleTimeout,
	}
}

type JellyfinStatusError struct {
	Op     string
	Status int
}

func (e *JellyfinStatusError) Error() string {
	return fmt.Sprintf("jellyfin %s: status %d", e.Op, e.Status)
}

func JellyfinRejected(err error) bool {
	se, ok := errors.AsType[*JellyfinStatusError](err)
	return ok && (se.Status == http.StatusBadRequest || se.Status == http.StatusNotFound)
}

func (c *JellyfinClient) Configured() bool { return c != nil && c.base != "" }

func (c *JellyfinClient) authorize(req *http.Request) {
	req.Header.Set("Authorization", `MediaBrowser Token="`+c.apiKey+`"`)
}

// jellyfinUser is the subset of GET /Users we need.
type jellyfinUser struct {
	ID   string `json:"Id"`
	Name string `json:"Name"`
}

// resolveUserID lazily fetches and caches a real Jellyfin user ID for
// user-scoped calls. Some Jellyfin builds throw ArgumentException ("Guid
// can't be empty") deep in UserManager.GetUserById when handed a zero GUID
// instead of treating it as anonymous — confirmed live via a PlaybackInfo
// 400. Uses the first account returned by GET /Users (the admin account on
// a typical single-user setup).
func (c *JellyfinClient) resolveUserID(ctx context.Context) (string, error) {
	c.userIDMu.Lock()
	defer c.userIDMu.Unlock()
	if c.userID != "" {
		return c.userID, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/Users", nil)
	if err != nil {
		return "", err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("jellyfin list users: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("jellyfin list users: status %d", resp.StatusCode)
	}
	var users []jellyfinUser
	if decodeErr := json.NewDecoder(resp.Body).Decode(&users); decodeErr != nil {
		return "", fmt.Errorf("jellyfin list users decode: %w", decodeErr)
	}
	if len(users) == 0 || users[0].ID == "" {
		return "", errors.New("jellyfin: no users found")
	}
	c.userID = users[0].ID
	return c.userID, nil
}

func (c *JellyfinClient) ListUsers(ctx context.Context) ([]string, error) {
	if !c.Configured() {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/Users", nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jellyfin list users: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("jellyfin list users: status %d", resp.StatusCode)
	}
	var users []jellyfinUser
	if decodeErr := json.NewDecoder(resp.Body).Decode(&users); decodeErr != nil {
		return nil, fmt.Errorf("jellyfin list users decode: %w", decodeErr)
	}
	names := make([]string, 0, len(users))
	for _, u := range users {
		if u.Name != "" {
			names = append(names, u.Name)
		}
	}
	return names, nil
}

type PlaybackInfoResult struct {
	MediaSources []MediaSource `json:"MediaSources"`
	ErrorCode    string        `json:"ErrorCode"`
}

type MediaSource struct {
	ID                   string        `json:"Id"`
	Path                 string        `json:"Path"`
	Protocol             string        `json:"Protocol"`
	SupportsTranscoding  bool          `json:"SupportsTranscoding"`
	SupportsDirectPlay   bool          `json:"SupportsDirectPlay"`
	SupportsDirectStream bool          `json:"SupportsDirectStream"`
	TranscodingURL       string        `json:"TranscodingUrl"`
	Container            string        `json:"Container"`
	Size                 int64         `json:"Size"`
	Bitrate              int           `json:"Bitrate,omitempty"`
	MediaStreams         []MediaStream `json:"MediaStreams"`
}

type MediaStream struct {
	Type           string `json:"Type"`
	Codec          string `json:"Codec"`
	Width          int    `json:"Width"`
	Height         int    `json:"Height"`
	BitRate        int    `json:"BitRate"`
	VideoRange     string `json:"VideoRange,omitempty"`
	VideoRangeType string `json:"VideoRangeType,omitempty"`
	IsExternal     bool   `json:"IsExternal"`

	Index                int    `json:"Index"`
	Language             string `json:"Language,omitempty"`
	Title                string `json:"Title,omitempty"`
	DisplayTitle         string `json:"DisplayTitle,omitempty"`
	IsForced             bool   `json:"IsForced,omitempty"`
	IsDefault            bool   `json:"IsDefault,omitempty"`
	IsTextSubtitleStream bool   `json:"IsTextSubtitleStream,omitempty"`
}

// maxStreamingBitrate is the DeviceProfile bitrate ceiling advertised in
// PlaybackInfo requests — generously high since this is a diagnostic caller,
// not an actual player.
const maxStreamingBitrate = 120_000_000

// PlaybackInfo calls the Jellyfin /Items/{id}/PlaybackInfo endpoint and
// returns the media sources. An empty MediaSources slice means Jellyfin
// cannot open the file.
func (c *JellyfinClient) PlaybackInfo(ctx context.Context, itemID string) (*PlaybackInfoResult, error) {
	userID, err := c.resolveUserID(ctx)
	if err != nil {
		return nil, fmt.Errorf("jellyfin PlaybackInfo: %w", err)
	}

	u := fmt.Sprintf("%s/Items/%s/PlaybackInfo", c.base, url.PathEscape(itemID))

	// POST with a minimal DeviceProfile so Jellyfin returns full info, and a
	// real UserId — some Jellyfin builds throw rather than treating a zero
	// GUID as anonymous (see resolveUserID).
	reqBody, err := json.Marshal(map[string]any{
		"DeviceProfile": map[string]any{
			"MaxStreamingBitrate": maxStreamingBitrate,
			"DirectPlayProfiles":  []map[string]any{{"Type": "Video"}},
			"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls"}},
		},
		"UserId": userID,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jellyfin PlaybackInfo: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, &JellyfinStatusError{Op: "PlaybackInfo", Status: resp.StatusCode}
	}
	var result PlaybackInfoResult
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("jellyfin PlaybackInfo decode: %w", decodeErr)
	}
	return &result, nil
}

type JellyfinItem struct {
	ID   string `json:"Id"`
	Name string `json:"Name"`
	Type string `json:"Type"`
	Path string `json:"Path"`

	IndexNumber       *int   `json:"IndexNumber,omitempty"`
	ParentIndexNumber *int   `json:"ParentIndexNumber,omitempty"`
	SeriesName        string `json:"SeriesName,omitempty"`
}

type ItemsResponse struct {
	Items            []JellyfinItem `json:"Items"`
	TotalRecordCount int            `json:"TotalRecordCount"`
}

// jellyfinSearchLimit is the maximum number of results returned by SearchItem.
const jellyfinSearchLimit = 5

// SearchItem searches Jellyfin for media items by name, returning up to 5 matches.
// Returns ErrNotFound if no items match.
func (c *JellyfinClient) SearchItem(ctx context.Context, name string) ([]JellyfinItem, error) {
	u, _ := url.Parse(c.base + "/Items")
	q := u.Query()
	q.Set("searchTerm", name)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie,Episode,Series")
	q.Set("Fields", "Path")
	q.Set("Limit", strconv.Itoa(jellyfinSearchLimit))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jellyfin search: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("jellyfin search: status %d", resp.StatusCode)
	}
	var result ItemsResponse
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, decodeErr
	}
	if len(result.Items) == 0 {
		return nil, ErrNotFound
	}
	return result.Items, nil
}

// ListEpisodes returns the episodes Jellyfin has indexed for a series.
// An empty slice means the series exists but has no episodes indexed — the
// classic "Series present, no playable items" failure.
func (c *JellyfinClient) ListEpisodes(ctx context.Context, seriesID string) ([]JellyfinItem, error) {
	u, _ := url.Parse(fmt.Sprintf("%s/Shows/%s/Episodes", c.base, url.PathEscape(seriesID)))
	q := u.Query()
	q.Set("Fields", "Path")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jellyfin episodes: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, &JellyfinStatusError{Op: "episodes", Status: resp.StatusCode}
	}
	var result ItemsResponse
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, decodeErr
	}
	return result.Items, nil
}

// LibraryScan triggers a full Jellyfin library refresh (POST /Library/Refresh).
// This is the heavier fix for items that exist on disk but are not indexed.
func (c *JellyfinClient) LibraryScan(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/Library/Refresh", nil)
	if err != nil {
		return err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("jellyfin library scan: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("jellyfin library scan: status %d", resp.StatusCode)
	}
	return nil
}

// Ping calls Jellyfin's lightweight, unauthenticated GET /System/Ping. Used
// to confirm the service is actually accepting requests after a restart —
// systemd considering the unit "active" only means the process launched,
// not that Jellyfin has finished initializing (plugin load, ffmpeg probe,
// etc. can take several more seconds); confirmed live via a restart_jellyfin
// that reported success while /Library/Refresh still connection-refused for
// a few more seconds.
func (c *JellyfinClient) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/System/Ping", nil)
	if err != nil {
		return err
	}
	// Authorized like every other call even though /System/Ping is normally
	// public: this is the readiness probe restart_jellyfin polls, and a probe
	// that can fail for an auth reason the rest of the client has already hit
	// would report the service as never coming back.
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("jellyfin ping: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("jellyfin ping: status %d", resp.StatusCode)
	}
	return nil
}

func (c *JellyfinClient) HealthCheck(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/System/Info", nil)
	if err != nil {
		return err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("jellyfin health: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jellyfin health: status %d", resp.StatusCode)
	}
	return nil
}

// ScanStatus reports whether a library scan is currently running and its progress.
type ScanStatus struct {
	Running     bool    `json:"running"`
	ProgressPct float64 `json:"progress_pct"`
}

// scheduledTask is the subset of Jellyfin's /ScheduledTasks entries we read.
type scheduledTask struct {
	Key                       string  `json:"Key"`
	Name                      string  `json:"Name"`
	State                     string  `json:"State"`
	CurrentProgressPercentage float64 `json:"CurrentProgressPercentage"`
}

// ScanStatus queries Jellyfin's scheduled tasks for the library-scan task so the
// agent can avoid re-triggering a scan that is already in progress.
func (c *JellyfinClient) ScanStatus(ctx context.Context) (*ScanStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/ScheduledTasks", nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jellyfin scan status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("jellyfin scan status: status %d", resp.StatusCode)
	}
	var tasks []scheduledTask
	if decodeErr := json.NewDecoder(resp.Body).Decode(&tasks); decodeErr != nil {
		return nil, decodeErr
	}
	for _, t := range tasks {
		if t.Key == "RefreshLibrary" || strings.Contains(strings.ToLower(t.Name), "scan media library") {
			return &ScanStatus{
				Running:     strings.EqualFold(t.State, "Running"),
				ProgressPct: t.CurrentProgressPercentage,
			}, nil
		}
	}
	return &ScanStatus{Running: false}, nil
}

// DeleteCache runs a full refresh and re-probe of an item; provider metadata and images are not replaced.
func (c *JellyfinClient) DeleteCache(ctx context.Context, itemID string) error {
	return c.RefreshItem(ctx, itemID)
}

func (c *JellyfinClient) RefreshItem(ctx context.Context, itemID string) error {
	p := fmt.Sprintf("/Items/%s/Refresh", url.PathEscape(itemID))
	q := url.Values{
		"metadataRefreshMode": {"FullRefresh"},
		"imageRefreshMode":    {"FullRefresh"},
		"replaceAllMetadata":  {queryFalse},
		"replaceAllImages":    {queryFalse},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+p+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	closeErr := resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("jellyfin refresh %s: status %d", p, resp.StatusCode)
	}
	if closeErr != nil {
		return fmt.Errorf("close response body: %w", closeErr)
	}
	return nil
}

const (
	subtitleTimeout  = 90 * time.Second
	subtitleMaxBytes = 512 << 10
)

type SubtitleFetch struct {
	Status   int    `json:"status"`
	Bytes    int    `json:"bytes"`
	Text     string `json:"-"`
	TimedOut bool   `json:"timed_out,omitempty"`
}

func (c *JellyfinClient) SubtitleText(ctx context.Context, itemID, sourceID string, index int) (*SubtitleFetch, error) {
	ctx, cancel := context.WithTimeout(ctx, c.subtitleTimeout)
	defer cancel()
	u := fmt.Sprintf("%s/Videos/%s/%s/Subtitles/%d/0/Stream.srt",
		c.base, url.PathEscape(itemID), url.PathEscape(sourceID), index)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)

	resp, err := c.subtitleHTTP.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &SubtitleFetch{TimedOut: true}, nil
		}
		return nil, fmt.Errorf("jellyfin subtitle: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, subtitleMaxBytes))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &SubtitleFetch{Status: resp.StatusCode, TimedOut: true}, nil
		}
		return nil, fmt.Errorf("jellyfin subtitle: %w", err)
	}
	return &SubtitleFetch{Status: resp.StatusCode, Bytes: len(body), Text: string(body)}, nil
}

type ItemInfo struct {
	ID         string `json:"Id"`
	Type       string `json:"Type"`
	Name       string `json:"Name"`
	SeriesID   string `json:"SeriesId,omitempty"`
	SeriesName string `json:"SeriesName,omitempty"`
	Season     int    `json:"ParentIndexNumber"`
	Episode    int    `json:"IndexNumber"`
}

func (c *JellyfinClient) ItemInfo(ctx context.Context, itemID string) (*ItemInfo, error) {
	u, _ := url.Parse(c.base + "/Items")
	q := u.Query()
	q.Set("ids", itemID)
	q.Set("Recursive", "true")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jellyfin item: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("jellyfin item %s: status %d", itemID, resp.StatusCode)
	}
	var result struct {
		Items []ItemInfo `json:"Items"`
	}
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("jellyfin item decode: %w", decodeErr)
	}
	if len(result.Items) == 0 {
		return nil, fmt.Errorf("jellyfin item %s: %w", itemID, ErrNotFound)
	}
	return &result.Items[0], nil
}

type Session struct {
	ID              string                  `json:"Id"`
	UserName        string                  `json:"UserName,omitempty"`
	Client          string                  `json:"Client,omitempty"`
	DeviceName      string                  `json:"DeviceName,omitempty"`
	RemoteEndPoint  string                  `json:"RemoteEndPoint,omitempty"`
	NowPlayingItem  *SessionItem            `json:"NowPlayingItem,omitempty"`
	PlayState       *SessionPlayState       `json:"PlayState,omitempty"`
	TranscodingInfo *SessionTranscodingInfo `json:"TranscodingInfo,omitempty"`
}

type SessionItem struct {
	ID         string `json:"Id"`
	Name       string `json:"Name"`
	SeriesName string `json:"SeriesName,omitempty"`
	Type       string `json:"Type,omitempty"`
	Path       string `json:"Path,omitempty"`
}

type SessionPlayState struct {
	PlayMethod    string `json:"PlayMethod,omitempty"`
	IsPaused      bool   `json:"IsPaused,omitempty"`
	PositionTicks int64  `json:"PositionTicks,omitempty"`
	MediaSourceID string `json:"MediaSourceId,omitempty"`
}

type SessionTranscodingInfo struct {
	AudioCodec           string   `json:"AudioCodec,omitempty"`
	VideoCodec           string   `json:"VideoCodec,omitempty"`
	Container            string   `json:"Container,omitempty"`
	IsVideoDirect        bool     `json:"IsVideoDirect"`
	IsAudioDirect        bool     `json:"IsAudioDirect"`
	Bitrate              int      `json:"Bitrate,omitempty"`
	Framerate            float64  `json:"Framerate,omitempty"`
	CompletionPercentage float64  `json:"CompletionPercentage,omitempty"`
	Width                int      `json:"Width,omitempty"`
	Height               int      `json:"Height,omitempty"`
	TranscodeReasons     []string `json:"TranscodeReasons,omitempty"`
}

func (c *JellyfinClient) Sessions(ctx context.Context) ([]Session, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/Sessions", nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jellyfin sessions: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("jellyfin sessions: status %d", resp.StatusCode)
	}
	var sessions []Session
	if decodeErr := json.NewDecoder(resp.Body).Decode(&sessions); decodeErr != nil {
		return nil, fmt.Errorf("jellyfin sessions decode: %w", decodeErr)
	}
	return sessions, nil
}
