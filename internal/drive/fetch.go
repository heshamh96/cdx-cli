package drive

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/rclone/rclone/vfs/vfscache"
	"github.com/rclone/rclone/vfs/vfscache/downloaders"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// fetches are the downloads in progress, and those a pause cut off.
type fetches struct {
	live    []*fetch
	held    map[string]Transfer  // by path; go on after the pause
	stopped map[string]time.Time // cancelled by the user
	resting map[string]rested    // paused by the user, each by itself
	cut     map[string]Transfer  // broke off, and go on by themselves
	open    map[string]int       // files that downloads still have open, even ended ones
	first   map[string]bool      // resumed by hand, so they don't wait for a turn
}

type fetch struct {
	path      string
	size      int64
	cancel    context.CancelFunc
	auto      bool // only because it is kept
	waiting   bool // for its turn
	cancelled bool // by the user
	rested    bool // paused by the user
}

// errTwice: another download of the same file is under way.
var errTwice = &problem{Code: "busy", Msg: "already being downloaded"}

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
	if r, was := d.fetches.resting[p]; was {
		if auto || time.Since(r.at) < 3*time.Second {
			over()
			return nil, nil, errPaused
		}
		delete(d.fetches.resting, p) // somebody opens it
		go func() { _ = d.saveResting() }()
	}
	if !ok {
		if _, held := d.fetches.held[p]; auto && !held {
			d.keepHeld(Transfer{Path: p, Direction: "down", Size: size})
		}
		return nil, nil, errPaused
	}
	delete(d.fetches.stopped, p)
	delete(d.fetches.held, p)
	delete(d.fetches.cut, p)
	mine, cancel := context.WithCancel(w)
	f := &fetch{path: p, size: size, cancel: cancel, auto: auto}
	d.fetches.live = append(d.fetches.live, f)
	return mine, func(done int64, err error) error {
		cut := d.Paused() // the pause may have ended ctx too, or only the connection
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
		case f.rested:
			if r, ok := d.fetches.resting[f.path]; ok && done > r.Done {
				r.Done = done
				d.fetches.resting[f.path] = r
			}
			return errPaused
		case cut:
			d.keepHeld(Transfer{Path: f.path, Direction: "down", Size: size, Done: done})
			return errPaused
		case ctx.Err() == nil && (f.auto || d.Offline()):
			t := Transfer{Path: f.path, Direction: "down", Size: size, Done: done}
			if d.later(t); !f.auto {
				go d.goOn(t)
			}
		}
		return err
	}, nil
}

// turn waits until a download that nobody waits for may begin. Files that are
// opened go first, and don't, and so does one that the user resumes: others took
// its place meanwhile, and it would seem that the click did nothing.
func (d *Drive) turn(ctx context.Context, p string) (leave func(), err error) {
	d.mu.Lock()
	first := d.fetches.first[p]
	delete(d.fetches.first, p)
	d.mu.Unlock()
	if first {
		return func() {}, nil
	}
	wait := func(on bool) {
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, f := range d.fetches.live {
			if f.path == p {
				f.waiting = on
			}
		}
	}
	wait(true)
	defer wait(false)
	return place(ctx)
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
	defer func() {
		if n > 0 {
			d.letGoOfSilent()
		}
	}()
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
	for h := range d.fetches.cut {
		if state.Under(h, p) {
			delete(d.fetches.cut, h)
			d.fetches.stopped[h] = time.Now()
			n++
		}
	}
	rested := false
	for h := range d.fetches.resting {
		if state.Under(h, p) {
			delete(d.fetches.resting, h)
			d.fetches.stopped[h] = time.Now()
			rested = true
			n++
		}
	}
	if rested {
		go func() { _ = d.saveResting() }()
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
	for p, t := range maps.Clone(d.fetches.cut) {
		if state.Under(p, from) {
			delete(d.fetches.cut, p)
			t.Path = to + strings.TrimPrefix(p, from)
			d.fetches.cut[t.Path] = t
		}
	}
	for p, r := range maps.Clone(d.fetches.resting) {
		if state.Under(p, from) {
			delete(d.fetches.resting, p)
			r.Path = to + strings.TrimPrefix(p, from)
			d.fetches.resting[r.Path] = r
			go func() { _ = d.saveResting() }()
		}
	}
	for p, at := range maps.Clone(d.fetches.stopped) {
		if state.Under(p, from) {
			delete(d.fetches.stopped, p)
			d.fetches.stopped[to+strings.TrimPrefix(p, from)] = at
		}
	}
}

func (d *Drive) wasCancelled(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, was := d.fetches.stopped[p]
	return was
}

// opened notes that a download has p open until closed is called.
func (d *Drive) opened(p string) (closed func()) {
	add := func(n int) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.fetches.open == nil {
			d.fetches.open = map[string]int{}
		}
		if d.fetches.open[p] += n; d.fetches.open[p] == 0 {
			delete(d.fetches.open, p)
		}
	}
	add(1)
	return func() { add(-1) }
}

// settle waits until the downloads under p that were ended are really over and
// have closed their files. One whose connection hangs is hung up on meanwhile.
func (d *Drive) settle(p string) {
	busy := func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		for o := range d.fetches.open {
			if state.Under(o, p) {
				return true
			}
		}
		return slices.ContainsFunc(d.fetches.live, func(f *fetch) bool { return f.cancelled && state.Under(f.path, p) })
	}
	for i := 0; i < 100 && busy(); i++ {
		time.Sleep(50 * time.Millisecond)
	}
}

func (d *Drive) isFetching(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.ContainsFunc(d.fetches.live, func(f *fetch) bool { return f.path == p })
}

// isHeld tells whether a download of p waits for the end of a pause.
func (d *Drive) isHeld(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.fetches.held[p]
	return ok
}

