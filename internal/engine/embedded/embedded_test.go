package embedded

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/elboletaire/bookkeeper/internal/engine"
)

const (
	testBTIHA = "0123456789abcdef0123456789abcdef01234567"
	testBTIHB = "fedcba9876543210fedcba9876543210fedcba98"
)

func magnetFor(btih string) string {
	return "magnet:?xt=urn:btih:" + btih + "&dn=test"
}

func openEngine(t *testing.T, dataDir, stateDir string) *Engine {
	t.Helper()
	e, err := New(Options{
		DataDir:    dataDir,
		StateDir:   stateDir,
		ListenPort: 0,
		Offline:    true,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e
}

func TestAddListIndex(t *testing.T) {
	root := t.TempDir()
	dataDir, stateDir := filepath.Join(root, "data"), filepath.Join(root, "state")
	e := openEngine(t, dataDir, stateDir)
	defer e.Close()
	ctx := context.Background()

	if err := e.Add(ctx, magnetFor(testBTIHA)); err != nil {
		t.Fatalf("Add: %v", err)
	}
	list, err := e.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("List len = %d, want 1", len(list))
	}
	got := list[0]
	if got.BTIH != testBTIHA || got.SizeBytes != 0 || got.Complete || got.AddedAt.IsZero() {
		t.Errorf("List[0] = %+v, want unknown size, incomplete, added", got)
	}
	if _, err := os.Stat(filepath.Join(stateDir, indexFile)); err != nil {
		t.Errorf("index.json missing: %v", err)
	}
}

func TestAddRejects(t *testing.T) {
	e := openEngine(t, t.TempDir(), t.TempDir())
	defer e.Close()
	ctx := context.Background()
	if err := e.Add(ctx, magnetFor(testBTIHA)); err != nil {
		t.Fatalf("first Add: %v", err)
	}

	tests := []struct {
		name   string
		magnet string
	}{
		{"garbage", "not a magnet"},
		{"empty", ""},
		{"no btih", "magnet:?dn=x"},
		{"duplicate", magnetFor(testBTIHA)},
		{"duplicate uppercase", magnetFor(strings.ToUpper(testBTIHA))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := e.Add(ctx, tt.magnet)
			if !errors.Is(err, engine.ErrRejected) {
				t.Errorf("Add(%q) = %v, want ErrRejected", tt.magnet, err)
			}
		})
	}
}

