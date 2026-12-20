// Package selection picks which torrents to seed within a space budget,
// using the five strategies of ATor's seed picker.
package selection

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"

	"github.com/elboletaire/bookkeeper/internal/triage"
)

const (
	MixedRescue   = "mixed-rescue"
	DangerFirst   = "danger-first"
	AnnaFormula   = "anna-formula"
	SmallestFirst = "smallest-first"
	BiggestImpact = "biggest-impact"
)

// Strategies lists every strategy name, in menu order.
func Strategies() []string {
	return []string{MixedRescue, DangerFirst, AnnaFormula, SmallestFirst, BiggestImpact}
}

func ValidStrategy(s string) bool {
	return slices.Contains(Strategies(), s)
}

type Options struct {
	Strategy        string
	BudgetBytes     int64 // space still free; <=0 selects nothing
	IncludeDead     bool
	IncludeMetadata bool
	Sources         []string        // allowlist on Row.Source; empty = all
	MinSizeBytes    int64           // 0 = no limit
	MaxSizeBytes    int64           // 0 = no limit
	Exclude         map[string]bool // lowercase btih to skip (held, or in cooldown)
	Rand            *rand.Rand      // nil = no jitter (deterministic)
}

// Select returns the rows to seed, in the order the strategy picks them. The
// total SizeBytes of the result never exceeds o.BudgetBytes.
func Select(rows []triage.Row, o Options) ([]triage.Row, error) {
	if !ValidStrategy(o.Strategy) {
		return nil, fmt.Errorf("selection: unknown strategy %q", o.Strategy)
	}

	var candidates []triage.Row
	for _, r := range rows {
		if eligible(r, o) {
			candidates = append(candidates, r)
		}
	}
	if o.BudgetBytes <= 0 || len(candidates) == 0 {
		return nil, nil
	}

	if o.Strategy == MixedRescue {
		return mixedRescue(candidates, o), nil
	}

	items := newItems(candidates, o, jitterWidth(o.Strategy))
	switch o.Strategy {
	case DangerFirst:
		slices.SortFunc(items, compareDangerFirst)
	case AnnaFormula:
		slices.SortFunc(items, compareAnnaFormula)
	case SmallestFirst:
		slices.SortFunc(items, compareSmallestFirst)
	case BiggestImpact:
		slices.SortFunc(items, compareBiggestImpact)
	}
	return greedy(items, o.BudgetBytes), nil
}

// Urgency ranks rows by how much they need seeders; lower is more urgent.
func Urgency(r triage.Row) float64 {
	return float64(r.LiveSeeders) + 0.3*float64(r.LiveLeechers) + swarmBonus(r.SwarmState) + trendBonus(r.Trend)
}

// eligible reports whether a row may be picked at all. Healthy and unknown
// rows are never picked, whatever the strategy.
func eligible(r triage.Row, o Options) bool {
	if r.Magnet == "" || r.Obsolete {
		return false
	}
	size := r.SizeBytes()
	if size <= 0 {
		return false
	}
	switch r.Danger {
	case triage.DangerCritical, triage.DangerEndangered:
	case triage.DangerDead:
		if !o.IncludeDead {
			return false
		}
	default:
		return false
	}
	if o.Exclude[r.BTIH] {
		return false
	}
	if len(o.Sources) > 0 && !slices.Contains(o.Sources, r.Source) {
		return false
	}
	if r.IsMetadata && !o.IncludeMetadata {
		return false
	}
	if o.MinSizeBytes > 0 && size < o.MinSizeBytes {
		return false
	}
	if o.MaxSizeBytes > 0 && size > o.MaxSizeBytes {
		return false
	}
	return true
}

// item carries a row with the jitter drawn for it, so the jitter is fixed
// for the whole sort instead of being redrawn on every comparison.
type item struct {
	row    triage.Row
	size   int64
	jitter float64
}

func newItems(rows []triage.Row, o Options, width float64) []item {
	items := make([]item, len(rows))
	for i, r := range rows {
		items[i] = item{row: r, size: r.SizeBytes(), jitter: jitter(o.Rand, width)}
	}
	return items
}

// jitter is uniform in [-width, width), or 0 without a random source.
func jitter(rnd *rand.Rand, width float64) float64 {
	if rnd == nil {
		return 0
	}
	return (rnd.Float64()*2 - 1) * width
}

