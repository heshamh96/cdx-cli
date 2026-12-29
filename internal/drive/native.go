package drive

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/vfs/vfscommon"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// native serves a drive to Apple's File Provider system, which puts it under
// Locations in Finder and stores the local copies itself. The extension inside
// Cloud-Drive-X calls the routes at the end of this file.
type native struct {
	d      *Drive
	helper string
	path   string
	idx    *index
	leave  map[string]bool // still to be freed; under mu
	look   chan struct{}   // asks for a check of what changed online
	hurry  hurry

	mu      sync.Mutex
	local   map[string]time.Time // files on this Mac: when they arrived
	turn    int                  // changes with local
	told    int64                // last change macOS asked for; under the index lock
	asked   map[string]time.Time // downloads macOS was asked for
	due     map[string]time.Time // those not over yet, and when to give up on them
	later   map[string]int       // files to ask for when some are over, by what the user wanted
	feeding sync.Mutex
	busy    map[string]int // uploads in progress
	pending int            // changes macOS has yet to hand over
	stale   queue          // folders that changed online
	all     queue          // every folder, after a start
}

const appHelper = "/Applications/Cloud-Drive-X.app/Contents/MacOS/cdx-files"

// Helper finds the program that registers drives with macOS, or "".
func Helper() string {
	if runtime.GOOS != "darwin" || (os.Getenv("CDX_HOME") != "" || os.Getenv("CDX_DEV") != "") {
		return ""
	}
	try := []string{appHelper}
	if exe, err := os.Executable(); err == nil {
		if exe, err = filepath.EvalSymlinks(exe); err == nil {
			try = append([]string{filepath.Join(filepath.Dir(exe), "cdx-files")}, try...)
		}
	}
	for _, p := range try {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// Window shows something with the app's name and icon on a Mac. ok is false
// where the app is missing.
func Window(args ...string) (answer string, ok bool, err error) {
	h := Helper()
	if h == "" {
		return "", false, nil
	}
	if args[0] == "notify" { // may wait until the user allows notifications
		return "", true, exec.Command(h, args...).Start()
	}
	answer, err = runHelper(h, args...)
	return answer, true, err
}

func runHelper(helper string, args ...string) (string, error) {
	return runHelperUntil(context.Background(), helper, args...)
}

func runHelperUntil(ctx context.Context, helper string, args ...string) (string, error) {
	limit := 90 * time.Second
	switch args[0] {
	case "download", "ask", "folder": // people may take their time
		limit = 6 * time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	c := exec.CommandContext(ctx, helper, args...)
	var msg strings.Builder
	c.Stderr = &msg
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("Finder: %s (%w)", strings.TrimSpace(msg.String()), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Forget removes a drive from Finder's Locations after signing out.
func Forget(a *state.Account) (left string, err error) {
	if left, err = dropCache(a); err != nil {
		return "", err
	}
	h := Helper()
	if a.Native == "" && h == "" {
		return left, nil
	}
	if fi, err := os.Lstat(a.Mountpoint); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(a.Mountpoint)
	}
	_ = os.Remove(indexFile(a.Name))
	_ = os.Remove(historyFile(a.Name))
	_ = os.Remove(binFile(a.Name))
	forgetChecks(a.Name)
	// Also for a drive that never came up: macOS may know it all the same.
	if h != "" {
		at, err := runHelper(h, "remove", a.Name)
		if err == nil && hasFiles(at) {
			left = at
		}
		return left, err
	}
	return left, nil
}

// dropCache removes the copies of a mounted drive that has stopped. If some
// were never uploaded it keeps them all, and says where they are.
func dropCache(a *state.Account) (left string, err error) {
	root, name := state.CacheDir(), a.Name
	if a.Provider == "local" { // the made-up drives of tests
		name = filepath.Join("local", a.Root)
	}
	files := filepath.Join(root, "vfs", name)
	_ = filepath.WalkDir(filepath.Join(root, "vfsMeta", name), func(p string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if m := readMeta(p); m == nil || m.Dirty {
				left = files
			}
		}
		return nil
	})
	if left != "" {
		return left, nil
	}
	return "", errors.Join(os.RemoveAll(files), os.RemoveAll(filepath.Join(root, "vfsMeta", name)), os.RemoveAll(filepath.Join(root, "mirrors", a.Name)))
}

// hasFiles is needed because macOS also hands back empty folders.
func hasFiles(dir string) (found bool) {
	if dir == "" {
		return false
	}
	_ = filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			found = true // could not look: say it
			return filepath.SkipAll
		}
		if err == nil && !e.IsDir() && e.Name() != ".DS_Store" {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func indexFile(name string) string { return filepath.Join(state.Home(), "index", name+".db") }

// oldCache deals with files the mounted drive kept. It reports whether some
// were never uploaded, in which case the drive must be mounted once more.
func oldCache(name string) (dirty bool) {
	root := state.CacheDir()
	metas := filepath.Join(root, "vfsMeta", name)
	_ = filepath.WalkDir(metas, func(p string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if m := readMeta(p); m != nil && m.Dirty {
				dirty = true
			}
		}
		return nil
	})
	if !dirty {
		_ = os.RemoveAll(metas)
		_ = os.RemoveAll(filepath.Join(root, "vfs", name))
	}
	return dirty
}

// register makes the app around the helper known to macOS again.
func register(helper string) {
	contents := filepath.Dir(filepath.Dir(helper))
	part := filepath.Join(contents, "PlugIns", "CdxFiles.appex")
	const ls = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
	for _, c := range [][]string{{"pluginkit", "-r", part}, {ls, "-u", filepath.Dir(contents)}, {ls, "-f", "-R", "-trusted", filepath.Dir(contents)}, {"pluginkit", "-a", part}} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			fs.Errorf(nil, "cdx: %v: %v %s", c, err, out)
		}
	}
	time.Sleep(3 * time.Second)
}

// Attach shows the drive under Locations. ok is false if it has to be mounted.
func (d *Drive) Attach(helper string, a *state.Account, label string) (ok bool, err error) {
	if helper == "" || oldCache(a.Name) {
		return false, nil
	}
	idx, err := openIndex(indexFile(a.Name))
	if err != nil {
		return false, err
	}
	n := &native{d: d, helper: helper, idx: idx, local: map[string]time.Time{}, asked: map[string]time.Time{}, due: map[string]time.Time{}, later: map[string]int{}, busy: map[string]int{}, leave: map[string]bool{}, stale: newQueue(), all: newQueue(), look: make(chan struct{}, 1)}
	n.path, err = runHelper(helper, "add", a.Name, label)
	if err != nil && strings.Contains(err.Error(), "NSFileProviderErrorDomain -2001") {
		// macOS sometimes loses track of the app when it is replaced.
		register(helper)
		n.path, err = runHelper(helper, "add", a.Name, label)
	}
	if err != nil {
		return false, errors.Join(err, idx.db.Close())
	}
	d.native = n
	// The familiar folder in the home folder leads to the drive.
	_ = os.Remove(a.Mountpoint) // only an empty folder or an old link
	if err := os.Symlink(n.path, a.Mountpoint); err != nil && !errors.Is(err, os.ErrExist) {
		fs.Errorf(nil, "cdx: %v", err)
	}
	return true, state.UpdateAccount(a.Name, func(a *state.Account) error { a.Native = n.path; return nil })
}

func (n *native) signal() {
	if _, err := runHelper(n.helper, "signal", n.d.Name); err != nil {
		fs.Errorf(nil, "cdx: %v", err)
	}
}

func (n *native) close() error {
	for i := 0; i < 300; i++ { // uploads get 30s to finish
		n.mu.Lock()
		left := len(n.busy)
		n.mu.Unlock()
		if left == 0 || n.d.Offline() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, err := runHelper(n.helper, "pause", n.d.Name)
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	return errors.Join(err, n.idx.db.Close())
}

// queue holds folders to list again.
type queue struct {
	ids  map[string]bool // under the drive's lock
	wake chan struct{}
}

func newQueue() queue { return queue{map[string]bool{}, make(chan struct{}, 1)} }

func (n *native) push(q *queue, ids ...string) {
	n.mu.Lock()
	for _, id := range ids {
		q.ids[id] = true
	}
	n.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// watch lists folders again when something changed online.
func (n *native) watch(ctx context.Context) {
	go n.badges(ctx)
	go n.hurry.connect(ctx, n.d)
	go n.nudge(ctx)
	n.signal()
	if err := n.askHere(); err != nil {
		fs.Errorf(nil, "cdx: %v", err)
	}
	// Checking a big drive takes minutes; fresh changes don't wait for it.
	go n.work(ctx, &n.stale)
	go n.work(ctx, &n.all)
	n.refreshAll()
	if notify := n.d.fs.Features().ChangeNotify; notify != nil {
		poll := make(chan time.Duration)
		notify(ctx, func(p string, _ fs.EntryType) { n.changed(p) }, poll)
		n.poll(ctx, poll)
		return
	}
	for ctx.Err() == nil { // only the local test drive
		time.Sleep(3 * time.Second)
		n.refreshAll()
	}
}

// poll asks what changed online every minute, and at once when look says so.
func (n *native) poll(ctx context.Context, every chan<- time.Duration) {
	set := func(t time.Duration) {
		select {
		case every <- t:
		case <-ctx.Done():
		}
	}
	for ctx.Err() == nil {
		set(time.Duration(vfscommon.Opt.PollInterval))
		select {
		case <-n.look:
		case <-ctx.Done():
			return
		}
		set(300 * time.Millisecond) // the first question comes after this time
		time.Sleep(500 * time.Millisecond)
	}
}

func (n *native) work(ctx context.Context, q *queue) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.wake:
			time.Sleep(time.Second) // changes come in bursts
		}
		for n.d.resumed(ctx) && n.d.link.online(ctx) {
			var ids []string
			n.mu.Lock()
			for id := range q.ids {
				if ids = append(ids, id); len(ids) == 50 {
					break
				}
			}
			for _, id := range ids {
				delete(q.ids, id)
			}
			n.mu.Unlock()
			if len(ids) == 0 {
				break
			}
			for _, id := range n.relist(ctx, ids) {
				n.mu.Lock()
				q.ids[id] = true
				n.mu.Unlock()
			}
		}
	}
}

