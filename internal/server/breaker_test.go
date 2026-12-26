package server

import (
	"errors"
	"testing"
	"time"

	"github.com/juev/go-cache-lru/internal/storage"
)

func TestBreaker(t *testing.T) {
	var b breaker
	now := time.Now()
	fail := errors.New("down")

	for i := range breakerErrors - 1 {
		if opened, _ := b.done(now, fail); opened || !b.allow(now) {
			t.Fatalf("open after %d errors", i+1)
		}
	}
	// A missing object is an answer: the count starts over.
	b.done(now, storage.ErrNotFound)
	for range breakerErrors - 1 {
		b.done(now, fail)
	}
	if !b.allow(now) {
		t.Fatal("open although the errors were not consecutive")
	}
	if opened, _ := b.done(now, fail); !opened {
		t.Fatal("did not open")
	}
	if b.allow(now.Add(breakerPause - time.Second)) {
		t.Fatal("allowed during the pause")
	}

	// After the pause one caller probes, the others keep skipping.
	now = now.Add(breakerPause)
	if !b.allow(now) || b.allow(now) {
		t.Fatal("want exactly one probe")
	}
	if opened, _ := b.done(now, fail); opened {
		t.Fatal("a failed probe reported as opening again")
	}
	if b.allow(now) {
		t.Fatal("allowed right after a failed probe")
	}
	now = now.Add(breakerPause)
	if !b.allow(now) {
		t.Fatal("no second probe")
	}
	if _, closed := b.done(now, nil); !closed || !b.allow(now) || !b.allow(now) {
		t.Fatal("did not close after a successful probe")
	}
}
