package sweepstate

import (
	"errors"
	"fmt"
	"slices"
)

type ItemResult string

const (
	ItemNone    ItemResult = ""
	Grabbing    ItemResult = "grabbing"
	Imported    ItemResult = "imported"
	ItemFailed  ItemResult = "failed"
	ItemRefused ItemResult = "refused"
	Archive     ItemResult = "archive"
	Downloading ItemResult = "downloading"
	NoPack      ItemResult = "no_pack"
	WouldGrab   ItemResult = "would_grab"
	Searched    ItemResult = "searched"
	WouldSearch ItemResult = "would_search"
)

type ItemMeta struct {
	Initial      bool
	Grab         bool
	DryOnly      bool
	LiveOnly     bool
	NeedsRelease bool
	NoRelease    bool
}

func ItemResults() []ItemResult {
	return []ItemResult{
		Grabbing, Imported, ItemFailed, ItemRefused, Archive, Downloading, NoPack, WouldGrab, Searched, WouldSearch,
	}
}

func ItemMetaOf(r ItemResult) ItemMeta {
	switch r {
	case Grabbing:
		return ItemMeta{Initial: true, Grab: true, LiveOnly: true, NeedsRelease: true}
	case Imported, ItemRefused, Archive, Downloading:
		return ItemMeta{Grab: true, LiveOnly: true, NeedsRelease: true}
	case ItemFailed:
		return ItemMeta{Initial: true, Grab: true}
	case NoPack:
		return ItemMeta{Initial: true, NoRelease: true}
	case WouldGrab:
		return ItemMeta{Initial: true, DryOnly: true, NeedsRelease: true}
	case Searched:
		return ItemMeta{Initial: true, LiveOnly: true, NoRelease: true}
	case WouldSearch:
		return ItemMeta{Initial: true, DryOnly: true, NoRelease: true}
	case ItemNone:
		return ItemMeta{}
	}
	return ItemMeta{}
}

func ItemsWhere(pred func(ItemMeta) bool) []ItemResult {
	var out []ItemResult
	for _, r := range ItemResults() {
		if pred(ItemMetaOf(r)) {
			out = append(out, r)
		}
	}
	return out
}

func CheckInsert(to ItemResult, dry bool, releaseTitle, episodes string) error {
	if !ItemMetaOf(to).Initial {
		return errors.New("illegal sweep item insert")
	}
	return CheckItem(to, dry, releaseTitle, episodes)
}

func Move(from, to ItemResult) error {
	switch from {
	case ItemNone:
		return errors.New("no row")
	case Grabbing:
		switch to {
		case Imported, ItemFailed, Downloading, Archive, ItemRefused:
			return nil
		case ItemNone, Grabbing, NoPack, WouldGrab, Searched, WouldSearch:
		}
		return errors.New("illegal sweep item move")
	case Searched:
		if to == ItemFailed {
			return nil
		}
		return errors.New("illegal sweep item move")
	case Imported, ItemFailed, ItemRefused, Archive, Downloading, NoPack, WouldGrab, WouldSearch:
		return errors.New("sweep item already settled")
	default:
		return fmt.Errorf("sweep item %q: unknown status", from)
	}
}

func CheckItem(r ItemResult, dry bool, releaseTitle, episodes string) error {
	m := ItemMetaOf(r)
	if !slices.Contains(ItemResults(), r) {
		return fmt.Errorf("%q is not a stored sweep item result", r)
	}
	switch {
	case m.DryOnly && !dry:
		return fmt.Errorf("%s item must be a dry item", r)
	case m.LiveOnly && dry:
		return fmt.Errorf("%s item must be a live item", r)
	case m.NeedsRelease && releaseTitle == "":
		return fmt.Errorf("%s item needs a release title", r)
	case m.NoRelease && releaseTitle != "":
		return fmt.Errorf("%s item has no release title", r)
	case (r == Searched || r == WouldSearch) && episodes == "":
		return fmt.Errorf("%s item needs episodes", r)
	}
	return nil
}
