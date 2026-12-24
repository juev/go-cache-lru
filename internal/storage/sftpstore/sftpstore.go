// Package sftpstore is a storage driver for a directory on an SSH server.
//
// URL form:
//
//	sftp://user@host[:port]/path?key=/home/me/.ssh/cache&known_hosts=/path
//
// The driver authenticates with the key file, or without one with the SSH
// agent and the unencrypted default keys in ~/.ssh. The host key must be in
// known_hosts. ~/.ssh/config is not read.
package sftpstore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/juev/go-cache-lru/internal/storage"
)

func init() {
	storage.Register("sftp", func(_ context.Context, u *url.URL) (storage.Backend, error) {
		return Open(u)
	})
}

const (
	tempPrefix = ".tmp-"
	staleTemp  = 24 * time.Hour
	// dialTimeout bounds a login. All requests wait for it, and the one that
	// started it may have no deadline of its own.
	dialTimeout = 15 * time.Second
	// aliveTimeout is how long a server may take to answer a keepalive.
	aliveTimeout = 5 * time.Second
	// posixRename replaces an existing file; plain SFTP renames do not.
	posixRename = "posix-rename@openssh.com"
)

// Store keeps each object in a file named by its key. Files are written to
// a temp name and renamed, so readers never see partial objects. All
// requests share one connection, which is opened on first use and again
// after it is lost.
type Store struct {
	addr, root string
	login      login
	// The timeouts are fields only for tests.
	dialTimeout, aliveTimeout time.Duration

	sem    chan struct{} // guards client; a channel, so waiting can time out
	client *client
}

// client is an SFTP session with its SSH connection.
type client struct {
	*sftp.Client
	ssh *ssh.Client
}

// shut closes the connection. Errors are ignored, because the server or an
// earlier call may have closed it already. SSH goes first: closing the SFTP
// session waits for the server, which would hang on a dead connection.
func (c *client) shut() {
	_ = c.ssh.Close()
	_ = c.Client.Close()
}

// Open returns a store for u. It does not connect yet: a server that is
// down must not keep the daemon from starting.
func Open(u *url.URL) (*Store, error) {
	if u.Hostname() == "" {
		return nil, errors.New("sftp storage: missing host")
	}
	if strings.Trim(u.Path, "/") == "" {
		return nil, errors.New("sftp storage: missing path")
	}
	if _, ok := u.User.Password(); ok {
		return nil, errors.New("sftp storage: no password allowed in the URL, other users could see it; use a key")
	}
	port := u.Port()
	if port == "" {
		port = "22"
	}
	q := u.Query()
	return &Store{
		addr:  net.JoinHostPort(u.Hostname(), port),
		root:  path.Clean(u.Path),
		login: login{user: u.User.Username(), key: q.Get("key"), knownHosts: q.Get("known_hosts")},
		sem:   make(chan struct{}, 1),

		dialTimeout: dialTimeout, aliveTimeout: aliveTimeout,
	}, nil
}

// connect returns the open connection or a new one.
func (s *Store) connect(ctx context.Context) (*client, error) {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.sem }()
	if s.client != nil {
		return s.client, nil
	}
	c, err := s.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("sftp storage: %w", err)
	}
	s.client = c
	go func() {
		_ = c.Wait()
		s.drop(c)
	}()
	return c, nil
}

// dial connects and logs in.
func (s *Store) dial(ctx context.Context) (*client, error) {
	ctx, cancel := context.WithTimeout(ctx, s.dialTimeout)
	defer cancel()
	config, done, err := s.login.config(ctx, s.addr)
	if err != nil {
		return nil, err
	}
	defer done()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, err
	}
	// The handshake does not know about contexts.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	sc, chans, reqs, err := ssh.NewClientConn(conn, s.addr, config)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	sshClient := ssh.NewClient(sc, chans, reqs)
	fc, err := sftp.NewClient(sshClient, sftp.UseConcurrentWrites(true))
	if err != nil {
		_ = sshClient.Close()
		return nil, err
	}
	return &client{Client: fc, ssh: sshClient}, nil
}

// drop closes c and makes the next request connect again.
func (s *Store) drop(c *client) {
	s.sem <- struct{}{}
	if s.client == c {
		s.client = nil
	}
	<-s.sem
	c.shut()
}

