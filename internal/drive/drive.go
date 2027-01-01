// Package drive runs one account: its mount and local cache.
package drive

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscache"
	"github.com/rclone/rclone/vfs/vfscommon"

	"github.com/heshamh96/cdx-cli/internal/state"
	"golang.org/x/sys/unix"
)

const (
	forever     = 100 * 365 * 24 * time.Hour
	missingWait = time.Minute
	graceWait   = 8 * time.Second // rclone holds a closed file open for 5s
)

type Drive struct {
	feed     feed
	sizes    sizes
	renames  renames
	track    tracker
	meter    meter
	metered  bool
	moves    movers
	hold     hold
	link     *link
	history  *history
	guard    guard
	bin      bin
	provider string
	cloudAt  string                     // instead of the real cloud, in tests
	lists    *listings                  // only of a mounted drive
	other    func(account, path string) // refreshes a drive that a move changed
	Name     string
	fs       fs.Fs
	vfs      *vfs.VFS
	cache    *vfscache.Cache
	mnt      *mountlib.MountPoint
	native   *native // set instead of the three above on macOS with the app
	keepMu   sync.Mutex
	streams  streams
	kick     chan struct{}
	whole    map[string]bool      // kept folders that are fully here; guarded by mu
	learning map[string]time.Time // folders that were looked through, and when; guarded by mu
	missing  map[string]time.Time // kept paths that are gone; guarded by keepMu
	mu       sync.Mutex
	fetches  fetches
	readers  readers
	running  context.Context    // of Run
	tending  context.CancelFunc // interrupts the downloads of kept files
	lastErr  string
	busy     string
}

type Entry struct {
	Path    string    `json:"path"`
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	Status  string    `json:"status"` // online, downloading, partial, local, uploading
	Kept    bool      `json:"kept"`
	Wanted  bool      `json:"wanted"` // to be downloaded once
}

type FreeResult struct {
	Freed   int64    `json:"freed"`
	Files   int      `json:"files"`
	Skipped []string `json:"skipped"`
}

type Status struct {
	Name       string `json:"name"`
	Mountpoint string `json:"mountpoint"`
	Used       int64  `json:"cloudUsed"`
	Total      int64  `json:"cloudTotal"`
	Local      int64  `json:"localUsed"`
	DiskFree   int64  `json:"diskFree"`  // on this device
	Uploading  int    `json:"uploading"` // changes not online yet
	Moving     int    `json:"moving"`    // files being sent right now
	Activity   string `json:"activity"`
	Error      string `json:"error"`
	Offline    bool   `json:"offline"`
	Version    string `json:"version"` // of the program that runs the drive
}

// meta matches the JSON rclone saves beside each cached file.
type meta struct {
	ModTime time.Time
	ATime   time.Time
	Size    int64
	Rs      []struct{ Pos, Size int64 }
	Dirty   bool
}

func (m *meta) present() (n int64) {
	for _, r := range m.Rs {
		n += r.Size
	}
	return n
}

// cacheOf reaches rclone's unexported cache, the only way to free a single
// file. The rclone version is pinned and TestFree fails if this breaks.
func cacheOf(v *vfs.VFS) (*vfscache.Cache, error) {
	f := reflect.ValueOf(v).Elem().FieldByName("cache")
	if !f.IsValid() || f.Type() != reflect.TypeOf((*vfscache.Cache)(nil)) {
		return nil, errors.New("this rclone version has an unexpected cache layout")
	}
	c := *(**vfscache.Cache)(unsafe.Pointer(f.UnsafeAddr()))
	if c == nil {
		return nil, errors.New("local cache could not be started")
	}
	return c, nil
}

func vfsOptions() vfscommon.Options {
	o := vfscommon.Opt
	o.CacheMode = vfscommon.CacheModeFull
	// cdx does its own eviction so that kept files are never removed.
	o.CacheMaxAge = fs.Duration(forever)
	o.CacheMaxSize = -1
	o.DirCacheTime = fs.Duration(time.Hour)
	o.PollInterval = fs.Duration(time.Minute)
	return o
}

func Remote(a *state.Account) string {
	if a.Provider == "local" {
		return a.Root
	}
	return a.Name + ":"
}

func Open(ctx context.Context, a *state.Account) (*Drive, error) {
	f, err := fs.NewFs(ctx, Remote(a))
	if err != nil {
		return nil, err
	}
	d := &Drive{Name: a.Name, provider: a.Provider, history: openHistory(a.Name), fs: f, kick: make(chan struct{}, 1), missing: map[string]time.Time{}}
	rememberRoot(ctx, a.Name, f)
	d.link = newLink(a.Provider)
	if at := config.GetValue(a.Name, "tenant_url"); at != "" {
		d.cloudAt = strings.TrimRight(at, "/") + "/" + cmp.Or(config.GetValue(a.Name, "tenant_api_version"), "v2.0")
	}
	d.metered = d.watch(f)
	d.rememberQuota()
	d.waitToNotify()
	d.link.lost(ctx) // does it start without the internet?
	d.setHold(a.IsPaused())
	d.loadResting(a)
	d.followRenames()
	return d, nil
}

