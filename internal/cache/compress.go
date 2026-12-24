package cache

// Evicted objects have to be built again, so a full cache first tries to
// make its objects smaller. The go command opens object files itself, which
// rules out compressing those in use. This file therefore moves objects
// between two forms: compressCold compresses the least recently used ones
// when the cache is full, and restore brings one back when it is needed.
// Both write a temp file without holding Cache.mu and take the lock only to
// rename it into place.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/juev/go-cache-lru/internal/codec"
)

// compressWorkers bounds the CPU cores that compression takes from builds.
const compressWorkers = 2

// suffixes tells the compression method of an object file by its name, so
// reading never depends on the current settings.
var suffixes = map[codec.Method]string{
	codec.None: blobSuffix,
	codec.Zstd: "-pz",
	codec.LZ4:  "-pl",
}

// path returns the file of an object stored with m.
func (c *Cache) path(output string, m codec.Method) string {
	return filepath.Join(c.dir, output[:2], output+suffixes[m])
}

// setFormLocked records how b is stored now and drops the file of the
// previous form. The new file must be in place.
func (c *Cache) setFormLocked(b *blob, m codec.Method, stored int64) {
	c.size += usage(stored) - usage(b.stored)
	c.peak = max(c.peak, c.size)
	if b.method != m {
		c.trash = append(c.trash, trashed{b.output, b.method})
		c.deleting[b.output]++
	}
	if m == codec.None {
		c.idx.setRaw(b.output)
	} else {
		c.idx.setCompressed(b.output, m, stored)
	}
	b.method, b.stored = m, stored
}

// shrinkIfNeeded frees space when the cache is above the size limit.
func (c *Cache) shrinkIfNeeded(ctx context.Context) {
	if c.Size() <= c.opts.MaxSize {
		return
	}
	c.compressCold(ctx, c.opts.TargetSize)
	if ctx.Err() != nil || c.Size() <= c.opts.TargetSize {
		return
	}
	c.evictToTarget()
}

// compressCold compresses the least recently used objects until the cache
// is no larger than target. The go command needs uncompressed files, so
// the most recently used objects stay raw, up to half of the target size:
// everyday builds never wait for decompression.
func (c *Cache) compressCold(ctx context.Context, target int64) {
	if c.opts.Compression == codec.None {
		return
	}
	start, before := c.now(), c.Size()
	cold := c.coldBlobs()
	next := make(chan *blob)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		done int
	)
	for range compressWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range next {
				ok, err := c.compress(b)
				if err != nil {
					c.logf("compress %s: %v", b.output, err)
				}
				if ok {
					mu.Lock()
					done++
					mu.Unlock()
				}
			}
		}()
	}
	for _, b := range cold {
		if ctx.Err() != nil || c.Size() <= target {
			break
		}
		next <- b
	}
	close(next)
	wg.Wait()
	if done > 0 {
		c.logf("compressed %d objects in %v, size %d -> %d", done, c.now().Sub(start).Round(time.Millisecond), before, c.Size())
	}
}

// coldBlobs returns the raw objects worth compressing, least recently used
// first. It leaves out objects in use, those that do not get smaller, and
// those that already fit in one block.
func (c *Cache) coldBlobs() []*blob {
	c.mu.Lock()
	defer c.mu.Unlock()
	hot := c.opts.TargetSize / 2
	seen := make(map[*blob]struct{}, len(c.blobs))
	var cold []*blob
	for el := c.lru.Front(); el != nil; el = el.Next() {
		b := el.Value.(*entry).blob
		if _, ok := seen[b]; ok || b.method != codec.None {
			continue
		}
		seen[b] = struct{}{}
		if hot -= usage(b.stored); hot >= 0 {
			continue
		}
		if b.pins == 0 && !b.dense && b.size > blockSize {
			cold = append(cold, b)
		}
	}
	for i, j := 0, len(cold)-1; i < j; i, j = i+1, j-1 {
		cold[i], cold[j] = cold[j], cold[i]
	}
	return cold
}

// compress replaces the raw file of b with a compressed one. It leaves b
// alone if it is in use before or after the work.
func (c *Cache) compress(b *blob) (bool, error) {
	current := func() bool { return c.blobs[b.output] == b && b.method == codec.None && b.pins == 0 }
	c.mu.Lock()
	ok := current()
	c.mu.Unlock()
	if !ok {
		return false, nil
	}
	m := c.opts.Compression
	f, err := os.Open(c.path(b.output, codec.None))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // the next get notices
	}
	if err != nil {
		return false, err
	}
	tmp, stored, err := c.tempFile(func(w io.Writer) error { return m.Compress(w, f) })
	_ = f.Close()
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(tmp) }() // fails after the rename

	c.mu.Lock()
	defer c.unlock()
	c.waitDeletedLocked(b.output)
	if !current() {
		return false, nil
	}
	if usage(stored) >= usage(b.size) {
		b.dense = true // do not try again
		return false, nil
	}
	if err := renameMkdir(tmp, c.path(b.output, m)); err != nil {
		return false, err
	}
	c.setFormLocked(b, m, stored)
	return true, nil
}

