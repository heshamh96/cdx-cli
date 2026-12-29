package drive

import (
	"context"
	"io"
	"reflect"
	"sync"
	"time"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscache/writeback"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// hold stops what a drive does by itself: uploads, changes from online, kept
// files, and moves. Files that are not on this device cannot be opened
// meanwhile. Commands work.
type hold struct {
	setting sync.Mutex // one change at a time
	mu      sync.Mutex
	on      bool
	open    chan struct{} // closed while not paused
	stop    chan struct{} // closed when a pause begins
	slots   int           // uploads rclone may do at once
}

// errPaused tells macOS to try again later.
var errPaused = &problem{Code: "paused", Msg: "syncing is paused"}

func (d *Drive) Paused() bool {
	d.hold.mu.Lock()
	defer d.hold.mu.Unlock()
	return d.hold.on
}

// unpaused gives a context that ends when a pause begins. ok is false in one.
func (d *Drive) unpaused(ctx context.Context) (w context.Context, done func(), ok bool) {
	d.hold.mu.Lock()
	defer d.hold.mu.Unlock()
	if d.hold.on {
		return ctx, func() {}, false
	}
	w, cancel := context.WithCancel(ctx)
	stop := d.hold.stop
	go func() {
		select {
		case <-stop:
			cancel()
		case <-w.Done():
		}
	}()
	return w, cancel, true
}

// resumed waits while the drive is paused.
func (d *Drive) resumed(ctx context.Context) bool {
	d.hold.mu.Lock()
	open := d.hold.open
	d.hold.mu.Unlock()
	select {
	case <-open:
		return true
	case <-ctx.Done():
		return false
	}
}

func (d *Drive) setHold(on bool) (changed bool) {
	h := &d.hold
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.open == nil { // the first time
		h.open, h.stop = make(chan struct{}), make(chan struct{})
		h.slots = fs.GetConfig(context.Background()).Transfers
		close(h.open)
	}
	if h.on == on {
		return false
	}
	h.on = on
	if on {
		h.open = make(chan struct{})
		close(h.stop)
	} else {
		h.stop = make(chan struct{})
		close(h.open)
	}
	// rclone starts no upload of the mounted drive without a free slot.
	slots := h.slots
	if on {
		slots = 0
	}
	fs.GetConfig(context.Background()).Transfers = slots
	return true
}

// CheckPause follows the pause in the settings.
func (d *Drive) CheckPause() error {
	d.hold.setting.Lock()
	defer d.hold.setting.Unlock()
	a, err := d.account()
	if err != nil {
		return err
	}
	on := a.IsPaused()
	if !d.setHold(on) {
		return nil
	}
	if on {
		if d.cache != nil {
			if wb, ok := peek[*writeback.WriteBack](d.cache, "writeback"); ok {
				cancelUploads(wb)
			}
		}
		d.holdMoves()
		d.letGoOfSilent()
		return nil
	}
	if d.cache != nil {
		d.sendWaiting()
	}
	d.mu.Lock()
	d.fetches.held = nil
	d.mu.Unlock()
	if d.native != nil {
		go d.native.signal() // macOS tries again what was refused
	}
	d.releaseMoves()
	d.Check()
	return nil
}

// watchPause ends a pause when its time is over. It compares the clock, since
// timers stand still while the computer sleeps.
func (d *Drive) watchPause(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.streams.drop(silence)
			if d.Paused() {
				_ = d.CheckPause()
			} else {
				d.followSources()
			}
		}
	}
}

// cancelUploads puts the files being sent back into rclone's queue.
func cancelUploads(wb *writeback.WriteBack) {
	v := reflect.ValueOf(wb).Elem()
	mu := (*sync.Mutex)(unsafe.Pointer(v.FieldByName("mu").UnsafeAddr()))
	mu.Lock()
	defer mu.Unlock()
	for i := v.FieldByName("lookup").MapRange(); i.Next(); {
		item := i.Value().Elem()
		if item.FieldByName("uploading").Bool() {
			if cancel := *(*context.CancelFunc)(unsafe.Pointer(item.FieldByName("cancel").UnsafeAddr())); cancel != nil {
				cancel()
			}
		}
	}
}

// sendWaiting wakes rclone's queue, which then sends all that is due.
func (d *Drive) sendWaiting() {
	defer func() { _ = recover() }() // the file started by itself just now
	q, _ := d.cache.Queue()["queue"].([]writeback.QueueInfo)
	for _, i := range q {
		if !i.Uploading {
			_ = d.cache.QueueSetExpiry(i.ID, time.Now(), 0)
			return
		}
	}
}

// sourcePaused tells whether the drive a move reads from is paused.
func sourcePaused(m *move) bool {
	st, err := state.Load()
	if err != nil {
		return false
	}
	a, err := st.Get(accountOf(m.From))
	return err == nil && a.IsPaused()
}

// followSources stops and starts moves with the drives they read from.
func (d *Drive) followSources() {
	d.moves.mu.Lock()
	for _, m := range d.moves.jobs {
		m.mu.Lock()
		running := m.cancel != nil
		m.mu.Unlock()
		if running && sourcePaused(m) {
			m.halt()
		}
	}
	d.moves.mu.Unlock()
	d.releaseMoves()
}

// holdMoves stops the moves into this drive, which continue where they were.
func (d *Drive) holdMoves() {
	d.moves.mu.Lock()
	defer d.moves.mu.Unlock()
	for _, m := range d.moves.jobs {
		m.halt()
	}
}

func (d *Drive) releaseMoves() {
	d.moves.mu.Lock()
	defer d.moves.mu.Unlock()
	for _, m := range d.moves.jobs {
		m.mu.Lock()
		idle := m.cancel == nil && m.State != "paused" && m.State != "done" && !sourcePaused(m)
		m.mu.Unlock()
		if idle {
			d.launch(m)
		}
	}
}

type until struct {
	ctx context.Context
	io.Reader
}

func (u until) Read(b []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.Reader.Read(b)
}
