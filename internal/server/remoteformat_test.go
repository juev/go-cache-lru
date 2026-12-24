package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/juev/go-cache-lru/internal/cache"
	"github.com/juev/go-cache-lru/internal/codec"
	"github.com/juev/go-cache-lru/internal/storage"
)

func openTestCache(t *testing.T) *cache.Cache {
	t.Helper()
	c, err := cache.Open(cache.Options{Dir: t.TempDir(), MaxSize: 1 << 30, TargetSize: 1 << 29})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func putLocal(t *testing.T, c *cache.Cache, action string, body []byte) cache.Entry {
	t.Helper()
	l := c.NewLease()
	defer l.Release()
	out := sha256.Sum256(body)
	e, err := c.Put(l, []byte(action), out[:], int64(len(body)), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// TestRemoteFormat uploads from a machine with each method and downloads on
// one that compresses nothing itself.
func TestRemoteFormat(t *testing.T) {
	random := make([]byte, 100<<10)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range random {
		random[i] = byte(r.Uint32())
	}
	text := bytes.Repeat([]byte("package main\n"), 10000)
	for _, m := range []codec.Method{codec.None, codec.Zstd, codec.LZ4} {
		for name, body := range map[string][]byte{"empty": {}, "short": []byte("x"), "text": text, "random": random} {
			t.Run(m.String()+"/"+name, func(t *testing.T) {
				b := &memBackend{}
				src := newRemote(b, openTestCache(t), m, t.Logf)
				e := putLocal(t, src.c, "action", body)
				src.upload(upload{action: []byte("action"), output: e.OutputID, size: e.Size})
				stored := b.objects[remoteKey([]byte("action"))]
				if len(stored) == 0 {
					t.Fatalf("not uploaded, objects %d", len(b.objects))
				}
				if name == "text" && m != codec.None && len(stored) > len(body)/10 {
					t.Errorf("%d bytes uploaded for %d", len(stored), len(body))
				}
				if len(stored) > len(body)+200 {
					t.Errorf("%d bytes uploaded for %d: grew", len(stored), len(body))
				}

				dst := newRemote(b, openTestCache(t), codec.None, t.Logf)
				l := dst.c.NewLease()
				defer l.Release()
				got, ok := dst.fetch(l, []byte("action"))
				if !ok || got.Size != int64(len(body)) || !bytes.Equal(got.OutputID, e.OutputID) {
					t.Fatalf("fetch: ok=%v %+v", ok, got)
				}
				mustContain(t, got.Path, body)
			})
		}
	}
}

func TestRemoteBadObjects(t *testing.T) {
	body := bytes.Repeat([]byte("package main\n"), 1000)
	out := sha256.Sum256(body)
	other := sha256.Sum256([]byte("other"))
	var z bytes.Buffer
	if err := codec.Zstd.Compress(&z, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	object := func(out [32]byte, size int, method string, data []byte) []byte {
		return append(fmt.Appendf(nil, "gclru2 %x %d %s\n", out, size, method), data...)
	}
	for name, data := range map[string][]byte{
		"empty":          {},
		"no header":      body,
		"long line":      bytes.Repeat([]byte("x"), 1<<20),
		"bad output":     []byte("gclru2 zz 5 none\nhello"),
		"negative size":  object(out, -1, "none", body),
		"unknown method": object(out, len(body), "brotli", body),
		"wrong hash":     object(other, len(body), "none", body),
		"truncated":      object(out, len(body), "none", body[:100]),
		"truncated zstd": object(out, len(body), "zstd", z.Bytes()[:z.Len()/2]),
		// Decoding must stop at the announced size.
		"more than announced": object(out, 10, "zstd", z.Bytes()),
	} {
		t.Run(name, func(t *testing.T) {
			b := &memBackend{objects: map[string][]byte{remoteKey([]byte("action")): data}}
			r := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
			l := r.c.NewLease()
			defer l.Release()
			if _, ok := r.fetch(l, []byte("action")); ok {
				t.Fatal("hit")
			}
			if k := r.c.Snapshot(); k.Counters.RemoteErrors != 1 || k.Entries != 0 {
				t.Fatalf("%d remote errors, %d entries; want 1 and 0", k.Counters.RemoteErrors, k.Entries)
			}
		})
	}
}

// TestDamagedObjectsKeepRemote checks that objects that arrive but are
// unusable do not make the daemon give up on the remote.
func TestDamagedObjectsKeepRemote(t *testing.T) {
	b := &memBackend{objects: map[string][]byte{remoteKey([]byte("action")): []byte("damaged")}}
	r := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
	l := r.c.NewLease()
	defer l.Release()
	for range 3 * breakerErrors {
		r.fetch(l, []byte("action"))
	}
	if b.gets != 3*breakerErrors {
		t.Fatalf("asked %d times, want %d", b.gets, 3*breakerErrors)
	}
}

// memBackend keeps objects in memory.
type memBackend struct {
	deleteErr, touchErr error

	mu                   sync.Mutex
	objects              map[string][]byte
	modTime              map[string]time.Time
	gets, lists, touches int
}

func (b *memBackend) set(key string, data []byte, mod time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.objects == nil {
		b.objects = make(map[string][]byte)
	}
	if b.modTime == nil {
		b.modTime = make(map[string]time.Time)
	}
	b.objects[key] = data
	b.modTime[key] = mod
}

func (b *memBackend) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.objects)
}

func (b *memBackend) Get(_ context.Context, key string) (*storage.Object, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gets++
	data, ok := b.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return &storage.Object{Size: int64(len(data)), ModTime: b.modTime[key], Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func (b *memBackend) Put(_ context.Context, key string, size int64, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("got %d bytes, announced %d", len(data), size)
	}
	b.set(key, data, time.Now())
	return nil
}

func (b *memBackend) List(_ context.Context, prefix string, fn func(storage.Item) error) error {
	b.mu.Lock()
	b.lists++
	var items []storage.Item
	for key, data := range b.objects {
		if strings.HasPrefix(key, prefix) {
			items = append(items, storage.Item{Key: key, Size: int64(len(data)), ModTime: b.modTime[key]})
		}
	}
	b.mu.Unlock()
	for _, it := range items {
		if err := fn(it); err != nil {
			return err
		}
	}
	return nil
}

func (b *memBackend) Delete(_ context.Context, key string) error {
	if b.deleteErr != nil {
		return b.deleteErr
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, key)
	return nil
}

func (b *memBackend) Touch(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.touches++
	return b.touchErr
}

func (b *memBackend) Close() error { return nil }

func mustContain(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s has %d bytes, want %d: %v", path, len(got), len(want), err)
	}
}
