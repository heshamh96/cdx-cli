package drive

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/fstest/mockfs"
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

// A save must not trust old knowledge of where folders are.
func TestForget(t *testing.T) {
	f, err := mockfs.NewFs(context.Background(), "own", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	flushed := 0
	f.Features().DirCacheFlush = func() { flushed++ }
	h := &hurry{own: f}
	for i, c := range []struct {
		age  time.Duration
		want int
	}{{time.Minute, 1}, {time.Minute, 1}, {0, 2}} {
		if h.forget(c.age); flushed != c.want {
			t.Errorf("%d: forgot %d times, not %d", i, flushed, c.want)
		}
	}
	ctx, done := h.save(context.Background())
	if ctx.Value(hurrying{}) == nil || h.waiting != 1 {
		t.Error("a save does not go first")
	}
	done()
	(&hurry{}).forget(0) // not connected yet
}
