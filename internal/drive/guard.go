package drive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"
	"unsafe"

	rfs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/vfs/vfscache"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// guard looks after what is in rclone's cache. rclone writes down which parts
// of a file it has only when the file is closed, so a crash or a restart would
// forget a download that has run for hours, and the user would pay for it
// twice. It also never compares a finished file with the one online.
type guard struct {
	mu      sync.Mutex        // held only for moments, as clicks wait for it
	writing sync.Mutex        // one WriteDown at a time
	filing  sync.Mutex        // one saveDoubts at a time
	saved   map[string]string // what was written down last, by path
	size    map[string]int64  // how much of the file that was
	open    map[string]*doubt // files that are not checked yet
	checked chan struct{}     // one file at a time
}

// doubt is a file that began to arrive and was not compared yet.
type doubt struct {
	Sum string `json:"sum,omitempty"` // of a copy that was different from the original
}

var errDifferent = errors.New("arrived damaged, and is downloaded again")

func guardFile(name string) string { return filepath.Join(state.Home(), "check", name+".json") }
func spareDir(name string) string  { return filepath.Join(state.Home(), "check", name) }

type spareCopy struct {
	Path string        `json:"path"`
	Info vfscache.Info `json:"info"`
}

func spareFile(name, p string) string {
	h := sha256.Sum256([]byte(p))
	return filepath.Join(spareDir(name), hex.EncodeToString(h[:16])+".json")
}

// forgetChecks removes these records with the account.
func forgetChecks(name string) {
	_ = os.Remove(guardFile(name))
	_ = os.RemoveAll(spareDir(name))
}

// writeSynced replaces a file so that a power cut leaves the old or the new one.
func writeSynced(file, tmpDir string, v any) error {
	b, err := json.MarshalIndent(v, "", "\t")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(tmpDir, "new-")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	err = errors.Join(err, f.Sync(), f.Close())
	if err == nil {
		err = os.Rename(f.Name(), file)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// cached lists rclone's records of cached files.
func (d *Drive) cached() map[string]*vfscache.Item {
	c := reflect.ValueOf(d.cache).Elem()
	mu := (*sync.Mutex)(unsafe.Pointer(c.FieldByName("mu").UnsafeAddr()))
	mu.Lock()
	defer mu.Unlock()
	return maps.Clone(*(*map[string]*vfscache.Item)(unsafe.Pointer(c.FieldByName("item").UnsafeAddr())))
}

type snapshot struct {
	vfscache.Info
	open bool
}

// snap copies a record. rclone changes the list of parts in place.
func snap(i *vfscache.Item) (s snapshot, ok bool) {
	mu := (*sync.Mutex)(unsafe.Pointer(reflect.ValueOf(i).Elem().FieldByName("mu").UnsafeAddr()))
	mu.Lock()
	defer mu.Unlock()
	s.Info, ok = peek[vfscache.Info](i, "info")
	fd, _ := peek[*os.File](i, "fd")
	s.Rs, s.open = slices.Clone(s.Rs), fd != nil
	return s, ok
}

func (s *snapshot) mark() string {
	b, _ := json.Marshal([]any{s.Size, s.Rs.Size(), s.Dirty, s.Fingerprint, s.ModTime})
	return string(b)
}

// WriteDown saves what is here of each file in use. The data goes to the disk
// first: a record of data that a power cut took away would be worse than none.
func (d *Drive) WriteDown() {
	if d.cache == nil {
		return
	}
	data, metas := d.roots()
	g := &d.guard
	g.writing.Lock()
	defer g.writing.Unlock()
	g.mu.Lock()
	if g.saved == nil {
		g.saved, g.size = map[string]string{}, map[string]int64{}
	}
	g.mu.Unlock()
	all, doubts := d.cached(), false
	for p, i := range all {
		s, ok := snap(i)
		if !ok {
			continue
		}
		mark := s.mark()
		g.mu.Lock()
		was, before := g.saved[p]
		same := was == mark || !s.open && !s.Dirty && !before
		if !same && !s.Dirty && s.open && s.Rs.Size() < s.Size && g.open[p] == nil {
			g.open[p], doubts = &doubt{}, true
		}
		g.mu.Unlock()
		if same {
			continue
		}
		if err := d.save(p, i, s, data, metas); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				rfs.Errorf(p, "cdx: saving the progress: %v", err)
			}
			continue
		}
		g.mu.Lock()
		if s.open || s.Dirty {
			g.saved[p], g.size[p] = mark, s.Rs.Size()
		} else {
			delete(g.saved, p)
			delete(g.size, p)
		}
		g.mu.Unlock()
		if !s.Dirty {
			_ = os.Remove(spareFile(d.Name, p))
		}
	}
	g.mu.Lock()
	for p := range g.saved { // renamed or removed
		if all[p] == nil {
			delete(g.saved, p)
			delete(g.size, p)
			_ = os.Remove(spareFile(d.Name, p))
		}
	}
	g.mu.Unlock()
	if doubts {
		d.saveDoubts()
	}
}

