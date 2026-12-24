package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/juev/go-cache-lru/internal/storage"
)

const (
	// touchAfter is the age at which a hit marks a remote object as used.
	// The modification time is the only access time all storages have, and
	// refreshing it on every hit would double the requests.
	touchAfter = 24 * time.Hour
	// trimInterval is how often a daemon looks at the size of the remote.
	trimInterval = 6 * time.Hour
	// trimRetry is how long it waits after a run that did not finish.
	trimRetry = time.Hour
	// trimWorkers delete in parallel, because each delete is a round trip.
	trimWorkers = 16
)

var (
	errNoRemoteLimit = errors.New("needs --remote and --remote-max-size")
	errTrimStopped   = errors.New("the daemon is shutting down")
)

// remoteKeyPattern matches the keys of remoteKey, so that trimming leaves
// other files in a shared bucket or directory alone.
var remoteKeyPattern = regexp.MustCompile(`^` + remotePrefix + `([0-9a-f]{2})/([0-9a-f]{2,})$`)

// trim deletes the least recently used remote objects if they take more
// than the limit, until 80% of it is left. Several machines may trim at
// once: they pick the same objects, and a deleted object is only a miss.
func (r *remote) trim(ctx context.Context) (CleanResult, error) {
	var res CleanResult
	if r.maxSize <= 0 {
		return res, errNoRemoteLimit
	}
	var items []storage.Item
	err := r.b.List(ctx, remotePrefix, func(it storage.Item) error {
		if m := remoteKeyPattern.FindStringSubmatch(it.Key); m != nil && m[2][:2] == m[1] {
			items = append(items, it)
			res.Size += it.Size
		}
		return nil
	})
	if err != nil || res.Size <= r.maxSize {
		return res, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ModTime.Before(items[j].ModTime) })
	target := r.maxSize / 5 * 4
	n, left := 0, res.Size
	for ; n < len(items) && left > target; n++ {
		left -= items[n].Size
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan storage.Item)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for range trimWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range next {
				if err := r.b.Delete(ctx, it.Key); err != nil {
					cancel(err) // most likely missing permissions
					continue
				}
				mu.Lock()
				res.Entries++
				res.Bytes += it.Size
				res.Size -= it.Size
				mu.Unlock()
			}
		}()
	}
	for _, it := range items[:n] {
		if ctx.Err() != nil {
			break
		}
		next <- it
	}
	close(next)
	wg.Wait()
	return res, context.Cause(ctx)
}

// trimNow trims for a control command. It returns as soon as the daemon shuts
// down, even if the driver hangs, because the shutdown waits for the command.
func (r *remote) trimNow() (CleanResult, error) {
	type result struct {
		res CleanResult
		err error
	}
	done := make(chan result, 1)
	r.trims.Add(1)
	go func() {
		defer r.trims.Done()
		res, err := r.trim(r.trimCtx)
		done <- result{res, err}
	}()
	select {
	case d := <-done:
		return d.res, d.err
	case <-r.trimCtx.Done():
		return CleanResult{}, errTrimStopped
	}
}

// trimIfDue trims in the background unless that happened within
// trimInterval. Listing a large remote takes many requests, so a stamp file
// carries the time over to the next daemon. It is written after a complete
// run, so a failure is tried again after trimRetry.
func (r *remote) trimIfDue(now time.Time) {
	if r.maxSize <= 0 || now.Before(r.nextTrim) {
		return
	}
	stamp := filepath.Join(r.c.StateDir(), "remote-trim")
	if info, err := os.Stat(stamp); err == nil && now.Sub(info.ModTime()) < trimInterval {
		r.nextTrim = info.ModTime().Add(trimInterval)
		return
	}
	r.nextTrim = now.Add(trimRetry)
	r.trims.Add(1)
	go func() {
		defer r.trims.Done()
		res, err := r.trim(r.trimCtx)
		if err == nil {
			err = os.WriteFile(stamp, nil, 0o600)
		}
		if err != nil {
			r.logf("remote trim: %v", err)
		}
		r.logf("remote trim: removed %d objects (%d bytes), size now %d", res.Entries, res.Bytes, res.Size)
	}()
}
