package selection

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/elboletaire/bookkeeper/internal/triage"
)

func gib(n float64) int64 { return int64(n * (1 << 30)) }

// row is a candidate by default: critical, 1 GB, with a magnet.
func row(btih, danger string, sizeGB float64) triage.Row {
	return triage.Row{
		BTIH:       btih,
		Magnet:     "magnet:?xt=urn:btih:" + btih,
		Danger:     danger,
		DataSizeGB: sizeGB,
		Source:     "s",
	}
}

func options(strategy string) Options {
	return Options{Strategy: strategy, BudgetBytes: gib(1000), IncludeMetadata: true}
}

func btihs(rows []triage.Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.BTIH
	}
	return out
}

func mustSelect(t *testing.T, rows []triage.Row, o Options) []string {
	t.Helper()
	picked, err := Select(rows, o)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	return btihs(picked)
}

func TestStrategies(t *testing.T) {
	for _, s := range Strategies() {
		if !ValidStrategy(s) {
			t.Errorf("ValidStrategy(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "Danger-First", "random"} {
		if ValidStrategy(s) {
			t.Errorf("ValidStrategy(%q) = true, want false", s)
		}
	}
}

func TestSelectUnknownStrategy(t *testing.T) {
	if _, err := Select([]triage.Row{row("a", triage.DangerCritical, 1)}, Options{Strategy: "random", BudgetBytes: gib(10)}); err == nil {
		t.Fatal("Select with unknown strategy: want error")
	}
}

func TestSelectExcludesIneligibleRows(t *testing.T) {
	ok := row("ok", triage.DangerCritical, 1)
	cases := []struct {
		name   string
		mutate func(*triage.Row)
	}{
		{"obsolete", func(r *triage.Row) { r.Obsolete = true }},
		{"no magnet", func(r *triage.Row) { r.Magnet = "" }},
		{"zero size", func(r *triage.Row) { r.DataSizeGB = 0 }},
		{"healthy", func(r *triage.Row) { r.Danger = triage.DangerHealthy }},
		{"unknown danger", func(r *triage.Row) { r.Danger = "" }},
		{"dead by default", func(r *triage.Row) { r.Danger = triage.DangerDead }},
		{"metadata", func(r *triage.Row) { r.IsMetadata = true }},
		{"other source", func(r *triage.Row) { r.Source = "other" }},
		{"held", func(r *triage.Row) { r.BTIH = "held" }},
		{"below min size", func(r *triage.Row) { r.DataSizeGB = 0.2 }},
		{"above max size", func(r *triage.Row) { r.DataSizeGB = 10 }},
	}
	for _, s := range Strategies() {
		for _, c := range cases {
			t.Run(s+"/"+c.name, func(t *testing.T) {
				bad := row("bad", triage.DangerCritical, 1)
				c.mutate(&bad)
				o := Options{
					Strategy:     s,
					BudgetBytes:  gib(1000),
					Sources:      []string{"s"},
					MinSizeBytes: gib(0.5),
					MaxSizeBytes: gib(5),
					Exclude:      map[string]bool{"held": true},
				}
				got := mustSelect(t, []triage.Row{ok, bad}, o)
				if !slices.Equal(got, []string{"ok"}) {
					t.Errorf("selected %v, want [ok]", got)
				}
			})
		}
	}
}

func TestSelectIncludeDead(t *testing.T) {
	rows := []triage.Row{row("dead", triage.DangerDead, 1)}
	o := options(DangerFirst)
	if got := mustSelect(t, rows, o); len(got) != 0 {
		t.Errorf("IncludeDead=false selected %v", got)
	}
	o.IncludeDead = true
	if got := mustSelect(t, rows, o); !slices.Equal(got, []string{"dead"}) {
		t.Errorf("IncludeDead=true selected %v, want [dead]", got)
	}
}

func TestSelectIncludeMetadata(t *testing.T) {
	meta := row("meta", triage.DangerCritical, 1)
	meta.IsMetadata = true
	o := options(DangerFirst)
	o.IncludeMetadata = false
	if got := mustSelect(t, []triage.Row{meta}, o); len(got) != 0 {
		t.Errorf("IncludeMetadata=false selected %v", got)
	}
	o.IncludeMetadata = true
	if got := mustSelect(t, []triage.Row{meta}, o); !slices.Equal(got, []string{"meta"}) {
		t.Errorf("IncludeMetadata=true selected %v, want [meta]", got)
	}
}

func TestSelectOrdering(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
		rows     []triage.Row
		want     []string
	}{
		{
			name:     "danger-first dead, critical, endangered, then urgency",
			strategy: DangerFirst,
			rows: []triage.Row{
				withSeeders(row("c1", triage.DangerCritical, 1), 2),
				withSeeders(row("c2", triage.DangerCritical, 1), 1),
				withSeeders(row("e1", triage.DangerEndangered, 1), 0),
				withSeeders(row("d1", triage.DangerDead, 1), 0),
			},
			want: []string{"d1", "c2", "c1", "e1"},
		},
		{
			name:     "anna-formula ascending score, no score last",
			strategy: AnnaFormula,
			rows: []triage.Row{
				withScore(row("a1", triage.DangerCritical, 1), -1),
				withScore(row("a2", triage.DangerCritical, 1), 5),
				withScore(row("a4", triage.DangerCritical, 1), 2),
				withScore(row("a3", triage.DangerCritical, 1), 2),
			},
			want: []string{"a3", "a4", "a2", "a1"},
		},
		{
			name:     "smallest-first ascending size",
			strategy: SmallestFirst,
			rows: []triage.Row{
				row("s3", triage.DangerCritical, 3),
				row("s1", triage.DangerCritical, 1),
				row("s2", triage.DangerCritical, 2),
			},
			want: []string{"s1", "s2", "s3"},
		},
		{
			name:     "biggest-impact danger rank, then descending size",
			strategy: BiggestImpact,
			rows: []triage.Row{
				row("e5", triage.DangerEndangered, 5),
				row("c1", triage.DangerCritical, 1),
				row("d1", triage.DangerDead, 1),
				row("c3", triage.DangerCritical, 3),
			},
			want: []string{"d1", "c3", "c1", "e5"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := options(c.strategy)
			o.IncludeDead = true
			if got := mustSelect(t, c.rows, o); !slices.Equal(got, c.want) {
				t.Errorf("selected %v, want %v", got, c.want)
			}
		})
	}
}

func TestMixedRescueRoundRobin(t *testing.T) {
	rows := []triage.Row{
		withSeeders(row("c1", triage.DangerCritical, 1), 0),
		withSeeders(row("c2", triage.DangerCritical, 1), 1),
		withSeeders(row("c3", triage.DangerCritical, 1), 2),
		withSeeders(row("e1", triage.DangerEndangered, 1), 0),
		withSeeders(row("e2", triage.DangerEndangered, 1), 1),
		withSeeders(row("d1", triage.DangerDead, 1), 0),
	}
	o := options(MixedRescue)
	o.IncludeDead = true
	want := []string{"c1", "e1", "d1", "c2", "e2", "c3"}
	if got := mustSelect(t, rows, o); !slices.Equal(got, want) {
		t.Errorf("selected %v, want %v", got, want)
	}
}

func TestMixedRescueSkipsOversizedAndContinues(t *testing.T) {
	rows := []triage.Row{
		withSeeders(row("big", triage.DangerCritical, 5), 0),
		withSeeders(row("small", triage.DangerCritical, 1), 1),
		withSeeders(row("e1", triage.DangerEndangered, 1), 0),
		withSeeders(row("e2", triage.DangerEndangered, 1), 1),
	}
	o := options(MixedRescue)
	o.BudgetBytes = gib(2.5)
	want := []string{"small", "e1"}
	if got := mustSelect(t, rows, o); !slices.Equal(got, want) {
		t.Errorf("selected %v, want %v", got, want)
	}
}

func TestGreedySkipsOversizedAndContinues(t *testing.T) {
	rows := []triage.Row{
		withSeeders(row("big", triage.DangerCritical, 5), 0),
		withSeeders(row("c2", triage.DangerCritical, 1), 1),
		withSeeders(row("c3", triage.DangerCritical, 1), 2),
	}
	o := options(DangerFirst)
	o.BudgetBytes = gib(3)
	want := []string{"c2", "c3"}
	if got := mustSelect(t, rows, o); !slices.Equal(got, want) {
		t.Errorf("selected %v, want %v", got, want)
	}
}

// The two rows' sort keys differ by more than 2*w, so jitter must not reorder them.
func TestSelectJitterKeepsWideGaps(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
		first    triage.Row
		second   triage.Row
	}{
		{
			name:     "danger-first",
			strategy: DangerFirst,
			first:    withSeeders(row("a", triage.DangerCritical, 1), 0),
			second:   withSeeders(row("b", triage.DangerCritical, 1), 10),
		},
		{
			name:     "anna-formula",
			strategy: AnnaFormula,
			first:    withScore(row("a", triage.DangerCritical, 1), 0),
			second:   withScore(row("b", triage.DangerCritical, 1), 10),
		},
		{
			name:     "smallest-first",
			strategy: SmallestFirst,
			first:    row("a", triage.DangerCritical, 1),
			second:   row("b", triage.DangerCritical, 5),
		},
		{
			name:     "biggest-impact",
			strategy: BiggestImpact,
			first:    row("a", triage.DangerCritical, 5),
			second:   row("b", triage.DangerCritical, 1),
		},
		{
			name:     "mixed-rescue",
			strategy: MixedRescue,
			first:    withSeeders(row("a", triage.DangerCritical, 1), 0),
			second:   withSeeders(row("b", triage.DangerCritical, 1), 10),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for seed := range uint64(3) {
				o := options(c.strategy)
				o.Rand = rand.New(rand.NewPCG(seed, 3))
				got := mustSelect(t, []triage.Row{c.second, c.first}, o)
				if !slices.Equal(got, []string{"a", "b"}) {
					t.Errorf("seed %d: selected %v, want [a b]", seed, got)
				}
			}
		})
	}
}

