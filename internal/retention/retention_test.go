package retention

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/elboletaire/bookkeeper/internal/engine"
	"github.com/elboletaire/bookkeeper/internal/triage"
)

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

const gib = int64(1) << 30

func hash(c byte) string { return strings.Repeat(string(c), 40) }

func policy() Policy {
	return Policy{
		BudgetBytes:   1 << 50,
		DropSeeders:   10,
		DropAfter:     72 * time.Hour,
		MinHold:       168 * time.Hour,
		StallAfter:    168 * time.Hour,
		ReaddCooldown: 336 * time.Hour,
	}
}

func ago(d time.Duration) time.Time { return now.Add(-d) }

func after(d time.Duration) time.Time { return now.Add(d) }

func ptr(t time.Time) *time.Time { return &t }

// heldOf is a torrent of 1 GiB with its entry pre-seeded as if it had been held for a while.
func heldOf(c byte, progress float64, complete bool) (engine.Torrent, *Entry) {
	t := engine.Torrent{BTIH: hash(c), SizeBytes: gib, Progress: progress, Complete: complete, AddedAt: ago(400 * time.Hour)}
	return t, &Entry{AddedAt: t.AddedAt, SizeBytes: gib, Progress: progress, ProgressAt: now}
}

func removalsOf(res Result) []string {
	var out []string
	for _, r := range res.Removals {
		out = append(out, r.Hash[:1]+":"+r.Reason)
	}
	return out
}

func TestHealthyRemoval(t *testing.T) {
	tests := []struct {
		name        string
		feedFresh   bool
		seeders     int
		addedAgo    time.Duration
		healthyAgo  time.Duration
		hasHealthy  bool
		wantRemoval bool
		wantHealthy bool
	}{
		{name: "healthy long enough and held long enough", feedFresh: true, seeders: 12, addedAgo: 200 * time.Hour, healthyAgo: 80 * time.Hour, hasHealthy: true, wantRemoval: true, wantHealthy: true},
		{name: "held under min hold", feedFresh: true, seeders: 12, addedAgo: 100 * time.Hour, healthyAgo: 80 * time.Hour, hasHealthy: true, wantHealthy: true},
		{name: "healthy under drop after", feedFresh: true, seeders: 12, addedAgo: 200 * time.Hour, healthyAgo: 10 * time.Hour, hasHealthy: true, wantHealthy: true},
		{name: "dip below threshold resets timer", feedFresh: true, seeders: 3, addedAgo: 200 * time.Hour, healthyAgo: 80 * time.Hour, hasHealthy: true},
		{name: "first healthy sighting starts timer", feedFresh: true, seeders: 12, addedAgo: 200 * time.Hour, wantHealthy: true},
		{name: "stale feed leaves timer untouched", feedFresh: false, seeders: 12, addedAgo: 200 * time.Hour, healthyAgo: 80 * time.Hour, hasHealthy: true, wantHealthy: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tor, e := heldOf('a', 1, true)
			tor.AddedAt = ago(tt.addedAgo)
			e.AddedAt = tor.AddedAt
			if tt.hasHealthy {
				e.HealthySince = ptr(ago(tt.healthyAgo))
			}
			st := &State{Torrents: map[string]*Entry{tor.BTIH: e}}
			rows := map[string]triage.Row{tor.BTIH: {LiveSeeders: tt.seeders}}

			res := Evaluate([]engine.Torrent{tor}, rows, st, policy(), tt.feedFresh, now)

			if got := len(res.Removals) == 1; got != tt.wantRemoval {
				t.Fatalf("removed = %v, want %v (removals %v)", got, tt.wantRemoval, res.Removals)
			}
			if tt.wantRemoval && res.Removals[0].Reason != ReasonHealthy {
				t.Fatalf("reason = %q, want %q", res.Removals[0].Reason, ReasonHealthy)
			}
			if got := e.HealthySince != nil; got != tt.wantHealthy {
				t.Fatalf("HealthySince set = %v, want %v", got, tt.wantHealthy)
			}
			if tt.name == "dip below threshold resets timer" && e.HealthySince != nil {
				t.Fatalf("HealthySince not reset: %v", e.HealthySince)
			}
			if tt.name == "stale feed leaves timer untouched" && !e.HealthySince.Equal(ago(80*time.Hour)) {
				t.Fatalf("stale feed moved HealthySince to %v", e.HealthySince)
			}
		})
	}
}

