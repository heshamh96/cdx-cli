package drive

import (
	"testing"
	"time"
)

// Checking the drive waits while somebody opens a file, and goes on after it.
func TestHurry(t *testing.T) {
	var h hurry
	_, done := h.begin(t.Context())
	went := make(chan struct{})
	go func() { h.yield(t.Context()); close(went) }()
	select {
	case <-went:
		t.Fatal("did not wait")
	case <-time.After(500 * time.Millisecond):
	}
	done()
	done() // counts once
	select {
	case <-went:
	case <-time.After(10 * time.Second):
		t.Fatal("never goes on")
	}
	if h.waiting != 0 {
		t.Fatal(h.waiting)
	}
}
