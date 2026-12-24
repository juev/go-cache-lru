package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/juev/go-cache-lru/internal/codec"
)

const objSize = 100 << 10 // 25 blocks, one or two when compressed

func openCompressed(t *testing.T, dir string, maxSize, target int64, m codec.Method) *Cache {
	t.Helper()
	clk := &clock{t: time.Now().Add(-time.Hour)}
	c, err := Open(Options{Dir: dir, MaxSize: maxSize, TargetSize: target, Compression: m, Now: clk.Now, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func randomBody(i, n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(uint64(i), 0))
	for j := range b {
		b[j] = byte(r.Uint32())
	}
	return b
}

// fill puts n objects of objSize, the last one being the most recent.
func fill(t *testing.T, c *Cache, n int, mk func(i, n int) []byte) {
	t.Helper()
	l := c.NewLease()
	defer l.Release()
	for i := range n {
		put(t, c, l, action(i), mk(i, objSize))
	}
}

// checkSize compares the accounted size with the files on disk.
func checkSize(t *testing.T, c *Cache) {
	t.Helper()
	var want int64
	for _, suffix := range suffixes {
		files, _ := filepath.Glob(filepath.Join(c.Dir(), "*", "*"+suffix))
		for _, f := range files {
			info, err := os.Stat(f)
			if err != nil {
				t.Fatal(err)
			}
			want += usage(info.Size())
		}
	}
	if got := c.Size(); got != want {
		t.Errorf("accounted size %d, files use %d", got, want)
	}
}

func files(t *testing.T, c *Cache, m codec.Method) int {
	t.Helper()
	f, err := filepath.Glob(filepath.Join(c.Dir(), "*", "*"+suffixes[m]))
	if err != nil {
		t.Fatal(err)
	}
	return len(f)
}

func TestCompressBeforeEvict(t *testing.T) {
	for _, m := range []codec.Method{codec.Zstd, codec.LZ4} {
		t.Run(m.String(), func(t *testing.T) {
			const n = 40
			c := openCompressed(t, t.TempDir(), n*objSize*3/4, n*objSize/2, m)
			fill(t, c, n, body)
			c.shrinkIfNeeded(context.Background())
			s := c.Snapshot()
			if s.Entries != n || s.Counters.Evictions != 0 {
				t.Fatalf("%d of %d entries left, %d evictions", s.Entries, n, s.Counters.Evictions)
			}
			if s.Compressed == 0 || s.CompressedSize >= s.CompressedFrom/4 || s.Size > c.opts.TargetSize {
				t.Fatalf("snapshot after compression: %+v", s)
			}
			checkSize(t, c)
			l := c.NewLease()
			for i := range n {
				mustHit(t, c, l, action(i), body(i, objSize))
			}
			if k := files(t, c, m); k != 0 {
				t.Fatalf("%d compressed files left next to the restored ones", k)
			}
			l.Release()
			checkSize(t, c)
		})
	}
}

func TestEvictAfterCompress(t *testing.T) {
	const n = 40
	c := openCompressed(t, t.TempDir(), n*objSize*3/4, n*objSize/2, codec.Zstd)
	fill(t, c, n, randomBody)
	c.shrinkIfNeeded(context.Background())
	if s := c.Snapshot(); s.Size > c.opts.TargetSize || s.Compressed != 0 || s.Counters.Evictions == 0 {
		t.Fatalf("incompressible objects: %+v", s)
	}
	mustMiss(t, c, action(0))
	l := c.NewLease()
	defer l.Release()
	mustHit(t, c, l, action(n-1), randomBody(n-1, objSize))
	checkSize(t, c)
}

func TestHotHalfStaysRaw(t *testing.T) {
	const n = 40
	target := int64(20 * usage(objSize))
	c := openCompressed(t, t.TempDir(), 2*target, target, codec.Zstd)
	fill(t, c, n, body)
	c.compressCold(context.Background(), 0) // as much as allowed
	if raw := files(t, c, codec.None); raw != 10 {
		t.Fatalf("%d raw objects, want the 10 that fill half of the target size", raw)
	}
	for i := n - 10; i < n; i++ {
		sum := sha256.Sum256(body(i, objSize))
		if !fileExists(c.blobPath(hex.EncodeToString(sum[:]))) {
			t.Errorf("recently used object %d was compressed", i)
		}
	}
}

// TestSwitchMethod reopens a cache with other settings: what is compressed
// must stay readable, with the index and without it.
func TestSwitchMethod(t *testing.T) {
	const n = 20
	dir := t.TempDir()
	c := openCompressed(t, dir, 1<<30, 5*objSize, codec.Zstd)
	fill(t, c, n, body)
	c.compressCold(context.Background(), 0)
	compressed := files(t, c, codec.Zstd)
	if compressed == 0 {
		t.Fatal("nothing compressed")
	}
	size := c.Size()
	for _, m := range []codec.Method{codec.None, codec.LZ4} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		c = openCompressed(t, dir, 1<<30, 5*objSize, m)
		if s := c.Snapshot(); s.Entries != n || s.Compressed != compressed || s.Size != size {
			t.Fatalf("reopened with %s: %+v; want %d entries, %d compressed, size %d", m, s, n, compressed, size)
		}
		// The next round finds the sizes on disk.
		if _, err := c.idx.db.Exec("DELETE FROM compressed"); err != nil {
			t.Fatal(err)
		}
	}
	l := c.NewLease()
	defer l.Release()
	for i := range n {
		mustHit(t, c, l, action(i), body(i, objSize))
	}
}

func TestPutOfCompressedObject(t *testing.T) {
	c := openCompressed(t, t.TempDir(), 1<<30, 1000, codec.Zstd)
	fill(t, c, 2, body)
	c.compressCold(context.Background(), 0)
	if files(t, c, codec.Zstd) != 2 {
		t.Fatal("not compressed")
	}
	l := c.NewLease()
	defer l.Release()
	e := put(t, c, l, action(100), body(0, objSize))
	if got, err := os.ReadFile(e.Path); err != nil || !bytes.Equal(got, body(0, objSize)) {
		t.Fatalf("put returned an unusable file: %v", err)
	}
	if n := files(t, c, codec.Zstd); n != 1 {
		t.Fatalf("%d compressed files, want 1", n)
	}
	mustHit(t, c, l, action(0), body(0, objSize))
	checkSize(t, c)
}

// TestOpenWithBothFiles covers a crash between writing one form of an
// object and removing the other.
func TestOpenWithBothFiles(t *testing.T) {
	dir := t.TempDir()
	c := openCompressed(t, dir, 1<<30, 1000, codec.Zstd)
	fill(t, c, 1, body)
	c.compressCold(context.Background(), 0)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body(0, objSize))
	if err := os.WriteFile(c.blobPath(hex.EncodeToString(sum[:])), body(0, objSize), 0o644); err != nil {
		t.Fatal(err)
	}
	c = openCompressed(t, dir, 1<<30, 1000, codec.Zstd)
	if files(t, c, codec.None) != 1 || files(t, c, codec.Zstd) != 0 {
		t.Fatal("want only the raw file")
	}
	checkSize(t, c)
	l := c.NewLease()
	defer l.Release()
	mustHit(t, c, l, action(0), body(0, objSize))
}

