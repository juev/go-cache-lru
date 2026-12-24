package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/juev/go-cache-lru/internal/cache"
	"github.com/juev/go-cache-lru/internal/codec"
	"github.com/juev/go-cache-lru/internal/storage"
)

const (
	remoteGetTimeout = 10 * time.Second
	remotePutTimeout = time.Minute
	uploadQueue      = 4096
	uploadWorkers    = 4
	// maxGets bounds concurrent downloads. A download that hangs keeps its
	// slot, so they cannot pile up.
	maxGets = 64
	// abandonTimeout is how long close waits for uploads that ignore their
	// cancellation, such as writes to a network share that went away.
	abandonTimeout = 5 * time.Second
)

// remote is the optional second tier. Local misses are looked up there and
// local puts are uploaded in the background, so a slow remote never holds
// up a build beyond remoteGetTimeout. Downloads and uploads have a breaker
// each: with read-only credentials every upload fails and downloads work.
type remote struct {
	b          storage.Backend
	c          *cache.Cache
	method     codec.Method // for uploads
	logf       func(string, ...any)
	queue      chan upload
	wg         sync.WaitGroup
	ctx        context.Context
	cancel     context.CancelFunc
	getTimeout time.Duration
	slots      chan struct{}
	gets, puts breaker

	maxSize    int64     // trim above this; 0 never
	nextTrim   time.Time // used by Serve only
	trims      sync.WaitGroup
	trimCtx    context.Context
	cancelTrim context.CancelFunc
}

// upload is a request to the remote that no build waits for.
type upload struct {
	action, output []byte
	size           int64
	touch          bool // only mark the remote object as used
}

// newRemote starts the upload workers. Stop them with close.
func newRemote(b storage.Backend, c *cache.Cache, m codec.Method, logf func(string, ...any)) *remote {
	ctx, cancel := context.WithCancel(context.Background())
	r := &remote{b: b, c: c, method: m, logf: logf, queue: make(chan upload, uploadQueue), ctx: ctx, cancel: cancel,
		getTimeout: remoteGetTimeout, slots: make(chan struct{}, maxGets)}
	r.trimCtx, r.cancelTrim = context.WithCancel(ctx)
	for range uploadWorkers {
		r.wg.Add(1)
		go r.uploader()
	}
	return r
}

// fetch copies an object from the remote into the local cache.
func (r *remote) fetch(l *cache.Lease, action []byte) (cache.Entry, bool) {
	k := r.c.Counters()
	if !r.gets.allow(time.Now()) {
		k.RemoteErrors.Add(1)
		return cache.Entry{}, false
	}
	e, remoteErr, err := r.download(l, action)
	r.record(&r.gets, "downloads", remoteErr)
	if errors.Is(err, storage.ErrNotFound) {
		k.RemoteMisses.Add(1)
		return cache.Entry{}, false
	}
	if err != nil {
		k.RemoteErrors.Add(1)
		r.logf("remote get %x: %v", action, err)
		return cache.Entry{}, false
	}
	k.RemoteHits.Add(1)
	return e, true
}

// download gets an object and stores it locally. remoteErr is set if the
// remote is to blame for err, rather than the object or the local disk.
//
// Drivers cannot always be interrupted: a read from a hung network share
// ignores its context. So the driver runs in a goroutine that download
// leaves behind at the timeout. The lease stays on this side, because the
// session may be over by the time the driver returns.
func (r *remote) download(l *cache.Lease, action []byte) (e cache.Entry, remoteErr, err error) {
	ctx, cancel := context.WithTimeout(r.ctx, r.getTimeout)
	defer cancel()
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return e, ctx.Err(), ctx.Err()
	}
	type result struct {
		obj *storage.Object
		err error
	}
	got := make(chan result, 1)
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }() // ends the copy below
	go func() {
		defer func() { <-r.slots }()
		obj, err := r.b.Get(ctx, remoteKey(action))
		got <- result{obj, err}
		if err != nil {
			return
		}
		defer func() { _ = obj.Body.Close() }()
		_, err = io.Copy(pw, obj.Body)
		_ = pw.CloseWithError(err)
	}()
	var res result
	select {
	case res = <-got:
	case <-ctx.Done():
		return e, ctx.Err(), ctx.Err()
	}
	if res.err != nil {
		return e, res.err, res.err
	}
	stop := context.AfterFunc(ctx, func() { _ = pw.CloseWithError(ctx.Err()) })
	defer stop()
	src := &errReader{r: pr}
	o, err := decodeRemote(src)
	if err != nil {
		return e, src.err, err
	}
	defer func() { _ = o.body.Close() }()
	e, err = r.c.Put(l, action, o.output, o.size, io.LimitReader(o.body, o.size+1))
	if mod := res.obj.ModTime; err == nil && !mod.IsZero() && time.Since(mod) > touchAfter {
		r.queueUpload(upload{action: action, touch: true})
	}
	return e, src.err, err
}

