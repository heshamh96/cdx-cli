package drive

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/rclone/rclone/vfs/vfscache/downloaders"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// fetches are the downloads in progress, and those a pause cut off.
type fetches struct {
	live    []*fetch
	held    map[string]Transfer  // by path; go on after the pause
	stopped map[string]time.Time // cancelled by the user
}

type fetch struct {
	path      string
	cancel    context.CancelFunc
	auto      bool // only because it is kept
	cancelled bool // by the user
}

var errCancelled = &problem{Code: "cancelled", Msg: "the download was cancelled"}

// fetching announces a download. A pause ends it, and none begins in one.
// auto: nobody is waiting for the file, so it comes by itself afterwards.
func (d *Drive) fetching(ctx context.Context, p string, size int64, auto bool) (w context.Context, end func(done int64, err error) error, err error) {
	w, over, ok := d.unpaused(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	if at, was := d.fetches.stopped[p]; was && (auto || time.Since(at) < 3*time.Second) {
		over()
		return nil, nil, errCancelled
	}
	if !ok {
		if _, held := d.fetches.held[p]; auto && !held {
			d.keepHeld(Transfer{Path: p, Direction: "down", Size: size})
		}
		return nil, nil, errPaused
	}
	delete(d.fetches.stopped, p)
	delete(d.fetches.held, p)
	mine, cancel := context.WithCancel(w)
	f := &fetch{path: p, cancel: cancel, auto: auto}
	d.fetches.live = append(d.fetches.live, f)
	return mine, func(done int64, err error) error {
		cut := w.Err() != nil && ctx.Err() == nil && d.Paused()
		cancel()
		over()
		d.mu.Lock()
		defer d.mu.Unlock()
		d.fetches.live = slices.DeleteFunc(d.fetches.live, func(o *fetch) bool { return o == f })
		switch {
		case err == nil:
			return nil
		case f.cancelled:
			return errCancelled
		case cut:
			d.keepHeld(Transfer{Path: f.path, Direction: "down", Size: size, Done: done})
			return errPaused
		}
		return err
	}, nil
}

// keepHeld remembers a download for after the pause. Callers hold the lock.
func (d *Drive) keepHeld(t Transfer) {
	if d.fetches.held == nil {
		d.fetches.held = map[string]Transfer{}
	}
	t.Paused, t.Cancelable = true, true
	d.fetches.held[t.Path] = t
}

// halt cancels the downloads under p and says how many there were. auto ones
// stay away until the file is wanted again.
func (d *Drive) halt(p string, onlyAuto bool) (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fetches.stopped == nil {
		d.fetches.stopped = map[string]time.Time{}
	}
	for _, f := range d.fetches.live {
		if state.Under(f.path, p) && (f.auto || !onlyAuto) {
			f.cancelled = true
			f.cancel()
			d.fetches.stopped[f.path] = time.Now()
			n++
		}
	}
	for h := range d.fetches.held {
		if state.Under(h, p) {
			delete(d.fetches.held, h)
			d.fetches.stopped[h] = time.Now()
			n++
		}
	}
	return n
}

// wanted lets cancelled downloads under p begin again.
func (d *Drive) wanted(p string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for s := range d.fetches.stopped {
		if state.Under(s, p) {
			delete(d.fetches.stopped, s)
		}
	}
}

// refile keeps track of downloads whose file or folder got another name.
func (d *Drive) refile(from, to string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.fetches.live {
		if state.Under(f.path, from) {
			f.path = to + strings.TrimPrefix(f.path, from)
		}
	}
	for p, t := range maps.Clone(d.fetches.held) {
		if state.Under(p, from) {
			delete(d.fetches.held, p)
			t.Path = to + strings.TrimPrefix(p, from)
			d.fetches.held[t.Path] = t
		}
	}
	for p, at := range maps.Clone(d.fetches.stopped) {
		if state.Under(p, from) {
			delete(d.fetches.stopped, p)
			d.fetches.stopped[to+strings.TrimPrefix(p, from)] = at
		}
	}
}

func (d *Drive) isFetching(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.ContainsFunc(d.fetches.live, func(f *fetch) bool { return f.path == p })
}

// Cancel stops the downloads under p. The files stay online and are no longer
// kept on this device, or they would come back.
func (d *Drive) Cancel(p string) error {
	d.mu.Lock()
	found := slices.ContainsFunc(d.fetches.live, func(f *fetch) bool { return state.Under(f.path, p) })
	for h := range d.fetches.held {
		found = found || state.Under(h, p)
	}
	d.mu.Unlock()
	if d.native == nil {
		found = d.stopReading(p) || found
	}
	if !found {
		return errors.New("not being downloaded")
	}
	_, err := d.Free(p)
	return err
}

// describeFetches adds what is known about downloads to a report.
func (d *Drive) describeFetches(a *Activity) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, t := range a.Transfers {
		a.Transfers[i].Cancelable = t.Cancelable || t.Direction == "down" && slices.ContainsFunc(d.fetches.live, func(f *fetch) bool { return f.path == t.Path })
	}
	held := slices.SortedFunc(maps.Values(d.fetches.held), func(x, y Transfer) int { return strings.Compare(x.Path, y.Path) })
	for _, t := range held {
		if !slices.ContainsFunc(a.Transfers, func(o Transfer) bool { return o.Direction == "down" && o.Path == t.Path }) {
			a.Transfers = append(a.Transfers, t)
		}
	}
}

// stopReading ends what apps are downloading under p from the mounted drive.
// They get an error, as if the connection broke.
func (d *Drive) stopReading(p string) (found bool) {
	for _, t := range d.Activity().Transfers {
		if t.Direction != "down" || !t.Cancelable || !state.Under(t.Path, p) || d.isFetching(t.Path) {
			continue
		}
		item := d.cache.Item(t.Path)
		mu := (*sync.Mutex)(unsafe.Pointer(reflect.ValueOf(item).Elem().FieldByName("mu").UnsafeAddr()))
		mu.Lock()
		dls, ok := peek[*downloaders.Downloaders](item, "downloaders")
		mu.Unlock()
		if ok && dls != nil {
			_ = dls.Close(errCancelled)
			found = true
		}
	}
	return found
}
