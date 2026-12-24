package sftpstore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/juev/go-cache-lru/internal/config"
)

// login says who logs in, and how both sides prove their identity.
type login struct {
	user       string // empty: the current user
	key        string // empty: the agent and the default keys
	knownHosts string // empty: the default files
}

// config returns the settings for a connection to addr. The caller must call
// done after the handshake: the SSH agent signs during it, so the connection
// to the agent has to stay open until then.
func (l login) config(ctx context.Context, addr string) (_ *ssh.ClientConfig, done func(), err error) {
	name := l.user
	if name == "" {
		u, err := user.Current()
		if err != nil {
			return nil, nil, err
		}
		name = u.Username
	}
	check, err := l.hostKeys()
	if err != nil {
		return nil, nil, err
	}
	signers, done, err := l.signers(ctx)
	if err != nil {
		return nil, nil, err
	}
	return &ssh.ClientConfig{
		User:              name,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback:   check,
		HostKeyAlgorithms: knownAlgorithms(check, addr),
	}, done, nil
}

// signers returns the keys to log in with: the configured one, or else those
// of the SSH agent and the default files.
func (l login) signers(ctx context.Context) (_ []ssh.Signer, done func(), err error) {
	done = func() {}
	if l.key != "" {
		s, err := readKey(config.ExpandHome(l.key))
		if err != nil {
			return nil, nil, err
		}
		return []ssh.Signer{s}, done, nil
	}
	var signers []ssh.Signer
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		// Without an agent the default files may still do.
		if conn, err := new(net.Dialer).DialContext(ctx, "unix", sock); err == nil {
			// An agent may wait for the user to confirm.
			if t, ok := ctx.Deadline(); ok {
				_ = conn.SetDeadline(t)
			}
			done = func() { _ = conn.Close() }
			signers, _ = agent.NewClient(conn).Signers()
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
			// Skip missing files and keys with a passphrase.
			if s, err := readKey(filepath.Join(home, ".ssh", name)); err == nil {
				signers = append(signers, s)
			}
		}
	}
	if len(signers) == 0 {
		done()
		return nil, nil, errors.New("no usable SSH key: set key in the URL, or load one into the SSH agent")
	}
	return signers, done, nil
}

// readKey reads a private key without a passphrase.
func readKey(path string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// hostKeys returns the check of the server's key. There is no way to turn
// it off: whoever poses as the server can plant objects that end up in
// programs.
func (l login) hostKeys() (ssh.HostKeyCallback, error) {
	if l.knownHosts != "" {
		return knownhosts.New(config.ExpandHome(l.knownHosts))
	}
	var files []string
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".ssh", "known_hosts"))
	}
	files = append(files, "/etc/ssh/ssh_known_hosts")
	var found []string
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			found = append(found, f)
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no known_hosts file; connect once with ssh to create %s", files[0])
	}
	return knownhosts.New(found...)
}

// knownAlgorithms returns the algorithms of the keys that known_hosts has
// for addr. A server offers several keys and the client picks one. If it
// picks one that is not in the file, the check fails although the server is
// known. The result is nil, meaning any, for an unknown server.
func knownAlgorithms(check ssh.HostKeyCallback, addr string) []string {
	// The error for a key that cannot match lists the keys on file.
	var keyErr *knownhosts.KeyError
	if !errors.As(check(addr, &net.TCPAddr{}, noKey{}), &keyErr) {
		return nil
	}
	var algorithms []string
	for _, k := range keyErr.Want {
		if t := k.Key.Type(); t == ssh.KeyAlgoRSA {
			algorithms = append(algorithms, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else {
			algorithms = append(algorithms, t)
		}
	}
	return algorithms
}

// noKey is a public key that no server has.
type noKey struct{}

func (noKey) Type() string                        { return "none" }
func (noKey) Marshal() []byte                     { return []byte("none") }
func (noKey) Verify([]byte, *ssh.Signature) error { return errors.New("no key") }