// Cancel stops the downloads under p. The files stay online and are no longer
// wanted on this device, or they would come back. What arrived already is left
// for a while, so that asking again goes on there.
func (d *Drive) Cancel(p string) error {
	d.mu.Lock()
	found := slices.ContainsFunc(d.fetches.live, func(f *fetch) bool { return state.Under(f.path, p) })
	for h := range d.fetches.held {
		found = found || state.Under(h, p)
	}
	for h := range d.fetches.cut {
		found = found || state.Under(h, p)
	}
	for h := range d.fetches.resting {
		found = found || state.Under(h, p)
	}
	d.mu.Unlock()
	if a, err := d.account(); err == nil && (a.IsFetched(p) || a.IsKept(p) && d.native == nil && d.lacks(p)) {
		found = true // still waiting for its turn
	}
	if d.native == nil {
		found = d.stopReading(p) || found
	}
	if !found {
		return errors.New("not being downloaded")
	}
	done, touched, err := d.unwant(p)
	if err != nil {
		return err
	}
	done()
	if d.native != nil {
		d.native.touch(touched...)
	}
	return nil
}

// lacks tells whether p is a file that is not all here.
func (d *Drive) lacks(p string) bool {
	n, err := d.vfs.Stat(p)
	return err == nil && !n.IsDir() && d.fileStatus(p, n.Size()) != "local"
}

// describeFetches adds what is known about downloads to a report.
func (d *Drive) describeFetches(a *Activity) {
	if d.native == nil { // rclone shows a file only once data arrives
		d.mu.Lock()
		live := slices.DeleteFunc(slices.Clone(d.fetches.live), func(f *fetch) bool { return f.waiting })
		d.mu.Unlock()
		for _, f := range live {
			if !slices.ContainsFunc(a.Transfers, func(o Transfer) bool { return o.Direction == "down" && o.Path == f.path }) {
				a.Transfers = append(a.Transfers, Transfer{Path: f.path, Direction: "down", Size: f.size, Done: d.have(f.path)})
			}
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.fetches.live {
		if f.waiting {
			a.Waiting++
		}
	}
	for i, t := range a.Transfers {
		a.Transfers[i].Cancelable = t.Cancelable || t.Direction == "down" && slices.ContainsFunc(d.fetches.live, func(f *fetch) bool { return f.path == t.Path })
	}
	d.describeResting(a)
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
		found = d.endReading(t.Path, errCancelled) || found
	}
	return found
}

// inItem looks into rclone's record of a cached file, under its lock.
func (d *Drive) inItem(p string, look func(*vfscache.Item)) {
	item := d.cache.Item(p)
	mu := (*sync.Mutex)(unsafe.Pointer(reflect.ValueOf(item).Elem().FieldByName("mu").UnsafeAddr()))
	mu.Lock()
	defer mu.Unlock()
	look(item)
}

// endReading makes everybody who waits for more of a file get err. While an
// app still has the file open, it gets no more of it.
func (d *Drive) endReading(p string, err error) bool {
	var dls *downloaders.Downloaders
	d.inItem(p, func(i *vfscache.Item) { dls, _ = peek[*downloaders.Downloaders](i, "downloaders") })
	if dls == nil {
		return false
	}
	_ = dls.Close(err)
	// rclone would use them again when the file is opened again soon, though
	// closed ones only fail. Without any it makes new ones.
	renew := func(now bool) (over bool) {
		d.inItem(p, func(i *vfscache.Item) {
			opens, known := peek[int](i, "opens")
			at := (**downloaders.Downloaders)(unsafe.Pointer(reflect.ValueOf(i).Elem().FieldByName("downloaders").UnsafeAddr()))
			if over = *at != dls; !over && (now || !known || opens == 0) {
				*at, over = nil, true
			}
		})
		return over
	}
	if !renew(d.Paused()) { // nothing is sent in a pause anyway
		go func() {
			for i := 0; i < 100 && !renew(false); i++ {
				time.Sleep(100 * time.Millisecond)
			}
			renew(true)
		}()
	}
	return true
}

// have says how much of a file is on this device, while it is being read.
//
// The record is locked while it is saved, which a busy disk makes slow. Then the
// answer is what was saved last: nobody's click waits for the disk.
func (d *Drive) have(p string) (n int64) {
	item := d.cache.Item(p)
	mu := (*sync.Mutex)(unsafe.Pointer(reflect.ValueOf(item).Elem().FieldByName("mu").UnsafeAddr()))
	for i := 0; !mu.TryLock(); i++ {
		if i == 20 {
			_, root := d.roots()
			if m := readMeta(filepath.Join(root, filepath.FromSlash(p))); m != nil {
				n = m.present()
			}
			return n
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer mu.Unlock()
	if info, ok := peek[vfscache.Info](item, "info"); ok {
		n = info.Rs.Size()
	}
	return n
}

// unblock ends a kept file's download that waits inside rclone, which would
// go on trying for a while after a pause or a cancel.
func (d *Drive) unblock(p string) {
	d.mu.Lock()
	_, cancelled := d.fetches.stopped[p]
	_, rested := d.fetches.resting[p]
	d.mu.Unlock()
	if cancelled {
		d.endReading(p, errCancelled)
	} else if rested || d.Paused() {
		d.endReading(p, errPaused)
	}
}

// halted tells whether a transfer ended because of a pause, a cancel, or the
// internet, and not because something is wrong.
func halted(err error) bool {
	if err == nil {
		return false
	}
	for _, e := range []error{errPaused, errCancelled, errTwice, errOffline} {
		if errors.Is(err, e) || strings.Contains(err.Error(), e.Error()) {
			return true
		}
	}
	return false
}