func TestObsoleteRemovedEvenWithStaleFeed(t *testing.T) {
	tor, e := heldOf('a', 1, true)
	st := &State{Torrents: map[string]*Entry{tor.BTIH: e}}
	rows := map[string]triage.Row{tor.BTIH: {Obsolete: true}}

	res := Evaluate([]engine.Torrent{tor}, rows, st, policy(), false, now)

	if got := removalsOf(res); !reflect.DeepEqual(got, []string{"a:obsolete"}) {
		t.Fatalf("removals = %v", got)
	}
	if _, ok := st.Removed[tor.BTIH]; !ok {
		t.Fatalf("obsolete removal not added to cooldown list")
	}
}

func TestStalled(t *testing.T) {
	tests := []struct {
		name        string
		complete    bool
		progress    float64
		entryProg   float64
		progressAgo time.Duration
		wantRemoval bool
		wantAtNow   bool
	}{
		{name: "no progress past stall window", progress: 0.5, entryProg: 0.5, progressAgo: 200 * time.Hour, wantRemoval: true},
		{name: "progress resets stall timer", progress: 0.6, entryProg: 0.5, progressAgo: 200 * time.Hour, wantAtNow: true},
		{name: "complete is never stalled", complete: true, progress: 1, entryProg: 1, progressAgo: 500 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tor, e := heldOf('a', tt.progress, tt.complete)
			e.Progress = tt.entryProg
			e.ProgressAt = ago(tt.progressAgo)
			st := &State{Torrents: map[string]*Entry{tor.BTIH: e}}

			res := Evaluate([]engine.Torrent{tor}, nil, st, policy(), false, now)

			if got := len(res.Removals) == 1; got != tt.wantRemoval {
				t.Fatalf("removed = %v, want %v", got, tt.wantRemoval)
			}
			if tt.wantRemoval && res.Removals[0].Reason != ReasonStalled {
				t.Fatalf("reason = %q, want %q", res.Removals[0].Reason, ReasonStalled)
			}
			if tt.wantAtNow && !e.ProgressAt.Equal(now) {
				t.Fatalf("ProgressAt = %v, want now", e.ProgressAt)
			}
		})
	}
}

func TestUnknownSizeFallsBackToEstimate(t *testing.T) {
	tests := []struct {
		name      string
		torSize   int64
		entrySize int64
		rowGB     float64
		want      int64
	}{
		{name: "real size wins", torSize: gib, entrySize: 5 * gib, rowGB: 2, want: gib},
		{name: "entry estimate larger than row", entrySize: 3 * gib, rowGB: 1, want: 3 * gib},
		{name: "row estimate larger than entry", entrySize: 1, rowGB: 2, want: (triage.Row{DataSizeGB: 2}).SizeBytes()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tor := engine.Torrent{BTIH: hash('a'), SizeBytes: tt.torSize, AddedAt: ago(time.Hour)}
			e := &Entry{AddedAt: tor.AddedAt, SizeBytes: tt.entrySize, ProgressAt: now}
			st := &State{Torrents: map[string]*Entry{tor.BTIH: e}}
			rows := map[string]triage.Row{tor.BTIH: {DataSizeGB: tt.rowGB}}

			res := Evaluate([]engine.Torrent{tor}, rows, st, policy(), false, now)

			if res.UsedBytes != tt.want {
				t.Fatalf("UsedBytes = %d, want %d", res.UsedBytes, tt.want)
			}
		})
	}
}

