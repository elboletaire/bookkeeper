// Package embedded runs the torrents in-process with anacrolix/torrent, so the
// tool needs no external client.
package embedded

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/elboletaire/bookkeeper/internal/engine"
	"github.com/elboletaire/bookkeeper/internal/fsutil"
)

const indexFile = "index.json"

type Options struct {
	DataDir    string       // torrent data: <DataDir>/<btih>/...
	StateDir   string       // index.json, <btih>.torrent, .torrent.bolt.db
	ListenPort int          // 0 = random (tests)
	Offline    bool         // tests: NoDHT, DisableTrackers, DisablePEX
	Logger     *slog.Logger // nil -> slog.Default()
}

// Engine implements engine.Engine on top of an anacrolix/torrent client.
type Engine struct {
	dataDir  string
	stateDir string
	logger   *slog.Logger
	pc       storage.PieceCompletion
	st       storage.ClientImplCloser
	cl       *torrent.Client

	mu    sync.Mutex // guards index
	index map[string]indexEntry
}

// indexEntry is persisted in index.json, keyed by lowercase btih.
type indexEntry struct {
	Magnet  string    `json:"magnet"`
	AddedAt time.Time `json:"added_at"`
}

var _ engine.Engine = (*Engine)(nil)

func New(o Options) (*Engine, error) {
	logger := o.Logger
	if logger == nil {
		logger = slog.Default()
	}
	for _, dir := range []string{o.DataDir, o.StateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
	}
	pc, err := storage.NewBoltPieceCompletion(o.StateDir)
	if err != nil {
		return nil, fmt.Errorf("open piece completion: %w", err)
	}
	st := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   o.DataDir,
		PieceCompletion: pc,
		// One directory per infohash lets Remove delete a torrent's data with one RemoveAll.
		TorrentDirMaker: func(base string, _ *metainfo.Info, ih metainfo.Hash) string {
			return filepath.Join(base, ih.HexString())
		},
	})
	cfg := torrent.NewDefaultClientConfig()
	cfg.ListenPort = o.ListenPort
	cfg.Seed = true
	cfg.NoDefaultPortForwarding = true
	cfg.DefaultStorage = st
	cfg.Slogger = logger
	if o.Offline {
		cfg.NoDHT = true
		cfg.DisableTrackers = true
		cfg.DisablePEX = true
	}
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		// Closing the storage also closes pc, which the client does not own.
		_ = st.Close()
		return nil, fmt.Errorf("new torrent client: %w", err)
	}

	e := &Engine{dataDir: o.DataDir, stateDir: o.StateDir, logger: logger, pc: pc, st: st, cl: cl}
	e.index, err = loadIndex(e.indexPath())
	if err != nil {
		_ = e.Close()
		return nil, err
	}
	for btih, entry := range e.index {
		if err := e.restore(btih, entry); err != nil {
			logger.Error("restore torrent", "btih", btih, "err", err)
		}
	}
	return e, nil
}

// restore prefers the saved .torrent so a complete torrent is complete at once, with no rehash.
func (e *Engine) restore(btih string, entry indexEntry) error {
	mi, err := metainfo.LoadFromFile(e.torrentPath(btih))
	if errors.Is(err, fs.ErrNotExist) {
		t, err := e.cl.AddMagnet(entry.Magnet)
		if err != nil {
			return fmt.Errorf("add magnet: %w", err)
		}
		e.watch(t)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load torrent file: %w", err)
	}
	t, err := e.cl.AddTorrent(mi)
	if err != nil {
		return fmt.Errorf("add torrent file: %w", err)
	}
	spec, err := torrent.TorrentSpecFromMagnetUri(entry.Magnet)
	if err != nil {
		return fmt.Errorf("parse magnet trackers: %w", err)
	}
	t.AddTrackers(spec.Trackers)
	e.watch(t)
	return nil
}

// watch saves the metainfo once it is known and starts downloading.
func (e *Engine) watch(t *torrent.Torrent) {
	go func() {
		select {
		case <-t.GotInfo():
		case <-t.Closed():
			return
		}
		var buf bytes.Buffer
		mi := t.Metainfo()
		if err := mi.Write(&buf); err != nil {
			e.logger.Error("encode torrent file", "btih", t.InfoHash().HexString(), "err", err)
		} else if err := fsutil.WriteFileAtomic(e.torrentPath(t.InfoHash().HexString()), buf.Bytes(), 0o644); err != nil {
			e.logger.Error("save torrent file", "btih", t.InfoHash().HexString(), "err", err)
		}
		t.DownloadAll()
	}()
}