func TestSwarmBonusPrecedence(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
		rows     []triage.Row
		want     []string
	}{
		{
			name:     "anna-formula supply-limited beats a better score",
			strategy: AnnaFormula,
			rows: []triage.Row{
				withScore(withSwarm(row("stable", triage.DangerCritical, 1), "stable"), 1),
				withScore(withSwarm(row("limited", triage.DangerCritical, 1), "supply-limited"), 100),
			},
			want: []string{"limited", "stable"},
		},
		{
			name:     "smallest-first supply-limited beats a smaller size",
			strategy: SmallestFirst,
			rows: []triage.Row{
				row("stable", triage.DangerCritical, 1),
				withSwarm(row("limited", triage.DangerCritical, 5), "supply-limited"),
			},
			want: []string{"limited", "stable"},
		},
		{
			name:     "biggest-impact supply-limited beats danger and size",
			strategy: BiggestImpact,
			rows: []triage.Row{
				row("dead-stable", triage.DangerDead, 5),
				withSwarm(row("crit-limited", triage.DangerCritical, 1), "supply-limited"),
			},
			want: []string{"crit-limited", "dead-stable"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := options(c.strategy)
			o.IncludeDead = true
			if got := mustSelect(t, c.rows, o); !slices.Equal(got, c.want) {
				t.Errorf("selected %v, want %v", got, c.want)
			}
		})
	}
}

