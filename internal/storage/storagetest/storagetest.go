// Package storagetest checks that a storage driver behaves as the cache
// expects.
package storagetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/juev/go-cache-lru/internal/storage"
)

// FileURL returns the file URL of the directory dir: file:///tmp/x, or
// file:///C:/x on Windows.
func FileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

// Run exercises b, which must be empty.
func Run(t *testing.T, b storage.Backend) {
	t.Helper()
	ctx := context.Background()
	const key = "v2/ab/abcdef"

	if _, err := b.Get(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("get missing: %v, want ErrNotFound", err)
	}
	// Each put replaces the object before.
	for _, body := range [][]byte{[]byte("first"), bytes.Repeat([]byte("x"), 1<<20), []byte("last")} {
		// Hide the type: the cache passes readers that cannot seek.
		if err := b.Put(ctx, key, int64(len(body)), io.MultiReader(bytes.NewReader(body))); err != nil {
			t.Fatalf("put %d bytes: %v", len(body), err)
		}
		obj, err := b.Get(ctx, key)
		if err != nil {
			t.Fatalf("get after put: %v", err)
		}
		got, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, body) || obj.Size != int64(len(body)) {
			t.Fatalf("get returned size %d, %d bytes; want %d", obj.Size, len(got), len(body))
		}
	}
	if err := b.Put(ctx, "v2/cd/short", 10, strings.NewReader("short")); err == nil {
		t.Error("put of a body shorter than its size: want an error")
	}
	if _, err := b.Get(ctx, "v2/cd/short"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("incomplete object is visible: %v", err)
	}

	// Touch must move the modification time and keep the object. Some
	// storages count in seconds.
	before, err := b.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	_ = before.Body.Close()
	if d := time.Since(before.ModTime); d < -time.Minute || d > time.Minute {
		t.Errorf("modification time %v is off by %v", before.ModTime, d)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := b.Touch(ctx, key); err != nil {
		t.Fatalf("touch: %v", err)
	}
	after, err := b.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(after.Body)
	_ = after.Body.Close()
	if err != nil || string(got) != "last" || !after.ModTime.After(before.ModTime) {
		t.Fatalf("after touch: %q, %v; modified %v, before %v", got, err, after.ModTime, before.ModTime)
	}

	if err := b.Touch(ctx, "v2/ab/missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("touch of a missing object: %v, want ErrNotFound", err)
	}

	for _, k := range []string{"v2/ab/ab01", "v2/ef/ef01", "other/ab/ab02"} {
		if err := b.Put(ctx, k, int64(len(k)), strings.NewReader(k)); err != nil {
			t.Fatal(err)
		}
	}
	list := func(prefix string) map[string]int64 {
		t.Helper()
		sizes := make(map[string]int64)
		if err := b.List(ctx, prefix, func(it storage.Item) error {
			sizes[it.Key] = it.Size
			if d := time.Since(it.ModTime); d < -time.Minute || d > time.Minute {
				t.Errorf("%s: modification time %v is off by %v", it.Key, it.ModTime, d)
			}
			return nil
		}); err != nil {
			t.Fatalf("list: %v", err)
		}
		return sizes
	}
	if got, want := list("v2/"), map[string]int64{key: 4, "v2/ab/ab01": 10, "v2/ef/ef01": 10}; !maps.Equal(got, want) {
		t.Errorf("list: %v, want %v", got, want)
	}
	if got := list("missing/"); len(got) != 0 {
		t.Errorf("list of a missing prefix: %v", got)
	}
	stop := errors.New("stop")
	if err := b.List(ctx, "v2/", func(storage.Item) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("list returned %v, want the error of the callback", err)
	}

	for range 2 { // the second time it is already gone
		if err := b.Delete(ctx, key); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if _, err := b.Get(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("get after delete: %v, want ErrNotFound", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}
