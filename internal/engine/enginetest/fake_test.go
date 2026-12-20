package enginetest

import (
	"context"
	"errors"
	"testing"

	"github.com/elboletaire/bookkeeper/internal/engine"
)

const (
	hashA = "e88eeb51f766be3ba91622f5a6a97a59e4a6bfa4"
	hashB = "0123456789abcdef0123456789abcdef01234567"
)

func magnet(h string) string { return "magnet:?xt=urn:btih:" + h }

func TestFakeAddRemoveList(t *testing.T) {
	ctx := context.Background()
	f := New()

	if err := f.Add(ctx, magnet(hashA)); err != nil {
		t.Fatal(err)
	}
	if err := f.Add(ctx, magnet(hashA)); !errors.Is(err, engine.ErrRejected) {
		t.Fatalf("duplicate add: got %v, want ErrRejected", err)
	}
	if err := f.Add(ctx, "not a magnet"); !errors.Is(err, engine.ErrRejected) {
		t.Fatalf("garbage add: got %v, want ErrRejected", err)
	}

	list, err := f.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].BTIH != hashA {
		t.Fatalf("list = %+v, want only %s", list, hashA)
	}

	if err := f.Remove(ctx, hashA, true); err != nil {
		t.Fatal(err)
	}
	list, _ = f.List(ctx)
	if len(list) != 0 {
		t.Fatalf("list after remove = %+v, want empty", list)
	}
	if len(f.Removed) != 1 || !f.RemovedWithData[0] {
		t.Fatalf("removal not recorded: %v %v", f.Removed, f.RemovedWithData)
	}
}

func TestFakeAddErrAndListErr(t *testing.T) {
	ctx := context.Background()
	f := New()
	boom := errors.New("boom")
	f.AddErr[hashA] = boom
	if err := f.Add(ctx, magnet(hashA)); !errors.Is(err, boom) {
		t.Fatalf("add: got %v, want boom", err)
	}

	f.ListErr = boom
	if _, err := f.List(ctx); !errors.Is(err, boom) {
		t.Fatalf("list: got %v, want boom", err)
	}
}

func TestFakeRemoveErr(t *testing.T) {
	ctx := context.Background()
	f := New()
	if err := f.Add(ctx, magnet(hashA)); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	f.RemoveErr[hashA] = boom
	if err := f.Remove(ctx, hashA, true); !errors.Is(err, boom) {
		t.Fatalf("remove: got %v, want boom", err)
	}
	if len(f.Removed) != 0 || len(f.Torrents) != 1 {
		t.Fatalf("failed remove must record nothing: removed=%v torrents=%d", f.Removed, len(f.Torrents))
	}
}

func TestValidBTIH(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"lowercase", hashA, true},
		{"uppercase", "E88EEB51F766BE3BA91622F5A6A97A59E4A6BFA4", true},
		{"39 chars", hashA[:39], false},
		{"non hex", "zz" + hashA[2:], false},
		{"path traversal", "../../etc", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := engine.ValidBTIH(tt.in); got != tt.want {
				t.Fatalf("ValidBTIH(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestBTIHFromMagnet(t *testing.T) {
	tests := []struct {
		name    string
		magnet  string
		want    string
		wantErr bool
	}{
		{"valid", magnet(hashA), hashA, false},
		{"uppercase hex is lowercased", magnet("E88EEB51F766BE3BA91622F5A6A97A59E4A6BFA4"), hashA, false},
		{"trackers after xt", magnet(hashA) + "&dn=x&tr=udp%3A%2F%2Fexample.org%3A1%2Fannounce", hashA, false},
		{"missing xt", "magnet:?dn=x", "", true},
		{"wrong length", magnet("abc123"), "", true},
		{"non hex", magnet("zz" + hashA[2:]), "", true},
		{"not a magnet scheme", "https://example.org/?xt=urn:btih:" + hashA, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := engine.BTIHFromMagnet(tt.magnet)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("btih = %q, want %q", got, tt.want)
			}
		})
	}
}