// relist lists folders online and tells macOS what is new. It returns those
// that the internet was gone for.
func (n *native) relist(ctx context.Context, ids []string) (left []string) {
	var mu sync.Mutex
	var g sync.WaitGroup
	var news atomic.Bool
	slot := make(chan struct{}, 4)
	for _, id := range ids {
		slot <- struct{}{}
		g.Go(func() {
			defer func() { <-slot }()
			n.hurry.yield(ctx)
			c, err := n.refresh(ctx, id)
			if err != nil && n.d.Offline() {
				mu.Lock()
				left = append(left, id)
				mu.Unlock()
			} else if err != nil && ctx.Err() == nil && !gone(err) {
				fs.Errorf(nil, "cdx: refresh: %v", err)
			}
			if c {
				news.Store(true)
			}
		})
	}
	g.Wait()
	if news.Load() {
		n.signal()
		n.d.Kick() // kept folders may have new files
	}
	return left
}

// nudge has macOS try again when it holds changes that nothing is sent of.
// It waits longer each time, as some changes can never be sent.
func (n *native) nudge(ctx context.Context) {
	const often = 30 * time.Second
	wait, since := often, time.Now()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		n.mu.Lock()
		stuck := n.pending > 0 && len(n.busy) == 0
		n.mu.Unlock()
		if !stuck || n.d.Paused() || n.d.Offline() {
			since = time.Now()
			if !stuck {
				wait = often
			}
			continue
		}
		if time.Since(since) >= wait {
			n.signal()
			since, wait = time.Now(), min(2*wait, 15*time.Minute)
		}
	}
}

// refreshUnder lists a folder and all known folders in it, right away.
func (n *native) refreshUnder(ctx context.Context, p string) {
	p = strings.Trim(p, "/")
	n.idx.mu.Lock()
	ids := map[string]bool{}
	k, rest := n.idx.find(p)
	if k.Listed {
		ids[k.ID] = true
	}
	if up := n.idx.get(k.Parent); rest == "" && up != nil && up.Listed {
		ids[up.ID] = true
	}
	if rest == "" {
		for id, c := range n.idx.nodes {
			if c.Dir && c.Listed && !c.Gone && state.Under(n.idx.path(c), p) {
				ids[id] = true
			}
		}
	}
	n.idx.mu.Unlock()
	n.relist(ctx, slices.Collect(maps.Keys(ids)))
}

func (n *native) mark(ids ...string) { n.push(&n.stale, ids...) }