func jitterWidth(strategy string) float64 {
	switch strategy {
	case SmallestFirst:
		return 0.75
	default:
		return 1.5
	}
}

// greedy takes each item that still fits the remaining budget, skipping the
// ones that don't and continuing with the rest.
func greedy(items []item, budget int64) []triage.Row {
	var picked []triage.Row
	var used int64
	for _, it := range items {
		if used+it.size > budget {
			continue
		}
		picked = append(picked, it.row)
		used += it.size
	}
	return picked
}

// mixedRescue round-robins the danger buckets, taking one fitting row per
// bucket per round. A row skipped for size is not revisited.
func mixedRescue(candidates []triage.Row, o Options) []triage.Row {
	order := []string{triage.DangerCritical, triage.DangerEndangered, triage.DangerDead}
	buckets := make([][]item, len(order))
	for i, danger := range order {
		var rows []triage.Row
		for _, r := range candidates {
			if r.Danger == danger {
				rows = append(rows, r)
			}
		}
		buckets[i] = newItems(rows, o, 1.5)
		slices.SortFunc(buckets[i], compareUrgency)
	}

	var picked []triage.Row
	var used int64
	next := make([]int, len(order))
	for {
		progressed := false
		for i, bucket := range buckets {
			for next[i] < len(bucket) {
				it := bucket[next[i]]
				next[i]++
				if used+it.size <= o.BudgetBytes {
					picked = append(picked, it.row)
					used += it.size
					progressed = true
					break
				}
			}
		}
		if !progressed {
			return picked
		}
	}
}

func compareDangerFirst(a, b item) int {
	return cmp.Or(
		cmp.Compare(dangerRank(a.row.Danger), dangerRank(b.row.Danger)),
		compareUrgency(a, b),
	)
}

func compareAnnaFormula(a, b item) int {
	return cmp.Or(
		cmp.Compare(swarmBonus(a.row.SwarmState), swarmBonus(b.row.SwarmState)),
		cmp.Compare(annaScore(a.row)+a.jitter, annaScore(b.row)+b.jitter),
		cmp.Compare(a.row.BTIH, b.row.BTIH),
	)
}

func compareSmallestFirst(a, b item) int {
	return cmp.Or(
		cmp.Compare(swarmBonus(a.row.SwarmState), swarmBonus(b.row.SwarmState)),
		cmp.Compare(a.row.DataSizeGB+a.jitter, b.row.DataSizeGB+b.jitter),
		cmp.Compare(a.row.BTIH, b.row.BTIH),
	)
}

func compareBiggestImpact(a, b item) int {
	return cmp.Or(
		cmp.Compare(swarmBonus(a.row.SwarmState), swarmBonus(b.row.SwarmState)),
		cmp.Compare(dangerRank(a.row.Danger), dangerRank(b.row.Danger)),
		cmp.Compare(-a.row.DataSizeGB+a.jitter, -b.row.DataSizeGB+b.jitter),
		cmp.Compare(a.row.BTIH, b.row.BTIH),
	)
}

func compareUrgency(a, b item) int {
	return cmp.Or(
		cmp.Compare(Urgency(a.row)+a.jitter, Urgency(b.row)+b.jitter),
		cmp.Compare(a.row.BTIH, b.row.BTIH),
	)
}

// dangerRank puts dead torrents first, then critical, then endangered.
func dangerRank(danger string) int {
	switch danger {
	case triage.DangerDead:
		return 0
	case triage.DangerCritical:
		return 1
	case triage.DangerEndangered:
		return 2
	default:
		return 3
	}
}

// annaScore sorts rows with no score (-1) last.
func annaScore(r triage.Row) float64 {
	if r.AnnaScore >= 0 {
		return r.AnnaScore
	}
	return 1e9
}

func swarmBonus(state string) float64 {
	switch state {
	case "supply-limited":
		return -2
	case "fragment":
		return 5
	case "gone":
		return 10
	default:
		return 0
	}
}

func trendBonus(trend string) float64 {
	switch trend {
	case "hemorrhaging":
		return -3
	case "bleeding":
		return -1
	case "recovering":
		return 1
	case "rallying":
		return 3
	default:
		return 0
	}
}
