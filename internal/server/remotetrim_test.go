package server

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/juev/go-cache-lru/internal/codec"
	"github.com/juev/go-cache-lru/internal/storage"
)

// oldObjects fills b with n objects of 100 bytes, the first being the least
// recently used.
func oldObjects(b *memBackend, n int) {
	for i := range n {
		b.set(remoteKey([]byte{byte(i), 1}), make([]byte, 100), time.Now().Add(time.Duration(i-n)*time.Hour))
	}
}

func TestRemoteTrimLRU(t *testing.T) {
	b := &memBackend{}
	oldObjects(b, 10)
	foreign := []string{"v2/readme", "v2/ab/notes.txt", "v2/ab/cdef", "v2/ab/c", "other/ab/abcd"}
	for _, key := range foreign {
		b.set(key, make([]byte, 5000), time.Time{})
	}
	r := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
	if _, err := r.trim(context.Background()); !errors.Is(err, errNoRemoteLimit) || b.len() != 15 {
		t.Fatalf("trim without a limit: %v, %d objects left", err, b.len())
	}
	r.maxSize = 1000
	if res, err := r.trim(context.Background()); err != nil || res.Entries != 0 || res.Size != 1000 {
		t.Fatalf("at the limit: %+v, %v", res, err)
	}
	r.maxSize = 750
	res, err := r.trim(context.Background())
	if err != nil || res != (CleanResult{Entries: 4, Bytes: 400, Size: 600}) {
		t.Fatalf("above the limit: %+v, %v; want 4 of 10 removed", res, err)
	}
	for i := range 10 {
		if _, ok := b.objects[remoteKey([]byte{byte(i), 1})]; ok != (i >= 4) {
			t.Errorf("object %d present: %v", i, ok)
		}
	}
	for _, key := range foreign {
		if _, ok := b.objects[key]; !ok {
			t.Errorf("deleted foreign object %s", key)
		}
	}
}

func TestTwoTrimmers(t *testing.T) {
	b := &memBackend{}
	oldObjects(b, 200)
	var wg sync.WaitGroup
	for range 2 {
		r := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
		r.maxSize = 10000
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.trim(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := b.len(); n != 80 {
		t.Fatalf("%d objects left, want 80 as after one run", n)
	}
}

func TestTrimStopsOnError(t *testing.T) {
	b := &memBackend{deleteErr: errors.New("access denied")}
	oldObjects(b, 200)
	r := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
	r.maxSize = 10000
	res, err := r.trim(context.Background())
	if !errors.Is(err, b.deleteErr) || res.Entries != 0 || res.Size != 20000 {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestTrimIfDue(t *testing.T) {
	b := &memBackend{}
	r := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
	r.trimIfDue(time.Now())
	if r.trims.Wait(); b.lists != 0 {
		t.Fatal("trimmed without a limit")
	}
	r.maxSize = 1
	now := time.Now()
	for range 3 {
		r.trimIfDue(now)
	}
	if r.trims.Wait(); b.lists != 1 {
		t.Fatalf("%d runs, want 1", b.lists)
	}
	// A new daemon goes by the stamp file.
	stamp := filepath.Join(r.c.StateDir(), "remote-trim")
	r.nextTrim = time.Time{}
	r.trimIfDue(now)
	if r.trims.Wait(); b.lists != 1 {
		t.Fatal("ran again after a restart")
	}
	old := now.Add(-trimInterval)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	r.nextTrim = time.Time{}
	r.trimIfDue(now)
	if r.trims.Wait(); b.lists != 2 {
		t.Fatalf("%d runs after the interval, want 2", b.lists)
	}
}

// A failed run must not count as done.
func TestTrimRetries(t *testing.T) {
	b := &memBackend{deleteErr: errors.New("connection lost")}
	oldObjects(b, 10)
	r := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
	r.maxSize = 500
	now := time.Now()
	r.trimIfDue(now)
	r.trims.Wait()
	b.deleteErr = nil
	r.trimIfDue(now.Add(trimInterval / 2))
	if r.trims.Wait(); b.len() != 4 {
		t.Fatalf("%d objects left, want 4", b.len())
	}
}

// hungList is a remote whose listing ignores its context, as a network
// share does.
type hungList struct {
	memBackend
	started, release chan struct{}
}

func (b *hungList) List(context.Context, string, func(storage.Item) error) error {
	close(b.started)
	<-b.release
	return nil
}

func TestShutdownDuringRemoteTrim(t *testing.T) {
	b := &hungList{started: make(chan struct{}), release: make(chan struct{})}
	defer close(b.release)
	s := New(Options{Cache: openTestCache(t), Remote: b, RemoteMaxSize: 1, DrainTimeout: 100 * time.Millisecond, Logf: t.Logf})
	dir, err := os.MkdirTemp("", "trim") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(context.Background(), ln) }()
	conn, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, `{"ID":1,"Command":"x-remote-trim"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	<-b.started
	s.Shutdown()
	select {
	case <-served:
	case <-time.After(abandonTimeout + 10*time.Second):
		t.Fatal("the server waits for the trim")
	}
}

func TestRemoteHitTouches(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		err  error
		want int
	}{
		{time.Hour, nil, 0},
		{25 * time.Hour, nil, 1},
		{25 * time.Hour, errors.New("read-only"), 1},
	} {
		b := &memBackend{touchErr: tc.err}
		src := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
		e := putLocal(t, src.c, "action", []byte("body"))
		src.upload(upload{action: []byte("action"), output: e.OutputID, size: e.Size})
		b.modTime[remoteKey([]byte("action"))] = time.Now().Add(-tc.age)

		dst := newRemote(b, openTestCache(t), codec.Zstd, t.Logf)
		l := dst.c.NewLease()
		if _, ok := dst.fetch(l, []byte("action")); !ok {
			t.Fatal("miss")
		}
		l.Release()
		dst.close(5 * time.Second) // flushes the queue
		if b.touches != tc.want {
			t.Errorf("age %v: touched %d times, want %d", tc.age, b.touches, tc.want)
		}
	}
}
