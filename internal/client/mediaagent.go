package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/minz1/mediafixer/internal/mediaagentapi"
)

// MediaAgentClient calls the media-agent sidecar running on minz-media-0.
type MediaAgentClient struct {
	baseURL string
	apiKey  string
	http    *http.Client

	stuckTimeout time.Duration
}

// MediaAgentTimeout is deliberately longer than defaultHTTPTimeout: a
// dd-test reads up to 100 MiB off a debrid-backed FUSE mount and can legitimately
// take a while. It is not unbounded, though — this client used to have no
// timeout at all, so a hung mount (the exact condition dd-test diagnoses) parked
// the calling incident goroutine forever with nothing to recover it.
const MediaAgentTimeout = 3 * time.Minute

const stuckReadsTimeout = 20 * time.Second

func NewMediaAgent(baseURL, apiKey string) *MediaAgentClient {
	return &MediaAgentClient{
		baseURL: baseURL,
		apiKey:  apiKey,
		http:    newHTTPClient(MediaAgentTimeout),

		stuckTimeout: stuckReadsTimeout,
	}
}

func (c *MediaAgentClient) Configured() bool { return c != nil && c.baseURL != "" }

func (c *MediaAgentClient) DDReadabilityTest(ctx context.Context, path string) (*mediaagentapi.DDTestResult, error) {
	body, _ := json.Marshal(mediaagentapi.DDTestRequest{Path: path})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/dd-test", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.auth(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("media-agent dd-test: status %d", resp.StatusCode)
	}
	var result mediaagentapi.DDTestResult
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("media-agent dd-test decode: %w", decodeErr)
	}
	return &result, nil
}

func (c *MediaAgentClient) RestartService(ctx context.Context, service string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/restart/"+service, nil)
	if err != nil {
		return err
	}
	c.auth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var e mediaagentapi.ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error != "" {
			return fmt.Errorf("media-agent restart %s: %s", service, e.Error)
		}
		return fmt.Errorf("media-agent restart %s: status %d", service, resp.StatusCode)
	}
	return nil
}

func (c *MediaAgentClient) DiskUsage(ctx context.Context) (*mediaagentapi.DiskResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/disk", nil)
	if err != nil {
		return nil, err
	}
	c.auth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("media-agent disk: status %d", resp.StatusCode)
	}
	var result mediaagentapi.DiskResult
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("media-agent disk decode: %w", decodeErr)
	}
	return &result, nil
}

func (c *MediaAgentClient) ListDirectory(ctx context.Context, path string) (*mediaagentapi.ListDirResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/ls?path="+url.QueryEscape(path), nil)
	if err != nil {
		return nil, err
	}
	c.auth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var e mediaagentapi.ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error != "" {
			return nil, fmt.Errorf("media-agent ls: %s", e.Error)
		}
		return nil, fmt.Errorf("media-agent ls: status %d", resp.StatusCode)
	}
	var result mediaagentapi.ListDirResult
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("media-agent ls decode: %w", decodeErr)
	}
	return &result, nil
}

func (c *MediaAgentClient) StuckReads(ctx context.Context) (*mediaagentapi.StuckReadsResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.stuckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/stuck-reads", nil)
	if err != nil {
		return nil, err
	}
	c.auth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var e mediaagentapi.ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error != "" {
			return nil, fmt.Errorf("media-agent stuck-reads: %s", e.Error)
		}
		return nil, fmt.Errorf("media-agent stuck-reads: status %d", resp.StatusCode)
	}
	var result mediaagentapi.StuckReadsResult
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("media-agent stuck-reads decode: %w", decodeErr)
	}
	return &result, nil
}

func (c *MediaAgentClient) auth(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
}

func (c *MediaAgentClient) ProbeStreams(ctx context.Context, path string) (*mediaagentapi.ProbeResult, error) {
	body, _ := json.Marshal(mediaagentapi.ProbeRequest{Path: path})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/probe", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.auth(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var e mediaagentapi.ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error != "" {
			return nil, fmt.Errorf("media-agent probe: %s", e.Error)
		}
		return nil, fmt.Errorf("media-agent probe: status %d", resp.StatusCode)
	}
	var result mediaagentapi.ProbeResult
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("media-agent probe decode: %w", decodeErr)
	}
	return &result, nil
}

func (c *MediaAgentClient) TranscodeLog(
	ctx context.Context, query string, sinceMinutes int,
) (*mediaagentapi.TranscodeLogResult, error) {
	u, err := url.Parse(c.baseURL + "/transcode-log")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	if query != "" {
		q.Set("query", query)
	}
	if sinceMinutes > 0 {
		q.Set("since_minutes", strconv.Itoa(sinceMinutes))
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	c.auth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var e mediaagentapi.ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error != "" {
			return nil, fmt.Errorf("media-agent transcode-log: %s", e.Error)
		}
		return nil, fmt.Errorf("media-agent transcode-log: status %d", resp.StatusCode)
	}
	var result mediaagentapi.TranscodeLogResult
	if decodeErr := json.NewDecoder(resp.Body).Decode(&result); decodeErr != nil {
		return nil, fmt.Errorf("media-agent transcode-log decode: %w", decodeErr)
	}
	return &result, nil
}
