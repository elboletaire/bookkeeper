package triage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/elboletaire/bookkeeper/internal/app"
	"github.com/elboletaire/bookkeeper/internal/fsutil"
)

const (
	feedFile       = "swarm_triage.json"
	metaFile       = "swarm_triage.meta.json"
	maxFeedBytes   = 512 << 20
	defaultTimeout = 2 * time.Minute
)

// errNotModified marks a 304 so Fetch can serve the cache without treating it as a failure.
var errNotModified = errors.New("triage: feed not modified")

type Feed struct {
	Rows       []Row
	ScrapeTime time.Time // stats.scrape_time (RFC3339); zero if missing or unparseable
	FromCache  bool      // served from disk (304 or fetch failure)
	FetchErr   error     // set when the network fetch failed and the cache was used
}

// ByHash indexes rows by their lowercase btih, which Parse guarantees.
func (f *Feed) ByHash() map[string]Row {
	m := make(map[string]Row, len(f.Rows))
	for _, r := range f.Rows {
		m[r.BTIH] = r
	}
	return m
}

type Fetcher struct {
	URL      string
	CacheDir string       // files: swarm_triage.json, swarm_triage.meta.json ({"etag":"...","fetched_at":"..."})
	Client   *http.Client // nil -> client with 2 min timeout
}

type cacheMeta struct {
	ETag      string `json:"etag"`
	FetchedAt string `json:"fetched_at"`
}

// Fetch prefers the network but falls back to the cached feed, so a flaky
// upstream does not stop the curator from acting on the last good data.
func (f *Fetcher) Fetch(ctx context.Context) (*Feed, error) {
	feed, err := f.download(ctx)
	if errors.Is(err, errNotModified) {
		cached, cerr := f.readCache()
		if cerr != nil {
			return nil, fmt.Errorf("feed not modified but cache unusable: %w", cerr)
		}
		cached.FromCache = true
		return cached, nil
	}
	if err == nil {
		return feed, nil
	}

	cached, cerr := f.readCache()
	if errors.Is(cerr, fs.ErrNotExist) {
		return nil, err
	}
	if cerr != nil {
		return nil, errors.Join(err, cerr)
	}
	cached.FromCache = true
	cached.FetchErr = err
	return cached, nil
}

func (f *Fetcher) download(ctx context.Context) (*Feed, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", app.Name)
	if etag := f.cachedETag(); etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", f.URL, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		return nil, errNotModified
	default:
		return nil, fmt.Errorf("fetch %s: unexpected status %s", f.URL, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBytes))
	if err != nil {
		return nil, fmt.Errorf("read feed body: %w", err)
	}
	feed, err := Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// The fresh feed is already in memory, so a cache write failure only costs the next run a download.
	if err := f.writeCache(body, resp.Header.Get("ETag")); err != nil {
		slog.Warn("cannot write triage cache", "dir", f.CacheDir, "err", err)
	}
	return feed, nil
}

// cachedETag returns the stored ETag only when the body it describes exists,
// so a lost body never turns a 304 into an empty feed.
func (f *Fetcher) cachedETag() string {
	if _, err := os.Stat(f.bodyPath()); err != nil {
		return ""
	}
	raw, err := os.ReadFile(f.metaPath())
	if err != nil {
		return ""
	}
	var meta cacheMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	return meta.ETag
}

func (f *Fetcher) readCache() (*Feed, error) {
	raw, err := os.ReadFile(f.bodyPath())
	if err != nil {
		return nil, err
	}
	feed, err := Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse cache %s: %w", f.bodyPath(), err)
	}
	return feed, nil
}

// writeCache stores the body before the meta, so a crash between the two
// leaves at worst a stale ETag, which only costs one extra download.
func (f *Fetcher) writeCache(body []byte, etag string) error {
	if err := os.MkdirAll(f.CacheDir, 0o755); err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(f.bodyPath(), body, 0o644); err != nil {
		return err
	}
	meta, err := json.Marshal(cacheMeta{ETag: etag, FetchedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(f.metaPath(), meta, 0o644)
}

func (f *Fetcher) bodyPath() string {
	return filepath.Join(f.CacheDir, feedFile)
}

func (f *Fetcher) metaPath() string {
	return filepath.Join(f.CacheDir, metaFile)
}

// Parse decodes a triage feed, lowercases every btih and rejects a feed with no rows.
func Parse(r io.Reader) (*Feed, error) {
	var doc struct {
		Rows  []Row `json:"rows"`
		Stats struct {
			ScrapeTime string `json:"scrape_time"`
		} `json:"stats"`
	}
	if err := json.NewDecoder(r).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode feed: %w", err)
	}
	if len(doc.Rows) == 0 {
		return nil, errors.New("triage feed has no rows")
	}
	for i := range doc.Rows {
		doc.Rows[i].BTIH = strings.ToLower(doc.Rows[i].BTIH)
	}

	feed := &Feed{Rows: doc.Rows}
	if t, err := time.Parse(time.RFC3339, doc.Stats.ScrapeTime); err == nil {
		feed.ScrapeTime = t
	}
	return feed, nil
}