func (n *native) changed(p string) {
	n.idx.mu.Lock()
	k, rest := n.idx.find(strings.Trim(p, "/"))
	ids := []string{}
	if k.Listed {
		ids = append(ids, k.ID)
	}
	if up := n.idx.get(k.Parent); rest == "" && up != nil && up.Listed {
		ids = append(ids, up.ID)
	}
	n.idx.mu.Unlock()
	if len(ids) > 0 {
		n.mark(ids...)
	}
}

func (n *native) refreshAll() {
	n.idx.mu.Lock()
	var ids []string
	for id, k := range n.idx.nodes {
		if k.Listed && !k.Gone {
			ids = append(ids, id)
		}
	}
	n.idx.mu.Unlock()
	n.push(&n.all, ids...)
}

func gone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrorDirNotFound) || errors.Is(err, fs.ErrorObjectNotFound)
}

func (n *native) entry(ctx context.Context, e fs.DirEntry) entry {
	_, dir := e.(fs.Directory)
	out := entry{name: path.Base(e.Remote()), dir: dir, size: e.Size(), mod: e.ModTime(ctx)}
	if i, ok := e.(fs.IDer); ok {
		out.id = i.ID()
	}
	if dir {
		out.size, out.ver = 0, "folder"
		return out
	}
	h := ""
	if o, ok := e.(fs.Object); ok && !n.d.fs.Features().SlowHash {
		if t := n.d.fs.Hashes().GetOne(); t != 0 {
			h, _ = o.Hash(ctx, t)
		}
	}
	if h == "" { // Google Docs, or a service without quick checksums
		h = strconv.FormatInt(out.mod.UnixNano(), 36)
	}
	out.ver = fmt.Sprintf("%x", sha1.Sum(fmt.Appendf(nil, "%s %d", h, out.size)))
	return out
}

// refresh lists one folder online and reports whether anything was new.
func (n *native) refresh(ctx context.Context, id string) (bool, error) {
	n.idx.mu.Lock()
	k, seq := n.idx.get(id), n.idx.seq
	p := n.idx.path(k)
	n.idx.mu.Unlock()
	if k == nil {
		return false, os.ErrNotExist
	}
	es, err := n.cloud(ctx).List(ctx, p)
	if err != nil {
		if gone(err) {
			n.idx.mu.Lock()
			up := n.idx.get(k.Parent)
			n.idx.mu.Unlock()
			if up != nil && up.Listed {
				n.mark(up.ID)
			}
		}
		return false, err
	}
	out := make([]entry, 0, len(es))
	for _, e := range es {
		out = append(out, n.entry(ctx, e))
	}
	return n.idx.list(id, out, seq)
}

// record stores what the service returned for an item we changed or read.
func (n *native) record(ctx context.Context, parent string, e fs.DirEntry, keepID string) (*node, error) {
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	en := n.entry(ctx, e)
	if old := n.idx.get(keepID); old != nil && (en.id == "" || en.id == keepID) {
		// Keep the identity of a renamed item on services without IDs.
		c := *old
		c.Parent, c.Name, c.Ver, c.Size = parent, en.name, en.ver, en.size
		if !c.Dir {
			c.Mod = en.mod.UTC()
		}
		return &c, n.idx.save(&c)
	}
	k, changed := n.idx.put(parent, en)
	return k, n.idx.save(changed...)
}

