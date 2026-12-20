package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/elboletaire/bookkeeper/internal/config"
)

func TestHeartbeatFresh(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	const maxAge = 3 * time.Minute

	tests := []struct {
		name    string
		mtime   *time.Time // nil -> no file
		wantErr bool
	}{
		{"fresh", ptr(now.Add(-time.Minute)), false},
		{"just written", ptr(now), false},
		{"stale", ptr(now.Add(-maxAge - time.Second)), true},
		{"exactly at limit", ptr(now.Add(-maxAge)), true},
		{"missing", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), heartbeatFile)
			if tt.mtime != nil {
				if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, *tt.mtime, *tt.mtime); err != nil {
					t.Fatal(err)
				}
			}
			err := heartbeatFresh(path, maxAge, now)
			if (err != nil) != tt.wantErr {
				t.Fatalf("heartbeatFresh() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewEngineUnknown(t *testing.T) {
	cfg := config.Config{Engine: "nope", DataDir: t.TempDir()}
	eng, err := newEngine(context.Background(), cfg, slog.New(slog.DiscardHandler))
	if err == nil {
		_ = eng.Close()
		t.Fatal("newEngine() succeeded for an unknown engine")
	}
}

func TestNewRand(t *testing.T) {
	a, err := newRand()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newRand()
	if err != nil {
		t.Fatal(err)
	}
	if a.Uint64() == b.Uint64() {
		t.Fatal("two seeds produced the same first value")
	}
}

func ptr[T any](v T) *T { return &v }
