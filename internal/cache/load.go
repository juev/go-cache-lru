package cache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juev/go-cache-lru/internal/codec"
)

type scannedMeta struct {
	action  string
	output  string
	size    int64
	putTime time.Time
	atime   time.Time
}

type scanResult struct {
	blobs  map[string]codec.Method // outputs with an object file
	stale  []trashed               // compressed files next to a raw one
	legacy []string                // index entry files of the file-based index
}

// loadLocked rebuilds the in-memory index from the database and reconciles
// it with the objects on disk: entries without an object and objects
// without an entry are deleted. This also repairs what a crash or
// "go clean -cache" left behind.
func (c *Cache) loadLocked() error {
	for i := range 256 {
		if err := os.MkdirAll(filepath.Join(c.dir, fmt.Sprintf("%02x", i)), 0o755); err != nil {
			return err
		}
	}
	if err := c.idx.flush(); err != nil {
		return err
	}
	res := c.scan()
	if len(res.legacy) > 0 {
		if err := c.importLegacy(res.legacy); err != nil {
			return err
		}
	}
	rows, err := c.idx.load()
	if err != nil {
		return err
	}
	forms, err := c.idx.loadCompressed()
	if err != nil {
		return err
	}
	for _, t := range res.stale {
		_ = os.Remove(c.path(t.output, t.method))
	}
	c.entries = make(map[string]*entry, len(rows))
	c.blobs = make(map[string]*blob, len(res.blobs))
	c.lru = list.New()
	c.size = 0

	// Rows come oldest first, so PushFront leaves the most recent at the
	// front.
	for _, r := range rows {
		if _, ok := res.blobs[r.output]; !ok {
			c.idx.delete(r.action)
			continue
		}
		b := c.blobs[r.output]
		if b == nil {
			b = &blob{output: r.output, size: r.size, stored: r.size, method: res.blobs[r.output]}
			if b.method != codec.None {
				if err := c.loadForm(b, forms[r.output]); err != nil {
					c.idx.delete(r.action)
					continue
				}
			}
			c.blobs[r.output] = b
			c.size += usage(b.stored)
		} else if b.size != r.size {
			c.idx.delete(r.action)
			continue
		}
		e := &entry{action: r.action, blob: b, putTime: r.putTime, atime: r.atime, touched: r.atime}
		e.lruEntry = c.lru.PushFront(e)
		c.entries[r.action] = e
		b.refs++
	}
	for output, m := range res.blobs {
		if c.blobs[output] == nil {
			_ = os.Remove(c.path(output, m))
		}
	}
	for output := range forms {
		if b := c.blobs[output]; b == nil || b.method == codec.None {
			c.idx.setRaw(output)
		}
	}
	return c.writeSentinel()
}

// loadForm sets the file size of a compressed object from the index, or
// from the file if a crash kept it out of the index.
func (c *Cache) loadForm(b *blob, f form) error {
	if f.method == b.method {
		b.stored = f.stored
		return nil
	}
	info, err := os.Stat(c.path(b.output, b.method))
	if err != nil {
		return err
	}
	b.stored = info.Size()
	c.idx.setCompressed(b.output, b.method, b.stored)
	return nil
}

// add records an object file. An object may have two files after a crash;
// the raw one can be used right away.
func (r *scanResult) add(output string, m codec.Method) {
	old, dup := r.blobs[output]
	switch {
	case !dup:
		r.blobs[output] = m
	case m == codec.None:
		r.blobs[output] = m
		r.stale = append(r.stale, trashed{output, old})
	default:
		r.stale = append(r.stale, trashed{output, m})
	}
}

// scan lists object files by name only: no per-file open or stat.
func (c *Cache) scan() scanResult {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		res = scanResult{blobs: make(map[string]codec.Method)}
		ch  = make(chan string)
	)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sub := range ch {
				des, err := os.ReadDir(sub)
				if err != nil {
					continue
				}
				mu.Lock()
				for _, de := range des {
					name := de.Name()
					if strings.HasSuffix(name, metaSuffix) {
						res.legacy = append(res.legacy, filepath.Join(sub, name))
						continue
					}
					for m, suffix := range suffixes {
						if output, ok := strings.CutSuffix(name, suffix); ok {
							res.add(output, m)
						}
					}
				}
				mu.Unlock()
			}
		}()
	}
	for i := range 256 {
		ch <- filepath.Join(c.dir, fmt.Sprintf("%02x", i))
	}
	close(ch)
	wg.Wait()
	return res
}