// stat reads a file's current state online.
func (n *native) stat(ctx context.Context, k *node) (fs.Object, *node, error) {
	n.idx.mu.Lock()
	p := n.idx.path(k)
	n.idx.mu.Unlock()
	o, err := n.cloud(ctx).NewObject(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	e := n.entry(ctx, o)
	if e.ver == k.Ver && (e.id == "" || e.id == k.ID) {
		return o, k, nil
	}
	k, err = n.record(ctx, k.Parent, o, k.ID)
	return o, k, err
}

type item struct {
	*node
	Kept bool `json:"kept"`
	Here bool `json:"here"` // may hold something to free
	Full bool `json:"full"` // all of it is on this Mac
	Part bool `json:"part"` // some of it is
}

func (n *native) item(k *node) item {
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	return n.items(k)[0]
}

// items adds which nodes were marked to be kept. Callers hold the index lock.
func (n *native) items(ks ...*node) []item {
	a, _ := n.d.account()
	out := make([]item, len(ks))
	for i, k := range ks {
		out[i] = item{node: k}
		n.mu.Lock()
		_, out[i].Here = n.local[k.ID]
		n.mu.Unlock()
		if k.Dir {
			out[i].Here, out[i].Full, out[i].Part = true, k.Full, k.Part
		} else {
			out[i].Full = out[i].Here
		}
		if a != nil && !k.Gone {
			out[i].Kept = slices.Contains(a.Kept, n.idx.path(k))
		}
	}
	return out
}

// lookup finds an item by path, listing folders that were never opened.
func (n *native) lookup(ctx context.Context, p string) (*node, error) {
	for {
		n.idx.mu.Lock()
		k, rest := n.idx.find(p)
		n.idx.mu.Unlock()
		if rest == "" {
			return k, nil
		}
		if !k.Dir || k.Listed {
			return nil, fmt.Errorf("%s: %w", p, os.ErrNotExist)
		}
		if _, err := n.refresh(ctx, k.ID); err != nil {
			return nil, err
		}
	}
}

// held counts the files in a folder that are on this Mac, and all of them. A
// folder that was never opened counts as one missing file. Callers hold both locks.
func (n *native) held(k *node, each func(k *node, here, all int)) (here, all int) {
	if !k.Dir {
		if _, ok := n.local[k.ID]; ok {
			here = 1
		}
		return here, 1
	}
	if !k.Listed {
		all = 1
	}
	for _, c := range n.idx.children(k.ID) {
		h, a := n.held(c, each)
		here, all = here+h, all+a
	}
	if each != nil {
		each(k, here, all)
	}
	return here, all
}

// badges tells macOS when folders become complete or partly complete on this
// Mac, or stop being so. It also repeats itself until macOS has asked for every change: a signal
// can get lost, and changes found while macOS opened a folder send none.
func (n *native) badges(ctx context.Context) {
	var seq int64 = -1
	turn := -1
	var next time.Time
	wait := time.Second
	for t := time.NewTicker(time.Second); ; {
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		n.idx.mu.Lock()
		n.mu.Lock()
		var ks []*node
		if n.idx.seq != seq || n.turn != turn {
			turn = n.turn
			n.held(n.idx.get(rootID), func(k *node, here, all int) {
				full := here == all
				part := here > 0 && !full
				if (k.Full != full || k.Part != part) && k.ID != rootID {
					c := *k
					c.Full, c.Part = full, part
					ks = append(ks, &c)
				}
			})
		}
		n.mu.Unlock()
		err := n.idx.save(ks...)
		news := n.idx.seq != seq
		seq = n.idx.seq
		late := seq > n.told
		n.idx.mu.Unlock()
		if err != nil {
			fs.Errorf(nil, "cdx: %v", err)
		}
		if news {
			wait, next = time.Second, time.Now().Add(time.Second)
		}
		if len(ks) > 0 || late && time.Now().After(next) {
			n.signal()
			wait = min(2*wait, 5*time.Minute)
			next = time.Now().Add(wait)
		}
	}
}

func (n *native) status(k *node) string {
	fetching := !k.Dir && n.d.isFetching(n.idx.path(k))
	n.mu.Lock()
	defer n.mu.Unlock()
	if !k.Dir {
		if n.busy[k.ID] > 0 {
			return "uploading"
		}
		if fetching {
			return "downloading"
		}
		if _, ok := n.local[k.ID]; ok {
			return "local"
		}
		return "online"
	}
	here, all := n.held(k, nil)
	switch {
	case here == all:
		return "local"
	case here == 0:
		return "online"
	}
	return "partial"
}

func (n *native) list(ctx context.Context, p string) ([]Entry, error) {
	k, err := n.lookup(ctx, p)
	if err != nil {
		return nil, err
	}
	if k.Dir && !k.Listed {
		if _, err := n.refresh(ctx, k.ID); err != nil {
			return nil, err
		}
	}
	a, err := n.d.account()
	if err != nil {
		return nil, err
	}
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	ks := []*node{k}
	if k.Dir {
		ks = n.idx.children(k.ID)
	}
	out := make([]Entry, len(ks))
	for i, k := range ks {
		full := n.idx.path(k)
		out[i] = Entry{Path: full, Dir: k.Dir, Size: max(k.Size, 0), ModTime: k.Mod, Status: n.status(k), Kept: a.IsKept(full), Wanted: !a.IsKept(full) && a.IsFetched(full)}
	}
	return out, nil
}

// touch makes macOS read an item again, such as after its kept mark changed.
func (n *native) touch(ps ...string) {
	n.idx.mu.Lock()
	var ks []*node
	for _, p := range ps {
		if k, rest := n.idx.find(p); rest == "" {
			c := *k
			ks = append(ks, &c)
		}
	}
	if err := n.idx.save(ks...); err != nil {
		fs.Errorf(nil, "cdx: %v", err)
	}
	n.idx.mu.Unlock()
	n.signal()
}

// moved tells macOS about files that came to or left this Mac, for their badges.
func (n *native) moved(ids []string) {
	n.idx.mu.Lock()
	var ks []*node
	for _, id := range ids {
		if k := n.idx.get(id); k != nil {
			c := *k
			ks = append(ks, &c)
		}
	}
	err := n.idx.save(ks...)
	n.idx.mu.Unlock()
	if err != nil {
		fs.Errorf(nil, "cdx: %v", err)
	}
	if len(ks) > 0 {
		n.signal()
	}
}

func (n *native) evict(ids []string) (map[string]bool, error) {
	done := map[string]bool{}
	defer func() { n.moved(slices.Collect(maps.Keys(done))) }()
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 200)]
		ids = ids[len(batch):]
		out, err := runHelper(n.helper, append([]string{"evict", n.d.Name}, batch...)...)
		if err != nil {
			return done, err
		}
		n.mu.Lock()
		for _, id := range strings.Fields(out) {
			done[id] = true
			delete(n.local, id)
			n.turn++
			delete(n.asked, id)
			delete(n.due, id)
		}
		n.mu.Unlock()
	}
	return done, nil
}

func (n *native) free(p string, r *FreeResult) error {
	if err := n.askHere(); err != nil {
		fs.Errorf(nil, "cdx: %v", err)
	}
	n.signal() // or macOS refuses, as it still thinks that they are kept
	n.idx.mu.Lock()
	k, rest := n.idx.find(p)
	var ks []*node
	if rest == "" {
		n.mu.Lock()
		n.idx.walk(k, func(c *node) {
			if _, ok := n.local[c.ID]; ok {
				ks = append(ks, c)
			}
		})
		n.mu.Unlock()
	}
	paths := map[string]string{}
	ids := make([]string, len(ks))
	for i, c := range ks {
		ids[i], paths[c.ID] = c.ID, n.idx.path(c)
	}
	n.idx.mu.Unlock()
	done, err := n.evict(ids)
	n.mu.Lock()
	for _, id := range ids {
		if !done[id] { // open in an app, or macOS is slow; maintain goes on
			n.leave[id] = true
		}
	}
	n.mu.Unlock()
	for _, c := range ks {
		if done[c.ID] {
			r.Freed += max(c.Size, 0)
			r.Files++
		} else {
			r.Skipped = append(r.Skipped, paths[c.ID])
		}
	}
	return err
}

// enforceLimit removes the copies that arrived first.
func (n *native) enforceLimit(a *state.Account) error {
	if a.CacheLimit <= 0 {
		return nil
	}
	type file struct {
		id   string
		at   time.Time
		size int64
	}
	var files []file
	var total int64
	n.idx.mu.Lock()
	n.mu.Lock()
	for id, at := range n.local {
		if k := n.idx.get(id); k != nil {
			total += max(k.Size, 0)
			if n.busy[id] == 0 && !a.IsWanted(n.idx.path(k)) {
				files = append(files, file{id, at, max(k.Size, 0)})
			}
		}
	}
	n.mu.Unlock()
	n.idx.mu.Unlock()
	sort.Slice(files, func(i, j int) bool { return files[i].at.Before(files[j].at) })
	var ids []string
	for _, f := range files {
		if total <= a.CacheLimit {
			break
		}
		total -= f.size
		ids = append(ids, f.id)
	}
	_, err := n.evict(ids)
	return err
}

