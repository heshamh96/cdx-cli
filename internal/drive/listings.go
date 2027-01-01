package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/dircache"
	bolt "go.etcd.io/bbolt"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// listings keeps the cloud's last answers about folders, so that a mounted drive
// shows its files, and opens those on this device, without the internet. The
// drive in Finder has an index of its own.
type listings struct {
	db    *bolt.DB
	again func(ctx context.Context, dir string) // lists a folder
	dirs  *dircache.DirCache
	save  chan answer

	mu    sync.Mutex
	stale map[string]bool // ids of folders with files that were just sent
	timer *time.Timer
	sent  map[string]bool   // the same, until their new list is here
	late  map[string]answer // came after the old answer was used
	show  func()            // makes the drive look at its folders again
	shown *time.Timer
	mute  bool // it did not answer in time, and nothing came since
}

type answer struct{ url, body string }

var answersKey = []byte("answers")

const largestAnswer = 32 << 20

func listingsFile(name string) string {
	return filepath.Join(state.Home(), "index", name+".lists.db")
}

// ForgetListings deletes what is kept about an account's folders.
func ForgetListings(name string) { _ = os.Remove(listingsFile(name)) }

func openListings(name string, f fs.Fs) (*listings, error) {
	dirs, ok := peek[*dircache.DirCache](f, "dirCache")
	if !ok {
		return nil, nil // the local test drive
	}
	p := listingsFile(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	open := func() (*bolt.DB, error) {
		db, err := bolt.Open(p, 0o600, &bolt.Options{Timeout: 5 * time.Second})
		if err != nil {
			return nil, err
		}
		return db, db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucketIfNotExists(answersKey); return err })
	}
	db, err := open()
	if err != nil { // only a copy of what is online
		_ = os.Remove(p)
		if db, err = open(); err != nil {
			return nil, err
		}
	}
	l := &listings{db: db, dirs: dirs, save: make(chan answer, 256), stale: map[string]bool{}, sent: map[string]bool{}, late: map[string]answer{},
		again: func(ctx context.Context, dir string) { _, _ = f.List(ctx, dir) }}
	go l.write()
	return l, nil
}

// write saves many answers at a time, as each time waits for the disk.
func (l *listings) write() {
	for a := range l.save {
		as := []answer{a}
		for len(l.save) > 0 {
			as = append(as, <-l.save)
		}
		err := l.db.Update(func(tx *bolt.Tx) error {
			for _, a := range as {
				if err := tx.Bucket(answersKey).Put([]byte(a.url), []byte(a.body)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			fs.Errorf(nil, "cdx: %v", err)
		}
	}
}

// worthKeeping recognizes questions about files and folders. Those about what
// changed must not get an old answer.
func worthKeeping(r *http.Request) bool {
	p := r.URL.Path
	return r.Method == http.MethodGet && !isDownload(r) && !strings.Contains(p, "/changes") && !strings.Contains(p, "/delta") && !strings.HasSuffix(p, "/delta()")
}

// keep saves an answer. The one who asked reads it as usual.
func (l *listings) keep(r *http.Request, res *http.Response) {
	sent := r.Method != http.MethodGet
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated || !strings.Contains(res.Header.Get("Content-Type"), "json") || !sent && !worthKeeping(r) {
		return
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, largestAnswer))
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(b), again{err}, res.Body), res.Body}
	if err != nil || len(b) == largestAnswer {
		return
	}
	if sent {
		l.changed(b)
		return
	}
	l.mu.Lock()
	for id := range l.sent {
		if about(r, id) {
			delete(l.sent, id)
		}
	}
	l.mu.Unlock()
	select {
	case l.save <- answer{r.URL.String(), string(b)}:
	default: // busy; the next look at this folder saves it
	}
}

// again repeats the error that ended a read.
type again struct{ err error }

func (a again) Read([]byte) (int, error) {
	if a.err != nil {
		return 0, a.err
	}
	return 0, io.EOF
}

// changed lists the folder of a file that was sent. With an old answer, the file
// on this device would look outdated without the internet, and be dropped.
func (l *listings) changed(body []byte) {
	var f struct {
		Parents []string `json:"parents"` // Google
		Parent  struct {
			ID    string `json:"id"`
			Drive string `json:"driveId"`
		} `json:"parentReference"` // OneDrive
	}
	if json.Unmarshal(body, &f) != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if f.Parent.ID != "" { // rclone puts the drive before it
		f.Parents = append(f.Parents, f.Parent.Drive+"#"+f.Parent.ID)
	}
	for _, id := range f.Parents {
		l.stale[id], l.sent[id] = true, true
	}
	if len(l.stale) == 0 {
		return
	}
	if l.timer == nil {
		l.timer = time.AfterFunc(2*time.Second, l.relist)
	} else {
		l.timer.Reset(2 * time.Second) // files often come in a row
	}
}

