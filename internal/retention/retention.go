// Package retention decides which held torrents to drop. Hysteresis timers
// keep one noisy feed refresh from churning the swarm.
package retention

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/elboletaire/bookkeeper/internal/engine"
	"github.com/elboletaire/bookkeeper/internal/triage"
)

// Entry is what we remember about one held torrent between runs.
type Entry struct {
	AddedAt      time.Time  `json:"added_at"`
	SizeBytes    int64      `json:"size_bytes"` // estimate recorded when added
	HealthySince *time.Time `json:"healthy_since,omitempty"`
	Progress     float64    `json:"progress"`
	ProgressAt   time.Time  `json:"progress_at"`
}

// State persists between runs; Removed is the readd cooldown list.
type State struct {
	Torrents map[string]*Entry    `json:"torrents"`
	Removed  map[string]time.Time `json:"removed"`
}

func NewState() *State {
	return &State{Torrents: map[string]*Entry{}, Removed: map[string]time.Time{}}
}

type Policy struct {
	BudgetBytes                                   int64
	DropSeeders                                   int
	DropAfter, MinHold, StallAfter, ReaddCooldown time.Duration
}

const (
	ReasonObsolete   = "obsolete"
	ReasonHealthy    = "healthy"
	ReasonStalled    = "stalled"
	ReasonOverBudget = "over-budget"
)

type Removal struct{ Hash, Reason string }

type Result struct {
	Removals  []Removal
	UsedBytes int64           // bytes held by what remains
	Exclude   map[string]bool // all held hashes (including ones removed now) plus the cooldown list
}

// progressEpsilon absorbs float noise so an unchanged download does not count as progress.
const progressEpsilon = 1e-6

// Evaluate mutates st and returns what to remove. Every held torrent is
// assumed to be ours; the engine guarantees that.
func Evaluate(held []engine.Torrent, rows map[string]triage.Row, st *State, p Policy, feedFresh bool, now time.Time) Result {
	if st.Torrents == nil {
		st.Torrents = map[string]*Entry{}
	}
	if st.Removed == nil {
		st.Removed = map[string]time.Time{}
	}

	holding := make(map[string]bool, len(held))
	for _, t := range held {
		holding[t.BTIH] = true
	}
	for h := range st.Torrents {
		if !holding[h] {
			delete(st.Torrents, h)
		}
	}
	for h, at := range st.Removed {
		if now.Sub(at) > p.ReaddCooldown {
			delete(st.Removed, h)
		}
	}
	for _, t := range held {
		if st.Torrents[t.BTIH] == nil {
			st.Torrents[t.BTIH] = newEntry(t, rows[t.BTIH], now)
		}
	}

	var removals []Removal
	drop := func(t engine.Torrent, reason string) {
		removals = append(removals, Removal{Hash: t.BTIH, Reason: reason})
		delete(st.Torrents, t.BTIH)
		// Over-budget is a space decision, not a verdict on the torrent, so it does not block a readd.
		if reason != ReasonOverBudget {
			st.Removed[t.BTIH] = now
		}
	}

	dropped := make(map[string]bool)
	for _, t := range held {
		e := st.Torrents[t.BTIH]
		row, hasRow := rows[t.BTIH]

		if hasRow && row.Obsolete {
			drop(t, ReasonObsolete)
			dropped[t.BTIH] = true
			continue
		}
		// A stale feed or a missing row says nothing about health, so the timer is left alone.
		if feedFresh && hasRow {
			if row.LiveSeeders >= p.DropSeeders {
				if e.HealthySince == nil {
					since := now
					e.HealthySince = &since
				}
			} else {
				e.HealthySince = nil
			}
		}
		if feedFresh && hasRow && e.HealthySince != nil &&
			now.Sub(*e.HealthySince) >= p.DropAfter && now.Sub(e.AddedAt) >= p.MinHold {
			drop(t, ReasonHealthy)
			dropped[t.BTIH] = true
			continue
		}

		// Any change in progress, including a regression from a recheck, restarts the stall timer.
		// A complete torrent is never stalled, but its progress is still tracked so a later recheck counts as a change.
		switch {
		case t.Complete, math.Abs(t.Progress-e.Progress) > progressEpsilon:
			e.Progress = t.Progress
			e.ProgressAt = now
		case now.Sub(e.ProgressAt) >= p.StallAfter:
			drop(t, ReasonStalled)
			dropped[t.BTIH] = true
		}
	}

	var remaining []engine.Torrent
	sizes := make(map[string]int64, len(held))
	var used int64
	for _, t := range held {
		if !dropped[t.BTIH] {
			remaining = append(remaining, t)
			sizes[t.BTIH] = effectiveSize(t, rows[t.BTIH], st.Torrents[t.BTIH])
			used += sizes[t.BTIH]
		}
	}
	if used > p.BudgetBytes {
		slices.SortFunc(remaining, func(a, b engine.Torrent) int {
			return victimOrder(a, b, rows, sizes)
		})
		for _, t := range remaining {
			if used <= p.BudgetBytes {
				break
			}
			used -= effectiveSize(t, rows[t.BTIH], st.Torrents[t.BTIH])
			drop(t, ReasonOverBudget)
		}
	}

	exclude := make(map[string]bool, len(held)+len(st.Removed))
	for _, t := range held {
		exclude[t.BTIH] = true
	}
	for h := range st.Removed {
		exclude[h] = true
	}
	return Result{Removals: removals, UsedBytes: used, Exclude: exclude}
}

func newEntry(t engine.Torrent, row triage.Row, now time.Time) *Entry {
	added := t.AddedAt
	if added.IsZero() {
		added = now
	}
	return &Entry{AddedAt: added, SizeBytes: row.SizeBytes(), Progress: t.Progress, ProgressAt: now}
}

// effectiveSize prefers the engine's real size; the estimate only covers torrents whose metadata is still unknown.
func effectiveSize(t engine.Torrent, row triage.Row, e *Entry) int64 {
	if t.SizeBytes > 0 {
		return t.SizeBytes
	}
	return max(e.SizeBytes, row.SizeBytes())
}

// victimOrder sorts the first torrents to drop first: incomplete ones by
// lowest progress, then complete ones by most live seeders, then larger
// first so the fewest torrents go.
func victimOrder(a, b engine.Torrent, rows map[string]triage.Row, sizes map[string]int64) int {
	if a.Complete != b.Complete {
		if !a.Complete {
			return -1
		}
		return 1
	}
	if !a.Complete {
		if c := cmp.Compare(a.Progress, b.Progress); c != 0 {
			return c
		}
	} else if c := cmp.Compare(rows[b.BTIH].LiveSeeders, rows[a.BTIH].LiveSeeders); c != 0 {
		return c
	}
	if c := cmp.Compare(sizes[b.BTIH], sizes[a.BTIH]); c != 0 {
		return c
	}
	return strings.Compare(a.BTIH, b.BTIH)
}