func TestOverBudgetOrdering(t *testing.T) {
	tests := []struct {
		name     string
		budget   int64
		torrents []engine.Torrent
		seeders  map[string]int
		want     []string
		wantUsed int64
	}{
		{
			name:   "lowest progress incomplete go first and stop once it fits",
			budget: 2 * gib,
			torrents: []engine.Torrent{
				{BTIH: hash('a'), SizeBytes: gib, Progress: 0.5, AddedAt: ago(time.Hour)},
				{BTIH: hash('b'), SizeBytes: gib, Progress: 0.2, AddedAt: ago(time.Hour)},
				{BTIH: hash('c'), SizeBytes: gib, Progress: 0.9, AddedAt: ago(time.Hour)},
				{BTIH: hash('d'), SizeBytes: gib, Progress: 1, Complete: true, AddedAt: ago(time.Hour)},
			},
			want:     []string{"b:over-budget", "a:over-budget"},
			wantUsed: 2 * gib,
		},
		{
			name:   "complete ones go by most live seeders first",
			budget: 2 * gib,
			torrents: []engine.Torrent{
				{BTIH: hash('c'), SizeBytes: gib, Progress: 1, Complete: true, AddedAt: ago(time.Hour)},
				{BTIH: hash('d'), SizeBytes: gib, Progress: 1, Complete: true, AddedAt: ago(time.Hour)},
				{BTIH: hash('e'), SizeBytes: gib, Progress: 1, Complete: true, AddedAt: ago(time.Hour)},
			},
			seeders:  map[string]int{hash('c'): 3, hash('d'): 50, hash('e'): 10},
			want:     []string{"d:over-budget"},
			wantUsed: 2 * gib,
		},
		{
			name:   "complete ones with no row rank below any seeded one",
			budget: 1 * gib,
			torrents: []engine.Torrent{
				{BTIH: hash('f'), SizeBytes: gib, Progress: 1, Complete: true, AddedAt: ago(time.Hour)},
				{BTIH: hash('g'), SizeBytes: gib, Progress: 1, Complete: true, AddedAt: ago(time.Hour)},
			},
			seeders:  map[string]int{hash('g'): 1},
			want:     []string{"g:over-budget"},
			wantUsed: gib,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := NewState()
			rows := map[string]triage.Row{}
			for h, s := range tt.seeders {
				rows[h] = triage.Row{LiveSeeders: s}
			}
			p := policy()
			p.BudgetBytes = tt.budget

			res := Evaluate(tt.torrents, rows, st, p, false, now)

			if got := removalsOf(res); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("removals = %v, want %v", got, tt.want)
			}
			if res.UsedBytes != tt.wantUsed {
				t.Fatalf("UsedBytes = %d, want %d", res.UsedBytes, tt.wantUsed)
			}
			if len(st.Removed) != 0 {
				t.Fatalf("over-budget must not enter the cooldown list: %v", st.Removed)
			}
		})
	}
}

func TestOverBudgetPrefersLargestWhenTied(t *testing.T) {
	// All at progress 0: size, not btih, must decide which one goes.
	torrents := []engine.Torrent{
		{BTIH: hash('a'), SizeBytes: 69e6, AddedAt: ago(time.Hour)},
		{BTIH: hash('b'), SizeBytes: 4.9e9, AddedAt: ago(time.Hour)},
		{BTIH: hash('c'), SizeBytes: 16e6, AddedAt: ago(time.Hour)},
	}
	st := NewState()
	p := policy()
	p.BudgetBytes = 100e6

	res := Evaluate(torrents, nil, st, p, false, now)

	if got := removalsOf(res); !reflect.DeepEqual(got, []string{"b:over-budget"}) {
		t.Fatalf("removals = %v, want only the 4.9GB torrent", got)
	}
	if res.UsedBytes != 85e6 {
		t.Fatalf("UsedBytes = %d, want 85e6", res.UsedBytes)
	}
}

func TestCooldownPopulatedAndPruned(t *testing.T) {
	kept, _ := heldOf('k', 1, true)
	st := NewState()
	st.Removed[hash('o')] = ago(400 * time.Hour) // past the readd cooldown
	st.Removed[hash('p')] = ago(100 * time.Hour) // still cooling down
	rows := map[string]triage.Row{kept.BTIH: {Obsolete: true}}

	res := Evaluate([]engine.Torrent{kept}, rows, st, policy(), false, now)

	if _, ok := st.Removed[hash('o')]; ok {
		t.Errorf("expired cooldown entry not pruned")
	}
	if !st.Removed[hash('p')].Equal(ago(100 * time.Hour)) {
		t.Errorf("active cooldown entry changed")
	}
	if !st.Removed[kept.BTIH].Equal(now) {
		t.Errorf("obsolete removal time = %v, want now", st.Removed[kept.BTIH])
	}
	for _, h := range []string{kept.BTIH, hash('p')} {
		if !res.Exclude[h] {
			t.Errorf("Exclude missing %s", h[:1])
		}
	}
	if res.Exclude[hash('o')] {
		t.Errorf("Exclude contains pruned cooldown entry")
	}
}