func (l *listings) relist() {
	l.mu.Lock()
	ids := l.stale
	l.stale = map[string]bool{}
	l.mu.Unlock()
	for id := range ids {
		drive, item, _ := strings.Cut(id, "#")
		for _, try := range []string{id, strings.ToLower(drive) + "#" + item, strings.ToUpper(drive) + "#" + item, item} {
			if dir, ok := l.dirs.GetInv(try); ok {
				l.again(context.Background(), dir)
				break
			}
		}
	}
}

// patience is how long the cloud may take to answer before its last answer is
// used. The drive would hang otherwise when the cloud says nothing.
var patience = 4 * time.Second

// about tells whether a question is about the folder with this id.
func about(r *http.Request, id string) bool {
	_, item, ok := strings.Cut(id, "#")
	if !ok {
		item = id
	}
	u, err := url.PathUnescape(strings.ReplaceAll(r.URL.String(), "+", " "))
	return err != nil || strings.Contains(strings.ToLower(u), strings.ToLower(item))
}

// ask asks the cloud, or gives its last answer when it takes too long. The new
// answer is shown when it comes.
func (l *listings) ask(r *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	if !worthKeeping(r) {
		return send(r)
	}
	at := r.URL.String()
	l.mu.Lock()
	a, ok := l.late[at]
	delete(l.late, at)
	fresh := true // a file was just sent there: the last answer lacks it
	for id := range l.sent {
		fresh = fresh && !about(r, id)
	}
	wait := patience
	if l.mute { // don't wait as long for every folder
		wait /= 8
	}
	l.mu.Unlock()
	if ok {
		return said(r, []byte(a.body)), nil
	}
	old := l.recall(r)
	if old == nil || !fresh {
		return send(r)
	}
	type reply struct {
		res *http.Response
		err error
	}
	got := make(chan reply, 1)
	ctx, stop := context.WithCancel(context.WithoutCancel(r.Context()))
	go func() {
		res, err := send(r.WithContext(ctx))
		got <- reply{res, err}
	}()
	after := time.NewTimer(wait)
	defer after.Stop()
	select {
	case g := <-got:
		l.hush(g.err != nil && l.muted())
		if g.err != nil {
			stop()
			return g.res, g.err
		}
		g.res.Body = &andThen{g.res.Body, stop}
		return g.res, nil
	case <-r.Context().Done():
		stop()
		return nil, r.Context().Err()
	case <-after.C:
	}
	l.hush(true)
	go func() {
		defer stop()
		giveUp := time.AfterFunc(5*time.Minute, stop)
		defer giveUp.Stop()
		g := <-got
		if g.err != nil {
			return
		}
		defer g.res.Body.Close()
		l.hush(false)
		l.keep(r, g.res)
		b, err := io.ReadAll(io.LimitReader(g.res.Body, largestAnswer))
		if err != nil || g.res.StatusCode != http.StatusOK || len(b) == largestAnswer {
			return
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.late[at] = answer{at, string(b)}
		if l.show == nil {
			return
		}
		if l.shown == nil {
			l.shown = time.AfterFunc(time.Second, l.show)
		} else {
			l.shown.Reset(time.Second) // many can come at once
		}
	}()
	return old, nil
}

func (l *listings) muted() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.mute
}

func (l *listings) hush(on bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mute = on
}

type andThen struct {
	io.ReadCloser
	then func()
}

func (c *andThen) Close() error {
	defer c.then()
	return c.ReadCloser.Close()
}

// recall gives the last answer to a question.
func (l *listings) recall(r *http.Request) *http.Response {
	if !worthKeeping(r) {
		return nil
	}
	var b []byte
	_ = l.db.View(func(tx *bolt.Tx) error {
		b = bytes.Clone(tx.Bucket(answersKey).Get([]byte(r.URL.String())))
		return nil
	})
	if b == nil {
		return nil
	}
	return said(r, b)
}

func said(r *http.Request, b []byte) *http.Response {
	return &http.Response{
		Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, ContentLength: int64(len(b)),
		Body: io.NopCloser(bytes.NewReader(b)), Request: r,
	}
}
