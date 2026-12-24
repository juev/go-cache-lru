package config

import (
	"flag"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/juev/go-cache-lru/internal/codec"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"30GiB": 30 << 30, "30G": 30 << 30, "30gb": 30e9, "512MiB": 512 << 20,
		"1.5G": 3 << 29, "100": 100, "4 KiB": 4096, "10B": 10,
	} {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "abc", "-1G", "G"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q): want error", in)
		}
	}
}

func parse(t *testing.T, args ...string) (Config, error) {
	t.Helper()
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	f := Register(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return f.Resolve()
}

func TestDefaults(t *testing.T) {
	gocache := t.TempDir()
	t.Setenv("GOCACHE", gocache)
	for _, k := range []string{EnvDir, EnvMaxSize, EnvTargetSize, EnvSocket, EnvRemote, EnvAutoUpdate, EnvUpdateEvery, EnvCompression} {
		t.Setenv(k, "")
	}
	c, err := parse(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.Dir != gocache || c.GoCache != gocache || c.MaxSize != 30<<30 || c.TargetSize != 25<<30 || c.Compression != codec.Zstd {
		t.Fatalf("defaults: %+v", c)
	}
	if c.AutoUpdate || c.UpdateInterval != 6*time.Hour {
		t.Fatalf("update defaults: auto-update %v, interval %v; want false, 6h", c.AutoUpdate, c.UpdateInterval)
	}
}

func TestAutoUpdateSettings(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv(EnvAutoUpdate, "true")
	t.Setenv(EnvUpdateEvery, "12h")
	c, err := parse(t)
	if err != nil {
		t.Fatal(err)
	}
	if !c.AutoUpdate || c.UpdateInterval != 12*time.Hour {
		t.Fatalf("from the environment: auto-update %v, interval %v; want true, 12h", c.AutoUpdate, c.UpdateInterval)
	}
	c, err = parse(t, "--auto-update=false", "--update-interval=24h")
	if err != nil {
		t.Fatal(err)
	}
	if c.AutoUpdate || c.UpdateInterval != 24*time.Hour {
		t.Fatalf("flags over the environment: auto-update %v, interval %v; want false, 24h", c.AutoUpdate, c.UpdateInterval)
	}
}

func TestRejectsBadUpdateSettings(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	for _, tc := range []struct{ auto, every string }{
		{"maybe", ""},
		{"", "soon"},
		{"", "0s"},
		{"", "-6h"},
		{"", "59m"}, // below the minimum, which keeps requests to GitHub rare
	} {
		t.Setenv(EnvAutoUpdate, tc.auto)
		t.Setenv(EnvUpdateEvery, tc.every)
		if _, err := parse(t); err == nil {
			t.Errorf("%s=%q %s=%q: want error", EnvAutoUpdate, tc.auto, EnvUpdateEvery, tc.every)
		}
	}
	t.Setenv(EnvAutoUpdate, "")
	t.Setenv(EnvUpdateEvery, "")
	if _, err := parse(t, "--update-interval=30m"); err == nil {
		t.Error("--update-interval=30m: want error")
	}
}

// TestArgsForwardUpdateSettings checks that a spawned daemon gets the
// client's update settings even when its inherited environment says
// otherwise.
func TestArgsForwardUpdateSettings(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	for _, auto := range []bool{true, false} {
		t.Setenv(EnvAutoUpdate, "")
		t.Setenv(EnvUpdateEvery, "")
		c, err := parse(t, "--auto-update="+strconv.FormatBool(auto), "--update-interval=3h")
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAutoUpdate, strconv.FormatBool(!auto))
		t.Setenv(EnvUpdateEvery, "48h")
		d, err := parse(t, c.Args()...)
		if err != nil {
			t.Fatal(err)
		}
		if d.AutoUpdate != auto || d.UpdateInterval != 3*time.Hour {
			t.Fatalf("daemon got auto-update %v, interval %v; client had %v, 3h (args %q)", d.AutoUpdate, d.UpdateInterval, auto, c.Args())
		}
	}
}

func TestFlagsOverrideEnv(t *testing.T) {
	gocache, dir := t.TempDir(), t.TempDir()
	t.Setenv("GOCACHE", gocache)
	t.Setenv(EnvDir, "/nonexistent")
	t.Setenv(EnvMaxSize, "1G")
	t.Setenv(EnvTargetSize, "")
	c, err := parse(t, "--dir="+dir, "--max-size=30GiB", "--target-size=25GiB")
	if err != nil {
		t.Fatal(err)
	}
	if c.Dir != dir || c.GoCache != gocache || c.MaxSize != 30<<30 || c.TargetSize != 25<<30 {
		t.Fatalf("got %+v", c)
	}
	if !strings.HasPrefix(c.Socket, filepath.Join(dir, "gocacheprog")) && !strings.Contains(c.Socket, "gocachelru-") {
		t.Fatalf("socket %s", c.Socket)
	}
}

func TestArgsRoundTrip(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	c, err := parse(t, "--dir="+t.TempDir(), "--max-size=3G", "--target-size=2G", "--remote=file:///x", "--idle-timeout=1h", "--compression=lz4", "--remote-max-size=5G")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := parse(t, c.Args()...)
	if err != nil {
		t.Fatal(err)
	}
	if c != c2 {
		t.Fatalf("round trip:\n%+v\n%+v", c, c2)
	}
}

func TestRejectsTargetAboveMax(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	if _, err := parse(t, "--max-size=1G", "--target-size=2G"); err == nil {
		t.Fatal("want error")
	}
}

func TestProgArgs(t *testing.T) {
	const self = "/usr/local/bin/go-cache-lru"
	for _, tc := range []struct {
		prog string
		want []string
	}{
		{"go-cache-lru", []string{}},
		{"/home/me/go/bin/go-cache-lru --dir=/tmp/c --max-size=1GiB", []string{"--dir=/tmp/c", "--max-size=1GiB"}},
		{`  "/my bin/go-cache-lru"  --dir '/a b'  `, []string{"--dir", "/a b"}},
		{"/usr/bin/other-prog --dir=/tmp/c", nil},
		{`go-cache-lru "--dir=/unterminated`, nil},
		{`go-cache-lru --dir="/a"`, []string{`--dir="/a"`}},
		{"", nil},
	} {
		got := progArgs(tc.prog, self)
		if (got == nil) != (tc.want == nil) || strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("progArgs(%q) = %q, want %q", tc.prog, got, tc.want)
		}
	}
}