// watch checks the connection when ctx times out. Requests ignore their
// context, so those on a dead connection would hang until TCP gives up. If
// the server still answers, one transfer was only slow, and dropping the
// connection would break all the others. A cancelled ctx says nothing about
// the server.
func (s *Store) watch(ctx context.Context, c *client) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && !c.alive(s.aliveTimeout) {
			s.drop(c)
		}
	})
}

// alive reports whether the server answers within timeout. Any answer
// counts, including a refusal of the request.
func (c *client) alive(timeout time.Duration) bool {
	answer := make(chan error, 1)
	go func() {
		_, _, err := c.ssh.SendRequest("keepalive@openssh.com", true, nil)
		answer <- err
	}()
	select {
	case err := <-answer:
		return err == nil
	case <-time.After(timeout):
		return false
	}
}

// contextReader ends an upload when its context does. Without it a slow
// upload would go on after its timeout.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// do runs fn with a connection.
func (s *Store) do(ctx context.Context, fn func(*client) error) error {
	c, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer s.watch(ctx, c)()
	return fn(c)
}

func (s *Store) path(key string) string { return path.Join(s.root, key) }

// body is an open remote file.
type body struct {
	*sftp.File
	stop func() bool
}

func (b *body) Close() error {
	b.stop()
	return b.File.Close()
}

// Get implements storage.Backend.
func (s *Store) Get(ctx context.Context, key string) (*storage.Object, error) {
	c, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	stop := s.watch(ctx, c)
	f, err := c.Open(s.path(key))
	if err != nil {
		stop()
		if errors.Is(err, os.ErrNotExist) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	b := &body{File: f, stop: stop}
	info, err := f.Stat()
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	return &storage.Object{Size: info.Size(), ModTime: info.ModTime(), Body: b}, nil
}

// Put implements storage.Backend.
func (s *Store) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	return s.do(ctx, func(c *client) error {
		p := s.path(key)
		tmp := path.Join(path.Dir(p), tempPrefix+rand.Text())
		f, err := c.Create(tmp)
		if errors.Is(err, os.ErrNotExist) {
			if err := c.MkdirAll(path.Dir(p)); err != nil {
				return err
			}
			f, err = c.Create(tmp)
		}
		if err != nil {
			return err
		}
		n, err := io.Copy(f, contextReader{ctx, body})
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil && n != size {
			err = fmt.Errorf("body is %d bytes, want %d", n, size)
		}
		if err == nil {
			err = rename(c, tmp, p)
		}
		if err != nil {
			_ = c.Remove(tmp)
		}
		return err
	})
}

// rename moves a finished temp file into place, replacing an older object.
func rename(c *client, from, to string) error {
	if _, ok := c.HasExtension(posixRename); ok {
		return c.PosixRename(from, to)
	}
	// Between the two steps the object is missing, which is only a miss.
	if err := c.Remove(to); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return c.Rename(from, to)
}

// List implements storage.Backend. It also removes temp files that a
// crashed writer left behind.
func (s *Store) List(ctx context.Context, prefix string, fn func(storage.Item) error) error {
	return s.do(ctx, func(c *client) error { return s.list(ctx, c, strings.TrimSuffix(prefix, "/"), fn) })
}

// list calls fn for the objects in dir and below.
func (s *Store) list(ctx context.Context, c *client, dir string, fn func(storage.Item) error) error {
	infos, err := c.ReadDirContext(ctx, s.path(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, info := range infos {
		key := path.Join(dir, info.Name())
		switch {
		case info.IsDir():
			err = s.list(ctx, c, key, fn)
		case !strings.HasPrefix(info.Name(), tempPrefix):
			err = fn(storage.Item{Key: key, Size: info.Size(), ModTime: info.ModTime()})
		case time.Since(info.ModTime()) > staleTemp:
			_ = c.Remove(s.path(key))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Delete implements storage.Backend.
func (s *Store) Delete(ctx context.Context, key string) error {
	return s.do(ctx, func(c *client) error {
		err := c.Remove(s.path(key))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

// Touch implements storage.Backend.
func (s *Store) Touch(ctx context.Context, key string) error {
	return s.do(ctx, func(c *client) error {
		now := time.Now()
		err := c.Chtimes(s.path(key), now, now)
		if errors.Is(err, os.ErrNotExist) {
			return storage.ErrNotFound
		}
		return err
	})
}

// Close implements storage.Backend.
func (s *Store) Close() error {
	s.sem <- struct{}{}
	c := s.client
	s.client = nil
	<-s.sem
	if c != nil {
		c.shut()
	}
	return nil
}
