package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/walk"
	bolt "go.etcd.io/bbolt"
	"google.golang.org/api/googleapi"

	"github.com/heshamh96/cdx-cli/internal/state"
)

const (
	smallFile = 4 << 20  // sent whole from memory; not worth continuing halfway
	docMax    = 64 << 20 // Google exports at most 10 MB
	giveUp    = 12       // tries of one file while the cloud answers with errors
	stall     = 90 * time.Second
)

// Job is a move of a file or folder from one drive to another. Files go
// through memory only, so the size of this device's disk does not matter.
type Job struct {
	ID        string    `json:"id"`
	From      string    `json:"from"` // account:path
	To        string    `json:"to"`   // account:folder it goes into
	Delete    bool      `json:"deleteSource"`
	Overwrite bool      `json:"overwrite"`
	State     string    `json:"state"`   // looking, moving, waiting, paused, done; stopped when its drive is not running
	Message   string    `json:"message"` // why it waits or paused
	Files     int       `json:"files"`
	FilesDone int       `json:"filesDone"`
	Bytes     int64     `json:"bytes"`
	BytesDone int64     `json:"bytesDone"`
	Speed     int64     `json:"speed"` // bytes per second
	Problems  []Problem `json:"problems"`
	Failed    int       `json:"failed"`
	Unchecked int       `json:"unchecked"` // arrived whole, but the cloud gave no checksum
	Kept      int       `json:"kept"`      // originals not deleted although asked to
	Started   time.Time `json:"started"`
	Ended     time.Time `json:"ended,omitzero"`
}

type Problem struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

func movesDir() string          { return filepath.Join(state.Home(), "moves") }
func jobFile(id string) string  { return filepath.Join(movesDir(), id+".json") }
func jobDB(id string) string    { return filepath.Join(movesDir(), id+".db") }
func accountOf(s string) string { a, _, _ := strings.Cut(s, ":"); return a }
func pathOf(s string) string    { _, p, _ := strings.Cut(s, ":"); return p }

// Finished reports whether nothing is left to do.
func (j *Job) Finished() bool { return j.State == "done" }

// Jobs reads all moves as they were last saved. They belong to the drive that
// receives the files, which may not be running.
func Jobs() ([]Job, error) {
	es, err := os.ReadDir(movesDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	out := []Job{}
	for _, e := range es {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(movesDir(), e.Name()))
		var j Job
		if err != nil || json.Unmarshal(b, &j) != nil || j.ID == "" {
			continue
		}
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b Job) int { return a.Started.Compare(b.Started) })
	return out, nil
}

// ForgetJobs clears the finished moves of an account that signs out.
func ForgetJobs(account string) {
	js, _ := Jobs()
	for _, j := range js {
		if accountOf(j.To) == account || accountOf(j.From) == account {
			removeJob(j.ID)
		}
	}
}

func removeJob(id string) {
	_ = os.Remove(jobDB(id))
	_ = os.Remove(jobFile(id))
}

// Place opens a folder of a drive for copying. Google Docs only exist online,
// so they are exported as Office files; the links shown in the drive folder
// would be useless anywhere else.
func Place(ctx context.Context, a *state.Account, p string) (fs.Fs, error) {
	root := a.Name + ":" + p
	switch a.Provider {
	case "local":
		root = path.Join(a.Root, p)
	case "google":
		root = a.Name + ",export_formats='docx,xlsx,pptx,svg':" + p
	}
	return fs.NewFs(ctx, root)
}

// movers runs the moves into this drive.
type movers struct {
	mu   sync.Mutex
	ctx  context.Context
	jobs map[string]*move
	wg   sync.WaitGroup // of the moves at work
}

// move is a job at work.
type move struct {
	d        *Drive
	cancel   context.CancelFunc // nil while it is not running
	ended    chan struct{}
	provider string // of the target
	src, dst fs.Fs
	up       uploader
	db       *bolt.DB

	mu      sync.Mutex
	Job     // guarded by mu
	live    map[*tracked]bool
	total   int64 // bytes sent by this run, for the speed
	samples []sample
	note    string // why it waits
	folders map[string]*folder
}

type sample struct {
	at time.Time
	n  int64
}

type folder struct {
	mu    sync.Mutex
	ready bool
	id    string
	names map[string]fs.DirEntry
}

// done is what the journal keeps about a finished file.
type done struct {
	Stamp   string `json:"s"`
	Size    int64  `json:"n"`
	Checked bool   `json:"c"`
}

// part is a file that is partly online.
type part struct {
	Stamp string `json:"s"`
	Addr  string `json:"a"`
	At    int64  `json:"n"`
	Sums  []byte `json:"h"`
	Old   bool   `json:"o"` // it replaces a file that was there before
}

var (
	bucketDone = []byte("done")
	bucketPart = []byte("part")
)

// stopped pauses the whole move, with the reason.
type stopped struct{ msg string }

func (s stopped) Error() string { return s.msg }

// final is an error that trying again doesn't solve.
type final struct{ msg string }

func (f final) Error() string { return f.msg }

