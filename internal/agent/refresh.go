package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/client"
)

const (
	refreshPollEvery = 2 * time.Second
	refreshPollFor   = 20 * time.Second

	refreshReadyHint   = "playback works again; finish with verify_item_id"
	refreshWaitHint    = "still not playable; finish with verify_item_id and verify_after_seconds 60-120"
	refreshSeriesHint  = "a Series refresh runs in the background; verify the Episode with verify_after_seconds"
	refreshUnknownHint = "the item type could not be read; verify with jellyfin_playback_info or verify_after_seconds"
)

var (
	errRefreshNoItem    = errors.New("item_id is required")
	errRefreshItemGone  = errors.New("this item is gone from Jellyfin; refresh its parent Series id instead")
	errNoPlayableSource = errors.New("no media source yet")
)

type RefreshItemResult struct {
	Status        string `json:"status"`
	ItemType      string `json:"item_type,omitempty"`
	SeriesID      string `json:"series_id,omitempty"`
	PlaybackReady *bool  `json:"playback_ready,omitempty"`
	PlaybackError string `json:"playback_error,omitempty"`
	Next          string `json:"next"`
}

func refreshItemSpec() toolSpec {
	return toolSpec{
		Name: toolJellyfinRefreshItem,
		Def: &openai.FunctionDefinition{
			Name: toolJellyfinRefreshItem,
			Description: "Refresh one Jellyfin item (Episode, Movie or parent Series) so it picks up a file that " +
				"Sonarr/Radarr replaced. Use it when jellyfin_playback_info returns status 400 or an old path. " +
				"Waits briefly and reports playback_ready for an Episode or Movie.",
			Parameters: jsonSchema(map[string]any{
				paramItemID: param("string", "Jellyfin Episode, Movie or Series item ID"),
			}, []string{paramItemID}),
		},
		Risk:       riskWrite,
		Impact:     impactItem,
		Handler:    (*Dispatcher).dispatchRefreshItem,
		UserPhrase: phraseReload,
	}
}

func (d *Dispatcher) dispatchRefreshItem(ctx context.Context, c *toolCall, args map[string]any) (any, error) {
	raw, _ := args[paramItemID].(string)
	itemID := strings.TrimSpace(raw)
	if itemID == "" {
		return nil, refuse(errRefreshNoItem.Error())
	}
	res := &RefreshItemResult{Status: "refreshed", Next: refreshUnknownHint}
	info, err := d.Jellyfin.ItemInfo(ctx, itemID)
	switch {
	case errors.Is(err, client.ErrNotFound):
		return nil, refuseCause(errRefreshItemGone)
	case err == nil:
		res.ItemType, res.SeriesID = info.Type, info.SeriesID
	}
	sctx, err := c.act(ctx, map[string]any{paramItemID: itemID})
	if err != nil {
		return nil, err
	}
	if err = d.Jellyfin.RefreshItem(sctx, itemID); err != nil {
		return nil, err
	}
	switch res.ItemType {
	case itemSeries:
		res.Next = refreshSeriesHint
	case itemEpisode, itemMovie:
		d.awaitPlayable(ctx, c, itemID, res)
	}
	return res, nil
}

func (d *Dispatcher) awaitPlayable(ctx context.Context, c *toolCall, itemID string, res *RefreshItemResult) {
	every := cmp.Or(c.pollEvery, c.readyInterval, refreshPollEvery)
	total := cmp.Or(c.pollFor, c.readyTimeout, refreshPollFor)
	err := waitUntilReady(ctx, total, every, func(ctx context.Context) error {
		pb, err := d.Jellyfin.PlaybackInfo(ctx, itemID)
		switch {
		case err != nil:
			return err
		case pb.ErrorCode != "":
			return fmt.Errorf("playback error code %s", pb.ErrorCode)
		case len(pb.MediaSources) == 0:
			return errNoPlayableSource
		}
		if path := pb.MediaSources[0].Path; path != "" && d.MediaAgent.Configured() {
			dd, derr := d.MediaAgent.DDReadabilityTest(ctx, path)
			if derr != nil {
				return derr
			}
			if unreadableProbe(dd) {
				return fmt.Errorf("media source path still unreadable: %s", path)
			}
		}
		return nil
	})
	ready := err == nil
	res.PlaybackReady, res.Next = &ready, refreshReadyHint
	if !ready {
		res.PlaybackError, res.Next = client.RedactCredentials(err.Error()), refreshWaitHint
	}
}
