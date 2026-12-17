package stuckqueue

import (
	"context"
	"sync"
	"time"

	"github.com/minz1/mediafixer/internal/card"
)

type Holder string

const (
	holderNone         Holder = "none"
	holderRun          Holder = "run"
	holderOwner        Holder = "owner"
	holderHousekeeping Holder = "housekeeping"
)

type refusedError string

func (e refusedError) Error() string { return string(e) }

func (e refusedError) Is(target error) bool { return target == ErrRefused }

const (
	ErrOwnerActing    refusedError = "an owner action is running, try again in a moment"
	errRunActiveOwner refusedError = "a stuck-queue run is active, try again in a moment"
	errHousekeeping   refusedError = "a background check is running, try again in a moment"
)

type update func(*slot)

type slot struct {
	holder    Holder
	lastStart time.Time
	last      Result
	hasLast   bool
	warned    string
}

func refusal(holder, claimant Holder) error {
	switch holder {
	case holderRun:
		if claimant == holderRun {
			return ErrRunActive
		}
		return errRunActiveOwner
	case holderOwner:
		return ErrOwnerActing
	case holderHousekeeping:
		return errHousekeeping
	case holderNone:
	}
	return nil
}

func (s *Scheduler) claim(c Holder, now time.Time) (func(update), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base.Err() != nil {
		return nil, card.ErrRestarting
	}
	if s.slot.holder != holderNone {
		return nil, refusal(s.slot.holder, c)
	}
	s.slot.holder = c
	if c == holderRun {
		s.slot.lastStart = now
	}
	var once sync.Once
	return func(u update) { once.Do(func() { s.release(c, u) }) }, nil
}

func (s *Scheduler) release(c Holder, u update) {
	s.mu.Lock()
	var encErr error
	if u != nil {
		u(&s.slot)
		if s.slot.hasLast {
			var last string
			if last, encErr = encodeLast(s.slot.last); encErr == nil {
				encErr = s.d.SetSetting(context.WithoutCancel(s.base), lastResultKey, last)
			}
		}
	}
	wrongHolder := s.slot.holder != c
	if !wrongHolder {
		s.slot.holder = holderNone
	}
	s.mu.Unlock()
	if wrongHolder {
		s.r.logger().ErrorContext(s.base, "stuck-queue: slot release rejected", "holder", c)
	}
	if encErr != nil {
		s.r.logger().WarnContext(s.base, "stuck-queue: store last result", "err", encErr)
	}
}
