package drive

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/drive"
	_ "github.com/rclone/rclone/backend/onedrive"
	"github.com/rclone/rclone/backend/onedrive/quickxorhash"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/rest"
	"google.golang.org/api/googleapi"
)

func TestSums(t *testing.T) {
	b := make([]byte, 1<<20+37)
	rand.New(rand.NewSource(1)).Read(b)
	for _, n := range []int{0, 1, 159, 160, 161, 5000, len(b)} {
		s := newSums()
		for at := 0; at < n; { // in uneven pieces, saved and loaded in between
			k := min(n-at, 1+rand.Intn(4000))
			_, _ = s.Write(b[at : at+k])
			at += k
			saved, err := s.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			s = newSums()
			if err := s.UnmarshalBinary(saved); err != nil {
				t.Fatal(err)
			}
		}
		m, q := md5.Sum(b[:n]), quickxorhash.Sum(b[:n])
		if s.MD5() != hex.EncodeToString(m[:]) || s.QuickXorHex() != hex.EncodeToString(q[:]) {
			t.Fatalf("wrong checksum of %d bytes", n)
		}
	}
}

// fakeCloud answers like the upload sides of Google and Microsoft.
type fakeCloud struct {
	mu      sync.Mutex
	data    []byte
	size    int
	breakAt int // cuts the connection once, here
	google  bool
	auth    []string
}

