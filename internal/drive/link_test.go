package drive

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/dircache"
	bolt "go.etcd.io/bbolt"
)

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(what)
}

// cable is a cloud whose network can be unplugged.
type cable struct {
	out   atomic.Bool
	asked atomic.Int32
	http.Transport
}

func plug(t *testing.T, answer http.HandlerFunc) (*cable, *Drive, *http.Client) {
	srv := httptest.NewServer(answer)
	t.Cleanup(srv.Close)
	c := &cable{}
	c.DisableKeepAlives = true
	c.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		c.asked.Add(1)
		if c.out.Load() {
			return nil, &net.OpError{Op: "dial", Err: errors.New("network is unreachable")}
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	d := &Drive{link: newLink("google"), kick: make(chan struct{}, 1)}
	d.link.probe = func(context.Context) bool { return !c.out.Load() }
	return c, d, &http.Client{Transport: metered{c, &d.meter, d.Paused, d}}
}

func TestOffline(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	text := atomic.Value{}
	text.Store("old")
	c, d, web := plug(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, text.Load().(string))
	})
	db, err := bolt.Open(t.TempDir()+"/l.db", 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucket(answersKey); return err }); err != nil {
		t.Fatal(err)
	}
	d.lists = &listings{db: db, save: make(chan answer, 9), stale: map[string]bool{}, sent: map[string]bool{}}
	go d.lists.write()
	get := func(p string) (string, error) {
		res, err := web.Get("http://www.googleapis.com" + p)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		return string(b), err
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var gone, back atomic.Int32
	go d.link.follow(ctx, func() { gone.Add(1) }, func() { back.Add(1) })

	for _, p := range []string{"/files?q=a", "/changes?x=1"} {
		if s, err := get(p); s != "old" || err != nil {
			t.Fatal(s, err)
		}
	}
	within(t, "answer not saved", func() bool {
		return d.lists.recall(httptest.NewRequest("GET", "http://www.googleapis.com/files?q=a", nil)) != nil
	})
	c.out.Store(true)
	if s, err := get("/files?q=a"); s != "old" || err != nil {
		t.Fatal("a known folder is not shown without the internet:", s, err)
	}
	if !d.Offline() {
		t.Fatal("not noticed")
	}
	n := c.asked.Load()
	for _, p := range []string{"/files?q=b", "/changes?x=1", "/files/1?alt=media"} {
		if _, err := get(p); !errors.Is(err, errOffline) || fserrors.ShouldRetry(err) || !halted(err) {
			t.Fatal(p, err)
		}
	}
	if _, err := web.Post("http://www.googleapis.com/files", "text/plain", strings.NewReader("x")); !errors.Is(err, errOffline) {
		t.Fatal(err)
	}
	if c.asked.Load() != n {
		t.Fatal("asks the cloud although the internet is gone")
	}
	text.Store("new")
	c.out.Store(false)
	within(t, "the internet's return was not noticed", func() bool { return back.Load() == 1 })
	if s, err := get("/files?q=a"); s != "new" || err != nil || d.Offline() || gone.Load() != 1 {
		t.Fatal(s, err, gone.Load())
	}
}

// One question that fails is no missing internet.
func TestOneFailure(t *testing.T) {
	c, d, web := plug(t, func(http.ResponseWriter, *http.Request) {})
	c.out.Store(true)
	d.link.probe = func(context.Context) bool { return true }
	if _, err := web.Get("http://www.googleapis.com/files"); err == nil || errors.Is(err, errOffline) || d.Offline() {
		t.Fatal(err)
	}
}

// The folder of a file that was sent is listed again, or its old answer would
// make the file on this device look outdated.
func TestSentFileListed(t *testing.T) {
	dirs := dircache.New("", "root", nil)
	dirs.Put("work", "f1")
	dirs.Put("home", "ABC#DEF!7")
	listed := make(chan string, 9)
	l := &listings{dirs: dirs, stale: map[string]bool{}, sent: map[string]bool{}, again: func(_ context.Context, dir string) { listed <- dir }}
	l.changed([]byte(`{"id":"x","parents":["f1"]}`))
	l.changed([]byte(`{"id":"y","parentReference":{"driveId":"abc","id":"DEF!7"}}`))
	l.changed([]byte(`{"id":"z","parents":["unknown"]}`))
	got := map[string]bool{}
	for range 2 {
		select {
		case dir := <-listed:
			got[dir] = true
		case <-time.After(5 * time.Second):
			t.Fatal("not listed, only", got)
		}
	}
	if !got["work"] || !got["home"] || len(listed) > 0 {
		t.Fatal(got)
	}
}

func TestWaitToNotify(t *testing.T) {
	_, d, _ := plug(t, func(http.ResponseWriter, *http.Request) {})
	f, err := fs.NewFs(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.fs = f
	got := make(chan time.Duration, 9)
	f.Features().ChangeNotify = func(_ context.Context, _ func(string, fs.EntryType), every <-chan time.Duration) {
		go func() {
			for t := range every {
				got <- t
			}
			close(got)
		}()
	}
	d.waitToNotify()
	d.link.probe = func(context.Context) bool { return false }
	d.link.lost(context.Background())
	every := make(chan time.Duration)
	f.Features().ChangeNotify(context.Background(), nil, every)
	every <- 1 // a mount waits for this
	every <- 2
	time.Sleep(50 * time.Millisecond)
	if len(got) != 0 {
		t.Fatal("asks without the internet")
	}
	close(d.link.back)
	if v := <-got; v != 2 {
		t.Fatal(v)
	}
	every <- 3
	if v := <-got; v != 3 {
		t.Fatal(v)
	}
	close(every)
	if _, ok := <-got; ok {
		t.Fatal("goes on after its end")
	}
}