// writeDownFast is for fast connections, which bring a lot between two looks.
func (d *Drive) writeDownFast() {
	const much = 32 << 20
	all := map[string]*vfscache.Item{}
	d.guard.mu.Lock()
	had := maps.Clone(d.guard.size)
	d.guard.mu.Unlock()
	if len(had) > 0 {
		all = d.cached()
	}
	for p, n := range had {
		if i := all[p]; i != nil {
			if s, ok := snap(i); ok && s.Rs.Size() > n+much {
				d.WriteDown()
				return
			}
		}
	}
}

func (d *Drive) save(p string, i *vfscache.Item, s snapshot, data, metas string) error {
	at := filepath.FromSlash(encoder.OS.FromStandardPath(p))
	f, err := os.OpenFile(filepath.Join(data, at), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	mu := (*sync.Mutex)(unsafe.Pointer(reflect.ValueOf(i).Elem().FieldByName("mu").UnsafeAddr()))
	mu.Lock()
	defer mu.Unlock()
	now, _ := peek[vfscache.Info](i, "info")
	fd, _ := peek[*os.File](i, "fd")
	if now.Fingerprint != s.Fingerprint || now.Dirty != s.Dirty || now.Size != s.Size || now.Rs.Size() < s.Rs.Size() {
		return nil // something else now; the next look sees it
	}
	if s.Dirty { // not online yet, so this device has the only copy
		if err := writeSynced(spareFile(d.Name, p), spareDir(d.Name), spareCopy{p, s.Info}); err != nil {
			return err
		}
	}
	if fd == nil && !s.Dirty {
		return nil // rclone wrote all of it when it closed the file
	}
	return writeSynced(filepath.Join(metas, at), spareDir(d.Name), s.Info)
}

// saveDoubts is called without the lock.
func (d *Drive) saveDoubts() {
	d.guard.filing.Lock()
	defer d.guard.filing.Unlock()
	now := map[string]doubt{}
	d.guard.mu.Lock()
	for p, o := range d.guard.open {
		now[p] = *o
	}
	d.guard.mu.Unlock()
	if err := writeSynced(guardFile(d.Name), spareDir(d.Name), now); err != nil {
		rfs.Errorf(nil, "cdx: %v", err)
	}
}

// mend runs before rclone reads its records. It throws away files whose record
// is damaged, even ones that were never uploaded.
func (d *Drive) mend(cache, remote string) {
	g := &d.guard
	g.open = map[string]*doubt{}
	if b, err := os.ReadFile(guardFile(d.Name)); err == nil {
		_ = json.Unmarshal(b, &g.open)
	}
	data, metas := filepath.Join(cache, "vfs", remote), filepath.Join(cache, "vfsMeta", remote)
	good := func(file string) bool {
		b, err := os.ReadFile(file)
		return err == nil && json.Unmarshal(b, &vfscache.Info{}) == nil
	}
	ents, _ := os.ReadDir(spareDir(d.Name))
	for _, e := range ents {
		file := filepath.Join(spareDir(d.Name), e.Name())
		var s spareCopy
		b, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(b, &s) != nil || s.Path == "" {
			_ = os.Remove(file)
			continue
		}
		at := filepath.FromSlash(encoder.OS.FromStandardPath(s.Path))
		if _, err := os.Stat(filepath.Join(data, at)); err != nil || good(filepath.Join(metas, at)) {
			continue
		}
		_ = os.MkdirAll(filepath.Dir(filepath.Join(metas, at)), 0o700)
		rfs.Errorf(s.Path, "cdx: its record was damaged, and is repaired: %v", writeSynced(filepath.Join(metas, at), spareDir(d.Name), s.Info))
	}
	_ = filepath.WalkDir(data, func(file string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(data, file)
		if good(filepath.Join(metas, rel)) || g.open[filepath.ToSlash(rel)] != nil {
			return nil
		}
		if fi, err := e.Info(); err != nil || fi.Size() == 0 {
			return nil
		}
		// Nothing says what this is. It may be the only copy of somebody's work.
		to := filepath.Join(state.Home(), "recovered", d.Name, rel)
		err = os.MkdirAll(filepath.Dir(to), 0o700)
		if err == nil {
			err = os.Rename(file, to)
		}
		rfs.Errorf(filepath.ToSlash(rel), "cdx: nothing is known about this copy. It was put into %s: %v", to, err)
		return nil
	})
}

func (d *Drive) isDoubted(p string) bool {
	d.guard.mu.Lock()
	defer d.guard.mu.Unlock()
	return d.guard.open[p] != nil
}

// sumOf is the checksum a cloud gives for a file, if that costs nothing.
func (d *Drive) sumOf(ctx context.Context, o rfs.Object) (hash.Type, string) {
	if d.fs.Features().SlowHash && d.provider != "local" {
		return hash.None, ""
	}
	t := d.fs.Hashes().GetOne()
	if d.provider == "local" {
		t = hash.MD5
	}
	if t == hash.None {
		return t, ""
	}
	s, err := o.Hash(ctx, t)
	if err != nil {
		return hash.None, ""
	}
	return t, s
}

// check compares a file that is completely here with the one online. A damaged
// copy is removed, and errDifferent says that it has to come again.
func (d *Drive) check(ctx context.Context, p string) error {
	g := &d.guard
	g.mu.Lock()
	seen := g.open[p]
	if g.checked == nil {
		g.checked = make(chan struct{}, 1)
	}
	turn := g.checked
	g.mu.Unlock()
	if seen == nil || d.cache == nil {
		return nil
	}
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		return ctx.Err()
	}
	g.mu.Lock()
	again := g.open[p] == seen
	g.mu.Unlock()
	if !again {
		return nil // somebody else checked it just now
	}
	settled := func() error {
		g.mu.Lock()
		mine := g.open[p] == seen
		if mine {
			delete(g.open, p)
		}
		g.mu.Unlock()
		if mine {
			d.saveDoubts()
		}
		return nil
	}
	i := d.cached()[p]
	if i == nil {
		return settled()
	}
	s, ok := snap(i)
	switch {
	case !ok || s.Dirty:
		return settled() // the user's own version now
	case s.Rs.Size() < s.Size:
		return nil // not all here
	}
	n, err := d.vfs.Stat(p)
	if err != nil {
		return nil // later
	}
	o, ok := n.DirEntry().(rfs.Object)
	if !ok || o.Size() < 0 {
		return settled()
	}
	fast := d.vfs.Opt.FastFingerprint
	if rfs.Fingerprint(ctx, o, fast) != s.Fingerprint {
		return settled() // another version online; rclone gets that one
	}
	t, want := d.sumOf(ctx, o)
	if want == "" {
		return settled()
	}
	data, _ := d.roots()
	got, err := sumFile(ctx, filepath.Join(data, filepath.FromSlash(encoder.OS.FromStandardPath(p))), t)
	if err != nil {
		return err
	}
	now, _ := snap(i)
	if now.Dirty || now.Fingerprint != s.Fingerprint {
		return nil // changed meanwhile
	}
	if got == want {
		return settled()
	}
	// It may have been changed online while it arrived.
	fresh, err := d.fs.NewObject(ctx, p)
	if err != nil {
		return err
	}
	same := rfs.Fingerprint(ctx, fresh, fast) == s.Fingerprint
	if same && seen.Sum == got {
		// Twice exactly the same: this is what the cloud has, and its checksum
		// is wrong. Microsoft does that with some photos and Office files.
		rfs.Logf(p, "cdx: the checksum online doesn't fit the file, which arrived the same twice")
		return settled()
	}
	if err := d.distrust(p, i, s.Fingerprint); err != nil {
		return err
	}
	rfs.Errorf(p, "cdx: arrived with the checksum %s instead of %s (same version online: %v)", got, want, same)
	g.mu.Lock()
	if same {
		seen.Sum = got
	}
	g.mu.Unlock()
	d.saveDoubts()
	if !same {
		d.lookAgain(p)
	}
	return errDifferent
}

