// Package storagetest checks that a storage driver behaves as the cache
// expects.
package storagetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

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
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}
