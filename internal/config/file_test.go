package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestMain keeps the developer's own configuration out of the tests.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gcl-config-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("XDG_CONFIG_HOME", dir)
	_ = os.Setenv("AppData", dir)
	systemPath = filepath.Join(dir, "system.conf")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// writeFiles sets the user's and the system's configuration file. An empty
// text means no file.
func writeFiles(t *testing.T, user, system string) (userPath string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("AppData", dir)
	old := systemPath
	t.Cleanup(func() { systemPath = old })
	systemPath = filepath.Join(dir, "system.conf")
	userPath = filepath.Join(dir, "go-cache-lru.conf")
	for path, text := range map[string]string{userPath: user, systemPath: system} {
		if text == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return userPath
}

func TestFilePrecedence(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv(EnvTargetSize, "1M")
	for _, tc := range []struct {
		flag, env, user, system string
		want                    int64
	}{
		{"5G", "4G", "3G", "2G", 5 << 30},
		{"", "4G", "3G", "2G", 4 << 30},
		{"", "", "3G", "2G", 3 << 30},
		{"", "", "", "2G", 2 << 30},
		{"", "", "", "", 30 << 30},
	} {
		line := func(v string) string {
			if v == "" {
				return ""
			}
			return "max-size = " + v + "\n"
		}
		writeFiles(t, line(tc.user), line(tc.system))
		t.Setenv(EnvMaxSize, tc.env)
		var args []string
		if tc.flag != "" {
			args = append(args, "--max-size="+tc.flag)
		}
		c, err := parse(t, args...)
		if err != nil {
			t.Fatal(err)
		}
		if c.MaxSize != tc.want {
			t.Errorf("%+v: max size %d", tc, c.MaxSize)
		}
	}
}

func TestFileSettings(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	for _, k := range settings {
		t.Setenv(k, "")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// The remote contains "=" and "#", which only count at the start of a
	// value and of a line.
	writeFiles(t, "\ufeff# comment\r\n\r\n dir = ~/lru dir\r\nidle-timeout=2h\nauto-update = true\n"+
		"remote = s3://b/p?region=x&insecure=1#f\nshutdown-timeout = \"3m\"\n", "")
	c, err := parse(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.Dir != filepath.Join(home, "lru dir") || c.IdleTimeout != 2*time.Hour || !c.AutoUpdate ||
		c.Remote != "s3://b/p?region=x&insecure=1#f" || c.DrainTimeout != 3*time.Minute {
		t.Fatalf("got %+v", c)
	}
}

func TestFileErrors(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	for _, k := range settings {
		t.Setenv(k, "")
	}
	for _, line := range []string{
		"max-siez = 1G", "max-size", "= 1G", "dir = /other", "json = true",
		"max-size = lots", "idle-timeout = soon", "auto-update = maybe",
	} {
		path := writeFiles(t, "dir = /x\n"+line+"\n", "")
		_, err := parse(t)
		if want := fmt.Sprintf("%s:2: ", path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want it to contain %q", line, err, want)
		}
	}

	path := writeFiles(t, "", "")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := parse(t); err == nil {
		t.Error("unreadable file: want error")
	}
}

// TestTemplate checks that the starter file names every setting, changes
// nothing until edited, and shows the real defaults.
func TestTemplate(t *testing.T) {
	t.Setenv(EnvFilesID, "same") // compare only the settings
	t.Setenv("GOCACHE", t.TempDir())
	for _, k := range settings {
		t.Setenv(k, "")
	}
	writeFiles(t, "", "")
	want, err := parse(t)
	if err != nil {
		t.Fatal(err)
	}
	path, err := WriteTemplate()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := parse(t); err != nil || got != want {
		t.Fatalf("starter file changes the settings: %+v, %v; want %+v", got, err, want)
	}
	if _, err := WriteTemplate(); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second WriteTemplate: %v, want ErrExist", err)
	}

	enabled := regexp.MustCompile(`(?m)^#(\S+ = )`).ReplaceAllString(template, "$1")
	values, err := parseFile(path, enabled)
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != len(settings) {
		t.Errorf("%d settings in the starter file, want %d", len(values), len(settings))
	}
	if err := os.WriteFile(path, []byte(enabled), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := parse(t)
	if err != nil {
		t.Fatal(err)
	}
	// These have no fixed default.
	got.Dir, got.Socket, got.Remote = want.Dir, want.Socket, want.Remote
	if got != want {
		t.Errorf("starter file shows other defaults:\n%+v\n%+v", got, want)
	}
}

func TestFilesID(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	path := writeFiles(t, "max-size = 50G\n", "")
	c, err := parse(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.FilesID == "" || FilesID() != c.FilesID {
		t.Fatalf("ID %q without a change, settings have %q", FilesID(), c.FilesID)
	}
	seen := map[string]string{c.FilesID: "start"}
	for _, step := range []struct {
		name   string
		change func() error
	}{
		// The same size: only the contents tell them apart.
		{"edited", func() error { return os.WriteFile(path, []byte("max-size = 60G\n"), 0o644) }},
		{"emptied", func() error { return os.WriteFile(path, nil, 0o644) }},
		{"deleted", func() error { return os.Remove(path) }},
		{"system file", func() error { return os.WriteFile(systemPath, []byte("max-size = 60G\n"), 0o644) }},
	} {
		if err := step.change(); err != nil {
			t.Fatal(err)
		}
		id := FilesID()
		if old, dup := seen[id]; dup {
			t.Errorf("%s: same ID as %s", step.name, old)
		}
		seen[id] = step.name
	}

	// A daemon that starts after an edit must still see it as a change.
	t.Setenv(EnvFilesID, c.FilesID)
	d, err := parse(t, c.Args()...)
	if err != nil {
		t.Fatal(err)
	}
	if d.FilesID != c.FilesID || FilesID() == d.FilesID {
		t.Error("the daemon takes the edited file for the one its settings came from")
	}
}

// A build can switch the remote off with an empty flag. The daemon reads the
// file too and must not switch it on again.
func TestEmptyRemoteReachesDaemon(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	writeFiles(t, "remote = file:///srv/cache\n", "")
	c, err := parse(t, "--remote=")
	if err != nil {
		t.Fatal(err)
	}
	d, err := parse(t, c.Args()...)
	if err != nil {
		t.Fatal(err)
	}
	if c.Remote != "" || d.Remote != "" {
		t.Errorf("client uses remote %q, daemon %q; want none", c.Remote, d.Remote)
	}
}
