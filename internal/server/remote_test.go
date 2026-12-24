package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/juev/go-cache-lru/internal/cache"
	"github.com/juev/go-cache-lru/internal/codec"
	"github.com/juev/go-cache-lru/internal/storage"
)

// fakeBackend answers with the functions a test sets.
type fakeBackend struct {
	get func(ctx context.Context) (*storage.Object, error)
	put func(ctx context.Context) error
}

func (f *fakeBackend) Get(ctx context.Context, _ string) (*storage.Object, error) { return f.get(ctx) }

func (f *fakeBackend) Put(ctx context.Context, _ string, _ int64, _ io.Reader) error {
	return f.put(ctx)
}

func (f *fakeBackend) Close() error { return nil }

func openRemote(t *testing.T, b storage.Backend) *remote {
	t.Helper()
	c, err := cache.Open(cache.Options{Dir: t.TempDir(), MaxSize: 1 << 30, TargetSize: 1 << 29})
	if err != nil {
		t.Fatal(err)
	}
	r := newRemote(b, c, codec.Zstd, t.Logf)
	t.Cleanup(func() {
		r.close(time.Second)
		_ = c.Close()
	})
	return r
}

func testObject(body []byte) *storage.Object {
	data := append(remoteHeader(outputOf(body), int64(len(body)), codec.None), body...)
	return &storage.Object{Size: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data))}
}

func outputOf(body []byte) []byte {
	out := sha256.Sum256(body)
	return out[:]
}

// hungReader blocks like a file on a network share that went away.
type hungReader struct{ release <-chan struct{} }

func (h hungReader) Read([]byte) (int, error) { <-h.release; return 0, io.EOF }

// TestFetchAbandonsHungBackend checks that a backend that ignores its
// context holds up a get only until the timeout.
func TestFetchAbandonsHungBackend(t *testing.T) {
	for _, where := range []string{"get", "body"} {
		t.Run(where, func(t *testing.T) {
			release := make(chan struct{})
			r := openRemote(t, &fakeBackend{get: func(context.Context) (*storage.Object, error) {
				if where == "get" {
					<-release
					return testObject([]byte("late")), nil
				}
				o := testObject([]byte("late"))
				o.Body = io.NopCloser(hungReader{release})
				return o, nil
			}})
			defer close(release)
			r.getTimeout = 50 * time.Millisecond
			l := r.c.NewLease()
			defer l.Release()
			start := time.Now()
			if _, ok := r.fetch(l, []byte("action")); ok {
				t.Fatal("hit from a hung backend")
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("fetch took %v", d)
			}
			if n := r.c.Counters().RemoteErrors.Load(); n != 1 {
				t.Fatalf("%d remote errors, want 1", n)
			}
		})
	}
}

// TestDeadRemoteIsSkipped checks that lookups stop asking a remote that
// keeps failing.
func TestDeadRemoteIsSkipped(t *testing.T) {
	calls := 0
	r := openRemote(t, &fakeBackend{get: func(context.Context) (*storage.Object, error) {
		calls++
		return nil, errors.New("down")
	}})
	l := r.c.NewLease()
	defer l.Release()
	for range 20 {
		if _, ok := r.fetch(l, []byte("action")); ok {
			t.Fatal("hit from a dead remote")
		}
	}
	if calls != breakerErrors {
		t.Fatalf("asked %d times, want %d", calls, breakerErrors)
	}
}

// TestPutErrorsDoNotStopGets checks that read-only credentials, which fail
// every upload, leave downloads working.
func TestPutErrorsDoNotStopGets(t *testing.T) {
	r := openRemote(t, &fakeBackend{
		get: func(context.Context) (*storage.Object, error) { return testObject([]byte("shared")), nil },
		put: func(context.Context) error { return errors.New("access denied") },
	})
	l := r.c.NewLease()
	defer l.Release()
	e := putLocal(t, r.c, "a1", []byte("local"))
	for range 2 * breakerErrors {
		r.upload(upload{action: []byte("a1"), output: e.OutputID, size: e.Size})
	}
	if n := r.c.Counters().RemoteErrors.Load(); n != 2*breakerErrors {
		t.Fatalf("%d remote errors, want %d", n, 2*breakerErrors)
	}
	if _, ok := r.fetch(l, []byte("a2")); !ok {
		t.Fatal("failed uploads disabled downloads")
	}
}