func (e *Engine) List(_ context.Context) ([]engine.Torrent, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]engine.Torrent, 0, len(e.index))
	for btih, entry := range e.index {
		var ih metainfo.Hash
		if err := ih.FromHexString(btih); err != nil {
			continue
		}
		t, ok := e.cl.Torrent(ih)
		if !ok {
			continue
		}
		out = append(out, describe(t, btih, entry))
	}
	return out, nil
}

func (e *Engine) Add(_ context.Context, magnet string) error {
	m, err := metainfo.ParseMagnetUri(magnet)
	if err != nil {
		return fmt.Errorf("%w: %w", engine.ErrRejected, err)
	}
	btih := m.InfoHash.HexString()

	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.index[btih]; ok {
		return engine.ErrRejected
	}
	t, err := e.cl.AddMagnet(magnet)
	if err != nil {
		return fmt.Errorf("add magnet %s: %w", btih, err)
	}
	e.index[btih] = indexEntry{Magnet: magnet, AddedAt: time.Now()}
	if err := e.saveIndexLocked(); err != nil {
		delete(e.index, btih)
		t.Drop()
		return err
	}
	e.watch(t)
	return nil
}

// Remove drops the torrent and its piece state. The btih is checked before any
// path is built from it, so deleteData can never remove anything outside DataDir.
func (e *Engine) Remove(_ context.Context, btih string, deleteData bool) error {
	btih = strings.ToLower(btih)
	if !engine.ValidBTIH(btih) {
		return fmt.Errorf("remove: invalid btih %q", btih)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.index[btih]; !ok {
		return nil
	}
	var ih metainfo.Hash
	if err := ih.FromHexString(btih); err != nil {
		return fmt.Errorf("remove %s: %w", btih, err)
	}
	if t, ok := e.cl.Torrent(ih); ok {
		t.Drop()
	}
	if d, ok := e.pc.(storage.PieceCompletionTorrentDeleter); ok {
		if err := d.DeleteTorrent(ih); err != nil {
			e.logger.Warn("delete piece completion", "btih", btih, "err", err)
		}
	}
	delete(e.index, btih)
	if err := e.saveIndexLocked(); err != nil {
		return err
	}
	if err := os.Remove(e.torrentPath(btih)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove torrent file: %w", err)
	}
	if deleteData {
		if err := os.RemoveAll(filepath.Join(e.dataDir, btih)); err != nil {
			return fmt.Errorf("remove data: %w", err)
		}
	}
	return nil
}

// Close stops the client before the storage: the client does not close the
// storage it was given, and the bolt file stays locked until it is closed.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	errs := e.cl.Close()
	errs = append(errs, e.st.Close())
	return errors.Join(errs...)
}

func describe(t *torrent.Torrent, btih string, entry indexEntry) engine.Torrent {
	out := engine.Torrent{BTIH: btih, Name: t.Name(), AddedAt: entry.AddedAt}
	if t.Info() == nil {
		return out
	}
	length := t.Length()
	out.SizeBytes = length
	if length > 0 {
		out.Progress = min(max(float64(t.BytesCompleted())/float64(length), 0), 1)
	}
	out.Complete = t.BytesMissing() == 0
	return out
}

func (e *Engine) indexPath() string {
	return filepath.Join(e.stateDir, indexFile)
}

func (e *Engine) torrentPath(btih string) string {
	return filepath.Join(e.stateDir, btih+".torrent")
}

// saveIndexLocked expects e.mu to be held.
func (e *Engine) saveIndexLocked() error {
	data, err := json.MarshalIndent(e.index, "", "  ")
	if err != nil {
		return fmt.Errorf("encode index: %w", err)
	}
	if err := fsutil.WriteFileAtomic(e.indexPath(), data, 0o600); err != nil {
		return fmt.Errorf("save index: %w", err)
	}
	return nil
}

func loadIndex(path string) (map[string]indexEntry, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]indexEntry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read index: %w", err)
	}
	var index map[string]indexEntry
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("decode index %s: %w", path, err)
	}
	if index == nil {
		index = map[string]indexEntry{}
	}
	return index, nil
}