// renames knows whether files are being renamed. For a moment after the cloud
// has renamed one, rclone has it under its new name but still asks for the old.
type renames struct {
	mu   sync.Mutex
	now  int
	last time.Time
}

func (r *renames) begin() (end func()) {
	add := func(n int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.now += n
		r.last = time.Now()
	}
	add(1)
	return func() { add(-1) }
}

// settle waits until the last rename is over, and tells whether it had to.
func (r *renames) settle(ctx context.Context) (waited bool) {
	for ctx.Err() == nil {
		r.mu.Lock()
		over := r.now == 0 && time.Since(r.last) > time.Second
		r.mu.Unlock()
		if over {
			return waited
		}
		waited = true
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
		}
	}
	return false
}

// followRenames keeps "always keep" marks on files that are renamed or moved.
func (d *Drive) followRenames() {
	ft := d.fs.Features()
	if move := ft.Move; move != nil {
		ft.Move = func(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
			from := src.Remote()
			defer d.renames.begin()()
			o, err := move(ctx, src, remote)
			if err == nil {
				d.renamed(from, remote)
			}
			return o, err
		}
	}
	if move := ft.DirMove; move != nil {
		ft.DirMove = func(ctx context.Context, src fs.Fs, from, to string) error {
			defer d.renames.begin()()
			err := move(ctx, src, from, to)
			if err == nil {
				d.renamed(from, to)
			}
			return err
		}
	}
}

// renamed also leaves the old mark for now: some editors save by renaming the
// original away and writing a new file in its place. maintain drops it later.
func (d *Drive) renamed(from, to string) {
	d.refile(from, to)
	a, err := d.account()
	if err != nil || !slices.ContainsFunc(slices.Concat(a.Kept, a.Fetch), func(k string) bool { return state.Under(k, from) }) {
		return
	}
	err = state.UpdateAccount(d.Name, func(a *state.Account) error {
		for _, k := range slices.Clone(a.Kept) {
			if n := to + strings.TrimPrefix(k, from); state.Under(k, from) && !a.IsKept(n) {
				a.Kept = append(a.Kept, n)
			}
		}
		for _, k := range slices.Clone(a.Fetch) {
			if n := to + strings.TrimPrefix(k, from); state.Under(k, from) && !a.IsWanted(n) {
				a.Fetch = append(a.Fetch, n)
			}
		}
		return nil
	})
	if err != nil {
		fs.Errorf(nil, "cdx: %v", err)
	}
	d.Kick()
}

func (d *Drive) attach(v *vfs.VFS) (err error) {
	d.vfs = v
	d.cache, err = cacheOf(v)
	return err
}

func (d *Drive) Mount(mountpoint, label string) error {
	if fi, err := os.Lstat(mountpoint); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(mountpoint) // led to the drive under Locations
	}
	if err := state.UpdateAccount(d.Name, func(a *state.Account) error { a.Native = ""; return nil }); err != nil {
		return err
	}
	if _, err := os.Stat(mountpoint); errors.Is(err, syscall.ENOTCONN) {
		_ = letGo(mountpoint) // left behind when cdx was killed
	}
	if err := os.MkdirAll(mountpoint, 0o755); err != nil {
		return fmt.Errorf("mount folder: %w", err)
	}
	ents, err := os.ReadDir(mountpoint)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Name() != ".DS_Store" {
			return fmt.Errorf("%s is not empty; move its files or choose another folder", mountpoint)
		}
	}
	kind := "mount"
	if runtime.GOOS == "darwin" {
		kind = "nfsmount" // needs no kernel extension
	}
	_, fn := mountlib.ResolveMountMethod(kind)
	if own := d.mounter(); own != nil {
		fn = own
	}
	if fn == nil {
		return fmt.Errorf("mounting is not supported on %s", runtime.GOOS)
	}
	if d.lists, err = openListings(d.Name, d.fs); err != nil {
		fs.Errorf(nil, "cdx: folders are not shown without the internet: %v", err)
	}
	if d.lists != nil {
		d.lists.show = func() {
			if d.vfs != nil {
				d.relist()
			}
		}
	}
	mo, vo := mountlib.Opt, vfsOptions()
	mo.VolumeName, mo.DeviceName = label, "cdx-"+d.Name
	if runtime.GOOS == "darwin" {
		// Finder would list the server, "localhost". The sidebar gets the folder.
		// By itself macOS would show a deleted file, and hide a new one, for up
		// to a minute. Asking this computer again costs next to nothing.
		mo.ExtraOptions = append(slices.Clone(mo.ExtraOptions), "nobrowse", "actimeo=1", "nonegnamecache")
	}
	d.mendAll()
	d.mnt = mountlib.NewMountPoint(fn, mountpoint, d.fs, &mo, &vo)
	if _, err := d.mnt.Mount(); err != nil {
		return err
	}
	return d.attach(d.mnt.VFS)
}

