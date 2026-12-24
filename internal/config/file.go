package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/juev/go-cache-lru/internal/codec"
)

// Flags in GOCACHEPROG are hard to read, and shells, IDEs and scripts each
// need the same ones. A configuration file holds the settings once. It only
// supplies defaults for flags, so everything behind the flags works the same
// with and without a file: Register asks defaults, and defaults asks the
// environment, the user's file and the system's file, in this order.

const fileName = "go-cache-lru.conf"

// settings maps each flag that a configuration file may set to its
// environment variable.
var settings = map[string]string{
	"dir":              EnvDir,
	"max-size":         EnvMaxSize,
	"target-size":      EnvTargetSize,
	"compression":      EnvCompression,
	"remote":           EnvRemote,
	"remote-max-size":  EnvRemoteMax,
	"socket":           EnvSocket,
	"idle-timeout":     EnvIdleTimeout,
	"shutdown-timeout": EnvDrainTimeout,
	"auto-update":      EnvAutoUpdate,
	"update-interval":  EnvUpdateEvery,
}

// template is what WriteTemplate writes. The settings are commented out, so
// a file nobody edited does not pin today's defaults.
const template = `# Configuration of go-cache-lru, see
# https://github.com/juev/go-cache-lru#configuration-file
#
# Remove the "#" in front of a setting to change it. The values shown are the
# defaults. Flags and GOCACHELRU_* variables win over this file.

# Cache directory. Default: the go command's GOCACHE.
#dir = ~/.cache/go-lru

# The cache is shrunk to target-size when it grows above max-size.
#max-size = 30GiB
#target-size = 25GiB

# Compression of objects not used recently: zstd, lz4 or none.
#compression = zstd

# Remote storage shared by several machines. Default: none.
#remote = s3://my-bucket/go-cache?region=eu-central-1

# Delete the least recently used remote objects above this size; 0 means
# never. One machine with this setting is enough.
#remote-max-size = 0

# Daemon socket. Default: gocacheprog/daemon.sock in the cache directory.
#socket = ~/.cache/go-lru/gocacheprog/daemon.sock

# Stop the daemon after this long without go commands; 0 means never.
#idle-timeout = 0s

# How long shutdown waits for running go commands.
#shutdown-timeout = 1m

# Install new releases from GitHub, and how often to look for them.
#auto-update = false
#update-interval = 6h
`

// WriteTemplate creates the user's configuration file and returns its path.
// It never overwrites a file, because the user may have edited it.
func WriteTemplate() (string, error) {
	path := userPath()
	if path == "" {
		return "", errors.New("no home directory for the configuration file")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(template)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return path, err
}

// Paths returns the configuration files in order of precedence. They need
// not exist.
func Paths() []string {
	var paths []string
	for _, p := range []string{userPath(), systemPath} {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// fileValue is a setting from a configuration file. It remembers its
// position, so that an error found later can still say where to fix it.
type fileValue struct {
	value string
	pos   string // "<path>:<line>"
}

// readFiles returns the contents of the files, nil for a missing one, and an
// ID that changes with them.
func readFiles(paths []string) (contents [][]byte, id string, err error) {
	h := sha256.New()
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, "unreadable", err
		}
		contents = append(contents, data)
		_, _ = fmt.Fprintf(h, "%q %v %d\n%s", path, err == nil, len(data), data)
	}
	return contents, hex.EncodeToString(h.Sum(nil)), nil
}

// FilesID identifies the current contents of the configuration files. The
// daemon compares it with Config.FilesID to notice a change.
func FilesID() string {
	_, id, _ := readFiles(Paths())
	return id
}

// loadFiles reads the files that exist. A setting in an earlier file wins,
// so a user can change a single one of the system's settings.
func loadFiles(paths []string) (values map[string]fileValue, id string, err error) {
	contents, id, err := readFiles(paths)
	if err != nil {
		return nil, id, err
	}
	values = make(map[string]fileValue)
	for i, path := range paths {
		file, err := parseFile(path, string(contents[i]))
		if err != nil {
			return nil, id, err
		}
		for key, v := range file {
			if _, ok := values[key]; !ok {
				values[key] = v
			}
		}
	}
	return values, id, nil
}

// parseFile parses lines of the form "flag-name = value". Lines starting
// with "#" are comments. Unknown and repeated settings are errors: ignoring
// a typo in max-size would let the cache grow unnoticed.
func parseFile(path, text string) (map[string]fileValue, error) {
	values := make(map[string]fileValue)
	text = strings.TrimPrefix(text, "\ufeff") // Windows editors add it
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		pos := fmt.Sprintf("%s:%d", path, i+1)
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s: want \"name = value\", got %q", pos, line)
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if _, ok := settings[key]; !ok {
			return nil, fmt.Errorf("%s: unknown setting %q", pos, key)
		}
		if _, dup := values[key]; dup {
			return nil, fmt.Errorf("%s: %s is set twice", pos, key)
		}
		if n := len(value); n >= 2 && value[0] == '"' && value[n-1] == '"' {
			value = value[1 : n-1]
		}
		values[key] = fileValue{value: value, pos: pos}
	}
	return values, nil
}

// defaults resolves the default of each flag: its environment variable,
// then the configuration files, then the built-in value. It collects
// errors, because flags are registered before errors can be reported.
type defaults struct {
	files map[string]fileValue
	id    string // see Config.FilesID
	err   error
}

// loadDefaults reads the configuration files.
func loadDefaults() *defaults {
	files, id, err := loadFiles(Paths())
	if v := os.Getenv(EnvFilesID); v != "" {
		id = v
	}
	return &defaults{files: files, id: id, err: err}
}

// lookup returns the configured value of a flag and where it comes from.
// The source is empty if the flag is not configured.
func (d *defaults) lookup(name string) (value, source string) {
	env := settings[name]
	if v := os.Getenv(env); v != "" {
		return v, env
	}
	v := d.files[name]
	return v.value, v.pos
}

// parse applies fn to the configured value of a flag, if there is one.
func (d *defaults) parse(name string, fn func(string) error) {
	v, source := d.lookup(name)
	if source == "" {
		return
	}
	if err := fn(v); err != nil {
		d.err = errors.Join(d.err, fmt.Errorf("%s: %w", source, err))
	}
}

// The methods below return the default of a flag by type. def is the
// built-in value.

func (d *defaults) string(name string) string {
	v, _ := d.lookup(name)
	return v
}

func (d *defaults) size(name, def string) string {
	d.parse(name, func(v string) error {
		def = v
		_, err := ParseSize(v)
		return err
	})
	return def
}

func (d *defaults) method(name string, def codec.Method) string {
	d.parse(name, func(v string) (err error) {
		def, err = codec.Parse(v)
		return err
	})
	return def.String()
}

func (d *defaults) duration(name string, def time.Duration) time.Duration {
	d.parse(name, func(v string) (err error) {
		def, err = time.ParseDuration(v)
		return err
	})
	return def
}

func (d *defaults) bool(name string) (b bool) {
	d.parse(name, func(v string) (err error) {
		if b, err = strconv.ParseBool(v); err != nil {
			return fmt.Errorf("invalid boolean %q", v)
		}
		return nil
	})
	return b
}
