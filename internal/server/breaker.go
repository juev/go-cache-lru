package server

import (
	"errors"
	"sync"
	"time"

	"github.com/juev/go-cache-lru/internal/storage"
)

const (
	// breakerErrors consecutive errors make the daemon stop asking the
	// remote.
	breakerErrors = 5
	// breakerPause is how long it then waits before it tries again.
	breakerPause = 30 * time.Second
)

// breaker stops using a remote that keeps failing. Without it a build waits
// for the timeout on every miss while a server or a VPN is down. After
// breakerPause a single request probes the remote; the others keep skipping
// it until the probe succeeds.
type breaker struct {
	mu     sync.Mutex
	errors int
	open   bool
	retry  time.Time // when to probe next
}

// allow reports whether to send a request. Each allowed request must be
// followed by done.
func (b *breaker) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return true
	}
	if now.Before(b.retry) {
		return false
	}
	b.retry = now.Add(breakerPause)
	return true
}

// paused reports whether allow would refuse, without starting a request.
func (b *breaker) paused(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.open && now.Before(b.retry)
}

// done records the outcome of a request and reports whether it opened or
// closed the breaker. A missing object is an answer, not a failure.
func (b *breaker) done(now time.Time, err error) (opened, closed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil || errors.Is(err, storage.ErrNotFound) {
		closed = b.open
		b.errors, b.open = 0, false
		return false, closed
	}
	b.errors++
	if b.errors < breakerErrors {
		return false, false
	}
	opened = !b.open
	b.open = true
	b.retry = now.Add(breakerPause)
	return opened, false
}
