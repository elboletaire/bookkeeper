package qbittorrent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/elboletaire/bookkeeper/internal/app"
	"github.com/elboletaire/bookkeeper/internal/engine"
)

// Options configures the connection to an existing qBittorrent.
type Options struct{ URL, Username, Password, SavePath string }

// Engine keeps every torrent it touches in the app.Name category, so the user's own torrents stay out of reach.
type Engine struct {
	client   *Client
	savePath string
}

var _ engine.Engine = (*Engine)(nil)

// New logs in when a password is set, checks the WebUI is reachable, and creates the category.
func New(ctx context.Context, o Options) (*Engine, error) {
	c := NewClient(o.URL, o.Username, o.Password)
	if o.Password != "" {
		if err := c.Login(ctx); err != nil {
			return nil, fmt.Errorf("login to qBittorrent: %w", err)
		}
	}
	if _, err := c.Version(ctx); err != nil {
		return nil, fmt.Errorf("connect to qBittorrent: %w", err)
	}
	if err := c.EnsureCategory(ctx, app.Name); err != nil {
		return nil, fmt.Errorf("ensure qBittorrent category: %w", err)
	}
	return &Engine{client: c, savePath: o.SavePath}, nil
}

func (e *Engine) List(ctx context.Context) ([]engine.Torrent, error) {
	infos, err := e.client.List(ctx, app.Name)
	if err != nil {
		return nil, err
	}
	out := make([]engine.Torrent, 0, len(infos))
	for _, i := range infos {
		// The server-side filter also matches subcategories, so foreign items are dropped here too.
		if i.Category != app.Name {
			continue
		}
		t := engine.Torrent{
			BTIH:      i.BTIH(),
			Name:      i.Name,
			SizeBytes: i.TotalSize,
			Progress:  i.Progress,
			Complete:  i.Progress >= 1 && i.State != "metaDL",
		}
		if i.AddedOn > 0 {
			t.AddedAt = time.Unix(i.AddedOn, 0)
		}
		out = append(out, t)
	}
	return out, nil
}

func (e *Engine) Add(ctx context.Context, magnet string) error {
	return e.client.Add(ctx, magnet, e.savePath, app.Name, app.Name)
}

// Remove deletes by the qBittorrent ID, which may differ from the infohash. A torrent
// outside our category is left alone and reported as success.
func (e *Engine) Remove(ctx context.Context, btih string, deleteData bool) error {
	infos, err := e.client.List(ctx, app.Name)
	if err != nil {
		return err
	}
	want := strings.ToLower(btih)
	for _, i := range infos {
		// The category filter is server-side; checking it again here keeps a
		// misbehaving WebUI from turning a match into a delete of a foreign torrent.
		if i.Category != app.Name || i.BTIH() != want {
			continue
		}
		// Hash goes straight into the delete request, so anything but a torrent ID is refused.
		if !isTorrentID(i.Hash) {
			return fmt.Errorf("qbittorrent: refusing to delete %q: invalid torrent ID %q", i.Name, i.Hash)
		}
		return e.client.Delete(ctx, []string{i.Hash}, deleteData)
	}
	return nil
}

func (e *Engine) Close() error { return nil }

// isTorrentID accepts a v1 (40 hex) or v2 (64 hex) torrent ID, in either case.
func isTorrentID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