// distrust makes rclone forget that it has any of a file, so that nobody gets
// the damaged copy, not even an app that still has the file open.
func (d *Drive) distrust(p string, i *vfscache.Item, version string) error {
	_, metas := d.roots()
	r := reflect.ValueOf(i).Elem()
	mu := (*sync.Mutex)(unsafe.Pointer(r.FieldByName("mu").UnsafeAddr()))
	mu.Lock()
	defer mu.Unlock()
	info := (*vfscache.Info)(unsafe.Pointer(r.FieldByName("info").UnsafeAddr()))
	if info.Dirty || info.Fingerprint != version {
		return nil // the user's own now, or another version
	}
	info.Rs = nil
	return writeSynced(filepath.Join(metas, filepath.FromSlash(encoder.OS.FromStandardPath(p))), spareDir(d.Name), *info)
}

// lookAgain makes rclone ask for the folder of p, which it has an old list of.
func (d *Drive) lookAgain(p string) {
	if root, err := d.vfs.Root(); err == nil {
		root.ForgetPath(p, rfs.EntryObject)
	}
}

func sumFile(ctx context.Context, file string, t hash.Type) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h, err := hash.NewMultiHasherTypes(hash.NewHashSet(t))
	if err != nil {
		return "", err
	}
	if _, err := io.CopyBuffer(struct{ io.Writer }{h}, struct{ io.Reader }{until{ctx, f}}, make([]byte, 1<<20)); err != nil {
		return "", err
	}
	return h.Sums()[t], nil
}

// watchOver saves progress every few seconds, and checks files that apps have
// read to their end.
func (d *Drive) watchOver(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if n%4 != 0 {
			d.writeDownFast()
			continue
		}
		d.WriteDown()
		if d.Offline() {
			continue
		}
		d.guard.mu.Lock()
		ps := slices.Collect(maps.Keys(d.guard.open))
		d.guard.mu.Unlock()
		for _, p := range ps {
			if d.isFetching(p) {
				continue
			}
			err := d.check(ctx, p)
			if errors.Is(err, errDifferent) {
				d.goOn(Transfer{Path: p, Direction: "down"})
				d.Kick()
			} else if err != nil && ctx.Err() == nil {
				rfs.Errorf(p, "cdx: checking: %v", err)
			}
		}
	}
}
