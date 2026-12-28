package drive

import (
	"context"
	"path"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/walk"
)

// sizes knows how much is in each folder. OneDrive says so when a folder is
// listed. Google Drive doesn't: there, everything is looked through once and
// added up, on a connection of its own so that opening files stays quick.
type sizes struct {
	mu     sync.Mutex
	folder map[string]int64
	busy   map[string]bool
	fresh  map[string]time.Time // until when a folder needs no new look
}

const sizesWait = 10 * time.Minute // for adding up one drive

// ListSizes is List with the sizes of folders: -1 for those not known yet,
// which are then looked up for the next time.
func (d *Drive) ListSizes(p string) ([]Entry, error) {
	es, err := d.List(p)
	if err != nil {
		return nil, err
	}
	s := &d.sizes
	s.mu.Lock()
	defer s.mu.Unlock()
	var dirs bool
	for i := range es {
		if e := &es[i]; e.Dir {
			n, ok := s.folder[e.Path]
			if e.Size = n; !ok {
				e.Size = -1
			}
			dirs = true
		}
	}
	if dirs {
		s.look(d, p)
	}
	return es, nil
}

// look finds the sizes of the folders in p, unless that was done just now.
// Callers hold the lock.
func (s *sizes) look(d *Drive, p string) {
	a, err := d.account()
	if err != nil {
		return
	}
	whole := a.Provider != "onedrive"
	if whole {
		p = ""
	}
	d.mu.Lock()
	ctx := d.running
	d.mu.Unlock()
	if ctx == nil || s.busy[p] || time.Now().Before(s.fresh[p]) {
		return
	}
	w, done, ok := d.unpaused(ctx)
	if !ok {
		return
	}
	if s.folder == nil {
		s.folder, s.busy, s.fresh = map[string]int64{}, map[string]bool{}, map[string]time.Time{}
	}
	s.busy[p] = true
	go func() {
		defer done()
		w, cancel := context.WithTimeout(w, sizesWait)
		defer cancel()
		began := time.Now()
		var got map[string]int64
		var err error
		if whole {
			got, err = d.addUp(w)
		} else {
			got, err = d.askSizes(w, p)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.busy, p)
		// A big drive takes longer, and is looked through less often.
		wait := max(20*time.Second, 20*time.Since(began))
		switch {
		case err != nil:
			if w.Err() == nil || ctx.Err() == nil && !d.Paused() {
				fs.Errorf(nil, "cdx: adding up folders: %v", err)
				wait = max(wait, 5*time.Minute)
			}
		case whole:
			s.folder = got
		default:
			for k, n := range got {
				s.folder[k] = n
			}
		}
		if ctx.Err() == nil && !d.Paused() {
			s.fresh[p] = time.Now().Add(wait)
		}
	}()
}

// askSizes lets the cloud tell the sizes of the folders in p.
func (d *Drive) askSizes(ctx context.Context, p string) (map[string]int64, error) {
	es, err := d.fs.List(ctx, p)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, e := range es {
		if x, ok := e.(fs.Directory); ok {
			out[x.Remote()] = x.Size()
		}
	}
	return out, nil
}

// addUp looks through the whole drive.
func (d *Drive) addUp(ctx context.Context) (map[string]int64, error) {
	a, err := d.account()
	if err != nil {
		return nil, err
	}
	f, err := fs.NewFs(ctx, Remote(a))
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	var mu sync.Mutex
	err = walk.ListR(ctx, f, "", true, -1, walk.ListAll, func(es fs.DirEntries) error {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range es {
			p, n := e.Remote(), max(e.Size(), 0)
			if _, dir := e.(fs.Directory); dir {
				out[p] += 0
				continue
			}
			for p = path.Dir(p); p != "." && p != "/"; p = path.Dir(p) {
				out[p] += n
			}
		}
		return ctx.Err()
	})
	return out, err
}