func TestSyncCreatesAndDropsEntries(t *testing.T) {
	newer := engine.Torrent{BTIH: hash('n'), SizeBytes: gib, Progress: 0.25, AddedAt: ago(2 * time.Hour)}
	zeroAdded := engine.Torrent{BTIH: hash('z'), SizeBytes: gib}
	st := NewState()
	st.Torrents[hash('v')] = &Entry{AddedAt: ago(time.Hour)} // vanished from the client

	rows := map[string]triage.Row{newer.BTIH: {DataSizeGB: 1}}
	res := Evaluate([]engine.Torrent{newer, zeroAdded}, rows, st, policy(), false, now)

	if len(res.Removals) != 0 {
		t.Fatalf("unexpected removals %v", res.Removals)
	}
	if _, ok := st.Torrents[hash('v')]; ok {
		t.Errorf("vanished torrent entry not dropped")
	}
	n := st.Torrents[newer.BTIH]
	if !n.AddedAt.Equal(newer.AddedAt) || n.Progress != 0.25 || !n.ProgressAt.Equal(now) {
		t.Errorf("new entry = %+v", n)
	}
	if n.SizeBytes != (triage.Row{DataSizeGB: 1}).SizeBytes() {
		t.Errorf("entry size estimate = %d", n.SizeBytes)
	}
	z := st.Torrents[zeroAdded.BTIH]
	if !z.AddedAt.Equal(now) {
		t.Errorf("zero AddedAt should fall back to now, got %v", z.AddedAt)
	}
	if res.Exclude[hash('v')] {
		t.Errorf("Exclude contains vanished torrent")
	}
}

func TestMissingRowKeptAndNilMapsTolerated(t *testing.T) {
	tor, _ := heldOf('a', 1, true)
	st := &State{}

	res := Evaluate([]engine.Torrent{tor}, nil, st, policy(), true, now)

	if len(res.Removals) != 0 {
		t.Fatalf("torrent without a row was removed: %v", res.Removals)
	}
	if e := st.Torrents[tor.BTIH]; e == nil || e.HealthySince != nil {
		t.Fatalf("entry = %+v, want created with no HealthySince", e)
	}
	if !res.Exclude[tor.BTIH] {
		t.Errorf("held torrent missing from Exclude")
	}
}

func TestCompleteThenRecheckIsNotStalled(t *testing.T) {
	tor, _ := heldOf('a', 1, true)
	st := NewState()
	// Complete for days, then an unclean-shutdown recheck reports partial and then zero progress.
	steps := []struct {
		at       time.Time
		progress float64
		complete bool
	}{
		{ago(300 * time.Hour), 1, true},
		{now, 0.98, false},
		{after(200 * time.Hour), 0, false},
	}
	for _, s := range steps {
		tor.Progress, tor.Complete = s.progress, s.complete
		res := Evaluate([]engine.Torrent{tor}, nil, st, policy(), false, s.at)
		if len(res.Removals) != 0 {
			t.Fatalf("at %v (progress %v): removed %v, want kept", s.at, s.progress, res.Removals)
		}
	}
}

func TestProgressRegressionRestartsStallTimer(t *testing.T) {
	tor, e := heldOf('a', 0.5, false)
	e.ProgressAt = ago(200 * time.Hour)
	st := &State{Torrents: map[string]*Entry{tor.BTIH: e}}

	tor.Progress = 0.3
	res := Evaluate([]engine.Torrent{tor}, nil, st, policy(), false, now)
	if len(res.Removals) != 0 {
		t.Fatalf("regression removed torrent in the same cycle: %v", res.Removals)
	}
	if e.Progress != 0.3 || !e.ProgressAt.Equal(now) {
		t.Fatalf("entry after regression = %+v, want Progress 0.3 at now", e)
	}

	res = Evaluate([]engine.Torrent{tor}, nil, st, policy(), false, after(100*time.Hour))
	if len(res.Removals) != 0 {
		t.Fatalf("removed before StallAfter from the regression: %v", res.Removals)
	}
	res = Evaluate([]engine.Torrent{tor}, nil, st, policy(), false, after(200*time.Hour))
	if got := removalsOf(res); !reflect.DeepEqual(got, []string{"a:stalled"}) {
		t.Fatalf("removals after StallAfter = %v, want stalled", got)
	}
}

func TestMissingRowNeverHealthyRemoval(t *testing.T) {
	tor, e := heldOf('a', 1, true)
	e.HealthySince = ptr(ago(200 * time.Hour))
	st := &State{Torrents: map[string]*Entry{tor.BTIH: e}}

	res := Evaluate([]engine.Torrent{tor}, nil, st, policy(), true, now)

	if len(res.Removals) != 0 {
		t.Fatalf("missing row removed torrent: %v", res.Removals)
	}
}
