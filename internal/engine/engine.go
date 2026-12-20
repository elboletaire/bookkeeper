// Package engine is the seam between the curator and whatever holds the
// torrents: the embedded client or an existing qBittorrent.
package engine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// ErrRejected: the engine refused the magnet (duplicate, invalid, or already present outside our control).
var ErrRejected = errors.New("engine: torrent rejected")

type Torrent struct {
	BTIH      string // lowercase 40-hex v1 infohash
	Name      string
	SizeBytes int64   // full size; <=0 until metadata is known
	Progress  float64 // 0..1
	Complete  bool
	AddedAt   time.Time // zero when unknown
}

// Engine only ever reports and touches torrents this tool added.
type Engine interface {
	List(ctx context.Context) ([]Torrent, error)
	Add(ctx context.Context, magnet string) error
	Remove(ctx context.Context, btih string, deleteData bool) error
	Close() error
}

const btihPrefix = "urn:btih:"

// BTIHFromMagnet extracts the lowercase hex v1 infohash from a magnet's xt=urn:btih: parameter.
func BTIHFromMagnet(magnet string) (string, error) {
	u, err := url.Parse(magnet)
	if err != nil {
		return "", fmt.Errorf("parse magnet: %w", err)
	}
	if u.Scheme != "magnet" {
		return "", errors.New("not a magnet link")
	}
	for _, xt := range u.Query()["xt"] {
		lower := strings.ToLower(xt)
		if !strings.HasPrefix(lower, btihPrefix) {
			continue
		}
		h := lower[len(btihPrefix):]
		if !ValidBTIH(h) {
			return "", fmt.Errorf("invalid btih %q", h)
		}
		return h, nil
	}
	return "", errors.New("magnet has no xt=urn:btih: parameter")
}

// ValidBTIH reports whether s is a 40-char hex v1 infohash, in either case.
// Callers use it before building paths from the value, so it must reject anything else.
func ValidBTIH(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