// mendAll repairs this drive's part of the cache.
func (d *Drive) mendAll() {
	root := strings.Trim(filepath.ToSlash(d.fs.Root()), "/")
	d.mend(config.GetCacheDir(), filepath.Join(d.fs.Name(), filepath.FromSlash(encoder.OS.FromStandardPath(root))))
}

// Wait blocks until the drive is unmounted, including from a file manager.
func (d *Drive) Wait() error {
	if d.native != nil {
		select {} // it stays in Finder until cdx stops
	}
	return <-d.mnt.ErrChan
}

func (d *Drive) Unmount() error {
	if d.native != nil {
		return d.native.close()
	}
	// Changes get some time to be sent. What is left stays on this device and is
	// sent after the next start. Downloads go on then too.
	for i := 0; i < 300 && !d.Offline() && !d.Paused() && d.unsent(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	err := d.mnt.Unmount()
	if err != nil && runtime.GOOS == "linux" {
		err = letGo(d.mnt.MountPoint) // open in a file manager or terminal
	}
	return err
}

// unsent tells whether a change on this device is not online yet.
func (d *Drive) unsent() bool {
	for _, i := range d.cached() {
		if s, ok := snap(i); ok && s.Dirty {
			return true
		}
	}
	return false
}

// letGo takes a mount out of the folder tree even while programs look into it.
func letGo(mountpoint string) error {
	var errs []error
	for _, tool := range []string{"fusermount3", "fusermount"} {
		out, err := exec.Command(tool, "-u", "-z", mountpoint).CombinedOutput()
		if err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w %s", tool, err, strings.TrimSpace(string(out))))
	}
	return errors.Join(errs...)
}

func (d *Drive) roots() (data, metaDir string) {
	s := d.cache.Stats()
	data, _ = s["path"].(string)
	metaDir, _ = s["pathMeta"].(string)
	return
}

func readMeta(p string) *meta {
	// rclone writes it in place, so it can be empty or cut off for a moment, on
	// a busy computer a long one. One that stays so was cut off by a crash.
	for range 1500 {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		m := &meta{}
		if json.Unmarshal(b, m) == nil {
			return m
		}
		if st, err := os.Stat(p); err != nil || time.Since(st.ModTime()) > 3*time.Second {
			return nil
		}
		time.Sleep(2 * time.Millisecond)
	}
	return nil
}

func (d *Drive) meta(p string) *meta {
	_, root := d.roots()
	m := readMeta(filepath.Join(root, filepath.FromSlash(p)))
	// rclone writes it down only some time after the file was closed.
	if m != nil && !m.Dirty && d.cache != nil && m.present() < m.Size {
		if n := d.have(p); n > m.present() {
			m.Rs = []struct{ Pos, Size int64 }{{0, n}}
		}
	}
	return m
}

// complete tells whether every file in a folder is here, as far as is known
// without asking online. known is false if that needs a folder that was not
// listed yet, such as after a restart.
func (d *Drive) complete(dir *vfs.Dir) (all, known bool) {
	type content struct {
		read  time.Time
		items map[string]vfs.Node
	}
	look := func(dir *vfs.Dir) (k content) {
		read, ok1 := peek[time.Time](dir, "read")
		items, ok2 := peek[map[string]vfs.Node](dir, "items")
		if ok1 && ok2 {
			k = content{read, maps.Clone(items)}
		}
		return k
	}
	mu := (*sync.RWMutex)(unsafe.Pointer(reflect.ValueOf(dir).Elem().FieldByName("mu").UnsafeAddr()))
	mu.RLock()
	k := look(dir)
	mu.RUnlock()
	if k.read.IsZero() {
		return false, false
	}
	known = true
	for _, n := range k.items {
		if sub, ok := n.(*vfs.Dir); ok {
			switch all, sure := d.complete(sub); {
			case !sure:
				known = false
			case !all:
				return false, true
			}
		} else if s := d.fileStatus(n.Path(), n.Size()); s != "local" && s != "uploading" {
			return false, true
		}
	}
	return known, known
}

// learn lists the folders in p until it is clear whether all of p is here. It
// ends at the first file that isn't, so it never walks through a whole drive.
func (d *Drive) learn(p string) {
	d.mu.Lock()
	if d.learning == nil {
		d.learning = map[string]time.Time{}
	}
	if time.Since(d.learning[p]) < 30*time.Second {
		d.mu.Unlock()
		return
	}
	d.learning[p] = time.Now()
	d.mu.Unlock()
	var all func(p string) bool
	all = func(p string) bool {
		infos, err := d.vfs.ReadDir(p)
		if err != nil {
			return false
		}
		var dirs []string
		for _, i := range infos {
			full := path.Join(p, i.Name())
			if i.IsDir() {
				dirs = append(dirs, full)
			} else if s := d.fileStatus(full, i.Size()); s != "local" && s != "uploading" {
				return false
			}
		}
		return !slices.ContainsFunc(dirs, func(s string) bool { return !all(s) })
	}
	all(p)
}

func (d *Drive) walkCache(dir string, fn func(p string, m *meta)) {
	_, root := d.roots()
	_ = filepath.WalkDir(filepath.Join(root, filepath.FromSlash(dir)), func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if rel = filepath.ToSlash(rel); readMeta(p) != nil {
			if m := d.meta(rel); m != nil {
				fn(rel, m)
			}
		}
		return nil
	})
}

