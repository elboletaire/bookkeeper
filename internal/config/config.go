// Package config reads the tool's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elboletaire/bookkeeper/internal/app"
)

const (
	EngineEmbedded    = "embedded"
	EngineQBittorrent = "qbittorrent"
)

// ReaddCooldown keeps torrents dropped as obsolete, healthy or stalled, or rejected by the engine, out of selection; over-budget drops are not held back.
const ReaddCooldown = 336 * time.Hour

// MaxFeedAge bounds how old a feed's scrape may be before its seeder counts stop driving healthy drops; older or undated feeds still drive picks and other removals.
const MaxFeedAge = 24 * time.Hour

const (
	defaultDataURL     = "https://raw.githubusercontent.com/Project-ELYX/ATor/data/swarm_triage.json"
	minStorageBudget   = 100 * 1000 * 1000
	minRefreshInterval = 5 * time.Minute
	minDropSeeders     = 7
)

// strategies is kept local so config does not depend on the selection package.
var strategies = []string{"mixed-rescue", "danger-first", "anna-formula", "smallest-first", "biggest-impact"}

type Config struct {
	StorageBudget   int64         // STORAGE_BUDGET, required, >= 100 MB
	Engine          string        // ENGINE, default "embedded"
	Strategy        string        // STRATEGY, default "mixed-rescue"; one of mixed-rescue, danger-first, anna-formula, smallest-first, biggest-impact
	IncludeDead     bool          // INCLUDE_DEAD, default false
	IncludeMetadata bool          // INCLUDE_METADATA, default true
	Sources         []string      // SOURCES, comma list of feed `source` values, trimmed; empty = all
	MinSize         int64         // MIN_SIZE per torrent, 0 = no limit
	MaxSize         int64         // MAX_SIZE per torrent, 0 = no limit; must be >= MinSize when both set
	RefreshInterval time.Duration // REFRESH_INTERVAL, default 2h, minimum 5m
	DataURL         string        // DATA_URL, default ATor URL above; http(s) only
	DataDir         string        // DATA_DIR, default "/data"
	ListenPort      int           // LISTEN_PORT, default 6881, 1..65535 (embedded only)
	QBitURL         string        // QBIT_URL, required when Engine == qbittorrent; http(s)
	QBitUser        string        // QBIT_USER, default "admin"
	QBitPass        string        // QBIT_PASS, default ""
	QBitSavePath    string        // QBIT_SAVE_PATH, default "" (qBittorrent's own default)
	DropSeeders     int           // DROP_SEEDERS, default 10, minimum 7
	DropAfter       time.Duration // DROP_AFTER, default 72h
	MinHold         time.Duration // MIN_HOLD, default 168h
	StallAfter      time.Duration // STALL_AFTER, default 168h
	DryRun          bool          // DRY_RUN, default false
}

