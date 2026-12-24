package main

import (
	"testing"

	"github.com/juev/go-cache-lru/internal/cache"
)

func TestCompressedLine(t *testing.T) {
	s := cache.Snapshot{Objects: 10}
	if got, want := compressedLine(s), "0 of 10 objects"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	s.Compressed, s.CompressedFrom, s.CompressedSize = 4, 8<<30, 2<<30
	if got, want := compressedLine(s), "4 of 10 objects, 8.0 GiB stored as 2.0 GiB, 6.0 GiB saved"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestTrimpathHint(t *testing.T) {
	for flags, want := range map[string]string{
		"":                       `go env -w GOFLAGS="-trimpath"`,
		"-mod=vendor":            `go env -w GOFLAGS="-mod=vendor -trimpath"`,
		"-trimpath=false -v":     `go env -w GOFLAGS="-v -trimpath"`,
		"-trimpath":              "",
		"-mod=vendor --trimpath": "",
		"-trimpath=true":         "",
	} {
		if got := trimpathHint(flags); got != want {
			t.Errorf("trimpathHint(%q) = %q, want %q", flags, got, want)
		}
	}
}