// importLegacy moves index entries of the file-based index into the
// database and removes the files.
func (c *Cache) importLegacy(paths []string) error {
	n := 0
	for _, p := range paths {
		m, err := c.readMeta(p)
		if err == nil {
			c.idx.add(op{kind: opUpsert, action: m.action, output: m.output, size: m.size,
				putTime: m.putTime.UnixNano(), atime: m.atime.UnixNano()})
			n++
		}
	}
	if err := c.idx.flush(); err != nil {
		return err
	}
	for _, p := range paths {
		_ = os.Remove(p)
	}
	c.logf("imported %d entries of the file-based index", n)
	return nil
}

func (c *Cache) readMeta(path string) (scannedMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return scannedMeta{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return scannedMeta{}, err
	}
	f := strings.Fields(string(data))
	if len(f) != 4 || f[0] != "v1" {
		return scannedMeta{}, fmt.Errorf("malformed")
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil {
		return scannedMeta{}, err
	}
	nanos, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil {
		return scannedMeta{}, err
	}
	action := strings.TrimSuffix(filepath.Base(path), metaSuffix)
	if len(action) < 2 || len(f[1]) < 2 {
		return scannedMeta{}, fmt.Errorf("malformed ID")
	}
	return scannedMeta{
		action:  action,
		output:  f[1],
		size:    size,
		putTime: time.Unix(0, nanos),
		atime:   info.ModTime(),
	}, nil
}

func (c *Cache) removeStaleTemps() {
	des, err := os.ReadDir(c.tmpDir)
	if err != nil {
		return
	}
	for _, de := range des {
		_ = os.Remove(filepath.Join(c.tmpDir, de.Name()))
	}
}

func (c *Cache) sentinelPath() string {
	name := sentinelName
	if c.goCache != c.dir {
		// Several caches may watch one GOCACHE.
		sum := sha256.Sum256([]byte(c.dir))
		name += "-" + hex.EncodeToString(sum[:6])
	}
	return filepath.Join(c.goCache, sentinelDir, name)
}

func (c *Cache) writeSentinel() error {
	p := c.sentinelPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte("go-cache-lru: removed by go clean -cache\n"), 0o644); err != nil {
		return err
	}
	if c.goCache == c.dir {
		return nil
	}
	return os.WriteFile(c.markerPath(), []byte("go-cache-lru: kept by go clean -cache\n"), 0o644)
}

// markerPath is a file next to the directories that "go clean -cache"
// removes. Tools delete a scratch GOCACHE as a whole when they are done. If
// the marker is gone too, that has happened, and nobody asked to empty a
// cache that lives elsewhere.
func (c *Cache) markerPath() string {
	return filepath.Join(c.goCache, filepath.Base(c.sentinelPath()))
}

// CheckExternalClean detects "go clean -cache" (or a manual wipe) by the
// missing sentinel and rebuilds the index from what is left on disk.
// It reports whether a rebuild happened.
func (c *Cache) CheckExternalClean() bool {
	if _, err := os.Stat(c.sentinelPath()); err == nil || !os.IsNotExist(err) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := os.Stat(c.sentinelPath()); !os.IsNotExist(err) {
		return false
	}
	if c.goCache != c.dir && !fileExists(c.markerPath()) {
		// Watch the folder again if a go command has created a new one.
		if fileExists(c.goCache) {
			if err := c.writeSentinel(); err != nil {
				c.logf("restore sentinel: %v", err)
			}
		}
		return false
	}
	before := c.size
	c.stats.ExternalCleans.Add(1)
	if c.goCache != c.dir {
		// Our files are elsewhere: do what the user asked for and drop
		// everything not in use.
		if err := c.writeSentinel(); err != nil {
			c.logf("restore sentinel: %v", err)
		}
		c.mu.Unlock()
		n, _ := c.evict(0, true)
		c.mu.Lock()
		c.logf("go clean -cache detected: removed %d entries, size %d -> %d", n, before, c.size)
		return true
	}
	// Pinned objects of live sessions are detached; leases still hold the
	// old records and simply forget them on release.
	if err := c.loadLocked(); err != nil {
		c.logf("rebuild index after external clean: %v", err)
	}
	c.logf("cache directory was cleaned externally: index rebuilt, size %d -> %d", before, c.size)
	return true
}

// Run compresses and evicts in the background until ctx is done, whenever a
// put or a released lease leaves the cache above the limit. Detecting "go
// clean -cache" and saving counters are driven by the server, which knows
// when go commands are active.
func (c *Cache) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.evictCh:
			c.shrinkIfNeeded(ctx)
		}
	}
}
