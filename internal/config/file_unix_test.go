//go:build !windows

package config

import (
	"path/filepath"
	"testing"
)

func TestPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	fallback := filepath.Join(home, ".config", "go-cache-lru.conf")
	// The XDG specification says to ignore a relative path.
	for xdg, want := range map[string]string{
		"": fallback, "conf": fallback, "/xdg": "/xdg/go-cache-lru.conf",
	} {
		t.Setenv("XDG_CONFIG_HOME", xdg)
		if got := Paths(); len(got) != 2 || got[0] != want || got[1] != systemPath {
			t.Errorf("XDG_CONFIG_HOME=%q: %q, want %q and %q", xdg, got, want, systemPath)
		}
	}
}