// errReader remembers the error that ended r. It tells a remote that broke
// off from an object that is damaged: only the former counts as a failure of
// the remote.
type errReader struct {
	r   io.Reader
	err error
}

func (e *errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

// record passes the outcome of a request to b and logs when the daemon
// stops or resumes using the remote.
func (r *remote) record(b *breaker, what string, err error) {
	opened, closed := b.done(time.Now(), err)
	switch {
	case opened:
		r.logf("remote: %d errors in a row, %s stop; next try in %v: %v", breakerErrors, what, breakerPause, err)
	case closed:
		r.logf("remote: %s work again", what)
	}
}

// enqueue schedules an upload. When the queue is full the object is
// skipped: the remote is a cache too.
func (r *remote) enqueue(action []byte, e cache.Entry) {
	r.queueUpload(upload{action: action, output: e.OutputID, size: e.Size})
}

// queueUpload adds u to the queue or, if it is full, counts an error.
func (r *remote) queueUpload(u upload) {
	select {
	case r.queue <- u:
	default:
		r.c.Counters().RemoteErrors.Add(1)
	}
}

// uploader works on the queue until close.
func (r *remote) uploader() {
	defer r.wg.Done()
	for u := range r.queue {
		if u.touch {
			r.touch(u.action)
			continue
		}
		r.upload(u)
	}
}

// upload sends an object. It asks the breaker twice: before the compression,
// to save that work while the remote is down, and right before the request,
// because only an allowed request may report its outcome.
func (r *remote) upload(u upload) {
	k := r.c.Counters()
	if r.puts.paused(time.Now()) {
		k.RemoteErrors.Add(1)
		return
	}
	p, err := r.c.OpenPacked(u.output, r.method)
	if errors.Is(err, os.ErrNotExist) {
		return // evicted before upload
	}
	if err != nil {
		k.RemoteErrors.Add(1)
		r.logf("remote put %x: %v", u.action, err)
		return
	}
	defer func() { _ = p.Close() }()
	if !r.puts.allow(time.Now()) {
		k.RemoteErrors.Add(1)
		return
	}
	header := remoteHeader(u.output, u.size, p.Method)
	ctx, cancel := context.WithTimeout(r.ctx, remotePutTimeout)
	defer cancel()
	err = r.b.Put(ctx, remoteKey(u.action), int64(len(header))+p.Size, io.MultiReader(bytes.NewReader(header), p))
	r.record(&r.puts, "uploads", err)
	if err != nil {
		k.RemoteErrors.Add(1)
		r.logf("remote put %x: %v", u.action, err)
		return
	}
	k.RemotePuts.Add(1)
}

// touch marks an object as used, so that trimming keeps it.
func (r *remote) touch(action []byte) {
	if !r.puts.allow(time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.getTimeout)
	defer cancel()
	err := r.b.Touch(ctx, remoteKey(action))
	r.record(&r.puts, "uploads", err)
	// Another machine may have trimmed the object since the download.
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		r.c.Counters().RemoteErrors.Add(1)
		r.logf("remote touch %x: %v", action, err)
	}
}

// close flushes queued uploads for up to timeout, then abandons the rest.
func (r *remote) close(timeout time.Duration) {
	r.cancelTrim()
	close(r.queue)
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		r.trims.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		r.logf("abandoning %d queued uploads after %v", len(r.queue), timeout)
		r.cancel()
		select {
		case <-done:
		case <-time.After(abandonTimeout):
			r.logf("remote does not respond, leaving uploads behind")
			return
		}
	}
	r.cancel()
	if err := r.b.Close(); err != nil {
		r.logf("close remote: %v", err)
	}
}