func (d *Drive) startMoves(ctx context.Context) {
	d.moves.mu.Lock()
	d.moves.ctx, d.moves.jobs = ctx, map[string]*move{}
	d.moves.mu.Unlock()
	js, err := Jobs()
	if err != nil {
		fs.Errorf(nil, "cdx: moves: %v", err)
	}
	for _, j := range js {
		if accountOf(j.To) != d.Name {
			continue
		}
		m := &move{d: d, Job: j}
		d.moves.mu.Lock()
		d.moves.jobs[j.ID] = m
		if j.State != "paused" && j.State != "done" {
			d.launch(m)
		}
		d.moves.mu.Unlock()
	}
}

// launch needs moves.mu.
func (d *Drive) launch(m *move) {
	if d.Paused() || sourcePaused(m) {
		m.mu.Lock()
		m.State, m.Message = "moving", ""
		m.mu.Unlock()
		m.save()
		return // CheckPause starts it
	}
	ctx, cancel := context.WithCancel(d.moves.ctx)
	m.mu.Lock()
	m.cancel, m.ended = cancel, make(chan struct{})
	m.State, m.Message, m.note, m.Ended = "looking", "", "", time.Time{}
	m.Problems, m.Failed, m.Unchecked, m.Kept = []Problem{}, 0, 0, 0
	m.live, m.folders, m.samples = map[*tracked]bool{}, map[string]*folder{}, nil
	m.mu.Unlock()
	m.save()
	d.moves.wg.Go(func() { m.run(ctx) })
}

// AddMove starts a move. req is a Job with From, To and the two choices.
func (d *Drive) AddMove(req string) (*Job, error) {
	var j Job
	if err := json.Unmarshal([]byte(req), &j); err != nil {
		return nil, err
	}
	st, err := state.Load()
	if err != nil {
		return nil, err
	}
	if _, err := st.Get(accountOf(j.From)); err != nil {
		return nil, err
	}
	if accountOf(j.To) != d.Name || accountOf(j.From) == d.Name {
		return nil, errors.New("choose two different drives")
	}
	d.moves.mu.Lock()
	defer d.moves.mu.Unlock()
	if d.moves.ctx == nil {
		return nil, errors.New("the drive is still starting")
	}
	for _, m := range d.moves.jobs {
		if o := m.view(); o.From == j.From && o.To == j.To && !o.Finished() {
			return nil, fmt.Errorf("this move already exists as %s, see: cdx migrate status", o.ID)
		}
	}
	j.ID, j.Started = time.Now().Format("0102-150405"), time.Now()
	for n := 2; d.moves.jobs[j.ID] != nil; n++ {
		j.ID = fmt.Sprintf("%s-%d", time.Now().Format("0102-150405"), n)
	}
	m := &move{d: d, Job: j}
	d.moves.jobs[j.ID] = m
	d.launch(m)
	v := m.view()
	return &v, nil
}

func (d *Drive) findMove(id string) (*move, error) {
	m := d.moves.jobs[id]
	if m == nil {
		return nil, fmt.Errorf("no move called %q (see: cdx migrate status)", id)
	}
	return m, nil
}

// halt stops the work and waits until nothing is touched anymore.
func (m *move) halt() {
	m.mu.Lock()
	cancel, ended := m.cancel, m.ended
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		<-ended
	}
}

func (d *Drive) PauseMove(id string) error {
	d.moves.mu.Lock()
	defer d.moves.mu.Unlock()
	m, err := d.findMove(id)
	if err != nil {
		return err
	}
	m.halt()
	m.mu.Lock()
	if m.State != "done" {
		m.State, m.Message = "paused", ""
	}
	m.mu.Unlock()
	m.save()
	return nil
}

// ContinueMove also tries the files again that failed before.
func (d *Drive) ContinueMove(id string) error {
	d.moves.mu.Lock()
	defer d.moves.mu.Unlock()
	m, err := d.findMove(id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	busy := m.cancel != nil
	m.mu.Unlock()
	if !busy {
		d.launch(m)
	}
	return nil
}

// CancelMove ends a move for good, or clears a finished one from the list.
// Files that arrived stay.
func (d *Drive) CancelMove(id string) error {
	d.moves.mu.Lock()
	defer d.moves.mu.Unlock()
	m, err := d.findMove(id)
	if err != nil {
		return err
	}
	m.halt()
	m.dropParts()
	delete(d.moves.jobs, id)
	removeJob(id)
	return nil
}

func (d *Drive) Moves() []Job {
	out := []Job{}
	d.moves.mu.Lock()
	ms := make([]*move, 0, len(d.moves.jobs))
	for _, m := range d.moves.jobs {
		ms = append(ms, m)
	}
	d.moves.mu.Unlock()
	for _, m := range ms {
		j := m.view()
		if (d.Paused() || sourcePaused(m)) && j.State != "paused" && j.State != "done" {
			j.State, j.Message, j.Speed = "held", "", 0
		}
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b Job) int { return a.Started.Compare(b.Started) })
	return out
}