func (d *Drive) fileStatus(p string, size int64) string {
	m := d.meta(p)
	switch {
	case m == nil:
		return "online"
	case m.Dirty:
		return "uploading"
	case m.present() >= size && m.Size == size && d.isFetching(p) && d.isDoubted(p):
		return "downloading" // being checked
	case m.present() >= size && m.Size == size:
		return "local"
	case m.present() == 0:
		return "online"
	}
	return "partial"
}

// dirStatus only looks at local copies, so it never lists folders online. It
// knows that a folder is complete once all of a kept one was downloaded.
func (d *Drive) dirStatus(p string) string {
	s := "online"
	d.walkCache(p, func(_ string, m *meta) {
		if m.Dirty {
			s = "uploading"
		} else if s == "online" && m.present() > 0 {
			s = "partial"
		}
	})
	if s == "uploading" {
		return s
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for k := range d.whole {
		if state.Under(p, k) {
			return "local"
		}
	}
	return s
}

func (d *Drive) isComplete(p string) (all, known bool) {
	n, err := d.vfs.Stat(p)
	if dir, ok := n.(*vfs.Dir); err == nil && ok {
		return d.complete(dir)
	}
	return false, true
}

func (d *Drive) List(p string) ([]Entry, error) {
	if d.native != nil {
		out, err := d.native.list(context.Background(), p)
		return sorted(out), err
	}
	a, err := d.account()
	if err != nil {
		return nil, err
	}
	n, err := d.vfs.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	infos := []os.FileInfo{n}
	base := path.Dir(p)
	if n.IsDir() {
		if infos, err = d.vfs.ReadDir(p); err != nil {
			return nil, err
		}
		base = p
	}
	out := make([]Entry, 0, len(infos))
	d.learnAll(base, infos)
	for _, i := range infos {
		full := strings.TrimPrefix(path.Join(base, i.Name()), "./")
		e := Entry{Path: full, Dir: i.IsDir(), ModTime: i.ModTime(), Kept: a.IsKept(full)}
		e.Wanted = !e.Kept && a.IsFetched(full)
		if e.Dir {
			if e.Status = d.dirStatus(full); e.Status == "partial" {
				if all, _ := d.isComplete(full); all {
					e.Status = "local"
				}
			}
		} else {
			e.Size = i.Size()
			e.Status = d.fileStatus(full, e.Size)
			if d.isFetching(full) {
				e.Status = "downloading"
			}
		}
		out = append(out, e)
	}
	return sorted(out), nil
}

// learnAll finds out which of these folders are complete, where that is not known
// yet. A slow connection holds up the list for a second at most, and only once.
func (d *Drive) learnAll(base string, infos []os.FileInfo) {
	var wg sync.WaitGroup
	for _, i := range infos {
		full := strings.TrimPrefix(path.Join(base, i.Name()), "./")
		if !i.IsDir() || d.dirStatus(full) != "partial" {
			continue
		}
		if _, known := d.isComplete(full); !known {
			wg.Go(func() { d.learn(full) })
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
}

func sorted(out []Entry) []Entry {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Path) < strings.ToLower(out[j].Path)
	})
	return out
}