func TestUrgency(t *testing.T) {
	r := triage.Row{LiveSeeders: 3, LiveLeechers: 10, SwarmState: "supply-limited", Trend: "rallying"}
	if got, want := Urgency(r), 7.0; got != want {
		t.Errorf("Urgency = %v, want %v", got, want)
	}
}

func TestSelectBudgetNeverExceeded(t *testing.T) {
	dangers := []string{triage.DangerCritical, triage.DangerEndangered, triage.DangerDead, triage.DangerHealthy}
	states := []string{"", "stable", "supply-limited", "fragment", "gone"}
	for seed := range uint64(50) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		var rows []triage.Row
		for i := range 200 {
			r := row(fmt.Sprintf("%04d", i), dangers[rnd.IntN(len(dangers))], 0.1+rnd.Float64()*20)
			r.SwarmState = states[rnd.IntN(len(states))]
			r.AnnaScore = float64(rnd.IntN(10)) - 1
			r.LiveSeeders = rnd.IntN(6)
			r.LiveLeechers = rnd.IntN(20)
			r.IsMetadata = rnd.IntN(10) == 0
			rows = append(rows, r)
		}
		budget := gib(1 + rnd.Float64()*100)
		for _, s := range Strategies() {
			o := Options{Strategy: s, BudgetBytes: budget, IncludeDead: true, IncludeMetadata: true}
			o.Rand = rand.New(rand.NewPCG(seed, 2))
			picked, err := Select(rows, o)
			if err != nil {
				t.Fatalf("seed %d %s: %v", seed, s, err)
			}
			var total int64
			for _, r := range picked {
				total += r.SizeBytes()
			}
			if total > budget {
				t.Errorf("seed %d %s: total %d exceeds budget %d", seed, s, total, budget)
			}
		}
	}
}

func TestSelectNilRandDeterministic(t *testing.T) {
	var rows []triage.Row
	for i := range 50 {
		rows = append(rows, withScore(row(fmt.Sprintf("%02d", i), triage.DangerCritical, float64(i%7)+1), float64(i%5)))
	}
	for _, s := range Strategies() {
		first := mustSelect(t, rows, options(s))
		second := mustSelect(t, rows, options(s))
		if !slices.Equal(first, second) {
			t.Errorf("%s: nil Rand gave different results", s)
		}
	}
}

func TestSelectSameSeedSameResult(t *testing.T) {
	var rows []triage.Row
	for i := range 50 {
		rows = append(rows, row(fmt.Sprintf("%02d", i), triage.DangerCritical, float64(i%7)+1))
	}
	for _, s := range Strategies() {
		o := options(s)
		o.BudgetBytes = gib(20)
		o.Rand = rand.New(rand.NewPCG(7, 7))
		first := mustSelect(t, rows, o)
		o.Rand = rand.New(rand.NewPCG(7, 7))
		second := mustSelect(t, rows, o)
		if !slices.Equal(first, second) {
			t.Errorf("%s: same seed gave different results", s)
		}
	}
}

func withSeeders(r triage.Row, seeders int) triage.Row {
	r.LiveSeeders = seeders
	return r
}

func withScore(r triage.Row, score float64) triage.Row {
	r.AnnaScore = score
	return r
}

func withSwarm(r triage.Row, state string) triage.Row {
	r.SwarmState = state
	return r
}
