package qbittorrent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/elboletaire/bookkeeper/internal/app"
)

const (
	ourBTIH  = "1111111111111111111111111111111111111111"
	foreignH = "2222222222222222222222222222222222222222"
)

// fakeWebUI serves just enough of the WebUI API for the engine. ignoreCategory makes
// torrents/info return every torrent, to check the engine's own category guard.
type fakeWebUI struct {
	mu             sync.Mutex
	infos          []Info
	ignoreCategory bool
	deletes        []string // "hashes|deleteFiles"
	added          []string
	categories     []string
}

func (f *fakeWebUI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/app/version":
			io.WriteString(w, "v5.3.1")
		case "/api/v2/torrents/info":
			out := f.infos
			if !f.ignoreCategory {
				out = nil
				for _, i := range f.infos {
					if i.Category == r.URL.Query().Get("category") {
						out = append(out, i)
					}
				}
			}
			if err := json.NewEncoder(w).Encode(out); err != nil {
				t.Error(err)
			}
		case "/api/v2/torrents/delete":
			f.deletes = append(f.deletes, r.PostFormValue("hashes")+"|"+r.PostFormValue("deleteFiles"))
		case "/api/v2/torrents/add":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			f.added = append(f.added, r.FormValue("urls")+"|"+r.FormValue("savepath")+"|"+r.FormValue("category")+"|"+r.FormValue("tags"))
			io.WriteString(w, "Ok.")
		case "/api/v2/torrents/createCategory":
			f.categories = append(f.categories, r.PostFormValue("category"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func newFakeEngine(t *testing.T, f *fakeWebUI) *Engine {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	e, err := New(context.Background(), Options{URL: srv.URL, SavePath: "/data/x"})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestNewEnsuresCategory(t *testing.T) {
	f := &fakeWebUI{}
	newFakeEngine(t, f)
	if len(f.categories) != 1 || f.categories[0] != app.Name {
		t.Errorf("categories = %v, want [%s]", f.categories, app.Name)
	}
}

func TestNewFailsWhenUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := New(context.Background(), Options{URL: url}); err == nil {
		t.Fatal("expected an error for an unreachable WebUI")
	}
}

func TestNewLogsInWhenPasswordSet(t *testing.T) {
	f := &fakeWebUI{}
	h := f.handler(t)
	var loggedIn bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			loggedIn = true
			io.WriteString(w, "Ok.")
			return
		}
		if !loggedIn {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	if _, err := New(context.Background(), Options{URL: srv.URL, Username: "u", Password: "p"}); err != nil {
		t.Fatal(err)
	}
	if !loggedIn {
		t.Fatal("expected a login")
	}
}

func TestListMapsFields(t *testing.T) {
	f := &fakeWebUI{infos: []Info{
		{Hash: foreignH, InfoHashV1: ourBTIH, Name: "done", Category: app.Name, State: "uploading", Progress: 1, TotalSize: 42, AddedOn: 1700000000},
		{Hash: "x", InfoHashV1: foreignH, Name: "meta", Category: app.Name, State: "metaDL", Progress: 1},
	}}
	e := newFakeEngine(t, f)
	got, err := e.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d torrents", len(got))
	}
	if got[0].BTIH != ourBTIH || got[0].SizeBytes != 42 || !got[0].Complete || got[0].AddedAt.Unix() != 1700000000 {
		t.Errorf("mapping mismatch: %+v", got[0])
	}
	if got[1].Complete {
		t.Errorf("metaDL torrent reported complete: %+v", got[1])
	}
	if !got[1].AddedAt.IsZero() {
		t.Errorf("AddedAt should be zero when added_on is 0")
	}
}

func TestAddUsesCategoryAndSavePath(t *testing.T) {
	f := &fakeWebUI{}
	e := newFakeEngine(t, f)
	magnet := "magnet:?xt=urn:btih:" + ourBTIH
	if err := e.Add(context.Background(), magnet); err != nil {
		t.Fatal(err)
	}
	want := magnet + "|/data/x|" + app.Name + "|" + app.Name
	if len(f.added) != 1 || f.added[0] != want {
		t.Errorf("added = %v, want [%s]", f.added, want)
	}
}

func TestRemoveDeletesOwnedTorrentByQBittorrentID(t *testing.T) {
	// The qBittorrent ID differs from the infohash, so Remove must delete by ID.
	f := &fakeWebUI{infos: []Info{
		{Hash: foreignH, InfoHashV1: ourBTIH, Category: app.Name},
	}}
	e := newFakeEngine(t, f)
	if err := e.Remove(context.Background(), ourBTIH, true); err != nil {
		t.Fatal(err)
	}
	if len(f.deletes) != 1 || f.deletes[0] != foreignH+"|true" {
		t.Errorf("deletes = %v, want [%s|true]", f.deletes, foreignH)
	}
}

// Remove must never delete a torrent outside app.Name, even when the WebUI
// ignores the category filter and returns a matching infohash from another category.
func TestRemoveNeverDeletesForeignCategory(t *testing.T) {
	tests := []struct {
		name           string
		ignoreCategory bool
	}{
		{name: "server filters category", ignoreCategory: false},
		{name: "server ignores category filter", ignoreCategory: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeWebUI{
				ignoreCategory: tt.ignoreCategory,
				infos: []Info{
					{Hash: foreignH, InfoHashV1: ourBTIH, Name: "user's own", Category: "movies"},
				},
			}
			e := newFakeEngine(t, f)
			if err := e.Remove(context.Background(), ourBTIH, true); err != nil {
				t.Fatal(err)
			}
			if len(f.deletes) != 0 {
				t.Fatalf("foreign torrent deleted: %v", f.deletes)
			}
		})
	}
}

func TestRemoveUnknownIsNoop(t *testing.T) {
	f := &fakeWebUI{infos: []Info{{Hash: "h", InfoHashV1: foreignH, Category: app.Name}}}
	e := newFakeEngine(t, f)
	if err := e.Remove(context.Background(), ourBTIH, false); err != nil {
		t.Fatal(err)
	}
	if len(f.deletes) != 0 {
		t.Fatalf("unexpected deletes: %v", f.deletes)
	}
}

func TestRemoveMatchesUppercaseBTIH(t *testing.T) {
	f := &fakeWebUI{infos: []Info{{Hash: foreignH, InfoHashV1: strings.ToUpper(ourBTIH), Category: app.Name}}}
	e := newFakeEngine(t, f)
	if err := e.Remove(context.Background(), ourBTIH, false); err != nil {
		t.Fatal(err)
	}
	if len(f.deletes) != 1 || f.deletes[0] != foreignH+"|false" {
		t.Errorf("deletes = %v", f.deletes)
	}
}

func TestCloseIsNoop(t *testing.T) {
	if err := (&Engine{}).Close(); err != nil {
		t.Fatal(err)
	}
}

// A WebUI may return subcategories or ignore the filter; List must still count only our category.
func TestListSkipsForeignCategories(t *testing.T) {
	f := &fakeWebUI{
		ignoreCategory: true,
		infos: []Info{
			{Hash: ourBTIH, Name: "ours", Category: app.Name, Progress: 1},
			{Hash: foreignH, Name: "sub", Category: app.Name + "/x", Progress: 1},
			{Hash: "3333333333333333333333333333333333333333", Name: "user", Category: "movies", Progress: 1},
		},
	}
	e := newFakeEngine(t, f)
	got, err := e.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "ours" {
		t.Fatalf("List() = %+v, want only the app category", got)
	}
}

func TestRemoveRefusesInvalidQBittorrentID(t *testing.T) {
	f := &fakeWebUI{infos: []Info{
		{Hash: "all", InfoHashV1: ourBTIH, Name: "odd", Category: app.Name},
	}}
	e := newFakeEngine(t, f)
	if err := e.Remove(context.Background(), ourBTIH, true); err == nil {
		t.Fatal("expected an error for a non-ID hash")
	}
	if len(f.deletes) != 0 {
		t.Fatalf("unexpected deletes: %v", f.deletes)
	}
}