// view is the job as it is now, with the files that are on their way.
func (m *move) view() Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.Job
	j.Problems = slices.Clone(m.Problems)
	m.d.track.mu.Lock()
	for x := range m.live {
		j.BytesDone += x.Done
	}
	m.d.track.mu.Unlock()
	if j.State == "moving" {
		now := time.Now()
		if n := len(m.samples); n == 0 || now.Sub(m.samples[n-1].at) > 500*time.Millisecond {
			m.samples = append(m.samples, sample{now, m.total})
		}
		for len(m.samples) > 2 && now.Sub(m.samples[0].at) > 15*time.Second {
			m.samples = m.samples[1:]
		}
		if s := m.samples[0]; now.Sub(s.at) > time.Second {
			j.Speed = int64(float64(m.total-s.n) / now.Sub(s.at).Seconds())
		}
		if m.note != "" {
			j.State, j.Message, j.Speed = "waiting", m.note, 0
		}
	} else if j.State == "looking" && m.note != "" {
		j.State, j.Message = "waiting", m.note
	}
	return j
}

func (m *move) save() {
	j := m.view()
	j.Speed = 0
	b, err := json.MarshalIndent(j, "", "  ")
	if err == nil {
		err = os.MkdirAll(movesDir(), 0o700)
	}
	if err == nil {
		tmp := jobFile(j.ID) + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, jobFile(j.ID))
		}
	}
	if err != nil {
		fs.Errorf(nil, "cdx: saving move: %v", err)
	}
}

func (m *move) run(ctx context.Context) {
	stop := stayAwake()
	err := m.work(ctx)
	stop()
	for _, ds := range []string{m.To, m.From} {
		if m.Delete || ds == m.To {
			m.d.refreshOther(accountOf(ds), pathOf(ds))
		}
	}
	m.mu.Lock()
	var s stopped
	switch {
	case ctx.Err() != nil: // paused, or the drive stops and goes on later
	case errors.As(err, &s):
		m.State, m.Message = "paused", s.msg
	case err != nil:
		m.State, m.Message = "paused", err.Error()
	default:
		m.State, m.Ended = "done", time.Now()
	}
	j := m.Job
	m.cancel = nil
	close(m.ended)
	m.mu.Unlock()
	m.save()
	if ctx.Err() == nil && Notify != nil {
		what := path.Base("/" + pathOf(j.From))
		if what == "/" {
			what = "The whole drive"
		}
		switch {
		case j.State == "paused":
			Notify(what + " is paused: " + j.Message)
		case j.Failed > 0:
			Notify(fmt.Sprintf("%s: %d files arrived, %d did not", what, j.FilesDone, j.Failed))
		default:
			Notify(fmt.Sprintf("%s has arrived: %d files", what, j.FilesDone))
		}
	}
}

// Notify shows a message on the desktop. The program that runs drives sets it.
var Notify func(string)

// moving is one file to move.
type moving struct {
	o     fs.Object
	to    string // its path in the target drive
	stamp string
}

func objectID(o any) string {
	if i, ok := o.(fs.IDer); ok {
		return i.ID()
	}
	return ""
}

func (m *move) work(parent context.Context) (err error) {
	ctx, ci := fs.AddConfig(parent)
	ci.LowLevelRetries = 2 // waiting is done here, where it can be shown
	st, err := state.Load()
	if err != nil {
		return err
	}
	from, err := st.Get(accountOf(m.From))
	if err != nil {
		return err
	}
	to, err := st.Get(m.d.Name)
	if err != nil {
		return err
	}
	m.provider = to.Provider
	if m.db, err = bolt.Open(jobDB(m.ID), 0o600, &bolt.Options{Timeout: 5 * time.Second}); err != nil {
		return err
	}
	defer m.db.Close()
	err = m.db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(bucketDone)
		_, err2 := tx.CreateBucketIfNotExists(bucketPart)
		return errors.Join(err, err2)
	})
	if err != nil {
		return err
	}
	single := false
	err = m.try(ctx, func() (err error) {
		if m.src, err = Place(ctx, from, pathOf(m.From)); errors.Is(err, fs.ErrorIsFile) {
			single, err = true, nil
		}
		return err
	})
	if err != nil {
		return err
	}
	if err = m.try(ctx, func() (err error) { m.dst, err = fs.NewFs(ctx, Remote(to)); return err }); err != nil {
		return err
	}
	if m.up = newUploader(m.dst, to.Provider, to.Root); m.up == nil {
		return errors.New("this version of cdx can't send files to the target drive")
	}

	files, dirs, err := m.look(ctx, single)
	if err != nil {
		return err
	}
	if err := m.room(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	m.State = "moving"
	m.mu.Unlock()
	m.save()

	saver, stopSaver := context.WithCancel(ctx)
	defer stopSaver()
	go func() {
		for saver.Err() == nil {
			select {
			case <-saver.Done():
			case <-time.After(10 * time.Second):
				m.save()
			}
		}
	}()

	// What fails is tried twice more at the end; much solves itself.
	for pass := 0; len(files) > 0 && pass < 3; pass++ {
		if pass > 0 {
			m.mu.Lock()
			m.Problems, m.Failed = []Problem{}, 0
			m.mu.Unlock()
		}
		again, clash, err := m.pass(ctx, files)
		if err != nil {
			return err
		}
		files = again
		if len(files) == 0 || pass == 2 {
			break
		}
		if !sleep(ctx, time.Duration(pass+1)*2*time.Second) {
			return ctx.Err()
		}
		files = append(files, clash...) // so that they are counted again
	}
	for _, p := range dirs { // empty folders
		if _, err := m.folder(ctx, p.to); err != nil {
			return err
		}
	}
	if m.Delete {
		m.dropFolders(ctx, dirs, single)
	}
	return ctx.Err()
}

