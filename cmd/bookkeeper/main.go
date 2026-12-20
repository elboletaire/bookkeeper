// Command bookkeeper keeps a storage budget filled with the torrents that
// need seeding most, and runs a healthcheck for container orchestrators.
package main

import (
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/elboletaire/bookkeeper/internal/app"
	"github.com/elboletaire/bookkeeper/internal/config"
	"github.com/elboletaire/bookkeeper/internal/curator"
	"github.com/elboletaire/bookkeeper/internal/engine"
	"github.com/elboletaire/bookkeeper/internal/engine/embedded"
	"github.com/elboletaire/bookkeeper/internal/engine/qbittorrent"
	"github.com/elboletaire/bookkeeper/internal/fsutil"
	"github.com/elboletaire/bookkeeper/internal/triage"
)

const (
	heartbeatFile  = "heartbeat"
	heartbeatEvery = 30 * time.Second
	heartbeatMax   = 3 * time.Minute // healthcheck fails once the heartbeat is older than this
	heartbeatList  = 15 * time.Second
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		default:
			fmt.Fprintf(os.Stderr, "usage: %s [healthcheck]\n", app.Name)
			os.Exit(2)
		}
	}
	os.Exit(run())
}

func run() int {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", app.Name, err)
		return 2
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)
	logConfig(logger, cfg)

	if err := os.MkdirAll(cfg.StateDir(), 0o755); err != nil {
		logger.Error("create state dir", "err", err)
		return 1
	}
	if cfg.Engine == config.EngineEmbedded {
		for _, dir := range []string{cfg.TorrentsDir(), cfg.EngineDir()} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				logger.Error("create engine dir", "dir", dir, "err", err)
				return 1
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	eng, err := newEngine(ctx, cfg, logger)
	if err != nil {
		logger.Error("start engine", "engine", cfg.Engine, "err", err)
		return 1
	}

	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		heartbeat(ctx, eng, filepath.Join(cfg.StateDir(), heartbeatFile), logger)
	}()

	rnd, err := newRand()
	if err != nil {
		logger.Error("seed jitter", "err", err)
		stop()
		<-heartbeatDone
		closeEngine(logger, eng)
		return 1
	}

	c := &curator.Curator{
		Cfg:    cfg,
		Feed:   &triage.Fetcher{URL: cfg.DataURL, CacheDir: cfg.StateDir()},
		Engine: eng,
		Rand:   rnd,
		Log:    logger,
	}
	logger.Info("started", "app", app.Name, "engine", cfg.Engine)
	if err := c.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("curator stopped", "err", err)
	}
	// A second signal during shutdown should kill the process, not wait for the engine to close.
	stop()

	// The heartbeat lists the engine, so it must stop before the engine closes.
	<-heartbeatDone
	closeEngine(logger, eng)
	logger.Info("stopped", "app", app.Name)
	return 0
}

// newEngine builds the backend named by cfg.Engine.
func newEngine(ctx context.Context, cfg config.Config, logger *slog.Logger) (engine.Engine, error) {
	switch cfg.Engine {
	case config.EngineEmbedded:
		eng, err := embedded.New(embedded.Options{
			DataDir:    cfg.TorrentsDir(),
			StateDir:   cfg.EngineDir(),
			ListenPort: cfg.ListenPort,
			Logger:     logger,
		})
		if err != nil {
			return nil, err
		}
		return eng, nil
	case config.EngineQBittorrent:
		eng, err := qbittorrent.New(ctx, qbittorrent.Options{
			URL:      cfg.QBitURL,
			Username: cfg.QBitUser,
			Password: cfg.QBitPass,
			SavePath: cfg.QBitSavePath,
		})
		if err != nil {
			return nil, err
		}
		return eng, nil
	default:
		return nil, fmt.Errorf("unknown engine %q", cfg.Engine)
	}
}

// heartbeat writes path after each successful engine listing, so the healthcheck sees a stalled engine.
func heartbeat(ctx context.Context, eng engine.Engine, path string, logger *slog.Logger) {
	ticker := time.NewTicker(heartbeatEvery)
	defer ticker.Stop()
	for {
		beat(ctx, eng, path, logger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func beat(ctx context.Context, eng engine.Engine, path string, logger *slog.Logger) {
	listCtx, cancel := context.WithTimeout(ctx, heartbeatList)
	defer cancel()
	if _, err := eng.List(listCtx); err != nil {
		if ctx.Err() == nil {
			logger.Warn("heartbeat: engine list failed", "err", err)
		}
		return
	}
	stamp := time.Now().UTC().Format(time.RFC3339) + "\n"
	if err := fsutil.WriteFileAtomic(path, []byte(stamp), 0o644); err != nil {
		logger.Warn("heartbeat: write failed", "err", err)
	}
}

// heartbeatFresh reports an error when path is missing or was last written more than maxAge before now.
func heartbeatFresh(path string, maxAge time.Duration, now time.Time) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("heartbeat: %w", err)
	}
	if age := now.Sub(info.ModTime()); age >= maxAge {
		return fmt.Errorf("heartbeat is %s old, want under %s", age.Round(time.Second), maxAge)
	}
	return nil
}

// healthcheck reads only DATA_DIR, since it runs without the rest of the configuration.
func healthcheck() int {
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "/data"
	}
	path := filepath.Join(config.Config{DataDir: dataDir}.StateDir(), heartbeatFile)
	if err := heartbeatFresh(path, heartbeatMax, time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		return 1
	}
	return 0
}

// newRand seeds a PCG from crypto/rand, so each run draws a different jitter sequence.
func newRand() (*rand.Rand, error) {
	var seed [16]byte
	if _, err := crand.Read(seed[:]); err != nil {
		return nil, fmt.Errorf("read seed: %w", err)
	}
	return rand.New(rand.NewPCG(binary.LittleEndian.Uint64(seed[:8]), binary.LittleEndian.Uint64(seed[8:]))), nil
}

func closeEngine(logger *slog.Logger, eng engine.Engine) {
	if err := eng.Close(); err != nil {
		logger.Error("close engine", "err", err)
	}
}

// logConfig logs the effective settings; QBIT_PASS is left out on purpose.
func logConfig(logger *slog.Logger, cfg config.Config) {
	logger.Info("effective config",
		"storage_budget", cfg.StorageBudget,
		"engine", cfg.Engine,
		"strategy", cfg.Strategy,
		"include_dead", cfg.IncludeDead,
		"include_metadata", cfg.IncludeMetadata,
		"sources", cfg.Sources,
		"min_size", cfg.MinSize,
		"max_size", cfg.MaxSize,
		"refresh_interval", cfg.RefreshInterval,
		"data_url", cfg.DataURL,
		"data_dir", cfg.DataDir,
		"listen_port", cfg.ListenPort,
		"qbit_url", cfg.QBitURL,
		"qbit_user", cfg.QBitUser,
		"qbit_save_path", cfg.QBitSavePath,
		"drop_seeders", cfg.DropSeeders,
		"drop_after", cfg.DropAfter,
		"min_hold", cfg.MinHold,
		"stall_after", cfg.StallAfter,
		"dry_run", cfg.DryRun,
	)
}