// Load builds the Config from getenv, which is os.Getenv in production.
// Empty variables count as unset, so defaults apply.
func Load(getenv func(string) string) (Config, error) {
	env := func(key string) string { return strings.TrimSpace(getenv(key)) }
	setString := func(dst *string, key string) {
		if v := env(key); v != "" {
			*dst = v
		}
	}

	c := Config{
		Engine:          EngineEmbedded,
		Strategy:        "mixed-rescue",
		IncludeMetadata: true,
		RefreshInterval: 2 * time.Hour,
		DataURL:         defaultDataURL,
		DataDir:         "/data",
		ListenPort:      6881,
		QBitUser:        "admin",
		DropSeeders:     10,
		DropAfter:       72 * time.Hour,
		MinHold:         168 * time.Hour,
		StallAfter:      168 * time.Hour,
	}

	budget := env("STORAGE_BUDGET")
	if budget == "" {
		return Config{}, errors.New("STORAGE_BUDGET is required")
	}
	size, err := ParseSize(budget)
	if err != nil {
		return Config{}, fmt.Errorf("STORAGE_BUDGET: %w", err)
	}
	if size < minStorageBudget {
		return Config{}, errors.New("STORAGE_BUDGET: must be at least 100MB")
	}
	c.StorageBudget = size

	setString(&c.Engine, "ENGINE")
	setString(&c.Strategy, "STRATEGY")
	setString(&c.DataURL, "DATA_URL")
	setString(&c.DataDir, "DATA_DIR")
	setString(&c.QBitURL, "QBIT_URL")
	setString(&c.QBitUser, "QBIT_USER")
	setString(&c.QBitSavePath, "QBIT_SAVE_PATH")
	// Spaces can be part of a password, so QBIT_PASS is not trimmed.
	c.QBitPass = getenv("QBIT_PASS")
	if v := env("SOURCES"); v != "" {
		c.Sources = splitList(v)
	}

	err = errors.Join(
		parseInto(&c.IncludeDead, "INCLUDE_DEAD", env("INCLUDE_DEAD"), strconv.ParseBool),
		parseInto(&c.IncludeMetadata, "INCLUDE_METADATA", env("INCLUDE_METADATA"), strconv.ParseBool),
		parseInto(&c.DryRun, "DRY_RUN", env("DRY_RUN"), strconv.ParseBool),
		parseInto(&c.MinSize, "MIN_SIZE", env("MIN_SIZE"), optionalSize),
		parseInto(&c.MaxSize, "MAX_SIZE", env("MAX_SIZE"), optionalSize),
		parseInto(&c.RefreshInterval, "REFRESH_INTERVAL", env("REFRESH_INTERVAL"), time.ParseDuration),
		parseInto(&c.ListenPort, "LISTEN_PORT", env("LISTEN_PORT"), strconv.Atoi),
		parseInto(&c.DropSeeders, "DROP_SEEDERS", env("DROP_SEEDERS"), strconv.Atoi),
		parseInto(&c.DropAfter, "DROP_AFTER", env("DROP_AFTER"), time.ParseDuration),
		parseInto(&c.MinHold, "MIN_HOLD", env("MIN_HOLD"), time.ParseDuration),
		parseInto(&c.StallAfter, "STALL_AFTER", env("STALL_AFTER"), time.ParseDuration),
	)
	if err != nil {
		return Config{}, err
	}

	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func (c Config) validate() error {
	if !slices.Contains([]string{EngineEmbedded, EngineQBittorrent}, c.Engine) {
		return fmt.Errorf("ENGINE: unknown engine %q", c.Engine)
	}
	if c.Engine == EngineQBittorrent && c.QBitURL == "" {
		return errors.New("QBIT_URL is required when ENGINE=qbittorrent")
	}
	if !slices.Contains(strategies, c.Strategy) {
		return fmt.Errorf("STRATEGY: unknown strategy %q", c.Strategy)
	}
	if c.RefreshInterval < minRefreshInterval {
		return errors.New("REFRESH_INTERVAL: must be at least 5m")
	}
	if c.DropSeeders < minDropSeeders {
		return errors.New("DROP_SEEDERS: must be at least 7")
	}
	if c.ListenPort < 1 || c.ListenPort > 65535 {
		return errors.New("LISTEN_PORT: must be between 1 and 65535")
	}
	for _, d := range []struct {
		key string
		v   time.Duration
	}{{"DROP_AFTER", c.DropAfter}, {"MIN_HOLD", c.MinHold}, {"STALL_AFTER", c.StallAfter}} {
		if d.v < 0 {
			return fmt.Errorf("%s: must not be negative", d.key)
		}
	}
	// Torrents still fetching metadata must not be dropped as stalled before a refresh can see them.
	if c.StallAfter <= 0 || c.StallAfter < c.RefreshInterval {
		return errors.New("STALL_AFTER: must be positive and at least REFRESH_INTERVAL")
	}
	if c.MinSize > 0 && c.MaxSize > 0 && c.MaxSize < c.MinSize {
		return errors.New("MAX_SIZE: must be at least MIN_SIZE")
	}
	if err := checkHTTPURL("DATA_URL", c.DataURL); err != nil {
		return err
	}
	if c.QBitURL != "" {
		if err := checkHTTPURL("QBIT_URL", c.QBitURL); err != nil {
			return err
		}
	}
	return nil
}

func checkHTTPURL(key, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s: must be an http or https URL", key)
	}
	return nil
}

// parseInto sets *dst from v, leaving it untouched when v is empty.
func parseInto[T any](dst *T, key, v string, parse func(string) (T, error)) error {
	if v == "" {
		return nil
	}
	n, err := parse(v)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	*dst = n
	return nil
}

// optionalSize lets zero through, since MIN_SIZE and MAX_SIZE treat it as no limit.
func optionalSize(s string) (int64, error) {
	return parseSize(s)
}

func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

var sizeRe = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([a-z]*)$`)

// sizeUnits maps lowercased units to bytes; a bare number means GB.
var sizeUnits = map[string]float64{
	"":    1e9,
	"b":   1,
	"kb":  1e3,
	"mb":  1e6,
	"gb":  1e9,
	"tb":  1e12,
	"kib": 1 << 10,
	"mib": 1 << 20,
	"gib": 1 << 30,
	"tib": 1 << 40,
}

// ParseSize parses a human size such as "500GB", "1.5 TiB" or "500" (GB).
func ParseSize(s string) (int64, error) {
	n, err := parseSize(s)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, fmt.Errorf("size %q must be positive", s)
	}
	return n, nil
}

// parseSize returns 0 for any zero value; ParseSize is the one that rejects it.
func parseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	mult, ok := sizeUnits[m[2]]
	if !ok {
		return 0, fmt.Errorf("unknown unit in size %q", s)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	if n == 0 {
		return 0, nil
	}
	size := math.Round(n * mult)
	if size <= 0 {
		return 0, fmt.Errorf("size %q must be positive", s)
	}
	if size >= math.MaxInt64 {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return int64(size), nil
}

// TorrentsDir holds the downloaded torrent data.
func (c Config) TorrentsDir() string { return filepath.Join(c.DataDir, "torrents") }

// StateDir holds the tool's own state under DataDir.
func (c Config) StateDir() string { return filepath.Join(c.DataDir, app.Name) }

// EngineDir holds the embedded engine's state.
func (c Config) EngineDir() string { return filepath.Join(c.StateDir(), "engine") }
