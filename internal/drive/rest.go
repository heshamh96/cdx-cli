package drive

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// rested is one download that the user paused by itself.
type rested struct {
	Transfer
	at time.Time
}

func (d *Drive) isResting(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.fetches.resting[p]
	return ok
}

// isCut tells whether a download broke off and goes on by itself.
func (d *Drive) isCut(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.fetches.cut[p]
	return ok
}

// PauseFile stops the downloads under p until ResumeFile. What arrived stays,
// and other files take their place.
func (d *Drive) PauseFile(p string) error {
	found := map[string]Transfer{}
	for _, t := range d.Activity().Transfers {
		if t.Direction == "down" && t.Cancelable && !t.Rested && state.Under(t.Path, p) {
			found[t.Path] = t
		}
	}
	if _, ok := found[p]; !ok && d.native == nil && !d.isResting(p) { // about to begin, or between two attempts
		if n, err := d.vfs.Stat(p); err == nil && !n.IsDir() {
			a, err := d.account()
			switch here := !d.lacks(p); {
			case here && !d.isFetching(p):
				return nil // it was complete before the click
			case !here && err == nil && a.IsWanted(p):
				found[p] = Transfer{Path: p, Direction: "down", Size: n.Size(), Done: d.have(p)}
			}
		}
	}
	d.mu.Lock()
	for _, f := range d.fetches.live { // also those that wait for their turn
		if _, ok := found[f.path]; !ok && state.Under(f.path, p) {
			found[f.path] = Transfer{Path: f.path, Direction: "down", Size: f.size}
		}
	}
	for q, t := range found {
		d.rest(t)
		for _, f := range d.fetches.live {
			if f.path == q {
				f.rested = true
				f.cancel()
			}
		}
	}
	d.mu.Unlock()
	d.letGoOfSilent()
	if len(found) == 0 {
		if d.isResting(p) {
			return nil
		}
		return errors.New("not being downloaded")
	}
	if d.native == nil {
		for q := range found {
			if !d.isFetching(q) { // an app reads it
				d.endReading(q, errPaused)
			}
		}
	}
	return d.saveResting()
}

// rest remembers a paused download. Callers hold the lock.
func (d *Drive) rest(t Transfer) {
	delete(d.fetches.first, t.Path)
	if d.fetches.resting == nil {
		d.fetches.resting = map[string]rested{}
	}
	delete(d.fetches.held, t.Path)
	delete(d.fetches.cut, t.Path)
	t.Paused, t.Rested, t.Cancelable, t.Waiting = true, true, true, false
	d.fetches.resting[t.Path] = rested{t, time.Now()}
}

// ResumeFile goes on with the paused downloads under p where they were.
func (d *Drive) ResumeFile(p string) error {
	d.mu.Lock()
	var ps []string
	for q := range d.fetches.resting {
		if state.Under(q, p) {
			ps = append(ps, q)
			delete(d.fetches.resting, q)
		}
	}
	d.mu.Unlock()
	if len(ps) == 0 {
		return d.Exists(p) // it goes on already
	}
	if one := len(ps) == 1 && ps[0] == p; one {
		d.mu.Lock()
		if d.fetches.first == nil {
			d.fetches.first = map[string]bool{}
		}
		d.fetches.first[p] = true
		d.mu.Unlock()
	}
	errs := []error{d.saveResting()}
	for _, q := range ps {
		errs = append(errs, d.Download(q))
	}
	// Until it has begun again, reports would leave it out and its row would jump.
	for i := 0; i < 50 && d.native == nil && !d.isFetching(ps[0]) && !d.Paused(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if d.native != nil {
		go d.native.signal() // macOS tries again what was refused
	}
	return errors.Join(errs...)
}

// unrest forgets a pause because somebody opens the file.
func (d *Drive) unrest(p string) {
	d.mu.Lock()
	_, was := d.fetches.resting[p]
	delete(d.fetches.resting, p)
	d.mu.Unlock()
	if was {
		if err := d.saveResting(); err != nil {
			fs.Errorf(nil, "cdx: %v", err)
		}
	}
}

// saveResting lets pauses outlive a restart.
func (d *Drive) saveResting() error {
	d.mu.Lock()
	now := slices.Sorted(maps.Keys(d.fetches.resting))
	d.mu.Unlock()
	return state.UpdateAccount(d.Name, func(a *state.Account) error { a.Resting = now; return nil })
}

func (d *Drive) loadResting(a *state.Account) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range a.Resting {
		d.rest(Transfer{Path: p, Direction: "down"})
	}
}

// later remembers a download that broke off, which goes on by itself. Callers
// hold the lock.
func (d *Drive) later(t Transfer) {
	if d.fetches.cut == nil {
		d.fetches.cut = map[string]Transfer{}
	}
	t.Waiting, t.Cancelable = true, true
	d.fetches.cut[t.Path] = t
}

// goOn makes a download that an app began, and the internet ended, go on by
// itself once that is back.
func (d *Drive) goOn(t Transfer) {
	d.mu.Lock()
	d.later(t)
	d.mu.Unlock()
	err := state.UpdateAccount(d.Name, func(a *state.Account) error {
		if !a.IsWanted(t.Path) {
			a.Fetch = append(a.Fetch, t.Path)
		}
		return nil
	})
	if err != nil {
		fs.Errorf(nil, "cdx: %v", err)
	}
}

// followReading notices what apps were reading when the internet went away.
func (d *Drive) followReading(before []Transfer) (now []Transfer) {
	a := d.Activity()
	if !d.Offline() || d.native != nil {
		for _, t := range a.Transfers {
			if t.Direction == "down" && t.Cancelable && !t.Paused && !t.Waiting && !d.isFetching(t.Path) {
				now = append(now, t)
			}
		}
		return now
	}
	for _, t := range before {
		if m := d.meta(t.Path); m != nil && m.present() < m.Size && !d.isResting(t.Path) && !d.wasCancelled(t.Path) {
			t.Done, t.Size = m.present(), m.Size
			d.goOn(t)
		}
	}
	return nil
}

// describeResting adds paused and waiting downloads to a report. Callers hold
// the lock.
func (d *Drive) describeResting(a *Activity) {
	has := func(p string) bool {
		return slices.ContainsFunc(a.Transfers, func(o Transfer) bool { return o.Direction == "down" && o.Path == p })
	}
	var more []Transfer
	for p, r := range d.fetches.resting {
		if !has(p) {
			if r.Size == 0 { // paused before a restart
				r.Size, r.Done = d.known(p)
			}
			more = append(more, r.Transfer)
		}
	}
	for p, t := range d.fetches.cut {
		if !has(p) {
			more = append(more, t)
		}
	}
	slices.SortFunc(more, func(x, y Transfer) int { return strings.Compare(x.Path, y.Path) })
	a.Transfers = append(a.Transfers, more...)
}

// known is the size of a file and how much of it is here.
func (d *Drive) known(p string) (size, done int64) {
	if d.native != nil {
		d.native.idx.mu.Lock()
		defer d.native.idx.mu.Unlock()
		if k, _ := d.native.idx.find(p); k != nil {
			size = k.Size
		}
		return size, 0
	}
	if d.cache == nil {
		return 0, 0
	}
	if m := d.meta(p); m != nil {
		return m.Size, m.present()
	}
	return 0, 0
}