type movingDir struct{ from, to string }

// look lists everything there is to move.
func (m *move) look(ctx context.Context, single bool) (files []moving, dirs []movingDir, err error) {
	base := pathOf(m.To)
	if single {
		name := path.Base(pathOf(m.From))
		var o fs.Object
		if err := m.try(ctx, func() (err error) { o, err = m.src.NewObject(ctx, name); return err }); err != nil {
			return nil, nil, err
		}
		files = []moving{{o: o, to: path.Join(base, name)}}
	} else {
		if p := pathOf(m.From); p != "" {
			base = path.Join(base, path.Base(p))
		}
		err := m.try(ctx, func() error {
			files, dirs = nil, []movingDir{{"", base}}
			if _, err := m.src.List(ctx, ""); err != nil {
				return err
			}
			return walk.ListR(ctx, m.src, "", true, -1, walk.ListAll, func(es fs.DirEntries) error {
				for _, e := range es {
					if o, ok := e.(fs.Object); ok {
						files = append(files, moving{o: o, to: path.Join(base, o.Remote())})
					} else {
						dirs = append(dirs, movingDir{e.Remote(), path.Join(base, e.Remote())})
					}
				}
				return nil
			})
		})
		if err != nil {
			return nil, nil, err
		}
	}
	slices.SortFunc(files, func(a, b moving) int {
		if c := strings.Compare(a.to, b.to); c != 0 {
			return c
		}
		return strings.Compare(objectID(a.o), objectID(b.o))
	})
	// Google Drive allows two files with one name, and OneDrive takes a.txt and
	// A.txt for the same. Neither may be lost.
	seen := map[string]bool{}
	for i := range files {
		f := &files[i]
		name, ext := f.to, path.Ext(f.to)
		for n := 2; seen[m.key(f.to)]; n++ {
			f.to = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), n, ext)
		}
		seen[m.key(f.to)] = true
		f.stamp = fmt.Sprintf("%d %d %s", f.o.Size(), f.o.ModTime(ctx).UnixNano(), objectID(f.o))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Files, m.FilesDone, m.Bytes, m.BytesDone = len(files), 0, 0, 0
	for _, f := range files {
		m.Bytes += max(0, f.o.Size())
	}
	// Originals that were deleted after they arrived still count.
	return files, dirs, m.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketDone).ForEach(func(k, v []byte) error {
			var x done
			if json.Unmarshal(v, &x) == nil && !seen[m.key(string(k))] {
				m.Files++
				m.FilesDone++
				m.Bytes += x.Size
				m.BytesDone += x.Size
			}
			return nil
		})
	})
}

// key makes names equal that the target takes for the same.
func (m *move) key(p string) string {
	if m.provider == "onedrive" {
		return strings.ToLower(p)
	}
	return p
}

// room checks that everything fits before the first file goes.
func (m *move) room(ctx context.Context) error {
	about := m.dst.Features().About
	if about == nil || m.provider == "local" {
		return nil
	}
	var u *fs.Usage
	if err := m.try(ctx, func() (err error) { u, err = about(ctx); return err }); err != nil {
		return err
	}
	need := m.Bytes - m.BytesDone
	_ = m.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketDone).ForEach(func(_, v []byte) error {
			var x done
			_ = json.Unmarshal(v, &x)
			need -= x.Size
			return nil
		})
	})
	if u.Free != nil && *u.Free < need {
		return stopped{fmt.Sprintf("%s of space is needed, but only %s is free in the target drive. Make room there, then continue", nice(need), nice(*u.Free))}
	}
	return nil
}

func nice(n int64) string { return fs.SizeSuffix(max(0, n)).ByteUnit() }

