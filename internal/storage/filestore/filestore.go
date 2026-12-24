// Package filestore is a storage driver for a directory, typically on a
// network share: file:///mnt/share/gocache.
package filestore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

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

const (
	tempPrefix = ".tmp-"
	staleTemp  = 24 * time.Hour
)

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
	return &storage.Object{Size: info.Size(), ModTime: info.ModTime(), Body: f}, nil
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

// List implements storage.Backend. It also removes temp files that a
// crashed writer left behind.
func (s *Store) List(ctx context.Context, prefix string, fn func(storage.Item) error) error {
	return filepath.WalkDir(s.path(prefix), func(p string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		var info fs.FileInfo
		if err == nil && !d.IsDir() {
			info, err = d.Info()
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil // nothing stored yet, or deleted meanwhile
		}
		if err != nil || info == nil {
			return err
		}
		if strings.HasPrefix(d.Name(), tempPrefix) {
			if time.Since(info.ModTime()) > staleTemp {
				_ = os.Remove(p)
			}
			return nil
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return err
		}
		return fn(storage.Item{Key: filepath.ToSlash(rel), Size: info.Size(), ModTime: info.ModTime()})
	})
}

// Delete implements storage.Backend.
func (s *Store) Delete(_ context.Context, key string) error {
	err := os.Remove(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Touch implements storage.Backend.
func (s *Store) Touch(_ context.Context, key string) error {
	now := time.Now()
	err := os.Chtimes(s.path(key), now, now)
	if errors.Is(err, os.ErrNotExist) {
		return storage.ErrNotFound
	}
	return err
}

// writeAtomic writes a temp file and renames it to path, so that readers on
// other machines see either the old object or the complete new one.
func writeAtomic(path string, write func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), tempPrefix)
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
