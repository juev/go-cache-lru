// Package storage defines the remote storage tier behind the local disk
// cache. The go command only reads objects from local files, so the local
// cache is always the primary store; a Backend shares objects between
// machines or survives a wiped disk. Drivers register themselves by URL
// scheme, the way database/sql drivers do.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrNotFound is returned by Get for a missing object.
var ErrNotFound = errors.New("storage: object not found")

// Object is a stored object.
type Object struct {
	Size    int64
	ModTime time.Time
	Body    io.ReadCloser
}

// Item is an object in a listing.
type Item struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Backend stores bytes under keys such as "v2/ab/abcdef". What they mean,
// including compression, is up to the caller.
type Backend interface {
	// Get returns the object stored under key or ErrNotFound.
	Get(ctx context.Context, key string) (*Object, error)
	// Put stores size bytes of body under key, replacing an earlier object.
	// Readers never see an incomplete object.
	Put(ctx context.Context, key string, size int64, body io.Reader) error
	// List calls fn for each object whose key starts with prefix, which
	// ends in "/", until fn returns an error. The order is not defined.
	List(ctx context.Context, prefix string, fn func(Item) error) error
	// Delete removes an object. A missing object is not an error.
	Delete(ctx context.Context, key string) error
	// Touch sets the modification time of an object to now. It returns
	// ErrNotFound for a missing object.
	Touch(ctx context.Context, key string) error
	// Close releases resources.
	Close() error
}

// OpenFunc creates a backend from its URL.
type OpenFunc func(ctx context.Context, u *url.URL) (Backend, error)

var (
	mu      sync.Mutex
	drivers = map[string]OpenFunc{}
)

// Register makes a driver available under a URL scheme.
func Register(scheme string, open OpenFunc) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := drivers[scheme]; dup {
		panic("storage: driver registered twice: " + scheme)
	}
	drivers[scheme] = open
}

// Open opens the backend for rawURL, e.g. "file:///mnt/share/gocache" or
// "s3://bucket/prefix?endpoint=...".
func Open(ctx context.Context, rawURL string) (Backend, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("storage: parse URL: %w", err)
	}
	mu.Lock()
	open := drivers[u.Scheme]
	mu.Unlock()
	if open == nil {
		return nil, fmt.Errorf("storage: unknown scheme %q (known: %s)", u.Scheme, strings.Join(Schemes(), ", "))
	}
	return open(ctx, u)
}

// Schemes lists registered URL schemes.
func Schemes() []string {
	mu.Lock()
	defer mu.Unlock()
	s := make([]string, 0, len(drivers))
	for k := range drivers {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}