func (c *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	reply := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	if r.Method == "POST" {
		if c.google {
			w.Header().Set("Location", "http://"+r.Host+"/session")
			return
		}
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"fail"`) || r.URL.EscapedPath() != "/D/items/F:/a%20b.bin:/createUploadSession" {
			reply(400, map[string]any{"error": map[string]string{"code": "bad", "message": r.URL.EscapedPath()}})
			return
		}
		reply(200, map[string]string{"uploadUrl": "http://" + r.Host + "/session"})
		return
	}
	c.auth = append(c.auth, r.Header.Get("Authorization"))
	if span := r.Header.Get("Content-Range"); r.Method == "PUT" && !strings.Contains(span, "*") {
		var from, to, size int
		_, _ = fmt.Sscanf(span, "bytes %d-%d/%d", &from, &to, &size)
		if from != len(c.data) {
			reply(416, map[string]any{})
			return
		}
		b := make([]byte, 1<<16)
		for {
			n, err := r.Body.Read(b)
			c.data = append(c.data, b[:n]...)
			if c.breakAt > 0 && len(c.data) >= c.breakAt {
				c.data, c.breakAt = c.data[:c.breakAt], 0
				panic(http.ErrAbortHandler)
			}
			if err != nil {
				break
			}
		}
	}
	if len(c.data) == c.size {
		s := newSums()
		_, _ = s.Write(c.data)
		if c.google {
			reply(200, map[string]string{"id": "x", "size": fmt.Sprint(c.size), "md5Checksum": s.MD5()})
		} else {
			reply(201, map[string]any{"id": "x", "size": c.size, "file": map[string]any{"hashes": map[string]string{"quickXorHash": s.QuickXor()}}})
		}
		return
	}
	if c.google {
		if len(c.data) > 0 {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(c.data)-1))
		}
		w.WriteHeader(308)
		return
	}
	code := 202
	if r.Method == "GET" {
		code = 200
	}
	reply(code, map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(c.data))}})
}

// A break in the middle of a block must cost only what the cloud did not get.
func TestUploadContinues(t *testing.T) {
	data := make([]byte, 3<<20)
	rand.New(rand.NewSource(2)).Read(data)
	for _, google := range []bool{true, false} {
		c := &fakeCloud{size: len(data), breakAt: 1500000, google: google}
		srv := httptest.NewServer(c)
		var up uploader = &googleUpload{srv.Client(), func(s string) string { return s }, srv.URL}
		if !google {
			up = &oneDriveUpload{rest.NewClient(srv.Client()), srv.Client(), func(s string) string { return s }, srv.URL, "D"}
		}
		ctx, size := context.Background(), int64(len(data))
		addr, err := up.begin(ctx, "D#F", "a b.bin", "", size, time.Now(), "")
		if err != nil {
			t.Fatal(google, err)
		}
		if _, err := up.send(ctx, addr, bytes.NewReader(data[:1<<20]), 0, 1<<20, size); err != nil {
			t.Fatal(google, err)
		}
		if _, err := up.send(ctx, addr, bytes.NewReader(data[1<<20:]), 1<<20, size-1<<20, size); err == nil {
			t.Fatal("the break was not noticed")
		} else if kind, _ := trouble(err); kind != "offline" {
			t.Fatalf("a broken connection is %q: %v", kind, err)
		}
		at, r, err := up.position(ctx, addr, size)
		if err != nil || r != nil || at != 1500000 {
			t.Fatal(google, at, r, err)
		}
		r, err = up.send(ctx, addr, bytes.NewReader(data[at:]), at, size-at, size)
		if err != nil || r == nil {
			t.Fatal(google, r, err)
		}
		s := newSums()
		_, _ = s.Write(data)
		if ok, checked := r.matches(s); !ok || !checked || !bytes.Equal(c.data, data) {
			t.Fatal("the file is not whole", google)
		}
		_, _ = s.Write([]byte("x"))
		if ok, _ := r.matches(s); ok {
			t.Fatal("a wrong file passed")
		}
		srv.Close()
	}
}

func TestTrouble(t *testing.T) {
	for want, errs := range map[string][]error{
		"offline": {&url.Error{Op: "Put", Err: errors.New("no such host")}, io.ErrUnexpectedEOF},
		"daily":   {&refused{Status: 403, Reason: "userRateLimitExceeded", Msg: "User rate limit exceeded."}},
		"busy":    {&refused{Status: 503}, &refused{Status: 429}, &googleapi.Error{Code: 500}, errMoved, &refused{Status: 403, Reason: "rateLimitExceeded", Msg: "Rate Limit Exceeded"}},
		"stop":    {&refused{Status: 403, Reason: "storageQuotaExceeded"}, &refused{Status: 507}, errors.New("couldn't fetch token: invalid_grant")},
		"no":      {&refused{Status: 400}, final{"x"}, errDamaged, fs.ErrorObjectNotFound},
	} {
		for _, e := range errs {
			if got, _ := trouble(e); got != want {
				t.Errorf("%v is %q, want %q", e, got, want)
			}
		}
	}
}

// An update of rclone that renames a field must not pass unseen.
func TestWire(t *testing.T) {
	for _, c := range []struct {
		kind string
		m    configmap.Simple
		n    int
	}{
		{"drive", configmap.Simple{"token": `{"access_token":"x","expiry":"2099-01-01T00:00:00Z"}`, "root_folder_id": "r", "client_id": "c", "client_secret": "s"}, 1},
		{"onedrive", configmap.Simple{"token": `{"access_token":"x","expiry":"2099-01-01T00:00:00Z"}`, "drive_id": "d", "drive_type": "personal", "root_folder_id": "r"}, 2},
	} {
		ri, err := fs.Find(c.kind)
		if err != nil {
			t.Fatal(err)
		}
		f, err := ri.NewFs(context.Background(), "test", "", fs.ConfigMap(ri.Prefix, ri.Options, "test", c.m))
		if f == nil {
			t.Fatal(c.kind, err)
		}
		if n := len(clients(f)); n != c.n {
			t.Errorf("%s: %d connections, want %d", c.kind, n, c.n)
		}
		if _, ok := peek[*dircache.DirCache](f, "dirCache"); !ok {
			t.Errorf("%s: no folder ids", c.kind)
		}
		if newUploader(f, map[string]string{"drive": "google", "onedrive": "onedrive"}[c.kind], "") == nil {
			t.Errorf("%s: no uploader", c.kind)
		}
		if _, ok := peek[string](f, "driveType"); c.kind == "onedrive" && !ok {
			t.Error("no drive type")
		}
	}
}

// slow lets a request body through in pieces, like a real network.
type slow struct {
	seen chan struct{}
	gate chan struct{}
}

func (s slow) RoundTrip(r *http.Request) (*http.Response, error) {
	b := make([]byte, 1000)
	for {
		_, err := io.ReadFull(r.Body, b)
		if err != nil {
			break
		}
		s.seen <- struct{}{}
		<-s.gate
	}
	return &http.Response{StatusCode: 308, Body: http.NoBody, Header: http.Header{}}, nil
}

func TestMeter(t *testing.T) {
	var m meter
	s := slow{make(chan struct{}), make(chan struct{})}
	c := &http.Client{Transport: metered{s, &m, func() bool { return false }, &Drive{}}}
	at := func() int64 { // rclone says that all 8000 are done
		ts := []Transfer{{Direction: "up", Size: 9000, Done: 8000}, {Direction: "down", Size: 9000, Done: 5}}
		m.correct(ts)
		if ts[1].Done != 5 {
			t.Fatal("changed a download")
		}
		return ts[0].Done
	}
	if at() != 0 {
		t.Fatal("nothing was sent yet")
	}
	req, _ := http.NewRequest("PUT", "http://cloud/session", bytes.NewReader(make([]byte, 8000)))
	req.Header.Set("Content-Range", "bytes 0-7999/9000")
	done := make(chan struct{})
	go func() { _, _ = c.Do(req); close(done) }()
	for i := int64(1); i <= 8; i++ {
		<-s.seen
		if got := at(); got != i*1000 {
			t.Fatalf("shows %d after %d", got, i*1000)
		}
		s.gate <- struct{}{}
	}
	<-done
}

// A pause saves the job at the same moment as the work that ends. Two writes on
// top of each other once made a move disappear.
func TestJobSurvivesSavingTwice(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	m := &move{d: &Drive{}, Job: Job{ID: "j", From: "a:", To: "b:", State: "moving", Problems: []Problem{}}}
	m.save()
	stop, wg := make(chan struct{}), sync.WaitGroup{}
	for i := range 6 {
		wg.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				m.mu.Lock()
				m.State, m.Message = "paused", strings.Repeat("x", (n*7+i*31)%200)
				m.mu.Unlock()
				m.save()
			}
		})
	}
	for range 400 {
		if js, err := Jobs(); err != nil || len(js) != 1 {
			t.Errorf("the move is gone: %v %v", js, err)
			break
		}
	}
	close(stop)
	wg.Wait()
}
