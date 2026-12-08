// SPDX-License-Identifier: Apache-2.0

package safety

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// FlapDetector quarantines targets that keep bouncing between resolved and
// reopened: when a (target, class) pair resolves and reopens Threshold times
// within Window, automation stops and the incident goes to NEEDS_HUMAN.
//
// A reopen only counts when a resolution was recorded for the pair since the
// last counted reopen: a stream of brand-new incidents (nothing ever
// resolved) is churn for the concurrency gate, not flapping, and a retried
// open transition must not count twice.
type FlapDetector struct {
	mu        sync.Mutex
	threshold int
	window    time.Duration
	reopens   map[string][]time.Time // key: target|class
	// pendingResolve[key] holds the time of the pair's most recent
	// resolution not yet consumed by a reopen.
	pendingResolve map[string]time.Time
	now            func() time.Time
	// store, when set via RestoreAndPersist, receives a write-through
	// snapshot after every change so restarts keep flap history.
	store    StateStore
	storeLog *slog.Logger
}

// NewFlapDetector builds a detector; threshold <= 0 disables detection.
func NewFlapDetector(threshold int, window time.Duration) *FlapDetector {
	return &FlapDetector{
		threshold:      threshold,
		window:         window,
		reopens:        map[string][]time.Time{},
		pendingResolve: map[string]time.Time{},
		now:            time.Now,
	}
}

// Window is the time within which resolutions and reopens of a pair count.
func (f *FlapDetector) Window() time.Duration {
	if f.threshold <= 0 {
		return 0
	}
	return f.window
}

// FlapHistory is what the store says of one incident for the flap history:
// when it opened, and when it resolved in a way that counts as a resolution
// of its pair, or zero.
type FlapHistory struct {
	Target   types.Target
	Class    types.ProblemClass
	Opened   time.Time
	Resolved time.Time
}

// Rebuild adds to the detector the resolutions and reopens that history,
// read from the store, shows, so flap history whose write was lost, or never
// made because the process ended first, counts after a restart. A reopen is
// an incident that opened while a resolution of its pair inside the window
// had not yet been followed by another incident. Of the reopens of a pair,
// the longer list of the detector's and the store's stays. A resolution not
// yet followed by an incident is kept, from the detector or from the store,
// unless the store shows an incident of the pair opened after it.
func (f *FlapDetector) Rebuild(history []FlapHistory) {
	if f.threshold <= 0 {
		return
	}
	type event struct {
		at   time.Time
		open bool
	}
	byKey := map[string][]event{}
	for _, h := range history {
		key := targetKey(h.Target) + "|" + string(h.Class)
		byKey[key] = append(byKey[key], event{at: h.Opened, open: true})
		if !h.Resolved.IsZero() {
			byKey[key] = append(byKey[key], event{at: h.Resolved})
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cutoff := f.now().Add(-f.window)
	for key, events := range byKey {
		// At the same instant a resolution goes first: the next incident of
		// a pair opens after the one before it closed.
		sort.SliceStable(events, func(i, j int) bool {
			if events[i].at.Equal(events[j].at) {
				return !events[i].open && events[j].open
			}
			return events[i].at.Before(events[j].at)
		})
		var reopens []time.Time
		var pending, lastOpen time.Time
		for _, e := range events {
			if !e.open {
				pending = e.at
				continue
			}
			if !pending.IsZero() && pending.After(e.at.Add(-f.window)) && e.at.After(cutoff) {
				reopens = append(reopens, e.at)
			}
			pending, lastOpen = time.Time{}, e.at
		}
		if len(reopens) > len(f.reopens[key]) {
			f.reopens[key] = reopens
		}
		if held, ok := f.pendingResolve[key]; ok && held.After(pending) && held.After(lastOpen) {
			pending = held
		}
		if pending.IsZero() {
			delete(f.pendingResolve, key)
		} else {
			f.pendingResolve[key] = pending
		}
	}
	f.gcLocked()
	persistCtx, cancel := boundedStateContext(context.Background())
	f.persistLocked(persistCtx)
	cancel()
}

// RecordResolved registers that an incident on (target, class) resolved. The
// next RecordReopen for the pair counts as one flap cycle.
func (f *FlapDetector) RecordResolved(target types.Target, class types.ProblemClass) {
	if f.threshold <= 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pendingResolve[targetKey(target)+"|"+string(class)] = f.now()
	f.gcLocked()
	persistCtx, cancel := boundedStateContext(context.Background())
	f.persistLocked(persistCtx)
	cancel()
}

// RecordReopen registers that a new incident opened on (target, class) and
// returns true when the pair is now flapping and must be quarantined. The
// call is idempotent until the next resolution: without a pending resolution
// it only reports the current verdict and counts nothing.
func (f *FlapDetector) RecordReopen(target types.Target, class types.ProblemClass) bool {
	flapping, _ := f.Reopen(target, class)
	return flapping
}

// Reopen is RecordReopen for a caller whose write of the reopened incident
// can still be refused. undo takes back what the call recorded: the reopen it
// counted, and the resolution it consumed unless the pair has resolved again
// since. undo runs once; calling it again does nothing.
func (f *FlapDetector) Reopen(target types.Target, class types.ProblemClass) (flapping bool, undo func()) {
	undo = func() {}
	if f.threshold <= 0 {
		return false, undo
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	key := targetKey(target) + "|" + string(class)
	now := f.now()
	cutoff := now.Add(-f.window)
	kept := f.reopens[key][:0]
	for _, t := range f.reopens[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if resolvedAt, ok := f.pendingResolve[key]; ok {
		delete(f.pendingResolve, key)
		if resolvedAt.After(cutoff) {
			kept = append(kept, now)
			undo = f.undoReopen(key, resolvedAt, now)
		}
	}
	if len(kept) == 0 {
		delete(f.reopens, key)
	} else {
		f.reopens[key] = kept
	}
	f.gcLocked()
	persistCtx, cancel := boundedStateContext(context.Background())
	f.persistLocked(persistCtx)
	cancel()
	return len(kept) >= f.threshold, undo
}

// undoReopen returns the undo of a reopen of key counted at countedAt that
// consumed the resolution recorded at resolvedAt.
func (f *FlapDetector) undoReopen(key string, resolvedAt, countedAt time.Time) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			times := f.reopens[key]
			for i, t := range times {
				if t.Equal(countedAt) {
					times = append(times[:i], times[i+1:]...)
					break
				}
			}
			if len(times) == 0 {
				delete(f.reopens, key)
			} else {
				f.reopens[key] = times
			}
			// A resolution recorded after the reopen is newer than the one the
			// reopen consumed, and stays.
			if _, ok := f.pendingResolve[key]; !ok {
				f.pendingResolve[key] = resolvedAt
			}
			f.gcLocked()
			persistCtx, cancel := boundedStateContext(context.Background())
			f.persistLocked(persistCtx)
			cancel()
		})
	}
}

// gcLocked drops pairs with no activity inside the window so the maps do not
// grow without bound across months of distinct nodes. Called with f.mu held.
func (f *FlapDetector) gcLocked() {
	cutoff := f.now().Add(-f.window)
	for key, times := range f.reopens {
		live := false
		for _, t := range times {
			if t.After(cutoff) {
				live = true
				break
			}
		}
		if !live {
			delete(f.reopens, key)
		}
	}
	for key, t := range f.pendingResolve {
		if !t.After(cutoff) {
			delete(f.pendingResolve, key)
		}
	}
}
