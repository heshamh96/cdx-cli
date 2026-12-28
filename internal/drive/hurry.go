package drive

import (
	"context"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// hurry serves what somebody waits for: opening a file or a folder, and saving. It has its
// own connection, as a cloud that slows one down makes everything on it wait,
// and checking a big drive after a start asks thousands of questions.
type hurry struct {
	mu      sync.Mutex
	own     fs.Fs // nil until connected
	waiting int
	last    time.Time // when the last one was served
	fresh   time.Time // when own last forgot where folders are
}

type hurrying struct{}

func (h *hurry) connect(ctx context.Context, d *Drive) {
	st, err := state.Load()
	if err != nil {
		return
	}
	a, err := st.Get(d.Name)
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
	d.watch(f)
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

// save is begin for a change made on this Mac. The connection remembers where
// folders are and hears nothing of moves, so a save first makes it look again: a
// file must never go to a folder that was moved or deleted.
func (h *hurry) save(ctx context.Context) (context.Context, func()) {
	ctx, done := h.begin(ctx)
	h.forget(5 * time.Second)
	time.AfterFunc(10*time.Second, done) // a big file must not hold up everything else
	return ctx, done
}

// forget drops what the connection knows about folders, if it is older than age.
func (h *hurry) forget(age time.Duration) {
	h.mu.Lock()
	own := h.own
	old := own != nil && time.Since(h.fresh) >= age
	if old {
		h.fresh = time.Now()
	}
	h.mu.Unlock()
	if old {
		if flush := own.Features().DirCacheFlush; flush != nil {
			flush()
		}
	}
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