// missing lists what a kept item still needs: folders before their contents,
// since macOS only knows files of folders it has opened.
func (n *native) missing(ctx context.Context, k *node) (ids []string, err error) {
	if !k.Dir {
		n.idx.mu.Lock()
		fetching := n.d.isFetching(n.idx.path(k))
		n.idx.mu.Unlock()
		n.mu.Lock()
		defer n.mu.Unlock()
		if _, ok := n.local[k.ID]; ok || time.Since(n.asked[k.ID]) < 5*time.Minute || fetching {
			return nil, nil
		}
		return []string{k.ID}, nil
	}
	if !k.Listed {
		if _, err := n.refresh(ctx, k.ID); err != nil {
			return nil, err
		}
	}
	n.idx.mu.Lock()
	kids := n.idx.children(k.ID)
	n.idx.mu.Unlock()
	for _, c := range kids {
		more, err := n.missing(ctx, c)
		if err != nil {
			return nil, err
		}
		ids = append(ids, more...)
	}
	if len(ids) > 0 {
		ids = append([]string{k.ID}, ids...)
	}
	return ids, nil
}

// maintain asks macOS to download kept files that are not here, and forgets
// marks of files that are gone. macOS itself keeps them current afterwards.
func (n *native) maintain(ctx context.Context, a *state.Account) error {
	errs := []error{n.freeLeft(a)}
	for _, p := range slices.Concat(a.Kept, a.Fetch) {
		k, err := n.lookup(ctx, p)
		if errors.Is(err, os.ErrNotExist) {
			n.d.dropMissing(p)
			continue
		}
		delete(n.d.missing, p)
		var ids []string
		if err == nil {
			ids, err = n.missing(ctx, k)
		}
		if err == nil {
			err = n.ask(ctx, p, ids)
		}
		if err == nil && slices.Contains(a.Fetch, p) {
			n.idx.mu.Lock()
			all := n.status(k) == "local"
			n.idx.mu.Unlock()
			if all {
				err = n.d.fetched(p)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("downloading %s: %w", p, err))
		}
	}
	return errors.Join(append(errs, n.enforceLimit(a))...)
}

// bring downloads p now.
func (n *native) bring(ctx context.Context, p string) error {
	k, err := n.lookup(ctx, p)
	if err != nil {
		return err
	}
	ids, err := n.missing(ctx, k)
	if err != nil {
		return err
	}
	return n.ask(ctx, p, ids)
}

// spare is how many files more than may be downloaded at once macOS is asked
// for, so that the next ones are ready. It is not asked for all: it hands over
// a limited number, and a file that somebody opens must not wait for the rest.
const spare = 8

// room is how many files macOS can be asked for now. Callers hold the lock.
func (n *native) room(atOnce int) int {
	now := time.Now()
	for id, until := range n.due {
		if _, ok := n.local[id]; ok || until.Before(now) {
			delete(n.due, id)
		}
	}
	return atOnce + spare - len(n.due)
}

// feed asks for more after some downloads are over.
func (n *native) feed(ctx context.Context) {
	if !n.feeding.TryLock() {
		return
	}
	defer n.feeding.Unlock()
	st, err := state.Load()
	if err != nil {
		return
	}
	n.mu.Lock()
	var ps []string
	if n.room(st.AtOnce()) >= spare-2 {
		ps = slices.Sorted(maps.Keys(n.later))
	}
	n.mu.Unlock()
	w, done, ok := n.d.unpaused(ctx)
	defer done()
	for _, p := range ps {
		if !ok {
			return
		}
		err := n.bring(w, p)
		if errors.Is(err, os.ErrNotExist) {
			n.mu.Lock()
			delete(n.later, p)
			n.mu.Unlock()
		} else if err != nil && !halted(err) && w.Err() == nil {
			fs.Errorf(nil, "cdx: downloading %s: %v", p, err)
		}
	}
}

// now picks what to ask for now from ids, and leaves the rest for later.
func (n *native) now(p string, ids []string) (some []string, err error) {
	st, err := state.Load()
	if err != nil {
		return nil, err
	}
	dir := map[string]bool{}
	n.idx.mu.Lock()
	for _, id := range ids {
		k := n.idx.get(id)
		dir[id] = k != nil && k.Dir
	}
	n.idx.mu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	room, left := n.room(st.AtOnce()), 0
	for _, id := range ids {
		if _, on := n.due[id]; dir[id] {
			if left == 0 {
				some = append(some, id)
			}
		} else if !on && room > 0 {
			room--
			some = append(some, id)
			n.due[id] = time.Now().Add(5 * time.Minute)
		} else if !on {
			left++
		}
	}
	if left > 0 {
		n.later[p] = left
	} else {
		delete(n.later, p)
	}
	return some, nil
}

