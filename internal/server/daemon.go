package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/juev/go-cache-lru/internal/cache"
	"github.com/juev/go-cache-lru/internal/config"
	"github.com/juev/go-cache-lru/internal/storage"
	_ "github.com/juev/go-cache-lru/internal/storage/filestore" // file:// driver
	_ "github.com/juev/go-cache-lru/internal/storage/s3store"   // s3:// driver
	_ "github.com/juev/go-cache-lru/internal/storage/sftpstore" // sftp:// driver
	"github.com/juev/go-cache-lru/internal/update"
)

// ErrAlreadyRunning means another daemon owns the cache directory.
var ErrAlreadyRunning = errors.New("daemon already running for this cache directory")

// errLocked means another process holds the lock.
var errLocked = errors.New("locked by another process")

// LockFile takes an exclusive lock on path, retrying for up to wait.
// The lock dies with the process, so a crashed daemon never blocks the
// next one.
func LockFile(path string, wait time.Duration) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err = tryLock(f)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, errLocked) || time.Now().After(deadline) {
			_ = f.Close()
			if errors.Is(err, errLocked) {
				return nil, ErrAlreadyRunning
			}
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Run starts the daemon for cfg and blocks until it stops. lockWait is how
// long to wait for a previous daemon that is still draining.
func Run(ctx context.Context, cfg config.Config, lockWait time.Duration, logf func(string, ...any)) error {
	lock, err := LockFile(cfg.LockPath(), lockWait)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	_ = lock.Truncate(0)
	_, _ = fmt.Fprintf(lock, "%d\n", os.Getpid())

	start := time.Now()
	c, err := cache.Open(cache.Options{
		Dir:         cfg.Dir,
		GoCache:     cfg.GoCache,
		MaxSize:     cfg.MaxSize,
		TargetSize:  cfg.TargetSize,
		Compression: cfg.Compression,
		Logf:        logf,
	})
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }() // for early returns; Close is idempotent
	snap := c.Snapshot()
	logf("opened %s in %v: %d entries, %s (limit %s, target %s)", cfg.Dir, time.Since(start).Round(time.Millisecond),
		snap.Entries, config.FormatSize(snap.Size), config.FormatSize(cfg.MaxSize), config.FormatSize(cfg.TargetSize))

	// We hold the lock, so any socket file left behind is stale.
	_ = os.Remove(cfg.Socket)
	if err := os.MkdirAll(filepath.Dir(cfg.Socket), 0o700); err != nil {
		return err
	}
	ln, err := net.Listen("unix", cfg.Socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(cfg.Socket, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	defer func() { _ = os.Remove(cfg.Socket) }()
	logf("listening on %s (pid %d)", cfg.Socket, os.Getpid())

	var backend storage.Backend
	if cfg.Remote != "" {
		backend, err = storage.Open(ctx, cfg.Remote)
		if err != nil {
			return err
		}
		logf("remote storage %s", redact(cfg.Remote))
	}

	exe, err := os.Executable()
	if err != nil {
		logf("executable: %v; the daemon will not notice an upgrade", err)
	}
	var updater func(context.Context)
	if cfg.AutoUpdate {
		bi, _ := debug.ReadBuildInfo()
		u, err := update.New(update.Options{
			Executable: exe,
			Version:    version,
			BuildInfo:  bi,
			Interval:   cfg.UpdateInterval,
			StatePath:  filepath.Join(cfg.StateDir(), "update-check"),
			Logf:       logf,
		})
		if err != nil {
			logf("auto-update is off: %v", err)
		} else {
			updater = u.Run
		}
	}
	srv := New(Options{
		Cache:         c,
		Remote:        backend,
		Compression:   cfg.Compression,
		RemoteMaxSize: cfg.RemoteMaxSize,
		IdleTimeout:   cfg.IdleTimeout,
		DrainTimeout:  cfg.DrainTimeout,
		Executable:    exe,
		ConfigChanged: func() bool { return config.FilesID() != cfg.FilesID },
		Update:        updater,
		Logf:          logf,
	})
	// Evict right away if the limit shrank since the last run.
	if c.Size() > cfg.MaxSize {
		go c.Trim()
	}
	err = srv.Serve(ctx, ln)
	if cerr := c.Close(); cerr != nil {
		logf("close index: %v", cerr)
	}
	logf("stopped")
	return err
}

// redact hides URL credentials in logs.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid URL)"
	}
	return u.Redacted()
}
