package curator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/elboletaire/bookkeeper/internal/config"
	"github.com/elboletaire/bookkeeper/internal/engine"
	"github.com/elboletaire/bookkeeper/internal/engine/enginetest"
	"github.com/elboletaire/bookkeeper/internal/retention"
	"github.com/elboletaire/bookkeeper/internal/selection"
	"github.com/elboletaire/bookkeeper/internal/triage"
)

const gib = int64(1) << 30

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// hash returns a lowercase 40-character btih made of one repeated character.
func hash(c byte) string { return strings.Repeat(string(c), 40) }

func row(c byte, gb float64, danger string) triage.Row {
	h := hash(c)
	return triage.Row{
		BTIH:       h,
		Name:       "row-" + string(c),
		Source:     "aa",
		DataSizeGB: gb,
		Danger:     danger,
		Magnet:     "magnet:?xt=urn:btih:" + h,
	}
}

// feedFunc adapts a function to Feeds so tests control each fetch.
type feedFunc func(ctx context.Context) (*triage.Feed, error)

func (f feedFunc) Fetch(ctx context.Context) (*triage.Feed, error) { return f(ctx) }

// staticFeed returns the rows with a scrape time equal to now, so the feed is fresh.
func staticFeed(now *time.Time, rows ...triage.Row) feedFunc {
	return func(context.Context) (*triage.Feed, error) {
		return &triage.Feed{Rows: rows, ScrapeTime: *now}, nil
	}
}

type harness struct {
	c      *Curator
	fake   *enginetest.Fake
	now    time.Time
	logBuf *bytes.Buffer
}

// newHarness builds a curator with the production defaults and a fixed clock the test can move.
func newHarness(t *testing.T, budget int64, feed func(now *time.Time) Feeds) *harness {
	t.Helper()
	h := &harness{fake: enginetest.New(), now: t0, logBuf: &bytes.Buffer{}}
	h.c = &Curator{
		Cfg: config.Config{
			StorageBudget:   budget,
			Strategy:        selection.MixedRescue,
			IncludeMetadata: true,
			RefreshInterval: 2 * time.Hour,
			DataDir:         t.TempDir(),
			DropSeeders:     10,
			DropAfter:       72 * time.Hour,
			MinHold:         168 * time.Hour,
			StallAfter:      168 * time.Hour,
		},
		Feed:   feed(&h.now),
		Engine: h.fake,
		Now:    func() time.Time { return h.now },
		Log:    slog.New(slog.NewTextHandler(h.logBuf, nil)),
	}
	h.fake.Now = func() time.Time { return h.now }
	return h
}

func readState(t *testing.T, c *Curator) *retention.State {
	t.Helper()
	data, err := os.ReadFile(c.StatePath())
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var st retention.State
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	return &st
}

func TestRunOnceAddsWhatFitsAndSavesState(t *testing.T) {
	// Each 1 GB row is about 1.079e9 bytes, so two fit in 3 GiB and the third does not.
	a, b, cc := row('a', 1, "critical"), row('b', 1, "critical"), row('c', 1, "critical")
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a, b, cc) })

	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sum.Added != 2 || len(h.fake.Added) != 2 {
		t.Fatalf("added = %d (engine %d), want 2", sum.Added, len(h.fake.Added))
	}
	if want := a.SizeBytes() + b.SizeBytes(); sum.UsedBytes != want {
		t.Errorf("UsedBytes = %d, want %d", sum.UsedBytes, want)
	}
	if st := readState(t, h.c); len(st.Torrents) != 2 {
		t.Errorf("state holds %d torrents, want 2", len(st.Torrents))
	}
}

func TestSecondCycleAddsNothing(t *testing.T) {
	a, b := row('a', 1, "critical"), row('b', 1, "critical")
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a, b) })

	if _, err := h.c.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if sum.Added != 0 || sum.Removed != 0 || len(h.fake.Added) != 2 {
		t.Errorf("second cycle changed things: %+v, engine added %d", sum, len(h.fake.Added))
	}
}

func TestHealthyTorrentRemovedWithData(t *testing.T) {
	a := row('a', 1, "critical")
	a.LiveSeeders = 12
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a) })
	h.fake.Torrents[a.BTIH] = engine.Torrent{BTIH: a.BTIH, Name: "alpha", Progress: 1, Complete: true, AddedAt: t0}

	// The first cycle starts the healthy timer; the second is past DropAfter and MinHold.
	if _, err := h.c.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	h.now = t0.Add(169 * time.Hour)
	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	if sum.Removed != 1 || !reflect.DeepEqual(h.fake.Removed, []string{a.BTIH}) {
		t.Fatalf("removed = %+v, engine removed %v; want %s", sum, h.fake.Removed, a.BTIH)
	}
	if !reflect.DeepEqual(h.fake.RemovedWithData, []bool{true}) {
		t.Errorf("RemovedWithData = %v, want [true]", h.fake.RemovedWithData)
	}
	if !strings.Contains(h.logBuf.String(), "name=alpha") {
		t.Errorf("log does not name the removed torrent:\n%s", h.logBuf.String())
	}
	if _, ok := readState(t, h.c).Removed[a.BTIH]; !ok {
		t.Errorf("healthy removal did not start the readd cooldown")
	}
	if len(h.fake.Added) != 0 {
		t.Errorf("cooled-down torrent was re-added: %v", h.fake.Added)
	}
}