// ask lets macOS download items, as long as p is wanted.
func (n *native) ask(ctx context.Context, p string, ids []string) error {
	if a, err := n.d.account(); err != nil || !a.IsWanted(p) {
		n.mu.Lock()
		delete(n.later, p)
		n.mu.Unlock()
		return err
	}
	ids, err := n.now(p, ids)
	if err != nil {
		return err
	}
	for len(ids) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := ids[:min(len(ids), 20)]
		ids = ids[len(batch):]
		a, err := n.d.account()
		if err != nil || !a.IsWanted(p) {
			return err
		}
		n.d.set("Downloading "+path.Base(p), nil)
		out, err := runHelperUntil(ctx, n.helper, append([]string{"download", n.d.Name}, batch...)...)
		n.mu.Lock()
		for _, id := range strings.Fields(out) {
			n.asked[id] = time.Now()
		}
		n.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// freeLeft frees what could not be freed when the user asked for it.
func (n *native) freeLeft(a *state.Account) error {
	n.idx.mu.Lock()
	n.mu.Lock()
	var ids []string
	for id := range n.leave {
		k := n.idx.get(id)
		if _, here := n.local[id]; k == nil || !here || a.IsWanted(n.idx.path(k)) {
			delete(n.leave, id)
			continue
		}
		ids = append(ids, id)
	}
	n.mu.Unlock()
	n.idx.mu.Unlock()
	done, err := n.evict(ids)
	n.mu.Lock()
	for id := range done {
		delete(n.leave, id)
	}
	n.mu.Unlock()
	return err
}

// askHere asks macOS which files are here. It only reports changes by itself, so
// without asking, cdx would know of none after a start.
func (n *native) askHere() error {
	out, err := runHelper(n.helper, "here", n.d.Name)
	if err != nil {
		return err
	}
	return n.hold(strings.Fields(out))
}

func (n *native) fill(ctx context.Context, s *Status) {
	s.Mountpoint = n.path
	if about := n.d.fs.Features().About; about != nil {
		if u, err := about(ctx); err == nil {
			if u.Used != nil {
				s.Used = *u.Used
			}
			if u.Total != nil {
				s.Total = *u.Total
			}
		}
	}
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	for id := range n.local {
		if k := n.idx.get(id); k != nil {
			s.Local += max(k.Size, 0)
		}
	}
	s.Uploading = max(len(n.busy), n.pending)
}

func (n *native) working(id string) func() {
	n.mu.Lock()
	n.busy[id]++
	n.mu.Unlock()
	return func() {
		n.mu.Lock()
		if n.busy[id]--; n.busy[id] <= 0 {
			delete(n.busy, id)
		}
		n.mu.Unlock()
	}
}

// problem is an error the extension translates for macOS.
type problem struct {
	Code string `json:"code"` // missing, exists, changed, full
	Msg  string `json:"error"`
	Item *item  `json:"item,omitempty"`
}

func (p *problem) Error() string { return p.Msg }

func (n *native) need(id string) (*node, error) {
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	if k := n.idx.get(id); k != nil {
		return k, nil
	}
	return nil, &problem{Code: "missing", Msg: "no longer online"}
}

// place checks that name is free in a folder and returns its full path.
func (n *native) place(ctx context.Context, parent, name, self string) (string, error) {
	up, err := n.need(parent)
	if err != nil {
		return "", err
	}
	if name == "" || strings.Contains(name, "/") {
		return "", errors.New("bad name")
	}
	if _, err := n.refresh(ctx, parent); err != nil {
		return "", err
	}
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	for _, k := range n.idx.children(parent) {
		if k.ID != self && strings.EqualFold(k.Name, name) {
			it := n.items(k)[0]
			return "", &problem{Code: "exists", Msg: name + " already exists", Item: &it}
		}
	}
	return path.Join(n.idx.path(up), name), nil
}

func (n *native) create(r *http.Request) (*item, error) {
	ctx, q := r.Context(), r.URL.Query()
	parent, name := q.Get("parent"), q.Get("name")
	p, err := n.place(ctx, parent, name, "")
	if err != nil {
		var pr *problem
		if errors.As(err, &pr) && pr.Code == "exists" && pr.Item.Dir && q.Get("dir") == "1" {
			return pr.Item, nil // both sides made the same folder
		}
		return nil, err
	}
	if q.Get("dir") == "1" {
		if err := n.d.fs.Mkdir(ctx, p); err != nil {
			return nil, err
		}
		if _, err := n.refresh(ctx, parent); err != nil {
			return nil, err
		}
		n.idx.mu.Lock()
		k := n.idx.get(n.idx.kids[parent][name])
		n.idx.mu.Unlock()
		if k == nil {
			return nil, errors.New("the new folder is not online yet")
		}
		it := n.item(k)
		return &it, nil
	}
	defer n.working("new " + p)()
	x := n.d.track.start(p, "up", r.ContentLength)
	o, err := n.cloud(ctx).Put(ctx, counted{r.Body, x}, source(r, p))
	x.end(err)
	if err != nil {
		return nil, err
	}
	k, err := n.record(ctx, parent, o, "")
	if err != nil {
		return nil, err
	}
	n.arrived(k.ID)
	it := n.item(k)
	return &it, nil
}

func (n *native) arrived(id string) {
	n.mu.Lock()
	n.local[id] = time.Now()
	n.turn++
	n.mu.Unlock()
}

func source(r *http.Request, p string) fs.ObjectInfo {
	mod := time.Now()
	if ms, err := strconv.ParseInt(r.URL.Query().Get("mod"), 10, 64); err == nil {
		mod = time.UnixMilli(ms)
	}
	return object.NewStaticObjectInfo(p, mod, r.ContentLength, true, nil, nil)
}

type modified struct {
	Item    *item `json:"item"`
	Refetch bool  `json:"refetch"` // the online contents won
}

func (n *native) modify(r *http.Request) (*modified, error) {
	ctx, q := r.Context(), r.URL.Query()
	k, err := n.need(q.Get("id"))
	if err != nil {
		return nil, err
	}
	out := &modified{}
	defer n.working(k.ID)()
	parent, name := k.Parent, k.Name
	if q.Has("parent") {
		parent = q.Get("parent")
	}
	if q.Has("name") {
		name = q.Get("name")
	}
	if parent != k.Parent || name != k.Name {
		to, err := n.place(ctx, parent, name, k.ID)
		if err != nil {
			return nil, err
		}
		n.idx.mu.Lock()
		from := n.idx.path(k)
		n.idx.mu.Unlock()
		if k.Dir {
			if err := operations.DirMove(ctx, n.d.fs, from, to); err != nil {
				return nil, err
			}
			n.hurry.forget(0)
			c := *k
			c.Parent, c.Name = parent, name
			n.idx.mu.Lock()
			err = n.idx.save(&c)
			n.idx.mu.Unlock()
			k = &c
		} else {
			var o fs.Object
			if o, err = n.d.fs.NewObject(ctx, from); err == nil {
				if o, err = operations.Move(ctx, n.d.fs, nil, to, o); err == nil {
					k, err = n.record(ctx, parent, o, k.ID)
				}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if q.Get("contents") == "1" {
		o, cur, err := n.stat(ctx, k)
		if err != nil {
			return nil, err
		}
		if base := q.Get("base"); base != "" && base != cur.Ver {
			// Changed on both sides: keep both, like every sync app.
			ext := path.Ext(name)
			copyName := fmt.Sprintf("%s (conflict %s)%s", strings.TrimSuffix(name, ext), time.Now().Format("2006-01-02 15.04.05"), ext)
			p, err := n.place(ctx, parent, copyName, "")
			if err != nil {
				return nil, err
			}
			x := n.d.track.start(p, "up", r.ContentLength)
			c, err := n.cloud(ctx).Put(ctx, counted{r.Body, x}, source(r, p))
			x.end(err)
			if err != nil {
				return nil, err
			}
			if _, err := n.record(ctx, parent, c, ""); err != nil {
				return nil, err
			}
			k, out.Refetch = cur, true
			defer func() { go n.signal() }()
		} else {
			x := n.d.track.start(o.Remote(), "up", r.ContentLength)
			err := o.Update(ctx, counted{r.Body, x}, source(r, o.Remote()))
			x.end(err)
			if err != nil {
				return nil, err
			}
			if k, err = n.record(ctx, parent, o, k.ID); err != nil {
				return nil, err
			}
			n.arrived(k.ID)
		}
	} else if q.Has("mod") && !k.Dir {
		if o, _, err := n.stat(ctx, k); err == nil {
			if err := o.SetModTime(ctx, source(r, "").ModTime(ctx)); err == nil {
				if k, err = n.record(ctx, parent, o, k.ID); err != nil {
					return nil, err
				}
			}
		}
	}
	it := n.item(k)
	out.Item = &it
	return out, nil
}

func (n *native) remove(ctx context.Context, k *node, recursive bool, base string) error {
	var err error
	if k.ID == rootID {
		return errors.New("the drive itself cannot be deleted")
	}
	n.idx.mu.Lock()
	p := n.idx.path(k)
	n.idx.mu.Unlock()
	if k.Dir {
		if recursive {
			err = operations.Purge(ctx, n.d.fs, p)
		} else {
			err = n.d.fs.Rmdir(ctx, p)
		}
		n.hurry.forget(0)
	} else {
		var o fs.Object
		var cur *node
		if o, cur, err = n.stat(ctx, k); err == nil {
			if base != "" && base != cur.Ver {
				it := n.item(cur)
				return &problem{Code: "changed", Msg: "changed online", Item: &it}
			}
			err = o.Remove(ctx)
		}
	}
	if err != nil && !gone(err) {
		return err
	}
	n.idx.mu.Lock()
	err = n.idx.save(n.idx.tombs(k)...)
	n.idx.mu.Unlock()
	return err
}

// contents sends a file. Its length must be known first, so that a broken
// connection can't look like the end of the file. "from" and "ver" name a part that was received before a
// break; the rest follows if the file is still the same. auto: macOS itself
// wants it, and no person.
func (n *native) contents(w http.ResponseWriter, r *http.Request) (err error) {
	q := r.URL.Query()
	k, err := n.need(q.Get("id"))
	if err != nil {
		return err
	}
	n.idx.mu.Lock()
	p := n.idx.path(k)
	n.idx.mu.Unlock()
	a, err := n.d.account()
	if err != nil {
		return err
	}
	n.mu.Lock()
	_, asked := n.asked[k.ID]
	n.mu.Unlock()
	auto := asked || q.Get("auto") == "1" || a.IsWanted(p)
	defer func() {
		n.mu.Lock()
		delete(n.due, k.ID)
		more := len(n.later) > 0
		n.mu.Unlock()
		if more {
			n.d.mu.Lock()
			ctx := n.d.running
			n.d.mu.Unlock()
			if ctx != nil {
				go n.feed(ctx)
			}
		}
	}()
	ctx, end, err := n.d.fetching(r.Context(), p, k.Size, auto)
	if err != nil {
		return err
	}
	var from int64
	var x *tracked
	began := time.Now()
	since := func() time.Duration { return time.Since(began).Round(time.Millisecond) }
	var known, opened time.Duration
	defer func() {
		var done int64
		if x != nil {
			done = x.done()
		}
		if err = end(done, err); x != nil {
			if err == error(errPaused) || err == error(errCancelled) || n.d.isCut(p) {
				x.drop()
			} else {
				x.end(err)
			}
		}
		if err != nil && x != nil && x.sent {
			// Too late for an answer. The extension asks for the reason.
			fs.Errorf(nil, "cdx: sending %s: %v", p, err)
			panic(http.ErrAbortHandler)
		}
	}()
	if auto {
		n.mu.Lock()
		if _, ok := n.due[k.ID]; ok {
			n.due[k.ID] = time.Now().Add(1000 * time.Hour) // over when this ends
		}
		n.mu.Unlock()
		leave, err := n.d.turn(ctx, p)
		if err != nil {
			return err
		}
		defer leave()
		began = time.Now()
	}
	hctx, over := n.hurry.begin(ctx)
	defer over()
	o, now, err := n.stat(hctx, k)
	if err != nil {
		return err // what is deferred above still needs k
	}
	k, known = now, since()
	size, ver := o.Size(), url.QueryEscape(k.Ver)
	if at, e := strconv.ParseInt(q.Get("from"), 10, 64); e == nil && at > 0 && at <= size && q.Get("ver") == ver {
		from = at
	}
	x = n.d.track.start(p, "down", size)
	x.set(from)
	var body io.Reader = strings.NewReader("")
	if from == 0 || from < size {
		var opts []fs.OpenOption
		if from > 0 {
			opts = append(opts, &fs.SeekOption{Offset: from})
		}
		in, err := operations.Open(ctx, o, opts...)
		if err != nil {
			return err
		}
		defer in.Close()
		body = counted{until{ctx, in}, x}
	}
	if size < 0 {
		tmp, err := os.CreateTemp("", "cdx")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		if size, err = io.Copy(tmp, body); err != nil {
			return err
		}
		if _, err = tmp.Seek(0, io.SeekStart); err != nil {
			return err
		}
		body = tmp
	}
	// macOS reads this once the file is complete, so it says so already.
	it := n.item(k)
	it.Here, it.Full = true, true
	b, _ := json.Marshal(it)
	w.Header().Set("X-Item", base64.StdEncoding.EncodeToString(b))
	w.Header().Set("X-Ver", ver)
	if t, sum := n.d.sumOf(ctx, o); sum != "" && o.Size() >= 0 {
		w.Header().Set("X-Sum", t.String()+" "+sum) // checked once all of it is there
	}
	w.Header().Set("X-From", strconv.FormatInt(from, 10))
	w.Header().Set("Content-Length", strconv.FormatInt(size-from, 10))
	x.sent, opened = true, since()
	over()
	if c, err := io.Copy(w, body); err != nil {
		return err
	} else if c != size-from {
		return io.ErrUnexpectedEOF
	}
	fs.Logf(nil, "cdx: sent %s from %d of %d in %v (found after %v, opened after %v)", p, from, size, since(), known, opened)
	n.arrived(k.ID)
	n.mu.Lock()
	delete(n.asked, k.ID)
	n.mu.Unlock()
	return nil
}

// why tells the extension how a download ended that broke off.
func (n *native) why(id string) error {
	k, err := n.need(id)
	if err != nil {
		return err
	}
	n.idx.mu.Lock()
	p := n.idx.path(k)
	n.idx.mu.Unlock()
	n.d.mu.Lock()
	defer n.d.mu.Unlock()
	if _, ok := n.d.fetches.stopped[p]; ok {
		return errCancelled
	}
	if _, ok := n.d.fetches.held[p]; ok {
		return errPaused
	}
	if _, ok := n.d.fetches.resting[p]; ok {
		return errPaused
	}
	return nil
}

type page struct {
	Items  []item   `json:"items"`
	Gone   []string `json:"gone"`
	Anchor string   `json:"anchor"`
	More   bool     `json:"more"`
}

const pageSize = 5000

func (n *native) children(r *http.Request) (*page, error) {
	id := r.URL.Query().Get("id")
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	if from == 0 {
		if _, err := n.need(id); err != nil {
			return nil, err
		}
		ctx, over := n.hurry.begin(r.Context())
		defer over()
		if _, err := n.refresh(ctx, id); err != nil {
			return nil, err
		}
	}
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	ks := n.idx.children(id)
	ks = ks[min(from, len(ks)):]
	more := len(ks) > pageSize
	return &page{Items: n.items(ks[:min(len(ks), pageSize)]...), More: more, Anchor: anchor(n.idx.epoch, n.idx.seq)}, nil
}

func (n *native) changes(since string) (*page, error) {
	n.idx.mu.Lock()
	defer n.idx.mu.Unlock()
	out := &page{Items: []item{}, Gone: []string{}, Anchor: anchor(n.idx.epoch, n.idx.seq)}
	if since == "" {
		return out, nil
	}
	seq, ok := n.idx.parseAnchor(since)
	if !ok {
		return nil, &problem{Code: "expired", Msg: "start over"}
	}
	ks, more := n.idx.since(seq, pageSize)
	var live []*node
	for _, k := range ks {
		if k.Gone {
			out.Gone = append(out.Gone, k.ID)
		} else {
			live = append(live, k)
		}
	}
	out.Items, out.More = n.items(live...), more
	n.told = n.idx.seq
	if more {
		n.told = ks[len(ks)-1].Seq
		out.Anchor = anchor(n.idx.epoch, n.told)
	}
	return out, nil
}

// present takes the list of files that macOS has on disk.
func (n *native) present(r io.Reader) error {
	var ids []string
	if err := json.NewDecoder(r).Decode(&ids); err != nil {
		return err
	}
	return n.hold(ids)
}

// hold takes over the list of files that are on this Mac.
func (n *native) hold(ids []string) error {
	n.idx.mu.Lock()
	n.mu.Lock()
	now := map[string]time.Time{}
	var changed []string
	for _, id := range ids {
		if k := n.idx.get(id); k == nil || k.Dir {
			continue
		}
		at, was := n.local[id]
		if p := n.idx.path(n.idx.get(id)); !was && (n.d.isFetching(p) || n.d.isHeld(p) || n.d.isResting(p)) {
			continue // on its way, not here
		}
		if now[id] = at; !was {
			now[id] = time.Now()
			changed = append(changed, id)
		}
	}
	for id := range n.local {
		if _, ok := now[id]; !ok {
			changed = append(changed, id)
		}
	}
	n.local = now
	n.turn++
	n.mu.Unlock()
	n.idx.mu.Unlock()
	n.moved(changed)
	return nil
}

// Routes adds what the extension needs. Mounted drives have none.
func (d *Drive) Routes(mux *http.ServeMux, action func(name string, paths []string) error) {
	n := d.native
	if n == nil {
		return
	}
	fail := func(w http.ResponseWriter, err error) {
		var p *problem
		if !errors.As(err, &p) {
			p = &problem{Msg: err.Error()}
			if gone(err) {
				p.Code = "missing"
			} else if unreachable(err) {
				p.Code = "offline"
			}
			fs.Errorf(nil, "cdx: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(p)
	}
	on := func(route string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			v, err := fn(r)
			if err != nil {
				fail(w, err)
				return
			}
			_ = json.NewEncoder(w).Encode(v)
		})
	}
	ok := map[string]bool{"ok": true}
	on("GET /fp/item", func(r *http.Request) (any, error) {
		k, err := n.need(r.URL.Query().Get("id"))
		if err != nil {
			return nil, err
		}
		return n.item(k), nil
	})
	on("GET /fp/children", func(r *http.Request) (any, error) { return n.children(r) })
	on("GET /fp/changes", func(r *http.Request) (any, error) { return n.changes(r.URL.Query().Get("since")) })
	// Changes made in Finder wait during a pause, and macOS keeps them until then.
	change := func(route string, fn func(r *http.Request) (any, error)) {
		on(route, func(r *http.Request) (any, error) {
			w, done, ok := d.unpaused(r.Context())
			if !ok {
				return nil, errPaused
			}
			defer done()
			if r.ContentLength > 0 { // stop sending a file, but finish a small change
				r = r.WithContext(w)
			}
			ctx, served := n.hurry.save(r.Context())
			defer served()
			v, err := fn(r.WithContext(ctx))
			if err != nil && w.Err() != nil && d.Paused() {
				return nil, errPaused
			}
			return v, err
		})
	}
	change("POST /fp/create", func(r *http.Request) (any, error) { return n.create(r) })
	change("POST /fp/modify", func(r *http.Request) (any, error) { return n.modify(r) })
	change("POST /fp/delete", func(r *http.Request) (any, error) {
		q := r.URL.Query()
		k, err := n.need(q.Get("id"))
		if err != nil {
			return ok, nil // already gone
		}
		return ok, n.remove(r.Context(), k, q.Get("recursive") == "1", q.Get("base"))
	})
	on("POST /fp/present", func(r *http.Request) (any, error) { return ok, n.present(r.Body) })
	on("GET /fp/why", func(r *http.Request) (any, error) { return ok, n.why(r.URL.Query().Get("id")) })
	on("POST /fp/action", func(r *http.Request) (any, error) {
		var ids []string
		if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
			return nil, err
		}
		var paths []string
		for _, id := range ids {
			k, err := n.need(id)
			if err != nil {
				return nil, err
			}
			n.idx.mu.Lock()
			paths = append(paths, d.Name+":"+n.idx.path(k))
			n.idx.mu.Unlock()
		}
		return ok, action(r.URL.Query().Get("name"), paths)
	})
	on("POST /fp/pending", func(r *http.Request) (any, error) {
		c, err := strconv.Atoi(r.URL.Query().Get("count"))
		n.mu.Lock()
		n.pending = c
		n.mu.Unlock()
		return ok, err
	})
	mux.HandleFunc("GET /fp/contents", func(w http.ResponseWriter, r *http.Request) {
		if err := n.contents(w, r); err != nil {
			fail(w, err)
		}
	})
}