func (d *Drive) Exists(p string) error {
	var err error
	if d.native != nil {
		_, err = d.native.lookup(context.Background(), p)
	} else {
		_, err = d.vfs.Stat(p)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	return nil
}

func (d *Drive) account() (*state.Account, error) {
	s, err := state.Load()
	if err != nil {
		return nil, err
	}
	return s.Get(d.Name)
}

// evict removes one local copy. rclone checks under its own lock that the file
// is closed and fully uploaded, so this can never lose a change.
func (d *Drive) evict(p string, until time.Time) (bool, int64) {
	for {
		if !d.cache.Exists(p) {
			return true, 0
		}
		if ok, n := d.cache.Item(p).RemoveNotInUse(0, false); ok {
			return true, n
		}
		if !time.Now().Before(until) {
			return false, 0
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// unwant ends the downloads under p and takes away what would start them
// again. Call done afterwards, to look after what is still kept. touched are the
// paths whose marks may have changed.
func (d *Drive) unwant(p string) (done func(), touched []string, err error) {
	if err := d.Exists(p); err != nil {
		return nil, nil, err
	}
	// Other downloads go on meanwhile: they may take hours, or hang on a bad
	// connection. On macOS they step aside and go on afterwards.
	d.halt(p, false)
	done = d.Kick
	if d.native != nil {
		d.mu.Lock()
		if d.tending != nil {
			d.tending()
		}
		d.mu.Unlock()
		d.keepMu.Lock()
		done = func() {
			d.keepMu.Unlock()
			d.Kick()
		}
	}
	a, err := d.account()
	if err == nil {
		var kept, fetch, around, more []string
		if kept, around, err = d.without(a.Kept, p); err == nil {
			fetch, more, err = d.without(a.Fetch, p)
		}
		if err == nil {
			touched = slices.Concat(a.Kept, around, more, []string{p})
			err = state.UpdateAccount(d.Name, func(a *state.Account) error {
				a.Kept, a.Fetch = kept, fetch
				return nil
			})
		}
	}
	if err != nil {
		done()
		return nil, nil, err
	}
	d.halt(p, false) // what began meanwhile
	return done, touched, nil
}

// without takes p out of a list. If p is inside a listed folder, everything
// around it stays listed.
func (d *Drive) without(list []string, p string) (left, around []string, err error) {
	left = []string{}
	for _, k := range list {
		if state.Under(k, p) {
			continue
		}
		if !state.Under(p, k) {
			left = append(left, k)
			continue
		}
		for dir := k; dir != p; {
			es, err := d.List(dir)
			if err != nil {
				return nil, nil, err
			}
			next := p
			for _, e := range es {
				if state.Under(p, e.Path) {
					next = e.Path
				} else {
					around = append(around, e.Path)
				}
			}
			dir = next
		}
	}
	return append(left, around...), around, nil
}

// Free removes local copies under p. The online files are not touched.
func (d *Drive) Free(p string) (*FreeResult, error) {
	done, touched, err := d.unwant(p)
	if err != nil {
		return nil, err
	}
	defer done()
	r := &FreeResult{Skipped: []string{}}
	if d.native != nil {
		d.native.touch(touched...)
		return r, d.native.free(p, r)
	}
	d.settle(p) // a download that was just stopped could still write
	files := []string{}
	d.walkCache(p, func(f string, _ *meta) { files = append(files, f) })
	until := time.Now().Add(graceWait)
	for _, f := range files {
		if ok, n := d.evict(f, until); ok {
			r.Freed += n
			r.Files++
		} else {
			r.Skipped = append(r.Skipped, f)
		}
	}
	return r, nil
}

func (d *Drive) Keep(p string) error {
	if err := d.Exists(p); err != nil {
		return err
	}
	d.wanted(p)
	err := state.UpdateAccount(d.Name, func(a *state.Account) error {
		if a.IsKept(p) {
			return nil
		}
		left := []string{p}
		for _, k := range a.Kept {
			if !state.Under(k, p) {
				left = append(left, k)
			}
		}
		a.Kept = left
		return nil
	})
	if d.native != nil && err == nil {
		d.native.touch(p)
	}
	d.Kick()
	return err
}

// Download brings p to this device once. Unlike what is kept, it may be
// removed again when space is needed. It goes on after a pause or a restart.
func (d *Drive) Download(p string) error {
	if err := d.Exists(p); err != nil {
		return err
	}
	d.wanted(p)
	d.unrest(p)
	err := state.UpdateAccount(d.Name, func(a *state.Account) error {
		if !a.IsWanted(p) {
			a.Fetch = append(slices.DeleteFunc(a.Fetch, func(k string) bool { return state.Under(k, p) }), p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	d.begin(p)
	return nil
}

// begin brings p here now, beside what is being downloaded already. If it
// doesn't work out, maintain tries again.
func (d *Drive) begin(p string) {
	d.mu.Lock()
	ctx := d.running
	d.mu.Unlock()
	if ctx == nil {
		return
	}
	go func() {
		defer d.Kick()
		w, done, ok := d.unpaused(ctx)
		if !ok {
			return // maintain begins after the pause
		}
		defer done()
		var err error
		if d.native != nil {
			err = d.native.bring(w, p)
		} else {
			err = d.download(w, p)
		}
		if err != nil && !halted(err) && w.Err() == nil {
			fs.Errorf(nil, "cdx: downloading %s: %v", p, err)
		}
	}()
}

// fetched forgets a request for a download that is complete.
func (d *Drive) fetched(p string) error {
	return state.UpdateAccount(d.Name, func(a *state.Account) error {
		a.Fetch = slices.DeleteFunc(a.Fetch, func(k string) bool { return k == p })
		return nil
	})
}

func (d *Drive) Unkeep(p string) error {
	err := state.UpdateAccount(d.Name, func(a *state.Account) error {
		for i, k := range a.Kept {
			if k == p {
				a.Kept = append(a.Kept[:i], a.Kept[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("%q was not marked to be kept", p)
	})
	if err == nil {
		d.halt(p, true) // nothing asks for it any more
	}
	if d.native != nil && err == nil {
		d.native.touch(p)
	}
	return err
}

// Delete removes a file or folder here and online, where it goes to the
// service's trash.
func (d *Drive) Delete(ctx context.Context, p string) error {
	if p == "" {
		return errors.New("the drive itself cannot be deleted")
	}
	if err := d.Exists(p); err != nil {
		return err
	}
	d.halt(p, false)
	if d.native != nil {
		k, err := d.native.lookup(ctx, p)
		if err != nil {
			return err
		}
		if err := d.native.remove(ctx, k, true, ""); err != nil {
			d.wanted(p) // it is still there
			return err
		}
		d.native.signal()
	} else if err := d.deleteMounted(ctx, p); err != nil {
		d.wanted(p)
		return err
	}
	return state.UpdateAccount(d.Name, func(a *state.Account) error {
		left := []string{}
		for _, k := range a.Kept {
			if !state.Under(k, p) {
				left = append(left, k)
			}
		}
		a.Kept = left
		a.Fetch = slices.DeleteFunc(a.Fetch, func(k string) bool { return state.Under(k, p) })
		return nil
	})
}

func (d *Drive) deleteMounted(ctx context.Context, p string) error {
	node, err := d.vfs.Stat(p)
	if err != nil {
		return err
	}
	if !node.IsDir() {
		return node.Remove()
	}
	// The folder goes to the trash as one item, so it can be restored as one.
	// An upload that ends afterwards would bring it back.
	waiting := 0
	files := []string{}
	d.walkCache(p, func(f string, m *meta) {
		files = append(files, f)
		if m.Dirty {
			waiting++
		}
	})
	if waiting > 0 {
		return fmt.Errorf("%d files in it are still uploading; try again when they are online", waiting)
	}
	if err := operations.Purge(ctx, d.vfs.Fs(), p); err != nil {
		return err
	}
	for _, f := range files {
		d.cache.Remove(f)
	}
	d.relist()
	return nil
}

// Check looks for changes on both sides now, not at the next regular time.
func (d *Drive) Check() {
	if d.native != nil {
		select {
		case d.native.look <- struct{}{}:
		default:
		}
	} else if d.vfs != nil {
		d.relist()
	}
	d.Kick()
}

// Refresh looks for changes online, at once if it is told where.
func (d *Drive) Refresh(ctx context.Context, p string) {
	if d.native != nil {
		if p != "" {
			d.native.refreshUnder(ctx, p)
			return
		}
		d.native.refreshAll()
		return
	}
	d.relist()
}

// relist makes every folder be asked for again. rclone's own way does nothing
// for a folder with an open file in it, or below it: while something downloads,
// new files would stay unseen.
func (d *Drive) relist() {
	d.vfs.FlushDirCache()
	if root, err := d.vfs.Root(); err == nil {
		expire(root)
	}
}

func expire(dir *vfs.Dir) {
	mu, ok := inside[sync.RWMutex](dir, "mu")
	items, ok2 := inside[map[string]vfs.Node](dir, "items")
	read, ok3 := inside[time.Time](dir, "read")
	if !ok || !ok2 || !ok3 {
		return
	}
	mu.Lock()
	*read = time.Time{}
	subs := []*vfs.Dir{}
	for _, n := range *items {
		if sub, ok := n.(*vfs.Dir); ok {
			subs = append(subs, sub)
		}
	}
	mu.Unlock()
	for _, sub := range subs {
		expire(sub)
	}
}

func (d *Drive) Kick() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

func (d *Drive) set(activity string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.busy = activity
	if err != nil {
		d.lastErr = err.Error()
	} else if activity == "" {
		d.lastErr = ""
	}
}

// each runs fn for a few of ps at the same time.
func (d *Drive) each(ctx context.Context, ps []string, fn func(context.Context, string) error) error {
	st, err := state.Load()
	if err != nil {
		return err
	}
	errs := make([]error, len(ps))
	slot := make(chan struct{}, st.AtOnce())
	var g sync.WaitGroup
	for i, p := range ps {
		slot <- struct{}{}
		if errs[i] = ctx.Err(); errs[i] != nil {
			break
		}
		g.Go(func() {
			defer func() { <-slot }()
			errs[i] = fn(ctx, p)
		})
	}
	g.Wait()
	return errors.Join(errs...)
}

// download makes every file under p fully local, skipping current ones.
func (d *Drive) download(ctx context.Context, p string) error {
	n, err := d.vfs.Stat(p)
	if err != nil {
		return err
	}
	if n.IsDir() {
		infos, err := d.vfs.ReadDir(p)
		if err != nil {
			return err
		}
		var ps []string
		for _, i := range infos {
			ps = append(ps, path.Join(p, i.Name()))
		}
		return d.each(ctx, ps, d.download)
	}
	if m := d.meta(p); m != nil {
		// Google Docs have no size online, so only their date can be compared.
		e := n.DirEntry()
		unsized := e != nil && e.Size() < 0
		if m.Dirty || ((unsized || m.Size == n.Size()) && m.present() >= m.Size && m.ModTime.Equal(n.ModTime())) {
			if err := d.check(ctx, p); !errors.Is(err, errDifferent) {
				return err
			}
		}
	}
	// It may have been freed or unkept while a large folder was downloading.
	if a, err := d.account(); err != nil || !a.IsWanted(p) {
		return err
	}
	if d.renames.settle(ctx) {
		return d.download(ctx, p) // it may be another file now
	}
	d.set("Downloading "+path.Base(p), nil)
	if d.isFetching(p) {
		return errTwice
	}
	for try, had := 0, int64(-1); ; try++ {
		err := d.fetchOnce(ctx, p, n)
		have := d.have(p)
		if have > had {
			try = 0 // it goes on, though in pieces
		}
		had = max(have, 0)
		if err == nil || try == 4 || ctx.Err() != nil || !d.isCut(p) && !errors.Is(err, errDifferent) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second << try):
		}
	}
}

// fetchOnce downloads what is missing of one file.
func (d *Drive) fetchOnce(ctx context.Context, p string, n vfs.Node) error {
	w, end, err := d.fetching(ctx, p, n.Size(), true)
	if err != nil {
		return err // paused, cancelled or on its way already
	}
	leave, err := d.turn(w, p)
	if err != nil {
		return end(d.have(p), err)
	}
	defer leave()
	if w.Err() != nil {
		return end(d.have(p), w.Err())
	}
	h, err := d.vfs.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return end(0, err)
	}
	// Free may have let go of it since the list was made. It does so before it
	// ends downloads, so this one either sees that here or is ended.
	if a, err := d.account(); err == nil && !a.IsWanted(p) {
		_ = h.Close()
		return end(d.have(p), errCancelled)
	}
	quiet := context.AfterFunc(w, func() { d.unblock(p) })
	read := make(chan error, 1)
	closed := d.opened(p)
	go func() {
		defer closed()
		_, err := io.Copy(io.Discard, until{w, h})
		read <- errors.Join(err, h.Close())
	}()
	select {
	case err = <-read:
	case <-w.Done():
		// A connection that brings nothing can take minutes to give up. Nobody
		// waits for that; the file is closed whenever it does.
		select {
		case err = <-read:
		case <-time.After(time.Second):
			err = w.Err()
		}
	}
	quiet()
	have := d.have(p)
	if err == nil {
		err = d.check(w, p) // only then it counts as here
	}
	return end(have, err)
}

func (d *Drive) enforceLimit(a *state.Account) {
	if a.CacheLimit <= 0 {
		return
	}
	type item struct {
		p string
		m *meta
	}
	var items []item
	var total int64
	d.walkCache("", func(p string, m *meta) {
		total += m.present()
		if !m.Dirty && !a.IsWanted(p) {
			items = append(items, item{p, m})
		}
	})
	sort.Slice(items, func(i, j int) bool { return items[i].m.ATime.Before(items[j].m.ATime) })
	for _, i := range items {
		if total <= a.CacheLimit {
			return
		}
		if ok, n := d.evict(i.p, time.Time{}); ok {
			total -= n
		}
	}
}

// dropMissing forgets the mark of a file that has been gone for a minute.
func (d *Drive) dropMissing(k string) {
	since, ok := d.missing[k]
	if !ok {
		d.missing[k] = time.Now()
	} else if time.Since(since) > missingWait {
		delete(d.missing, k)
		_ = d.Unkeep(k)
	}
}

func (d *Drive) maintain(ctx context.Context) error {
	d.keepMu.Lock()
	defer d.keepMu.Unlock()
	a, err := d.account()
	if err != nil {
		return err
	}
	if d.native != nil {
		return d.native.maintain(ctx, a)
	}
	var errs []error
	whole := map[string]bool{}
	defer func() {
		d.mu.Lock()
		d.whole = whole
		d.mu.Unlock()
	}()
	var mu sync.Mutex
	_ = d.each(ctx, slices.Concat(a.Kept, a.Fetch), func(ctx context.Context, k string) error {
		err := d.download(ctx, k)
		mu.Lock()
		defer mu.Unlock()
		now, _ := d.account() // it may have been freed meanwhile
		if err == nil && ctx.Err() == nil && now != nil && slices.Contains(slices.Concat(now.Kept, now.Fetch), k) {
			whole[k] = true
			if slices.Contains(a.Fetch, k) {
				errs = append(errs, d.fetched(k))
			}
		}
		if halted(err) {
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			if _, err := d.vfs.Stat(k); errors.Is(err, os.ErrNotExist) {
				d.dropMissing(k)
				return nil
			}
		}
		delete(d.missing, k)
		if err != nil {
			errs = append(errs, fmt.Errorf("downloading %s: %w", k, err))
		}
		return nil
	})
	d.enforceLimit(a)
	return errors.Join(errs...)
}

// tend is maintain that Free can interrupt.
func (d *Drive) tend(ctx context.Context) error {
	w, cancel := context.WithCancel(ctx)
	defer cancel()
	d.mu.Lock()
	d.tending = cancel
	d.mu.Unlock()
	err := d.maintain(w)
	if w.Err() != nil && ctx.Err() == nil {
		return nil
	}
	return err
}

// Run keeps files and limits up to date until ctx ends.
func (d *Drive) Run(ctx context.Context) {
	d.mu.Lock()
	d.running = ctx
	d.mu.Unlock()
	d.startMoves(ctx)
	defer d.moves.wg.Wait()
	if d.native != nil {
		go d.native.watch(ctx)
	}
	go d.watchPause(ctx)
	go d.remember(ctx)
	if d.native == nil {
		go d.watchOver(ctx)
	}
	go d.followLink(ctx)
	go Throttle(ctx, d.moving)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		var err error
		if w, done, ok := d.unpaused(ctx); ok && !d.Offline() {
			err = d.tend(w)
			if done(); d.Paused() || d.Offline() {
				err = nil // cut off, and goes on later
			}
		}
		if err != nil {
			fs.Errorf(nil, "cdx: %v", err)
		}
		d.set("", err)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.kick:
		}
	}
}

// OnMove sets how a move tells the drives it changed to look again.
func (d *Drive) OnMove(fn func(account, path string)) { d.other = fn }

func (d *Drive) refreshOther(account, p string) {
	if d.other != nil {
		d.other(account, p)
	}
}

func diskFree() int64 {
	var s unix.Statfs_t
	if unix.Statfs(state.Home(), &s) != nil {
		return 0
	}
	return int64(s.Bavail) * int64(s.Bsize)
}

func (d *Drive) Status() *Status {
	s := &Status{Name: d.Name, Version: state.Version, Offline: d.Offline(), DiskFree: diskFree()}
	if d.native != nil {
		d.native.fill(s)
	} else {
		s.Mountpoint = d.mnt.MountPoint
		if d.fs.Features().About == nil {
			s.Total, s.Used, _ = d.vfs.Statfs()
		}
		d.fillQuota(s)
		d.walkCache("", func(_ string, m *meta) {
			s.Local += m.present()
			if m.Dirty {
				s.Uploading++
			}
		})
	}
	d.mu.Lock()
	s.Activity, s.Error = d.busy, d.lastErr
	d.mu.Unlock()
	for _, t := range d.Activity().Transfers {
		if t.Direction == "up" {
			s.Moving++
		}
	}
	return s
}

func (d *Drive) Link(ctx context.Context, p string) (string, error) {
	f := d.fs.Features().PublicLink
	if f == nil {
		return "", errors.New("this provider cannot create links")
	}
	return f(ctx, p, fs.DurationOff, false)
}
