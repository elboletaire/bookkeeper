package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/elboletaire/bookkeeper/internal/app"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"500GB", 500e9},
		{"1TB", 1e12},
		{"1.5TiB", 1.5 * (1 << 40)},
		{"500 gb", 500e9},
		{"500", 500e9},
		{"100GiB", 100 * (1 << 30)},
		{"512 MiB", 512 * (1 << 20)},
		{"2048B", 2048},
		{" 10 kb ", 10e3},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseSize(tt.in)
			if err != nil {
				t.Fatalf("ParseSize(%q) error: %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("ParseSize(%q) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseSizeErrors(t *testing.T) {
	for _, in := range []string{"", "0", "0GB", "0.0", "00", "0.4B", "-5GB", "abc", "5XB", "1e3GB", "99999999999TB"} {
		t.Run(in, func(t *testing.T) {
			if _, err := ParseSize(in); err == nil {
				t.Errorf("ParseSize(%q) succeeded, want error", in)
			}
		})
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(envMap(map[string]string{"STORAGE_BUDGET": "500GB"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		StorageBudget:   500e9,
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
	if !reflect.DeepEqual(c, want) {
		t.Errorf("Load defaults = %+v, want %+v", c, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(envMap(map[string]string{
		"STORAGE_BUDGET":   "1TiB",
		"INCLUDE_DEAD":     "true",
		"INCLUDE_METADATA": "false",
		"DRY_RUN":          "1",
		"MIN_SIZE":         "1GB",
		"MAX_SIZE":         "0",
		"REFRESH_INTERVAL": "30m",
		"DROP_SEEDERS":     "12",
		"DROP_AFTER":       "24h",
		"LISTEN_PORT":      "50000",
		"QBIT_PASS":        " pa ss ",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.StorageBudget != 1<<40 || !c.IncludeDead || c.IncludeMetadata || !c.DryRun {
		t.Errorf("bool or budget overrides not applied: %+v", c)
	}
	if c.MinSize != 1e9 || c.MaxSize != 0 {
		t.Errorf("MinSize/MaxSize = %d/%d, want 1e9/0", c.MinSize, c.MaxSize)
	}
	if c.RefreshInterval != 30*time.Minute || c.DropSeeders != 12 || c.DropAfter != 24*time.Hour || c.ListenPort != 50000 {
		t.Errorf("numeric overrides not applied: %+v", c)
	}
	if c.QBitPass != " pa ss " {
		t.Errorf("QBitPass = %q, want verbatim value", c.QBitPass)
	}
}

func TestLoadZeroSizeIsNoLimit(t *testing.T) {
	for _, v := range []string{"0", "0GB", "0.0", "00"} {
		t.Run(v, func(t *testing.T) {
			c, err := Load(envMap(map[string]string{"STORAGE_BUDGET": "1TB", "MIN_SIZE": v, "MAX_SIZE": v}))
			if err != nil {
				t.Fatalf("Load(MIN_SIZE=MAX_SIZE=%q): %v", v, err)
			}
			if c.MinSize != 0 || c.MaxSize != 0 {
				t.Errorf("MinSize/MaxSize = %d/%d, want 0/0", c.MinSize, c.MaxSize)
			}
		})
	}
}

func TestLoadQBittorrent(t *testing.T) {
	c, err := Load(envMap(map[string]string{
		"STORAGE_BUDGET": "500GB",
		"ENGINE":         "qbittorrent",
		"QBIT_URL":       "http://qbit:8080",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Engine != EngineQBittorrent || c.QBitURL != "http://qbit:8080" {
		t.Errorf("qBittorrent settings not loaded: %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantKey string
	}{
		{"budget missing", map[string]string{}, "STORAGE_BUDGET"},
		{"budget invalid", map[string]string{"STORAGE_BUDGET": "abc"}, "STORAGE_BUDGET"},
		{"budget below 100MB", map[string]string{"STORAGE_BUDGET": "99MB"}, "STORAGE_BUDGET"},
		{"unknown engine", map[string]string{"STORAGE_BUDGET": "1TB", "ENGINE": "transmission"}, "ENGINE"},
		{"qbittorrent without URL", map[string]string{"STORAGE_BUDGET": "1TB", "ENGINE": "qbittorrent"}, "QBIT_URL"},
		{"qbittorrent URL not http", map[string]string{"STORAGE_BUDGET": "1TB", "QBIT_URL": "ftp://qbit"}, "QBIT_URL"},
		{"unknown strategy", map[string]string{"STORAGE_BUDGET": "1TB", "STRATEGY": "random"}, "STRATEGY"},
		{"refresh too short", map[string]string{"STORAGE_BUDGET": "1TB", "REFRESH_INTERVAL": "1m"}, "REFRESH_INTERVAL"},
		{"refresh invalid", map[string]string{"STORAGE_BUDGET": "1TB", "REFRESH_INTERVAL": "soon"}, "REFRESH_INTERVAL"},
		{"drop seeders too low", map[string]string{"STORAGE_BUDGET": "1TB", "DROP_SEEDERS": "6"}, "DROP_SEEDERS"},
		{"port zero", map[string]string{"STORAGE_BUDGET": "1TB", "LISTEN_PORT": "0"}, "LISTEN_PORT"},
		{"port too high", map[string]string{"STORAGE_BUDGET": "1TB", "LISTEN_PORT": "65536"}, "LISTEN_PORT"},
		{"data url not http", map[string]string{"STORAGE_BUDGET": "1TB", "DATA_URL": "file:///tmp/x"}, "DATA_URL"},
		{"bad bool", map[string]string{"STORAGE_BUDGET": "1TB", "INCLUDE_DEAD": "maybe"}, "INCLUDE_DEAD"},
		{"negative drop after", map[string]string{"STORAGE_BUDGET": "1TB", "DROP_AFTER": "-1h"}, "DROP_AFTER"},
		{"negative min hold", map[string]string{"STORAGE_BUDGET": "1TB", "MIN_HOLD": "-1h"}, "MIN_HOLD"},
		{"negative stall after", map[string]string{"STORAGE_BUDGET": "1TB", "STALL_AFTER": "-1h"}, "STALL_AFTER"},
		{"stall after zero", map[string]string{"STORAGE_BUDGET": "1TB", "STALL_AFTER": "0s"}, "STALL_AFTER"},
		{"stall after below refresh", map[string]string{"STORAGE_BUDGET": "1TB", "REFRESH_INTERVAL": "2h", "STALL_AFTER": "1h"}, "STALL_AFTER"},
		{"min above max", map[string]string{"STORAGE_BUDGET": "1TB", "MIN_SIZE": "10GB", "MAX_SIZE": "1GB"}, "MAX_SIZE"},
		{"bad min size", map[string]string{"STORAGE_BUDGET": "1TB", "MIN_SIZE": "lots"}, "MIN_SIZE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(envMap(tt.env))
			if err == nil {
				t.Fatalf("Load succeeded, want error mentioning %s", tt.wantKey)
			}
			if !strings.Contains(err.Error(), tt.wantKey) {
				t.Errorf("error %q does not name %s", err, tt.wantKey)
			}
		})
	}
}

func TestLoadStrategies(t *testing.T) {
	for _, s := range strategies {
		t.Run(s, func(t *testing.T) {
			if _, err := Load(envMap(map[string]string{"STORAGE_BUDGET": "1TB", "STRATEGY": s})); err != nil {
				t.Errorf("strategy %q rejected: %v", s, err)
			}
		})
	}
}

func TestLoadSources(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"zlib, lgli ,, libgen ", []string{"zlib", "lgli", "libgen"}},
		{"zlib", []string{"zlib"}},
		{"", nil},
	}
	for _, tt := range tests {
		c, err := Load(envMap(map[string]string{"STORAGE_BUDGET": "1TB", "SOURCES": tt.in}))
		if err != nil {
			t.Fatalf("Load(SOURCES=%q): %v", tt.in, err)
		}
		if !reflect.DeepEqual(c.Sources, tt.want) {
			t.Errorf("Sources for %q = %q, want %q", tt.in, c.Sources, tt.want)
		}
	}
}

func TestDirs(t *testing.T) {
	c := Config{DataDir: "/d"}
	if got, want := c.TorrentsDir(), filepath.Join("/d", "torrents"); got != want {
		t.Errorf("TorrentsDir = %q, want %q", got, want)
	}
	if got, want := c.StateDir(), filepath.Join("/d", app.Name); got != want {
		t.Errorf("StateDir = %q, want %q", got, want)
	}
	if got, want := c.EngineDir(), filepath.Join("/d", app.Name, "engine"); got != want {
		t.Errorf("EngineDir = %q, want %q", got, want)
	}
}
