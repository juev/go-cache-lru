// Package filestore is a storage driver for a directory, typically on a
// network share: file:///mnt/share/gocache.
package filestore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"github.com/juev/go-cache-lru/internal/storage"
)

func init() {
	storage.Register("file", func(_ context.Context, u *url.URL) (storage.Backend, error) {
		if u.Host != "" && u.Host != "localhost" {
			return nil, fmt.Errorf("file storage: remote host %q not supported", u.Host)
		}
		return New(urlPath(u.Path))
	})
}

// Store keeps each object in a file named by its key. Files are written to
// a temp name and renamed, so readers never see partial objects.
type Store struct {
	root string
}

// New opens a store rooted at dir.
func New(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("file storage: empty path")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{root: dir}, nil
}

func (s *Store) path(key string) string {
	return filepath.Join(s.root, filepath.FromSlash(key))
}

// Get implements storage.Backend.
func (s *Store) Get(_ context.Context, key string) (*storage.Object, error) {
	f, err := os.Open(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &storage.Object{Size: info.Size(), Body: f}, nil
}

// Put implements storage.Backend.
func (s *Store) Put(_ context.Context, key string, size int64, body io.Reader) error {
	p := s.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return writeAtomic(p, func(w io.Writer) error {
		n, err := io.Copy(w, body)
		if err == nil && n != size {
			err = fmt.Errorf("body is %d bytes, want %d", n, size)
		}
		return err
	})
}

func writeAtomic(path string, write func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	err = write(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o644)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// Close implements storage.Backend.
func (s *Store) Close() error { return nil }
