// Package enginetest provides an in-memory engine.Engine for tests.
package enginetest

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/elboletaire/bookkeeper/internal/engine"
)

// Fake records what the curator asked for, so tests can assert on engine calls.
type Fake struct {
	mu sync.Mutex

	Torrents        map[string]engine.Torrent
	Added           []string // magnets accepted by Add
	Removed         []string // btihs removed
	RemovedWithData []bool
	AddErr          map[string]error // keyed by btih
	RemoveErr       map[string]error // keyed by btih
	ListErr         error
	Now             func() time.Time // nil -> time.Now
}

var _ engine.Engine = (*Fake)(nil)

func New() *Fake {
	return &Fake{
		Torrents:  map[string]engine.Torrent{},
		AddErr:    map[string]error{},
		RemoveErr: map[string]error{},
	}
}

func (f *Fake) List(_ context.Context) ([]engine.Torrent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	out := make([]engine.Torrent, 0, len(f.Torrents))
	for _, t := range f.Torrents {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b engine.Torrent) int { return cmp.Compare(a.BTIH, b.BTIH) })
	return out, nil
}

func (f *Fake) Add(_ context.Context, magnet string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	btih, err := engine.BTIHFromMagnet(magnet)
	if err != nil {
		return fmt.Errorf("%w: %w", engine.ErrRejected, err)
	}
	if err := f.AddErr[btih]; err != nil {
		return err
	}
	if _, ok := f.Torrents[btih]; ok {
		return engine.ErrRejected
	}
	f.Torrents[btih] = engine.Torrent{BTIH: btih, AddedAt: f.now()}
	f.Added = append(f.Added, magnet)
	return nil
}

func (f *Fake) Remove(_ context.Context, btih string, deleteData bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.RemoveErr[btih]; err != nil {
		return err
	}
	if _, ok := f.Torrents[btih]; !ok {
		return nil
	}
	delete(f.Torrents, btih)
	f.Removed = append(f.Removed, btih)
	f.RemovedWithData = append(f.RemovedWithData, deleteData)
	return nil
}

func (f *Fake) Close() error { return nil }

func (f *Fake) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}