func TestFeedOrListErrorMakesNoEngineChanges(t *testing.T) {
	a := row('a', 1, "critical")
	tests := []struct {
		name string
		feed func(now *time.Time) Feeds
		list error
	}{
		{
			name: "feed error",
			feed: func(*time.Time) Feeds {
				return feedFunc(func(context.Context) (*triage.Feed, error) { return nil, errors.New("down") })
			},
		},
		{
			name: "list error",
			feed: func(now *time.Time) Feeds { return staticFeed(now, a) },
			list: errors.New("engine down"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, 3*gib, tt.feed)
			h.fake.Torrents[a.BTIH] = engine.Torrent{BTIH: a.BTIH, Complete: true, AddedAt: t0}
			h.fake.ListErr = tt.list

			if _, err := h.c.RunOnce(context.Background()); err == nil {
				t.Fatal("RunOnce succeeded, want error")
			}
			if len(h.fake.Added) != 0 || len(h.fake.Removed) != 0 {
				t.Errorf("engine changed: added %v, removed %v", h.fake.Added, h.fake.Removed)
			}
		})
	}
}

func TestRejectedAddCoolsDownAndRestContinues(t *testing.T) {
	// Selection picks aa before bb because ties break on btih.
	a, b := row('a', 1, "critical"), row('b', 1, "critical")
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a, b) })
	h.fake.AddErr[a.BTIH] = engine.ErrRejected

	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sum.Added != 1 || !reflect.DeepEqual(h.fake.Added, []string{b.Magnet}) {
		t.Errorf("added %d, engine added %v; want only %s", sum.Added, h.fake.Added, b.Magnet)
	}
	if _, ok := readState(t, h.c).Removed[a.BTIH]; !ok {
		t.Errorf("rejected torrent was not put on cooldown")
	}
}

func TestOtherAddErrorStopsAdds(t *testing.T) {
	a, b := row('a', 1, "critical"), row('b', 1, "critical")
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a, b) })
	h.fake.AddErr[a.BTIH] = errors.New("boom")

	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sum.Added != 0 || len(h.fake.Added) != 0 {
		t.Errorf("added %d (engine %v) after a failed add, want none", sum.Added, h.fake.Added)
	}
	if st := readState(t, h.c); len(st.Removed) != 0 {
		t.Errorf("non-rejection error put torrents on cooldown: %v", st.Removed)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	a, b := row('a', 1, "critical"), row('b', 1, "critical")
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a, b) })
	h.c.Cfg.DryRun = true
	// Held data that alone exceeds the budget, so a live run would remove it.
	h.fake.Torrents[hash('z')] = engine.Torrent{BTIH: hash('z'), SizeBytes: 5 * gib, Complete: true, AddedAt: t0}

	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(h.fake.Added) != 0 || len(h.fake.Removed) != 0 {
		t.Errorf("dry run touched the engine: added %v, removed %v", h.fake.Added, h.fake.Removed)
	}
	if sum.Removed != 1 || sum.Added != 2 || sum.UsedBytes != a.SizeBytes()+b.SizeBytes() {
		t.Errorf("dry run summary = %+v, want 2 would-add within budget", sum)
	}
	if _, err := os.Stat(h.c.StatePath()); !os.IsNotExist(err) {
		t.Errorf("dry run wrote state: %v", err)
	}
}

func TestFailedRemoveKeepsEntryAndCountsData(t *testing.T) {
	z := hash('z')
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now) })
	h.fake.Torrents[z] = engine.Torrent{BTIH: z, SizeBytes: 5 * gib, Complete: true, AddedAt: t0}
	h.fake.RemoveErr[z] = errors.New("busy")

	// The seeded hysteresis timer must survive the failed drop so it is retried next cycle.
	healthy := t0.Add(-10 * time.Hour)
	seed := retention.NewState()
	seed.Torrents[z] = &retention.Entry{AddedAt: t0, SizeBytes: 5 * gib, HealthySince: &healthy, ProgressAt: t0}
	data, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.c.Cfg.StateDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.c.StatePath(), data, 0o644); err != nil {
		t.Fatal(err)
	}

	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// The torrent still occupies its 5 GiB, so nothing may be added on top of it.
	if sum.Removed != 0 || sum.UsedBytes != 5*gib || len(h.fake.Added) != 0 {
		t.Errorf("summary = %+v, added %v; want nothing removed, 5 GiB used, nothing added", sum, h.fake.Added)
	}
	st := readState(t, h.c)
	e, ok := st.Torrents[z]
	if !ok || e.HealthySince == nil || !e.HealthySince.Equal(healthy) {
		t.Errorf("entry after failed remove = %+v, want HealthySince %v kept", e, healthy)
	}
	if _, ok := st.Removed[z]; ok {
		t.Errorf("failed remove put the torrent on cooldown")
	}
}

