package main

import "testing"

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
