package triage

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elboletaire/bookkeeper/internal/app"
)

const validFeed = `{"rows": [{"btih": "AABBCC0000000000000000000000000000000001", "name": "a", "danger": "critical", "data_size_gb": 1.5}, {"btih": "bbccdd0000000000000000000000000000000002", "name": "b", "danger": "endangered"}], "stats": {"scrape_time": "2026-12-19T10:00:00Z"}}`

// newTestFetcher serves handler at a fresh URL and caches under a temp dir.
func newTestFetcher(t *testing.T, handler http.HandlerFunc) *Fetcher {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Fetcher{URL: srv.URL, CacheDir: t.TempDir(), Client: srv.Client()}
}

func TestFetchStoresCacheAndETag(t *testing.T) {
	f := newTestFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		if ua := r.Header.Get("User-Agent"); ua != app.Name {
			t.Errorf("User-Agent = %q, want %q", ua, app.Name)
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(validFeed))
	})

	feed, err := f.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if feed.FromCache || feed.FetchErr != nil {
		t.Fatalf("fresh fetch marked as cached: %+v", feed)
	}
	if len(feed.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(feed.Rows))
	}

	meta, err := os.ReadFile(filepath.Join(f.CacheDir, metaFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), `"etag":"\"v1\""`) {
		t.Fatalf("meta = %s, want etag v1", meta)
	}
}

func TestFetchRevalidatesWith304(t *testing.T) {
	var sawINM string
	f := newTestFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			sawINM = r.Header.Get("If-None-Match")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(validFeed))
	})

	if _, err := f.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	feed, err := f.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sawINM != `"v1"` {
		t.Fatalf("If-None-Match = %q, want \"v1\"", sawINM)
	}
	if !feed.FromCache || feed.FetchErr != nil {
		t.Fatalf("304 should serve cache without error: %+v", feed)
	}
	if len(feed.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(feed.Rows))
	}
}

func TestFetchServerErrorFallsBackToCache(t *testing.T) {
	fail := false
	f := newTestFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(validFeed))
	})

	if _, err := f.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	fail = true
	feed, err := f.Fetch(context.Background())
	if err != nil {
		t.Fatalf("expected cached feed, got error: %v", err)
	}
	if !feed.FromCache || feed.FetchErr == nil {
		t.Fatalf("want FromCache and FetchErr set: %+v", feed)
	}
	if len(feed.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(feed.Rows))
	}
}

func TestFetchRefetchesWhenCachedBodyUnreadable(t *testing.T) {
	f := newTestFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(validFeed))
	})

	if _, err := f.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.CacheDir, feedFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	feed, err := f.Fetch(context.Background())
	if err != nil {
		t.Fatalf("expected refetch to succeed, got error: %v", err)
	}
	if feed.FromCache || feed.FetchErr != nil {
		t.Fatalf("refetch should be a fresh feed: %+v", feed)
	}
	if len(feed.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(feed.Rows))
	}
}

func TestFetchServerErrorWithoutCache(t *testing.T) {
	f := newTestFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	if _, err := f.Fetch(context.Background()); err == nil {
		t.Fatal("expected error without cache")
	}
}

func TestFetchInvalidFeedKeepsOldCache(t *testing.T) {
	body := validFeed
	f := newTestFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	})

	if _, err := f.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(f.CacheDir, feedFile))
	if err != nil {
		t.Fatal(err)
	}

	body = `{"rows": []}`
	feed, err := f.Fetch(context.Background())
	if err != nil {
		t.Fatalf("expected cached feed, got error: %v", err)
	}
	if !feed.FromCache || feed.FetchErr == nil {
		t.Fatalf("want FromCache and FetchErr set: %+v", feed)
	}

	after, err := os.ReadFile(filepath.Join(f.CacheDir, feedFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("invalid feed overwrote the cache")
	}
}

func TestFetchCorruptCacheAndFailedFetch(t *testing.T) {
	f := newTestFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	if err := os.WriteFile(filepath.Join(f.CacheDir, feedFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Fetch(context.Background()); err == nil {
		t.Fatal("expected error when both fetch and cache are unusable")
	}
}

const oneRow = `{"btih": "cc00000000000000000000000000000000000001"}`

func TestParse(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantErr  bool
		wantRows int
		wantTime time.Time
		wantBTIH string
	}{
		{
			name:     "uppercase btih is lowercased and scrape time parsed",
			input:    validFeed,
			wantRows: 2,
			wantTime: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
			wantBTIH: "aabbcc0000000000000000000000000000000001",
		},
		{
			name:     "missing stats leaves zero scrape time",
			input:    `{"rows": [` + oneRow + `]}`,
			wantRows: 1,
			wantBTIH: "cc00000000000000000000000000000000000001",
		},
		{
			name:     "unparseable scrape time leaves zero",
			input:    `{"rows": [` + oneRow + `], "stats": {"scrape_time": "yesterday"}}`,
			wantRows: 1,
			wantBTIH: "cc00000000000000000000000000000000000001",
		},
		{
			name:     "non-string scrape time leaves zero",
			input:    `{"rows": [` + oneRow + `], "stats": {"scrape_time": 1734700000}}`,
			wantRows: 1,
			wantBTIH: "cc00000000000000000000000000000000000001",
		},
		{
			name:     "rows with invalid btih are dropped",
			input:    `{"rows": [{"btih": "ab"}, {"btih": "zz00000000000000000000000000000000000001"}, ` + oneRow + `]}`,
			wantRows: 1,
			wantBTIH: "cc00000000000000000000000000000000000001",
		},
		{name: "empty rows is an error", input: `{"rows": []}`, wantErr: true},
		{name: "all rows invalid is an error", input: `{"rows": [{"btih": "ab"}]}`, wantErr: true},
		{name: "truncated json is an error", input: `{"rows": [{"btih":`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			feed, err := Parse(strings.NewReader(tt.input))
			if (err != nil) != tt.wantErr {
				t.Fatalf("Parse() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if len(feed.Rows) != tt.wantRows {
				t.Fatalf("rows = %d, want %d", len(feed.Rows), tt.wantRows)
			}
			if !feed.ScrapeTime.Equal(tt.wantTime) {
				t.Fatalf("ScrapeTime = %v, want %v", feed.ScrapeTime, tt.wantTime)
			}
			if feed.Rows[0].BTIH != tt.wantBTIH {
				t.Fatalf("BTIH = %q, want %q", feed.Rows[0].BTIH, tt.wantBTIH)
			}
		})
	}
}

func TestByHash(t *testing.T) {
	feed, err := Parse(strings.NewReader(validFeed))
	if err != nil {
		t.Fatal(err)
	}
	m := feed.ByHash()
	if len(m) != 2 {
		t.Fatalf("ByHash len = %d, want 2", len(m))
	}
	if r, ok := m["aabbcc0000000000000000000000000000000001"]; !ok || r.Danger != DangerCritical {
		t.Fatalf("lookup by lowercase btih failed: %+v, %v", r, ok)
	}
}

func TestParseRealSample(t *testing.T) {
	const sample = "/tmp/ator-dl/swarm.json"
	f, err := os.Open(sample)
	if err != nil {
		t.Skipf("sample feed not available: %v", err)
	}
	defer f.Close()

	feed, err := Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(feed.Rows) <= 20000 {
		t.Fatalf("rows = %d, want > 20000", len(feed.Rows))
	}
	if feed.ScrapeTime.IsZero() {
		t.Fatal("ScrapeTime not parsed from sample")
	}
}
