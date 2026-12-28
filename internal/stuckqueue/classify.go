package stuckqueue

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/minz1/mendarr/internal/card"
	"github.com/minz1/mendarr/internal/client"
)

type App string

const (
	AppSonarr App = "sonarr"
	AppRadarr App = "radarr"
)

type Verdict string

const (
	VerdictClear    Verdict = "clear"
	VerdictGap      Verdict = "gap"
	VerdictUnmapped Verdict = "unmapped"
)

const (
	statusCompleted = "completed"
	targetMovie     = "movie"
)

type Download struct {
	App        App
	DownloadID string
	Title      string
	Records    []client.QueueEntry
}

func Group(app App, entries []client.QueueEntry) []Download {
	var out []Download
	idx := map[string]int{}
	for _, e := range entries {
		key := strings.ToLower(e.DownloadID)
		i, ok := idx[key]
		if !ok {
			i = len(out)
			idx[key] = i
			out = append(out, Download{App: app, DownloadID: e.DownloadID, Title: e.Title})
		}
		out[i].Records = append(out[i].Records, e)
	}
	return out
}

func Find(app App, entries []client.QueueEntry, downloadID string) (Download, bool) {
	downloads := Group(app, entries)
	i := slices.IndexFunc(downloads, func(d Download) bool { return strings.EqualFold(d.DownloadID, downloadID) })
	if i < 0 {
		return Download{}, false
	}
	return downloads[i], true
}

func (d Download) Stuck() bool {
	return len(d.Records) > 0 && !slices.ContainsFunc(d.Records, func(r client.QueueEntry) bool {
		return r.Status != statusCompleted ||
			(r.TrackedDownloadState != "importPending" && r.TrackedDownloadState != "importBlocked")
	})
}

func (d Download) MaybeHasFile() bool {
	return slices.ContainsFunc(d.Records, func(r client.QueueEntry) bool { return r.File != client.FileMissing })
}

func (d Download) Targets() string { return targets(d.Records) }

func (d Download) TargetsFP() string { return card.Fingerprint([]byte(targetIDs(d.Records))) }

func targetIDs(recs []client.QueueEntry) string {
	ids := make([]string, 0, len(recs))
	for _, r := range recs {
		switch {
		case r.MovieID != 0:
			ids = append(ids, "m"+strconv.Itoa(r.MovieID))
		case r.EpisodeID != 0:
			ids = append(ids, "e"+strconv.Itoa(r.EpisodeID))
		default:
			ids = append(ids, "u"+strconv.Itoa(r.ID))
		}
	}
	slices.Sort(ids)
	return strings.Join(slices.Compact(ids), " ")
}

func Classify(d Download) Verdict {
	if slices.ContainsFunc(d.Records, unmapped) {
		return VerdictUnmapped
	}
	allHaveFiles := !slices.ContainsFunc(
		d.Records,
		func(r client.QueueEntry) bool { return r.File != client.FilePresent },
	)
	notUpgrade, otherMessage := false, false
	for _, r := range d.Records {
		for _, m := range r.Messages {
			switch {
			case hasAnyPrefix(m, notUpgradePrefixes()):
				notUpgrade = true
			case strings.HasPrefix(m, samplePrefix):
			default:
				otherMessage = true
			}
		}
	}
	if allHaveFiles && notUpgrade && !otherMessage {
		return VerdictClear
	}
	return VerdictGap
}

const samplePrefix = "Unable to determine if file is a sample"

func notUpgradePrefixes() []string {
	return []string{"Not an upgrade", "Not a Custom Format upgrade", "Not a quality revision upgrade"}
}

func hasAnyPrefix(s string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

func unmapped(r client.QueueEntry) bool { return r.EpisodeID == 0 && r.MovieID == 0 }

func targets(recs []client.QueueEntry) string {
	if slices.ContainsFunc(recs, func(r client.QueueEntry) bool { return r.MovieID != 0 }) {
		return targetMovie
	}
	eps := slices.DeleteFunc(slices.Clone(recs), unmapped)
	slices.SortFunc(eps, func(a, b client.QueueEntry) int {
		return cmp.Or(cmp.Compare(a.SeasonNumber, b.SeasonNumber), cmp.Compare(a.EpisodeNumber, b.EpisodeNumber))
	})
	parts := make([]string, 0, len(eps))
	for _, r := range eps {
		parts = append(parts, fmt.Sprintf("S%02dE%02d", r.SeasonNumber, r.EpisodeNumber))
	}
	return strings.Join(parts, ", ")
}
