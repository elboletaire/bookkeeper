// Package curator runs the refresh cycle: it evaluates held torrents against
// the feed, drops what no longer belongs, and fills the budget with new picks.
package curator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/elboletaire/bookkeeper/internal/config"
	"github.com/elboletaire/bookkeeper/internal/engine"
	"github.com/elboletaire/bookkeeper/internal/fsutil"
	"github.com/elboletaire/bookkeeper/internal/retention"
	"github.com/elboletaire/bookkeeper/internal/selection"
	"github.com/elboletaire/bookkeeper/internal/triage"
)

type Feeds interface {
	Fetch(ctx context.Context) (*triage.Feed, error)
}

type Curator struct {
	Cfg    config.Config
	Feed   Feeds
	Engine engine.Engine
	Now    func() time.Time // nil -> time.Now
	Rand   *rand.Rand       // nil = no jitter
	Log    *slog.Logger     // nil -> slog.Default()
}

type Summary struct {
	Added, Removed         int
	UsedBytes, BudgetBytes int64
	FeedFromCache          bool
}

func (c *Curator) StatePath() string {
	return filepath.Join(c.Cfg.StateDir(), "state.json")
}

// RunOnce runs one refresh cycle. A feed or engine listing failure aborts the
// cycle before any engine change, so a broken upstream never empties the swarm.
func (c *Curator) RunOnce(ctx context.Context) (Summary, error) {
	log := c.logger()
	now := c.now()

	st, err := c.loadState()
	if err != nil {
		return Summary{}, err
	}

	feed, err := c.Feed.Fetch(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("fetch feed: %w", err)
	}
	if feed.FetchErr != nil {
		log.Warn("feed fetch failed, using cached feed", "err", feed.FetchErr)
	}
	feedAge := time.Duration(0)
	feedFresh := !feed.ScrapeTime.IsZero() && now.Sub(feed.ScrapeTime) <= config.MaxFeedAge
	if !feed.ScrapeTime.IsZero() {
		feedAge = now.Sub(feed.ScrapeTime).Round(time.Minute)
	}
	rows := feed.ByHash()

	held, err := c.Engine.List(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("list engine torrents: %w", err)
	}
	names := make(map[string]string, len(held))
	for _, t := range held {
		names[t.BTIH] = t.Name
	}

	res := retention.Evaluate(held, rows, st, retention.Policy{
		BudgetBytes:   c.Cfg.StorageBudget,
		DropSeeders:   c.Cfg.DropSeeders,
		DropAfter:     c.Cfg.DropAfter,
		MinHold:       c.Cfg.MinHold,
		StallAfter:    c.Cfg.StallAfter,
		ReaddCooldown: config.ReaddCooldown,
	}, feedFresh, now)

	sum := Summary{BudgetBytes: c.Cfg.StorageBudget, FeedFromCache: feed.FromCache}
	used := res.UsedBytes
	for _, rm := range res.Removals {
		if c.Cfg.DryRun {
			log.Info("would remove", "btih", rm.Hash, "name", names[rm.Hash], "reason", rm.Reason)
			sum.Removed++
			continue
		}
		if err := c.Engine.Remove(ctx, rm.Hash, true); err != nil {
			// The data is still on disk, so it keeps counting against the budget.
			used += heldSize(held, rows, rm.Hash)
			log.Error("remove failed", "btih", rm.Hash, "name", names[rm.Hash], "err", err)
			continue
		}
		sum.Removed++
		log.Info("removed", "btih", rm.Hash, "name", names[rm.Hash], "reason", rm.Reason)
	}

	picks, err := selection.Select(feed.Rows, selection.Options{
		Strategy:        c.Cfg.Strategy,
		BudgetBytes:     c.Cfg.StorageBudget - res.UsedBytes,
		IncludeDead:     c.Cfg.IncludeDead,
		IncludeMetadata: c.Cfg.IncludeMetadata,
		Sources:         c.Cfg.Sources,
		MinSizeBytes:    c.Cfg.MinSize,
		MaxSizeBytes:    c.Cfg.MaxSize,
		Exclude:         res.Exclude,
		Rand:            c.Rand,
	})
	if err != nil {
		return Summary{}, fmt.Errorf("select torrents: %w", err)
	}

	for _, r := range picks {
		// Second guard: selection budgets against the pre-removal estimate, this one uses the running total.
		if used+r.SizeBytes() > c.Cfg.StorageBudget {
			continue
		}
		if c.Cfg.DryRun {
			log.Info("would add", "btih", r.BTIH, "name", r.Name, "size", r.SizeBytes(), "danger", r.Danger)
			used += r.SizeBytes()
			sum.Added++
			continue
		}
		err := c.Engine.Add(ctx, r.Magnet)
		if errors.Is(err, engine.ErrRejected) {
			log.Warn("engine rejected torrent, cooling down", "btih", r.BTIH, "name", r.Name, "err", err)
			st.Removed[r.BTIH] = now
			continue
		}
		if err != nil {
			// Other failures usually mean the engine is unhealthy, so the rest of the cycle waits.
			log.Error("add failed, stopping adds", "btih", r.BTIH, "name", r.Name, "err", err)
			break
		}
		st.Torrents[r.BTIH] = &retention.Entry{AddedAt: now, SizeBytes: r.SizeBytes(), ProgressAt: now}
		used += r.SizeBytes()
		sum.Added++
		log.Info("added", "btih", r.BTIH, "name", r.Name, "size", r.SizeBytes(), "danger", r.Danger)
	}
	sum.UsedBytes = used

	log.Info("cycle done",
		"strategy", c.Cfg.Strategy,
		"added", sum.Added,
		"removed", sum.Removed,
		"used", fmt.Sprintf("%.2f GiB", float64(used)/(1<<30)),
		"budget", fmt.Sprintf("%.2f GiB", float64(c.Cfg.StorageBudget)/(1<<30)),
		"feed_fresh", feedFresh,
		"feed_age", feedAge,
	)

	if c.Cfg.DryRun {
		return sum, nil
	}
	return sum, c.saveState(st)
}

// Run refreshes immediately, then every RefreshInterval, until ctx is done.
func (c *Curator) Run(ctx context.Context) error {
	for {
		if _, err := c.RunOnce(ctx); err != nil {
			c.logger().Error("refresh cycle failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.Cfg.RefreshInterval):
		}
	}
}

// loadState treats a corrupt state file as empty: the worst case is a
// re-evaluation, while a missing or unreadable file must not be overwritten silently.
func (c *Curator) loadState() (*retention.State, error) {
	data, err := os.ReadFile(c.StatePath())
	if errors.Is(err, fs.ErrNotExist) {
		return retention.NewState(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	st := retention.NewState()
	if err := json.Unmarshal(data, st); err != nil {
		c.logger().Warn("state file is corrupt, starting empty", "path", c.StatePath(), "err", err)
		return retention.NewState(), nil
	}
	return st, nil
}

func (c *Curator) saveState(st *retention.State) error {
	if err := os.MkdirAll(c.Cfg.StateDir(), 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if err := fsutil.WriteFileAtomic(c.StatePath(), data, 0o644); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	return nil
}

// heldSize is the space a held torrent occupies, falling back to the feed estimate while metadata is unknown.
func heldSize(held []engine.Torrent, rows map[string]triage.Row, btih string) int64 {
	for _, t := range held {
		if t.BTIH == btih && t.SizeBytes > 0 {
			return t.SizeBytes
		}
	}
	return rows[btih].SizeBytes()
}

func (c *Curator) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Curator) logger() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}
