package drive

import (
	"context"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// hurry serves what somebody waits for: opening a file or a folder. It has its
// own connection, as a cloud that slows one down makes everything on it wait,
// and checking a big drive after a start asks thousands of questions.
type hurry struct {
	mu      sync.Mutex
	own     fs.Fs // nil until connected
	waiting int
	last    time.Time // when the last one was served
}

type hurrying struct{}

func (h *hurry) connect(ctx context.Context, name string) {
	st, err := state.Load()
	if err != nil {
		return
	}
	a, err := st.Get(name)
	if err != nil {
		return
	}
	f, err := fs.NewFs(ctx, Remote(a))
	if err != nil {
		if ctx.Err() == nil {
			fs.Errorf(nil, "cdx: opening files shares the connection of the drive: %v", err)
		}
		return
	}
	h.mu.Lock()
	h.own = f
	h.mu.Unlock()
}

// begin announces that somebody waits, until done is called.
func (h *hurry) begin(ctx context.Context) (_ context.Context, done func()) {
	h.mu.Lock()
	h.waiting++
	h.mu.Unlock()
	return context.WithValue(ctx, hurrying{}, true), sync.OnceFunc(func() {
		h.mu.Lock()
		h.waiting--
		h.last = time.Now()
		h.mu.Unlock()
	})
}

// yield lets those who wait go first. They often come in a row, so it stays
// aside for a moment, but never for long.
func (h *hurry) yield(ctx context.Context) {
	for range 100 {
		h.mu.Lock()
		busy := h.waiting > 0 || time.Since(h.last) < 2*time.Second
		h.mu.Unlock()
		if !busy || ctx.Err() != nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// cloud is the connection to use for ctx.
func (n *native) cloud(ctx context.Context) fs.Fs {
	if ctx.Value(hurrying{}) != nil {
		n.hurry.mu.Lock()
		defer n.hurry.mu.Unlock()
		if n.hurry.own != nil {
			return n.hurry.own
		}
	}
	return n.d.fs
}