// pass moves the files, several at once. It returns those worth another try,
// and those that are not.
func (m *move) pass(parent context.Context, files []moving) (again, clash []moving, err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	work := make(chan moving)
	var wg sync.WaitGroup
	var mu sync.Mutex
	atOnce := 1
	if st, e := state.Load(); e == nil {
		atOnce = st.AtOnce()
	}
	for range atOnce {
		wg.Go(func() {
			for f := range work {
				leave, e := place(ctx)
				if e == nil {
					e = m.one(ctx, f)
					leave()
				}
				if e == nil || ctx.Err() != nil {
					continue
				}
				mu.Lock()
				var s stopped
				var fin final
				if errors.As(e, &s) {
					err = e
					cancel()
				} else {
					fs.Errorf(nil, "cdx: moving %s: %v", f.to, e)
					if errors.As(e, &fin) {
						clash = append(clash, f)
					} else {
						again = append(again, f)
					}
					m.mu.Lock()
					m.Failed++
					if len(m.Problems) < 100 {
						m.Problems = append(m.Problems, Problem{f.o.Remote(), e.Error()})
					}
					m.mu.Unlock()
				}
				mu.Unlock()
			}
		})
	}
feed:
	for _, f := range files {
		select {
		case work <- f:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	if err == nil {
		err = parent.Err()
	}
	return again, clash, err
}

// one brings one file over, unless it is there already, and then deletes the
// original if asked to.
func (m *move) one(ctx context.Context, f moving) error {
	d := m.journal(f)
	if d == nil {
		var err error
		if d, err = m.bring(ctx, f); err != nil {
			return err
		}
		d.Stamp, d.Size = f.stamp, max(0, f.o.Size())
		if err := m.put(bucketDone, f.to, d); err != nil {
			return err
		}
	}
	var err error
	if m.Delete {
		err = m.dropSource(ctx, f, d.Checked)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		return err
	}
	m.FilesDone++
	m.BytesDone += d.Size
	if !d.Checked {
		m.Unchecked++
	}
	return nil
}

func (m *move) journal(f moving) (d *done) {
	_ = m.db.View(func(tx *bolt.Tx) error {
		var x done
		if v := tx.Bucket(bucketDone).Get([]byte(f.to)); v != nil && json.Unmarshal(v, &x) == nil && x.Stamp == f.stamp {
			d = &x
		}
		return nil
	})
	return d
}

func (m *move) put(bucket []byte, k string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return m.db.Batch(func(tx *bolt.Tx) error {
		if v == nil {
			return tx.Bucket(bucket).Delete([]byte(k))
		}
		return tx.Bucket(bucket).Put([]byte(k), b)
	})
}

func (m *move) loadPart(f moving) (p part) {
	_ = m.db.View(func(tx *bolt.Tx) error {
		if v := tx.Bucket(bucketPart).Get([]byte(f.to)); v != nil && (json.Unmarshal(v, &p) != nil || p.Stamp != f.stamp) {
			p = part{}
		}
		return nil
	})
	p.Stamp = f.stamp
	return p
}

// folder makes a folder in the target and learns what it holds.
func (m *move) folder(ctx context.Context, p string) (*folder, error) {
	m.mu.Lock()
	x := m.folders[m.key(p)]
	if x == nil {
		x = &folder{}
		m.folders[m.key(p)] = x
	}
	m.mu.Unlock()
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.ready {
		return x, nil
	}
	fresh := false // made here, so it is empty and needs no look
	if base := pathOf(m.To); p != base && strings.HasPrefix(p, base) && p != "" {
		up, err := m.folder(ctx, parentOf(p))
		if err != nil {
			return nil, err
		}
		_, there := up.names[m.key(path.Base(p))]
		fresh = !there
	}
	err := m.try(ctx, func() (err error) {
		if dc, ok := m.dirs(); ok {
			x.id, err = dc.FindDir(ctx, p, true)
		} else {
			x.id, err = p, m.dst.Mkdir(ctx, p)
		}
		if err != nil || fresh {
			return err
		}
		es, err := m.dst.List(ctx, p)
		if err != nil {
			return err
		}
		x.names = map[string]fs.DirEntry{}
		for _, e := range es {
			x.names[m.key(path.Base(e.Remote()))] = e
		}
		return nil
	})
	x.ready = err == nil
	return x, err
}

func parentOf(p string) string {
	if p = path.Dir(p); p == "." || p == "/" {
		return ""
	}
	return p
}

// equal compares by checksum where both clouds have the same kind, otherwise
// by size and date.
func equal(ctx context.Context, a, b fs.Object) (same, checked bool) {
	if a.Size() != b.Size() {
		return false, true
	}
	if t := a.Fs().Hashes().Overlap(b.Fs().Hashes()).GetOne(); t != hash.None {
		x, err := a.Hash(ctx, t)
		y, err2 := b.Hash(ctx, t)
		if err == nil && err2 == nil && x != "" && y != "" {
			return x == y, true
		}
	}
	return a.ModTime(ctx).Sub(b.ModTime(ctx)).Abs() <= 2*time.Second, false
}

func (m *move) bring(ctx context.Context, f moving) (*done, error) {
	dir, err := m.folder(ctx, parentOf(f.to))
	if err != nil {
		return nil, err
	}
	leaf := path.Base(f.to)
	var old fs.Object
	e, there := dir.names[m.key(leaf)]
	if o, ok := e.(fs.Object); ok && o.Size() == 0 && f.o.Size() > 0 {
		// OneDrive shows an empty file while an upload is not finished. That is ours.
		if p := m.loadPart(f); p.Addr != "" && !p.Old {
			there = false
		}
	}
	if there {
		var ok bool
		if old, ok = e.(fs.Object); !ok {
			return nil, final{"a folder with this name is already there"}
		}
		same, checked := equal(ctx, f.o, old)
		if f.o.Size() < 0 { // an export is never the same twice
			same, checked = f.o.ModTime(ctx).Sub(old.ModTime(ctx)).Abs() <= 2*time.Second, false
		} else if same && !checked && m.Delete {
			// Before the original goes, be sure.
			if same, err = m.compare(ctx, f.o, old); err != nil {
				return nil, err
			}
			checked = true
		}
		if same {
			return &done{Checked: checked}, nil
		}
		if !m.Overwrite {
			return nil, final{"a different file with this name is already there"}
		}
	}
	x := m.d.track.start(f.to, "up", f.o.Size())
	x.t.mu.Lock()
	x.exact = true
	x.t.mu.Unlock()
	m.mu.Lock()
	m.live[x] = true
	m.mu.Unlock()
	d, err := m.send(ctx, f, x, dir, leaf, old)
	m.mu.Lock()
	delete(m.live, x)
	m.mu.Unlock()
	if ctx.Err() != nil {
		x.drop()
	} else {
		x.end(err)
	}
	return d, err
}

func (m *move) send(ctx context.Context, f moving, x *tracked, dir *folder, leaf string, old fs.Object) (d *done, err error) {
	for n := 0; ; n++ {
		if f.o.Size() < smallFile {
			d, err = m.whole(ctx, f, x, old)
		} else {
			d, err = m.blocks(ctx, f, x, dir, leaf, old)
		}
		if !errors.Is(err, errDamaged) || n == 2 {
			return d, err
		}
	}
}

var errDamaged = errors.New("the file did not arrive as it was sent")

// whole sends a small file from memory.
func (m *move) whole(ctx context.Context, f moving, x *tracked, old fs.Object) (*done, error) {
	var b []byte
	size := f.o.Size()
	err := m.try(ctx, func() error {
		in, err := f.o.Open(ctx)
		if err != nil {
			return err
		}
		defer in.Close()
		if size < 0 {
			b, err = io.ReadAll(io.LimitReader(in, docMax))
			return err
		}
		b, err = io.ReadAll(io.LimitReader(in, max(size, 0)+1))
		if err == nil && int64(len(b)) != size {
			err = io.ErrUnexpectedEOF
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	s := newSums()
	_, _ = s.Write(b)
	if err := m.readRight(ctx, f.o, s); err != nil {
		return nil, err
	}
	info := object.NewStaticObjectInfo(f.to, f.o.ModTime(ctx), int64(len(b)), true, nil, nil)
	var o fs.Object
	err = m.try(ctx, func() (err error) {
		x.set(0)
		in := counter{bytes.NewReader(b), func(n int64) { m.progress(x, n) }}
		if o = old; o != nil {
			return o.Update(ctx, in, info)
		}
		o, err = m.dst.Put(ctx, in, info)
		return err
	})
	if err != nil {
		return nil, err
	}
	d := &done{Checked: true}
	if o.Size() == 0 && len(b) == 0 {
		return d, nil
	}
	for _, t := range m.dst.Hashes().Array() {
		h, err := o.Hash(ctx, t)
		if err != nil || h == "" {
			continue
		}
		if want := s.of(t); want != "" {
			if h == want && o.Size() == int64(len(b)) {
				return d, nil
			}
			return m.damaged(old == nil, func() { _ = o.Remove(ctx) })
		}
	}
	d.Checked = false
	return d, nil
}

func (s *sums) of(t hash.Type) string {
	switch t.String() {
	case "md5":
		return s.MD5()
	case "quickxor":
		return s.QuickXorHex()
	}
	return ""
}

// readRight compares what was read with what the source says about it.
func (m *move) readRight(ctx context.Context, o fs.Object, s *sums) error {
	if o.Size() < 0 {
		return nil
	}
	for _, t := range o.Fs().Hashes().Array() {
		if h, err := o.Hash(ctx, t); err == nil && h != "" {
			if want := s.of(t); want != "" && want != h {
				return errors.New("the file changed while it was read")
			}
		}
	}
	return nil
}

// damaged removes a file that arrived wrong. Microsoft rewrites Office files
// in work and school drives as they arrive, so those differ without harm: they
// stay, and count as not checked.
func (m *move) damaged(mine bool, remove func()) (*done, error) {
	if kind, _ := peek[string](m.dst, "driveType"); kind == "business" || kind == "documentLibrary" {
		return &done{}, nil
	}
	if mine {
		remove()
	}
	return nil, errDamaged
}

// blocks sends a large file so that it can always be continued.
func (m *move) blocks(ctx context.Context, f moving, x *tracked, dir *folder, leaf string, old fs.Object) (*done, error) {
	size, p := f.o.Size(), m.loadPart(f)
	var r *sent
	var s *sums
	empty, _ := newSums().MarshalBinary()
	err := m.try(ctx, func() (err error) {
		s = newSums()
		at := int64(0)
		if p.Addr != "" {
			if at, r, err = m.up.position(ctx, p.Addr, size); errors.Is(err, errGone) || (err == nil && r == nil && at < p.At) {
				p.Addr, at = "", 0
			} else if err != nil {
				return err
			}
			if r != nil { // it was complete, only the answer got lost
				return m.catchUp(ctx, f.o, &p, s, size)
			}
		}
		if p.Addr == "" {
			p.At, p.Sums, p.Old = 0, empty, old != nil
			id := ""
			if old != nil {
				id = objectID(old)
			}
			if p.Addr, err = m.up.begin(ctx, dir.id, leaf, id, size, f.o.ModTime(ctx), fs.MimeType(ctx, f.o)); err != nil {
				return err
			}
			if err = m.put(bucketPart, f.to, p); err != nil {
				return err
			}
		}
		if err := s.UnmarshalBinary(p.Sums); err != nil {
			p.Addr = ""
			return err
		}
		x.set(at)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		in, err := openAt(ctx, f.o, p.At)
		if err != nil {
			return err
		}
		defer in.Close()
		// A cloud may have more than we knew. Those bytes are read again, only
		// for the checksum.
		if _, err := io.CopyN(s, in, at-p.At); err != nil {
			return unexpected(err)
		}
		// A connection that hangs is as bad as a broken one.
		dog := time.AfterFunc(stall, cancel)
		defer dog.Stop()
		for r == nil && at < size {
			n := min(blockSize, size-at)
			body := &reading{in: io.LimitReader(in, n), left: n, each: func(b []byte) {
				_, _ = s.Write(b)
				m.progress(x, int64(len(b)))
				dog.Reset(stall)
			}}
			r, err = m.up.send(ctx, p.Addr, body, at, n, size)
			if body.err != nil {
				return body.err // the source broke, whatever the target says
			}
			if err != nil {
				if errors.Is(err, errGone) {
					p.Addr = ""
				}
				if ctx.Err() != nil {
					err = errors.Join(io.ErrUnexpectedEOF, err)
				}
				return err
			}
			at += n
			p.At = at
			if p.Sums, err = s.MarshalBinary(); err != nil {
				return err
			}
			if r == nil {
				if err := m.put(bucketPart, f.to, p); err != nil {
					return err
				}
			}
			m.moved()
		}
		if r == nil {
			p.Addr = ""
			return errors.New("the cloud did not finish the file")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := m.put(bucketPart, f.to, nil); err != nil {
		return nil, err
	}
	if err := m.readRight(ctx, f.o, s); err != nil {
		m.removeSent(ctx, f, old)
		return nil, err
	}
	ok, checked := r.matches(s)
	if ok && !checked { // Microsoft computes the checksum a little later
		for i := 0; i < 5 && !checked && sleep(ctx, time.Duration(i)*time.Second); i++ {
			if o, err := m.dst.NewObject(ctx, f.to); err == nil {
				for _, t := range m.dst.Hashes().Array() {
					if h, err := o.Hash(ctx, t); err == nil && h != "" && s.of(t) != "" {
						ok, checked = h == s.of(t), true
					}
				}
			}
		}
	}
	if !ok {
		return m.damaged(old == nil, func() { m.removeSent(ctx, f, old) })
	}
	return &done{Checked: checked}, nil
}

func (m *move) removeSent(ctx context.Context, f moving, old fs.Object) {
	if old != nil {
		return // the cloud keeps the earlier version; trying again replaces it
	}
	if o, err := m.dst.NewObject(ctx, f.to); err == nil {
		_ = o.Remove(ctx)
	}
}

func openAt(ctx context.Context, o fs.Object, at int64) (io.ReadCloser, error) {
	if at == 0 {
		return o.Open(ctx)
	}
	return o.Open(ctx, &fs.RangeOption{Start: at, End: -1})
}

// catchUp hashes the rest of a file that is online already.
func (m *move) catchUp(ctx context.Context, o fs.Object, p *part, s *sums, size int64) error {
	if err := s.UnmarshalBinary(p.Sums); err != nil {
		return err
	}
	if s.n == size {
		return nil
	}
	in, err := openAt(ctx, o, s.n)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.CopyN(s, in, size-s.n)
	return unexpected(err)
}

// compare reads the original again and checks it against the copy.
func (m *move) compare(ctx context.Context, o, copy fs.Object) (same bool, err error) {
	var s *sums
	err = m.try(ctx, func() error {
		s = newSums()
		in, err := o.Open(ctx)
		if err != nil {
			return err
		}
		defer in.Close()
		n, err := io.Copy(s, in)
		if err == nil && n != o.Size() {
			err = io.ErrUnexpectedEOF
		}
		return err
	})
	if err != nil {
		return false, err
	}
	for _, t := range copy.Fs().Hashes().Array() {
		if h, err := copy.Hash(ctx, t); err == nil && h != "" && s.of(t) != "" {
			return h == s.of(t), nil
		}
	}
	return false, nil
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

type counter struct {
	in   io.Reader
	each func(int64)
}

func (c counter) Read(b []byte) (int, error) {
	n, err := c.in.Read(b)
	c.each(int64(n))
	return n, err
}

// reading is the body of one request. It remembers if the source failed.
type reading struct {
	in   io.Reader
	left int64
	each func([]byte)
	err  error
}

func (r *reading) Read(b []byte) (int, error) {
	n, err := r.in.Read(b)
	r.left -= int64(n)
	if n > 0 {
		r.each(b[:n])
	}
	if err == io.EOF && r.left > 0 {
		err = io.ErrUnexpectedEOF
	}
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func (m *move) progress(x *tracked, n int64) {
	x.t.mu.Lock()
	x.Done += n
	x.t.mu.Unlock()
	m.mu.Lock()
	m.total += n
	m.mu.Unlock()
}

// moved tells that the connection works.
func (m *move) moved() {
	m.mu.Lock()
	m.note = ""
	m.mu.Unlock()
}

// try repeats fn until it works. A missing connection is waited for as long as
// it takes; other trouble a limited number of times.
func (m *move) try(ctx context.Context, fn func() error) error {
	for n, bad := 0, 0; ; n++ {
		m.mu.Lock()
		before := m.total
		m.mu.Unlock()
		err := fn()
		if err == nil {
			m.moved()
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.mu.Lock()
		if m.total-before > blockSize {
			n, bad = 0, 0
		}
		m.mu.Unlock()
		wait := min(time.Second<<min(n, 5), 30*time.Second)
		note := ""
		kind, after := trouble(err)
		switch kind {
		case "no":
			return err
		case "stop":
			return err
		case "offline":
			note = "Waiting for the internet connection. It continues by itself."
		case "daily":
			wait, note = 20*time.Minute, "Google takes no more uploads today (at most 750 GB a day). It continues by itself."
		default:
			if bad++; bad > giveUp {
				return err
			}
			if n > 2 {
				note = "The cloud is busy. It continues by itself."
			}
		}
		fs.Infof(nil, "cdx: move waits %v: %v", wait, err)
		m.mu.Lock()
		m.note = note
		m.mu.Unlock()
		if !sleep(ctx, max(wait, after)) {
			return ctx.Err()
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// trouble sorts errors: offline, daily (Google's limit), busy, stop (the whole
// move) or no (this file).
func trouble(err error) (kind string, after time.Duration) {
	var s stopped
	var f final
	if errors.As(err, &s) {
		return "stop", 0
	}
	if errors.As(err, &f) || errors.Is(err, errDamaged) {
		return "no", 0
	}
	if errors.Is(err, errGone) || errors.Is(err, errMoved) {
		return "busy", 0
	}
	status, reason, msg := 0, "", ""
	var r *refused
	var g *googleapi.Error
	if errors.As(err, &r) {
		status, reason, msg, after = r.Status, r.Reason, r.Msg, r.After
	} else if errors.As(err, &g) {
		status, msg = g.Code, g.Message
		if len(g.Errors) > 0 {
			reason = g.Errors[0].Reason
		}
	}
	text := strings.ToLower(reason + " " + msg + " " + err.Error())
	has := func(ss ...string) bool {
		return slices.ContainsFunc(ss, func(s string) bool { return strings.Contains(text, s) })
	}
	switch {
	case has("invalid_grant", "couldn't fetch token", "empty token found"):
		if offline(err) {
			return "offline", 0
		}
		return "stop", 0
	case has("storagequotaexceeded", "quotalimitreached", "insufficientstorage", "insufficient storage") || status == 507:
		return "stop", 0
	case has("dailylimitexceeded", "uploadlimitexceeded", "user rate limit exceeded."):
		return "daily", 0
	case status == 429 || status == 408 || status >= 500 || has("ratelimitexceeded", "activitylimitreached", "toomanyrequests"):
		return "busy", after
	case status != 0:
		return "no", 0
	case offline(err):
		return "offline", 0
	case fserrors.IsRetryAfterError(err):
		return "busy", time.Until(fserrors.RetryAfterErrorTime(err))
	case fserrors.IsRetryError(err) || fserrors.ShouldRetry(err):
		return "busy", 0
	}
	return "no", 0
}

func offline(err error) bool {
	var u *url.Error
	var n net.Error
	return errors.As(err, &u) || errors.As(err, &n) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed)
}

// dropSource deletes an original that is safely over. It goes to the cloud's
// trash.
func (m *move) dropSource(ctx context.Context, f moving, checked bool) error {
	keep := func() error {
		m.mu.Lock()
		m.Kept++
		m.mu.Unlock()
		return nil
	}
	if !checked || f.o.Size() < 0 { // an Office copy does not replace a Google Doc
		return keep()
	}
	var now fs.Object
	err := m.try(ctx, func() (err error) { now, err = m.src.NewObject(ctx, f.o.Remote()); return err })
	if errors.Is(err, fs.ErrorObjectNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if objectID(now) != objectID(f.o) || now.Size() != f.o.Size() || !now.ModTime(ctx).Equal(f.o.ModTime(ctx)) {
		return keep()
	}
	return m.try(ctx, func() error {
		err := f.o.Remove(ctx)
		if gone(err) || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

// dropFolders deletes the folders that are empty now. The drive itself and
// folders with files in them stay.
func (m *move) dropFolders(ctx context.Context, dirs []movingDir, single bool) {
	if single {
		return
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].from > dirs[j].from })
	for _, d := range dirs {
		if d.from == "" && pathOf(m.From) == "" {
			continue
		}
		if es, err := m.src.List(ctx, d.from); err == nil && len(es) == 0 {
			_ = m.src.Rmdir(ctx, d.from)
		}
	}
}

// dropParts tells the cloud to forget half-sent files.
func (m *move) dropParts() {
	db, err := bolt.Open(jobDB(m.ID), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return
	}
	defer db.Close()
	if m.up == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPart)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var p part
			if json.Unmarshal(v, &p) == nil && p.Addr != "" {
				m.up.abandon(ctx, p.Addr)
			}
			return nil
		})
	})
}