func TestCorruptCompressedObject(t *testing.T) {
	c := openCompressed(t, t.TempDir(), 1<<30, 1000, codec.Zstd)
	fill(t, c, 1, body)
	c.compressCold(context.Background(), 0)
	found, _ := filepath.Glob(filepath.Join(c.Dir(), "*", "*"+suffixes[codec.Zstd]))
	if len(found) != 1 {
		t.Fatalf("compressed files: %q", found)
	}
	if err := os.WriteFile(found[0], []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustMiss(t, c, action(0))
	if s := c.Snapshot(); s.Entries != 0 || s.Size != 0 {
		t.Fatalf("damaged object kept: %+v", s)
	}
}

func TestPinnedObjectsStayRaw(t *testing.T) {
	c := openCompressed(t, t.TempDir(), 1<<30, 1000, codec.Zstd)
	l := c.NewLease()
	e := put(t, c, l, action(0), body(0, objSize))
	c.compressCold(context.Background(), 0)
	if !fileExists(e.Path) {
		t.Fatal("compressed an object in use")
	}
	l.Release()
}

// TestGetDuringCompression gets, puts and evicts objects while others are
// compressed: every returned file must stay complete until its lease ends.
func TestGetDuringCompression(t *testing.T) {
	const n = 16
	c := openCompressed(t, t.TempDir(), 1<<30, 1000, codec.Zstd)
	fill(t, c, n, body)
	stop := make(chan struct{})
	var bg, wg sync.WaitGroup
	bg.Add(1)
	go func() {
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				c.compressCold(context.Background(), 0)
			}
		}
	}()
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range 200 {
				i := (w + r) % n
				want := body(i, objSize)
				l := c.NewLease()
				var path string
				if w == 0 {
					out := sha256.Sum256(want)
					e, err := c.Put(l, action(i), out[:], objSize, bytes.NewReader(want))
					if err != nil {
						t.Error(err)
					}
					path = e.Path
				} else {
					e, ok, err := c.Get(l, action(i))
					if err != nil || !ok {
						t.Errorf("get %d: ok=%v err=%v", i, ok, err)
					}
					path = e.Path
				}
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
					t.Errorf("object %d: %d bytes, %v", i, len(got), err)
				}
				l.Release()
			}
		}()
	}
	wg.Wait()
	close(stop)
	bg.Wait()
	checkSize(t, c)
}

// TestOpenPacked opens objects for upload in every form they can have.
func TestOpenPacked(t *testing.T) {
	c := openCompressed(t, t.TempDir(), 1<<30, 1000, codec.Zstd)
	l := c.NewLease()
	put(t, c, l, action(0), body(0, objSize))
	put(t, c, l, action(1), randomBody(1, objSize))
	l.Release()
	check := func(b []byte, m, want codec.Method) {
		t.Helper()
		out := sha256.Sum256(b)
		p, err := c.OpenPacked(out[:], m)
		if err != nil || p.Method != want {
			t.Fatalf("method %v, %v; want %s", p, err, want)
		}
		info, err := p.Stat()
		if err != nil || info.Size() != p.Size {
			t.Fatalf("size %d, file has %d, %v", p.Size, info.Size(), err)
		}
		r, err := p.Method.NewReader(p)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, b) {
			t.Fatalf("read %d of %d bytes: %v", len(got), len(b), err)
		}
		_ = r.Close()
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
	}
	check(body(0, objSize), codec.None, codec.None)
	check(body(0, objSize), codec.LZ4, codec.LZ4)
	check(randomBody(1, objSize), codec.Zstd, codec.None)
	c.compressCold(context.Background(), 0)
	check(body(0, objSize), codec.LZ4, codec.Zstd) // sent as stored
	if left, _ := os.ReadDir(c.tmpDir); len(left) != 0 {
		t.Errorf("%d temp files left", len(left))
	}
	c.Clean()
	out := sha256.Sum256(body(0, objSize))
	if _, err := c.OpenPacked(out[:], codec.Zstd); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed object: %v, want ErrNotExist", err)
	}
}