// restore writes the raw file of a compressed object. The caller has b
// pinned. Concurrent calls for one object wait for the first.
func (c *Cache) restore(b *blob) error {
	c.mu.Lock()
	for b.restoring != nil {
		wait := b.restoring
		c.mu.Unlock()
		<-wait
		c.mu.Lock()
	}
	m, size := b.method, b.size
	if m == codec.None {
		c.mu.Unlock()
		return nil
	}
	done := make(chan struct{})
	b.restoring = done
	c.mu.Unlock()

	tmp, err := c.decompress(b.output, m, size)
	if err == nil {
		defer func() { _ = os.Remove(tmp) }() // fails after the rename
	}
	c.mu.Lock()
	defer c.unlock()
	defer func() {
		b.restoring = nil
		close(done)
	}()
	c.waitDeletedLocked(b.output)
	// A put may have stored the raw file meanwhile, and a rescan after "go
	// clean -cache" may have dropped the object.
	if b.method != m || c.blobs[b.output] != b {
		return nil
	}
	if err != nil {
		return err
	}
	if err := renameMkdir(tmp, c.path(b.output, codec.None)); err != nil {
		return err
	}
	c.setFormLocked(b, codec.None, b.size)
	c.signalEvictLocked()
	return nil
}

// decompress writes the body of an object to a temp file and returns its
// name. It checks the size, so a damaged file is not taken for the object.
func (c *Cache) decompress(output string, m codec.Method, size int64) (string, error) {
	f, err := os.Open(c.path(output, m))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	r, err := m.NewReader(f)
	if err != nil {
		return "", err
	}
	defer func() { _ = r.Close() }()
	tmp, _, err := c.tempFile(func(w io.Writer) error {
		n, err := io.Copy(w, io.LimitReader(r, size+1))
		if err == nil && n != size {
			err = fmt.Errorf("object is %d bytes, want %d", n, size)
		}
		return err
	})
	return tmp, err
}

// tempFile creates a file from what write produces. The caller renames it
// into place, so a crash never leaves a partial object behind.
func (c *Cache) tempFile(write func(io.Writer) error) (name string, size int64, err error) {
	f, err := c.createTemp()
	if err != nil {
		return "", 0, err
	}
	w := bufio.NewWriterSize(f, 64<<10)
	if err = write(w); err == nil {
		err = w.Flush()
	}
	if err == nil {
		size, err = f.Seek(0, io.SeekCurrent)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o644)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", 0, err
	}
	return f.Name(), size, nil
}

// Packed is the body of an object for transfer to another machine. Sending
// it compressed saves transfer time and remote storage.
type Packed struct {
	*os.File
	Method codec.Method
	Size   int64 // of the file
	temp   bool
}

// Close closes the file and removes it if it was made for the transfer.
func (p *Packed) Close() error {
	err := p.File.Close()
	if p.temp {
		_ = os.Remove(p.Name())
	}
	return err
}

// OpenPacked opens an object for transfer. A raw object is compressed with m
// unless that does not make it smaller; a compressed one is used as it is.
// The file stays readable if the object is evicted.
func (c *Cache) OpenPacked(outputID []byte, m codec.Method) (*Packed, error) {
	p, err := c.openObject(outputID)
	if err != nil || p.Method != codec.None || m == codec.None {
		return p, err
	}
	name, size, err := c.tempFile(func(w io.Writer) error { return m.Compress(w, p.File) })
	if err == nil && size < p.Size {
		_ = p.Close()
		f, err := os.Open(name)
		if err != nil {
			_ = os.Remove(name)
			return nil, err
		}
		return &Packed{File: f, Method: m, Size: size, temp: true}, nil
	}
	if err == nil {
		_ = os.Remove(name)
		_, err = p.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

// openObject opens the file of an object as it is stored.
func (c *Cache) openObject(outputID []byte) (*Packed, error) {
	output, err := encodeID(outputID)
	if err != nil {
		return nil, err
	}
	for try := 0; ; try++ {
		c.mu.Lock()
		b := c.blobs[output]
		if b == nil {
			c.mu.Unlock()
			return nil, os.ErrNotExist
		}
		m, size := b.method, b.stored
		c.mu.Unlock()
		f, err := os.Open(c.path(output, m))
		if err == nil {
			return &Packed{File: f, Method: m, Size: size}, nil
		}
		// The object may have changed its form in between.
		if try == 3 || !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
}
