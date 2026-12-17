package agent

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/minz1/mediafixer/internal/client"
)

type TranscodeSummary struct {
	RemoteIPs           []string `json:"remote_ips,omitempty"`
	IsInLocalNetwork    *bool    `json:"is_in_local_network,omitempty"`
	TargetBitrateBps    int64    `json:"target_bitrate_bps,omitempty"`
	TargetBitrateMbps   float64  `json:"target_bitrate_mbps,omitempty"`
	RemoteLimitBps      int64    `json:"remote_limit_bps,omitempty"`
	RemoteLimitMbps     float64  `json:"remote_limit_mbps,omitempty"`
	RemoteLimitBypassed bool     `json:"remote_limit_bypassed,omitempty"`
	Finding             string   `json:"finding,omitempty"`
	SpeedMinX           float64  `json:"speed_min_x,omitempty"`
	SpeedMaxX           float64  `json:"speed_max_x,omitempty"`
}

const (
	bpsPerMbps      = 1_000_000.0
	tenthsPrecision = 10.0
)

var (
	reRemoteIP      = regexp.MustCompile(`(?i)\bRemote(?:IP|EndPoint)\s*[:=]\s*"?([0-9a-fA-F:.]+)"?`)
	reLocalNetwork  = regexp.MustCompile(`(?i)\bIsInLocalNetwork\s*[:=]\s*(true|false)\b`)
	reTargetBitrate = regexp.MustCompile(`(?:-b:v\s+|-maxrate\s+|VideoBitrate=)(\d+)`)
	reRemoteLimit   = regexp.MustCompile(`(?i)\bRemoteClientBitrateLimit\s*[:=]\s*(\d+)`)
	reFFmpegSpeed   = regexp.MustCompile(`\bspeed=\s*([0-9]+(?:\.[0-9]+)?)x\b`)
)

func extractTranscodeSummary(lines []client.LokiLine) *TranscodeSummary {
	var s TranscodeSummary
	found := false

	for _, l := range lines {
		if parseTranscodeLine(l.Message, &s) {
			found = true
		}
	}
	if !found {
		return nil
	}
	if s.TargetBitrateBps > 0 {
		s.TargetBitrateMbps = math.Round((float64(s.TargetBitrateBps)/bpsPerMbps)*tenthsPrecision) / tenthsPrecision
	}
	if s.RemoteLimitBps > 0 {
		s.RemoteLimitMbps = math.Round((float64(s.RemoteLimitBps)/bpsPerMbps)*tenthsPrecision) / tenthsPrecision
	}
	if s.IsInLocalNetwork != nil && *s.IsInLocalNetwork &&
		s.RemoteLimitBps > 0 && s.TargetBitrateBps > s.RemoteLimitBps {
		s.RemoteLimitBypassed = true
		ips := strings.Join(s.RemoteIPs, ", ")
		if ips == "" {
			ips = "unspecified"
		}
		s.Finding = fmt.Sprintf(
			"Jellyfin treated remote client (%s) as local (IsInLocalNetwork=true), bypassing %.1f Mbps "+
				"RemoteClientBitrateLimit and sending %.1f Mbps",
			ips, s.RemoteLimitMbps, s.TargetBitrateMbps,
		)
	}
	return &s
}

func parseTranscodeLine(msg string, s *TranscodeSummary) bool {
	found := false
	for _, m := range reRemoteIP.FindAllStringSubmatch(msg, -1) {
		if !slices.Contains(s.RemoteIPs, m[1]) {
			s.RemoteIPs = append(s.RemoteIPs, m[1])
		}
		found = true
	}
	if m := reLocalNetwork.FindStringSubmatch(msg); m != nil {
		v := strings.EqualFold(m[1], "true")
		s.IsInLocalNetwork = &v
		found = true
	}
	for _, m := range reTargetBitrate.FindAllStringSubmatch(msg, -1) {
		if bps, err := strconv.ParseInt(m[1], 10, 64); err == nil && bps > s.TargetBitrateBps {
			s.TargetBitrateBps = bps
			found = true
		}
	}
	if m := reRemoteLimit.FindStringSubmatch(msg); m != nil {
		if bps, err := strconv.ParseInt(m[1], 10, 64); err == nil && bps > 0 {
			s.RemoteLimitBps = bps
			found = true
		}
	}
	if parseTranscodeSpeed(msg, s) {
		found = true
	}
	return found
}

func parseTranscodeSpeed(msg string, s *TranscodeSummary) bool {
	found := false
	for _, m := range reFFmpegSpeed.FindAllStringSubmatch(msg, -1) {
		spd, err := strconv.ParseFloat(m[1], 64)
		if err != nil || spd <= 0 {
			continue
		}
		if s.SpeedMinX == 0 || spd < s.SpeedMinX {
			s.SpeedMinX = spd
		}
		if spd > s.SpeedMaxX {
			s.SpeedMaxX = spd
		}
		found = true
	}
	return found
}
