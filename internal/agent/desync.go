package agent

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
)

const desyncReason = "Subtitles reported out of sync; not fixed by Bazarr. "

var desyncPattern = regexp.MustCompile(
	`(?i)(out[ -]of[ -]sync|not in sync|desync|\b(subs?|subtitles?)\b.{0,40}\b(late|early|ahead|behind|delay(ed)?|lag(s|ging)?|timing)\b)`,
)

func IsDesyncReport(text string) bool { return desyncPattern.MatchString(text) }

func escalateDesync(result *DiagnosticResult, streams *Alignment) {
	result.SubtitleDesync = true
	result.SubtitleStreams = streams
	result.RequiresApproval = true
	result.EscalateAction = EscalateManualInvestigation
	result.EscalateParams = nil
	result.VerifyAfterSeconds = 0
	result.PrimaryReason = desyncReason + result.PrimaryReason
	result.Outcome = DiagnosisOutcome{Kind: DiagnosisManual, Reason: result.PrimaryReason}
}

func matchesReportedEpisode(inc *db.Incident, info *client.ItemInfo) bool {
	if !matchesReportedSeries(inc.Title, info) {
		return false
	}
	m := inc.Media
	if m != nil && m.Season != nil && m.Episode != nil {
		return info.Season == *m.Season && info.Episode == *m.Episode
	}
	if season, episode, ok := db.ParseEpisodeRef(inc.Title, inc.Details); ok {
		return info.Season == season && info.Episode == episode
	}
	return m == nil || m.Season == nil || info.Season == *m.Season
}

func matchesReportedSeries(reportTitle string, info *client.ItemInfo) bool {
	series := normalizeTitleWords(info.SeriesName)
	report := normalizeTitleWords(reportTitle)
	if series == "" || report == "" {
		return true
	}
	return report == series || strings.HasPrefix(report, series+" ") || strings.HasPrefix(series, report+" ")
}

func normalizeTitleWords(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
		default:
			space = true
		}
	}
	return b.String()
}

func (a *Agent) ladderSucceeded(
	ctx context.Context, inc *db.Incident, result *DiagnosticResult, search *BazarrSearchResult,
	resync *BazarrResyncResult,
) bool {
	want, _, ok := langCodes(result.VerifySubtitleLanguage)
	if !ok || result.SubtitleItemID == "" || a.disp == nil || a.disp.Jellyfin == nil {
		return false
	}
	info, err := a.disp.Jellyfin.ItemInfo(ctx, result.SubtitleItemID)
	if err != nil {
		return false
	}
	movie := info.Type == itemMovie
	if !movie && result.SubtitleItemID != inc.JellyfinItemID && !matchesReportedEpisode(inc, info) {
		return false
	}
	if resync != nil && (resync.Synced || resync.Submitted) && sameLanguage(resync.Language, want) &&
		(movie && resync.coversMovie(info) || !movie && resync.coversEpisode(info)) {
		return true
	}
	return search != nil && search.Found && sameLanguage(search.Language, want) &&
		(movie && search.coversMovie(info) || !movie && search.coversEpisode(info)) &&
		!a.searchedElsewhereOrUnknown(ctx, inc.ID, search)
}

func sameLanguage(lang, iso1 string) bool {
	got, _, ok := langCodes(lang)
	return ok && got == iso1
}

func (d *Dispatcher) searchedElsewhere(ctx context.Context, incidentID string, s *BazarrSearchResult) (bool, error) {
	if d.Attempts == nil {
		return false, errAttemptsUnavailable
	}
	attempts, err := d.Attempts.AttemptsSince(ctx, toolBazarrSearch, time.Now().Add(-resyncGuardWindow))
	if err != nil {
		return false, err
	}
	for _, at := range attempts {
		lang, _ := at.Params[paramLanguage].(string)
		if at.IncidentID != incidentID && sameLanguage(lang, s.Language) && sameSearchTarget(at.Params, s) {
			return true, nil
		}
	}
	return false, nil
}

func sameSearchTarget(params map[string]any, s *BazarrSearchResult) bool {
	if target, _ := params[paramTarget].(string); target != "" {
		return target == s.Target
	}
	title, _ := params[paramTitle].(string)
	mediaType, _ := params[paramMediaType].(string)
	if !strings.EqualFold(title, s.Title) || (mediaType == client.ReplaceMediaMovie) != s.Movie {
		return false
	}
	return s.Movie || intArgOrSentinel(params, paramSeason) == s.Season &&
		intArgOrSentinel(params, paramEpisode) == s.Episode
}

func (a *Agent) searchedElsewhereOrUnknown(ctx context.Context, incidentID string, s *BazarrSearchResult) bool {
	found, err := a.disp.searchedElsewhere(ctx, incidentID, s)
	return found || err != nil
}
