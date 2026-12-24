package sftpstore

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/juev/go-cache-lru/internal/storage"
	"github.com/juev/go-cache-lru/internal/storage/storagetest"
)

// server is an SSH server that offers SFTP on the local file system.
type server struct {
	addr     string
	hostKeys []ssh.Signer
	userKey  ed25519.PrivateKey // the only one that may log in

	mu    sync.Mutex
	conns []net.Conn
}

func newSigner(t *testing.T, key any) ssh.Signer {
	t.Helper()
	s, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func startServer(t *testing.T) *server {
	t.Helper()
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{userKey: newKey(t), hostKeys: []ssh.Signer{newSigner(t, ec), newSigner(t, newKey(t))}}
	allowed := string(newSigner(t, s.userKey).PublicKey().Marshal())
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) != allowed {
				return nil, errors.New("unknown key")
			}
			return nil, nil
		},
	}
	for _, k := range s.hostKeys {
		config.AddHostKey(k)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.addr = l.Addr().String()
	t.Cleanup(func() { _ = l.Close(); s.hangUp() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			go serve(conn, config)
		}
	}()
	return s
}

func serve(conn net.Conn, config *ssh.ServerConfig) {
	defer func() { _ = conn.Close() }()
	_, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range reqs {
				_ = r.Reply(r.Type == "subsystem", nil)
			}
		}()
		go func() {
			if s, err := sftp.NewServer(ch); err == nil {
				_ = s.Serve()
			}
			_ = ch.Close()
		}()
	}
}

// hangUp cuts all connections and returns how many there were.
func (s *server) hangUp() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.conns)
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
	return n
}

func writeFile(t *testing.T, path, data string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (s *server) writeKey(t *testing.T, path string) string {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(s.userKey, "")
	if err != nil {
		t.Fatal(err)
	}
	return writeFile(t, path, string(pem.EncodeToMemory(block)))
}

// knownHosts writes a known_hosts file that has key for the server.
func (s *server) knownHosts(t *testing.T, path string, key ssh.PublicKey) string {
	t.Helper()
	return writeFile(t, path, knownhosts.Line([]string{s.addr}, key)+"\n")
}

// open returns a store in a new directory of the server.
func (s *server) open(t *testing.T, query url.Values) storage.Backend {
	t.Helper()
	u := url.URL{Scheme: "sftp", User: url.User("me"), Host: s.addr,
		Path:     strings.TrimPrefix(storagetest.FileURL(filepath.Join(t.TempDir(), "cache")), "file://"),
		RawQuery: query.Encode()}
	b, err := storage.Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// login returns the URL parameters of a login that works.
func (s *server) login(t *testing.T) url.Values {
	t.Helper()
	dir := t.TempDir()
	return url.Values{
		"key":         {s.writeKey(t, filepath.Join(dir, "key"))},
		"known_hosts": {s.knownHosts(t, filepath.Join(dir, "known_hosts"), s.hostKeys[0].PublicKey())},
	}
}

// reach reports whether the server answers a request.
func reach(b storage.Backend) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := b.Get(ctx, "v2/ab/missing"); !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return nil
}

func TestStore(t *testing.T) {
	s := startServer(t)
	storagetest.Run(t, s.open(t, s.login(t)))
}

func TestHostKey(t *testing.T) {
	s := startServer(t)
	login := s.login(t)
	// Whichever of its keys is on file, the client must ask for that one.
	for _, k := range s.hostKeys {
		login.Set("known_hosts", s.knownHosts(t, filepath.Join(t.TempDir(), "known_hosts"), k.PublicKey()))
		if err := reach(s.open(t, login)); err != nil {
			t.Errorf("known %s key: %v", k.PublicKey().Type(), err)
		}
	}
	for name, file := range map[string]string{
		"unknown": writeFile(t, filepath.Join(t.TempDir(), "known_hosts"), ""),
		"changed": s.knownHosts(t, filepath.Join(t.TempDir(), "known_hosts"), newSigner(t, newKey(t)).PublicKey()),
		"no file": filepath.Join(t.TempDir(), "missing"),
	} {
		login.Set("known_hosts", file)
		if err := reach(s.open(t, login)); err == nil {
			t.Errorf("%s host key accepted", name)
		}
	}
}

func TestLogin(t *testing.T) {
	s := startServer(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	s.knownHosts(t, filepath.Join(home, ".ssh", "known_hosts"), s.hostKeys[0].PublicKey())

	if err := reach(s.open(t, nil)); err == nil || !strings.Contains(err.Error(), "no usable SSH key") {
		t.Errorf("without a key: %v", err)
	}

	key := s.writeKey(t, filepath.Join(home, ".ssh", "id_ed25519"))
	if err := reach(s.open(t, nil)); err != nil {
		t.Errorf("default key: %v", err)
	}
	if err := os.Rename(key, filepath.Join(home, "cache_key")); err != nil {
		t.Fatal(err)
	}
	if err := reach(s.open(t, url.Values{"key": {"~/cache_key"}})); err != nil {
		t.Errorf("key in the home directory: %v", err)
	}

	keys := agent.NewKeyring()
	if err := keys.Add(agent.AddedKey{PrivateKey: s.userKey}); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "agent") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keys, conn); _ = conn.Close() }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", l.Addr().String())
	if err := reach(s.open(t, nil)); err != nil {
		t.Errorf("agent: %v", err)
	}
}