func TestRemove(t *testing.T) {
	root := t.TempDir()
	dataDir, stateDir := filepath.Join(root, "data"), filepath.Join(root, "state")
	e := openEngine(t, dataDir, stateDir)
	defer e.Close()
	ctx := context.Background()

	for _, btih := range []string{testBTIHA, testBTIHB} {
		if err := e.Add(ctx, magnetFor(btih)); err != nil {
			t.Fatalf("Add %s: %v", btih, err)
		}
		dir := filepath.Join(dataDir, btih)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.Remove(ctx, testBTIHA, true); err != nil {
		t.Fatalf("Remove with data: %v", err)
	}
	if err := e.Remove(ctx, testBTIHB, false); err != nil {
		t.Fatalf("Remove without data: %v", err)
	}

	list, _ := e.List(ctx)
	if len(list) != 0 {
		t.Errorf("List after remove = %+v, want empty", list)
	}
	if _, err := os.Stat(filepath.Join(dataDir, testBTIHA)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("data for removed torrent kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, testBTIHB, "x")); err != nil {
		t.Errorf("data kept without deleteData was removed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, indexFile))
	if err != nil {
		t.Fatal(err)
	}
	var index map[string]indexEntry
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index) != 0 {
		t.Errorf("index entries after remove = %v, want none", index)
	}
}

func TestRemoveRejectsInvalidBTIH(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	keep := filepath.Join(root, "keep")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	e := openEngine(t, dataDir, filepath.Join(root, "state"))
	defer e.Close()

	if err := e.Remove(context.Background(), "../keep", true); err == nil {
		t.Error("Remove with invalid btih = nil, want error")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("directory outside DataDir was removed: %v", err)
	}
}

func TestRestartKeepsAddedAt(t *testing.T) {
	root := t.TempDir()
	dataDir, stateDir := filepath.Join(root, "data"), filepath.Join(root, "state")
	ctx := context.Background()

	e := openEngine(t, dataDir, stateDir)
	if err := e.Add(ctx, magnetFor(testBTIHA)); err != nil {
		t.Fatalf("Add: %v", err)
	}
	before, _ := e.List(ctx)
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	e = openEngine(t, dataDir, stateDir)
	defer e.Close()
	after, err := e.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(after) != 1 || after[0].BTIH != testBTIHA {
		t.Fatalf("List after restart = %+v, want %s", after, testBTIHA)
	}
	if !after[0].AddedAt.Equal(before[0].AddedAt) {
		t.Errorf("AddedAt after restart = %v, want %v", after[0].AddedAt, before[0].AddedAt)
	}
}

// TestExistingDataCompletes seeds a torrent whose data is already on disk and
// expects it to be complete without downloading anything.
func TestExistingDataCompletes(t *testing.T) {
	root := t.TempDir()
	dataDir, stateDir := filepath.Join(root, "data"), filepath.Join(root, "state")
	srcDir := filepath.Join(root, "src")
	for _, dir := range []string{srcDir, stateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const size = 1 << 20
	payload := make([]byte, size)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcDir, "book.bin")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(srcFile); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}
	btih := mi.HashInfoBytes().HexString()

	torrentDir := filepath.Join(dataDir, btih)
	if err := os.MkdirAll(torrentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(torrentDir, "book.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, btih+".torrent"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	index := map[string]indexEntry{btih: {Magnet: magnetFor(btih), AddedAt: time.Now()}}
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, indexFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	e := openEngine(t, dataDir, stateDir)
	defer e.Close()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		list, err := e.List(ctx)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list) == 1 && list[0].Complete && list[0].SizeBytes == size {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("torrent not complete within 5s, List = %+v", list)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestRestoreFallsBackToMagnet corrupts the saved .torrent, so restore must fall back to the magnet.
func TestRestoreFallsBackToMagnet(t *testing.T) {
	root := t.TempDir()
	dataDir, stateDir := filepath.Join(root, "data"), filepath.Join(root, "state")
	ctx := context.Background()

	e := openEngine(t, dataDir, stateDir)
	if err := e.Add(ctx, magnetFor(testBTIHA)); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, testBTIHA+".torrent"), []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}

	e = openEngine(t, dataDir, stateDir)
	defer e.Close()
	list, err := e.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].BTIH != testBTIHA {
		t.Fatalf("List after corrupt .torrent = %+v, want %s", list, testBTIHA)
	}
	if err := e.Remove(ctx, testBTIHA, false); err != nil {
		t.Errorf("Remove of unrestored torrent: %v", err)
	}
}

func TestNewRejectsCorruptIndex(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, indexFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(Options{
		DataDir:  filepath.Join(root, "data"),
		StateDir: stateDir,
		Offline:  true,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err == nil || !strings.Contains(err.Error(), "to start over") {
		t.Errorf("New with corrupt index = %v, want a message saying how to recover", err)
	}
}

// TestMissingTorrentListedAndRemovable covers an index entry whose magnet cannot
// be restored: List must still report it, and Remove must clean up its data.
func TestMissingTorrentListedAndRemovable(t *testing.T) {
	root := t.TempDir()
	dataDir, stateDir := filepath.Join(root, "data"), filepath.Join(root, "state")
	ctx := context.Background()

	torrentDir := filepath.Join(dataDir, testBTIHA)
	for _, dir := range []string{stateDir, torrentDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(torrentDir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]indexEntry{testBTIHA: {Magnet: "not a magnet", AddedAt: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, indexFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	e := openEngine(t, dataDir, stateDir)
	defer e.Close()
	list, err := e.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].BTIH != testBTIHA || list[0].SizeBytes != 0 || list[0].Complete {
		t.Fatalf("List = %+v, want %s with unknown size and not complete", list, testBTIHA)
	}

	if err := e.Remove(ctx, testBTIHA, true); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(torrentDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("data dir kept after Remove: %v", err)
	}
	if list, _ := e.List(ctx); len(list) != 0 {
		t.Errorf("List after Remove = %+v, want empty", list)
	}
	raw, err = os.ReadFile(filepath.Join(stateDir, indexFile))
	if err != nil {
		t.Fatal(err)
	}
	var index map[string]indexEntry
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if _, ok := index[testBTIHA]; ok {
		t.Errorf("index still holds %s after Remove", testBTIHA)
	}
}
