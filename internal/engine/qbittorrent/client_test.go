package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/elboletaire/bookkeeper/internal/app"
	"github.com/elboletaire/bookkeeper/internal/engine"
)

func newServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestLogin(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{name: "ok", status: http.StatusOK, body: "Ok."},
		{name: "fails body", status: http.StatusOK, body: "Fails.", wantErr: ErrUnauthorized},
		{name: "401", status: http.StatusUnauthorized, body: "", wantErr: ErrUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/auth/login" || r.Method != http.MethodPost {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				if err := r.ParseForm(); err != nil {
					t.Error(err)
					return
				}
				if r.PostForm.Get("username") != "u" || r.PostForm.Get("password") != "p" {
					t.Errorf("credentials not sent: %v", r.PostForm)
				}
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			})
			checkErr(t, NewClient(srv.URL, "u", "p").Login(context.Background()), tt.wantErr)
		})
	}
}

func TestListSendsCategoryAndDecodes(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/info" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("category"); got != app.Name {
			t.Errorf("category = %q", got)
		}
		fmt.Fprintf(w, `[
			{"hash":"AAAA","infohash_v1":"","name":"x","category":%[1]q,"state":"stalledUP","progress":1,"total_size":100,"added_on":1700000000},
			{"hash":"bbbb","infohash_v1":"CCCC","name":"y","category":%[1]q,"state":"metaDL","progress":0,"total_size":0,"added_on":0}
		]`, app.Name)
	})
	infos, err := NewClient(srv.URL, "", "").List(context.Background(), app.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 2 {
		t.Fatalf("got %d infos", len(infos))
	}
	if got := infos[0].BTIH(); got != "aaaa" {
		t.Errorf("BTIH() fallback = %q, want hash lowercased", got)
	}
	if got := infos[1].BTIH(); got != "cccc" {
		t.Errorf("BTIH() = %q, want infohash_v1 lowercased", got)
	}
	if infos[0].TotalSize != 100 || infos[0].AddedOn != 1700000000 {
		t.Errorf("decode mismatch: %+v", infos[0])
	}
}

func TestAdd(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{name: "Ok. body", status: http.StatusOK, body: "Ok."},
		{name: "json 202", status: http.StatusAccepted, body: `{"ok":true}`},
		{name: "409 rejected", status: http.StatusConflict, body: "", wantErr: engine.ErrRejected},
		{name: "Fails. body", status: http.StatusOK, body: "Fails.", wantErr: engine.ErrRejected},
		{name: "500 generic", status: http.StatusInternalServerError, body: "boom", wantErr: errAny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v2/torrents/add" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Error(err)
					return
				}
				if got := r.FormValue("urls"); got != "magnet:?xt=urn:btih:abc" {
					t.Errorf("urls = %q", got)
				}
				if got := r.FormValue("category"); got != app.Name {
					t.Errorf("category = %q", got)
				}
				if got := r.FormValue("tags"); got != app.Name {
					t.Errorf("tags = %q", got)
				}
				if _, ok := r.MultipartForm.Value["savepath"]; ok {
					t.Errorf("empty savepath was sent")
				}
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			})
			err := NewClient(srv.URL, "", "").Add(context.Background(), "magnet:?xt=urn:btih:abc", "", app.Name, app.Name)
			checkErr(t, err, tt.wantErr)
		})
	}
}

func TestAddSendsSavePathWhenSet(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		if got := r.FormValue("savepath"); got != "/data/x" {
			t.Errorf("savepath = %q", got)
		}
		io.WriteString(w, "Ok.")
	})
	if err := NewClient(srv.URL, "", "").Add(context.Background(), "magnet:?x", "/data/x", app.Name, app.Name); err != nil {
		t.Fatal(err)
	}
}

func TestDelete(t *testing.T) {
	var calls atomic.Int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v2/torrents/delete" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.PostFormValue("hashes"); got != "h1|h2" {
			t.Errorf("hashes = %q", got)
		}
		if got := r.PostFormValue("deleteFiles"); got != "true" {
			t.Errorf("deleteFiles = %q", got)
		}
	})
	if err := NewClient(srv.URL, "", "").Delete(context.Background(), []string{"h1", "h2"}, true); err != nil {
		t.Fatal(err)
	}
	if err := NewClient(srv.URL, "", "").Delete(context.Background(), nil, false); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("empty hashes sent a request: %d calls", n)
	}
}

func TestEnsureCategoryToleratesConflict(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "created", status: http.StatusOK},
		{name: "exists", status: http.StatusConflict},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/torrents/createCategory" {
					t.Errorf("path = %s", r.URL.Path)
				}
				if got := r.PostFormValue("category"); got != app.Name {
					t.Errorf("category = %q", got)
				}
				w.WriteHeader(tt.status)
			})
			err := NewClient(srv.URL, "", "").EnsureCategory(context.Background(), app.Name)
			if (err != nil) != tt.wantErr {
				t.Fatalf("EnsureCategory() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestReloginAndRetryOnForbidden(t *testing.T) {
	var loggedIn atomic.Bool
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			loggedIn.Store(true)
			io.WriteString(w, "Ok.")
		case "/api/v2/app/version":
			if !loggedIn.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			io.WriteString(w, "v5.3.1\n")
		}
	})
	got, err := NewClient(srv.URL, "u", "p").Version(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != "v5.3.1" {
		t.Errorf("Version() = %q", got)
	}
}

func TestForbiddenWithoutPasswordIsUnauthorized(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := NewClient(srv.URL, "u", "").Version(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error = %v, want ErrUnauthorized", err)
	}
}

func TestPersistentForbiddenAfterReloginIsUnauthorized(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			io.WriteString(w, "Ok.")
			return
		}
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := NewClient(srv.URL, "u", "p").Version(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error = %v, want ErrUnauthorized", err)
	}
}

func TestNonOKErrorCarriesStatusAndBody(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		io.WriteString(w, strings.Repeat("x", 500))
	})
	_, err := NewClient(srv.URL, "", "").Version(context.Background())
	if err == nil || !strings.Contains(err.Error(), "status 418") {
		t.Fatalf("error = %v, want status 418", err)
	}
	if len(err.Error()) > 300 {
		t.Errorf("error body not truncated: %d bytes", len(err.Error()))
	}
}

// errAny marks a case that only needs some error.
var errAny = errors.New("any error")

func checkErr(t *testing.T, got, want error) {
	t.Helper()
	switch {
	case want == nil && got != nil:
		t.Fatalf("unexpected error: %v", got)
	case want == errAny && got == nil:
		t.Fatal("expected an error")
	case want != nil && want != errAny && !errors.Is(got, want):
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func TestDeleteRefusesUnsafeIDs(t *testing.T) {
	tests := []struct {
		name   string
		hashes []string
	}{
		{name: "empty entry", hashes: []string{"h1", ""}},
		{name: "all", hashes: []string{"all"}},
		{name: "ALL in list", hashes: []string{"h1", "All"}},
		{name: "pipe inside entry", hashes: []string{"h1|h2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
			})
			err := NewClient(srv.URL, "", "").Delete(context.Background(), tt.hashes, true)
			if err == nil {
				t.Fatal("expected an error")
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("unsafe delete sent %d requests", n)
			}
		})
	}
}