func TestReconnect(t *testing.T) {
	s := startServer(t)
	b := s.open(t, s.login(t))
	if err := reach(b); err != nil {
		t.Fatal(err)
	}
	if n := s.hangUp(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
	// The request that meets the lost connection may fail.
	var err error
	for range 50 {
		if err = reach(b); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no new connection: %v", err)
}

// A server that accepts connections and stays silent must not hold a
// request beyond its timeout.
func TestSilentServer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	s := &server{addr: l.Addr().String(), userKey: newKey(t), hostKeys: []ssh.Signer{newSigner(t, newKey(t))}}
	b := s.open(t, s.login(t))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := b.Get(ctx, "v2/ab/abcdef"); err == nil {
		t.Error("want an error")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("returned after %v", d)
	}
	b.(*Store).dialTimeout = 100 * time.Millisecond
	within(t, 5*time.Second, "delete without a deadline", func() {
		if err := b.Delete(context.Background(), "v2/ab/abcdef"); err == nil {
			t.Error("want an error")
		}
	})
}

// freezer forwards connections to addr until frozen is closed. Then it
// passes nothing on but keeps them open, like a VPN that went down.
func freezer(t *testing.T, addr string, frozen <-chan struct{}) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	forward := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			select {
			case <-frozen:
				_, _ = io.Copy(io.Discard, src)
				return
			default:
			}
			if err != nil {
				_ = dst.Close()
				return
			}
			_, _ = dst.Write(buf[:n])
		}
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", addr)
			if err != nil {
				_ = in.Close()
				continue
			}
			t.Cleanup(func() { _ = in.Close(); _ = out.Close() })
			go forward(in, out)
			go forward(out, in)
		}
	}()
	return l.Addr().String()
}

// within fails the test if fn does not return in time.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Errorf("%s still hangs after %v", what, d)
	}
}

// A connection that died without notice must hold up neither requests nor
// the shutdown.
func TestDeadConnection(t *testing.T) {
	for _, name := range []string{"get", "close"} {
		t.Run(name, func(t *testing.T) {
			s := startServer(t)
			frozen := make(chan struct{})
			s.addr = freezer(t, s.addr, frozen)
			u := s.open(t, s.login(t)).(*Store)
			u.aliveTimeout = 200 * time.Millisecond
			if err := reach(u); err != nil {
				t.Fatal(err)
			}
			close(frozen)
			if name == "close" {
				within(t, 5*time.Second, "close", func() { _ = u.Close() })
				return
			}
			within(t, 5*time.Second, "get", func() {
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				defer cancel()
				if _, err := u.Get(ctx, "v2/ab/abcdef"); err == nil {
					t.Error("want an error")
				}
			})
		})
	}
}

// One slow transfer must not break the others on the same connection.
func TestTimeoutKeepsConnection(t *testing.T) {
	s := startServer(t)
	b := s.open(t, s.login(t))
	if err := reach(b); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := b.Put(ctx, "v2/ab/slow", 1<<30, slowReader{}); err == nil {
		t.Error("upload went on after its timeout")
	}
	time.Sleep(100 * time.Millisecond) // for the check of the connection
	if err := reach(b); err != nil {
		t.Error(err)
	}
	if n := s.hangUp(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

type slowReader struct{}

func (slowReader) Read(p []byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	return min(len(p), 100), nil
}

func TestURL(t *testing.T) {
	for _, raw := range []string{
		"sftp:///path",
		"sftp://host",
		"sftp://host/",
		"sftp://me:secret@host/path",
	} {
		_, err := storage.Open(context.Background(), raw)
		if err == nil {
			t.Errorf("%s: want an error", raw)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error shows the password: %v", raw, err)
		}
	}
}