func TestLoweringBudgetRemovesOverBudget(t *testing.T) {
	a, b := row('a', 1, "critical"), row('b', 1, "critical")
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a, b) })
	if _, err := h.c.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}

	// Both held torrents are incomplete with equal progress, so the lower btih goes first.
	h.c.Cfg.StorageBudget = 3 * gib / 2
	sum, err := h.c.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if !reflect.DeepEqual(h.fake.Removed, []string{a.BTIH}) {
		t.Fatalf("removed %v, want only %s", h.fake.Removed, a.BTIH)
	}
	if sum.Removed != 1 || sum.UsedBytes > h.c.Cfg.StorageBudget {
		t.Errorf("summary = %+v, budget %d", sum, h.c.Cfg.StorageBudget)
	}
	if _, ok := readState(t, h.c).Removed[a.BTIH]; ok {
		t.Errorf("over-budget removal put the torrent on cooldown")
	}
}

func TestCorruptStateIsRecovered(t *testing.T) {
	a := row('a', 1, "critical")
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds { return staticFeed(now, a) })
	if err := os.MkdirAll(h.c.Cfg.StateDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.c.StatePath(), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := h.c.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if _, ok := readState(t, h.c).Torrents[a.BTIH]; !ok {
		t.Errorf("state after recovery does not hold the added torrent")
	}
}

func TestSizeFiltersReachSelection(t *testing.T) {
	small := row('a', 0.5, "critical") // about 5.4e8 bytes
	big := row('b', 1, "critical")     // about 1.08e9 bytes
	tests := []struct {
		name     string
		min, max int64
		want     triage.Row
	}{
		{name: "min size", min: 1e9, want: big},
		{name: "max size", max: 1e9, want: small},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, 10*gib, func(now *time.Time) Feeds { return staticFeed(now, small, big) })
			h.c.Cfg.MinSize = tt.min
			h.c.Cfg.MaxSize = tt.max

			if _, err := h.c.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if !reflect.DeepEqual(h.fake.Added, []string{tt.want.Magnet}) {
				t.Errorf("added %v, want only %s", h.fake.Added, tt.want.Magnet)
			}
		})
	}
}

func TestBudgetNeverExceeded(t *testing.T) {
	dangers := []string{triage.DangerDead, triage.DangerCritical, triage.DangerEndangered, triage.DangerHealthy}
	for _, strategy := range selection.Strategies() {
		t.Run(strategy, func(t *testing.T) {
			gen := rand.New(rand.NewPCG(7, 9))
			var rows []triage.Row
			for i := range 60 {
				btih := fmt.Sprintf("%040x", i+1)
				rows = append(rows, triage.Row{
					BTIH:       btih,
					Name:       "row-" + btih[38:],
					Source:     "aa",
					DataSizeGB: 0.1 + gen.Float64()*4,
					Danger:     dangers[gen.IntN(len(dangers))],
					Magnet:     "magnet:?xt=urn:btih:" + btih,
				})
			}
			budget := int64(1+gen.IntN(20)) * gib / 2
			h := newHarness(t, budget, func(now *time.Time) Feeds { return staticFeed(now, rows...) })
			h.c.Cfg.Strategy = strategy
			h.c.Cfg.IncludeDead = true
			h.c.Rand = rand.New(rand.NewPCG(1, 2))

			sum, err := h.c.RunOnce(context.Background())
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			sizes := make(map[string]int64, len(rows))
			for _, r := range rows {
				sizes[r.Magnet] = r.SizeBytes()
			}
			var total int64
			for _, m := range h.fake.Added {
				total += sizes[m]
			}
			if total > budget || sum.UsedBytes > budget {
				t.Errorf("held %d bytes (summary %d), budget %d", total, sum.UsedBytes, budget)
			}
		})
	}
}

func TestRunReturnsOnCancel(t *testing.T) {
	a := row('a', 1, "critical")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newHarness(t, 3*gib, func(now *time.Time) Feeds {
		return feedFunc(func(context.Context) (*triage.Feed, error) {
			// Cancelling inside the first fetch makes Run return without waiting for RefreshInterval.
			cancel()
			return &triage.Feed{Rows: []triage.Row{a}, ScrapeTime: *now}, nil
		})
	})

	if err := h.c.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
}
