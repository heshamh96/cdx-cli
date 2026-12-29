package drive

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
)

// peek reads an unexported field of a pinned library's struct, and tells
// whether it is there. TestWire fails if an update of rclone changes one.
func peek[T any](v any, name string) (out T, ok bool) {
	r := reflect.ValueOf(v)
	if r.Kind() != reflect.Pointer || r.Elem().Kind() != reflect.Struct {
		return out, false
	}
	f := r.Elem().FieldByName(name)
	if !f.IsValid() || f.Type() != reflect.TypeFor[T]() {
		return out, false
	}
	return *(*T)(unsafe.Pointer(f.UnsafeAddr())), true
}

// clients are the connections a cloud's uploads go through.
func clients(f fs.Fs) (out []*http.Client) {
	if c, ok := peek[*http.Client](f, "client"); ok { // Google Drive
		out = append(out, c)
	}
	for _, n := range []string{"srv", "unAuth"} { // OneDrive
		if r, ok := peek[*rest.Client](f, n); ok {
			if c, ok := peek[*http.Client](r, "c"); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// meter counts what an upload really sends. rclone reads a block of 8 or 10 MB
// into memory before sending it, and calls that progress.
type meter struct {
	mu   sync.Mutex
	live []*upload // in the order they began
}

type upload struct {
	url        string
	size, sent int64
}

// watch counts the uploads of f. Without it, progress is as rclone reports it.
// It also refuses to download files while paused, whoever reads them, and knows
// when the internet is gone.
func (d *Drive) watch(f fs.Fs) bool {
	cs := clients(f)
	for _, c := range cs {
		c.Transport = metered{c.Transport, &d.meter, d.Paused, d}
	}
	return len(cs) > 0
}

type metered struct {
	http.RoundTripper
	m      *meter
	paused func() bool
	d      *Drive
}

// isDownload recognizes requests for a file's contents.
func isDownload(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	p := r.URL.Path
	// OneDrive addresses folders by name, which may be anything.
	google := strings.HasSuffix(r.URL.Host, "googleapis.com") || strings.HasSuffix(r.URL.Host, "google.com")
	return google && (r.URL.Query().Get("alt") == "media" || strings.Contains(p, "/export")) ||
		strings.HasSuffix(p, "/content") || strings.HasSuffix(p, "/contentStream") // OneDrive
}

// receiving ends a download when a pause begins.
type receiving struct {
	io.ReadCloser
	paused func() bool
}

func (r receiving) Read(b []byte) (int, error) {
	if r.paused() {
		return 0, fserrors.NoRetryError(errPaused)
	}
	return r.ReadCloser.Read(b)
}

// block reads "bytes 0-99/1000", the part of a file that a request carries.
func block(h string) (from, size int64, ok bool) {
	span, total, _ := strings.Cut(strings.TrimPrefix(h, "bytes "), "/")
	first, _, _ := strings.Cut(span, "-")
	from, err := strconv.ParseInt(first, 10, 64)
	size, err2 := strconv.ParseInt(total, 10, 64)
	return from, size, err == nil && err2 == nil
}

func (t metered) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.d.link.offline() {
		gone := t.d.deleting(req, t.send)
		res, err := t.send(req)
		if err == nil {
			if gone != nil && res.StatusCode/100 == 2 {
				gone()
			}
			if l := t.d.lists; l != nil {
				l.keep(req, res)
			}
			return res, nil
		}
		if req.Context().Err() != nil || errors.Is(err, errPaused) || !t.d.link.lost(req.Context()) {
			return res, err
		}
	} else if req.Body != nil {
		_ = req.Body.Close()
	}
	if l := t.d.lists; l != nil {
		if res := l.recall(req); res != nil {
			return res, nil
		}
	}
	return nil, fserrors.NoRetryError(errOffline)
}

func (t metered) send(req *http.Request) (*http.Response, error) {
	from, size, ok := block(req.Header.Get("Content-Range"))
	base := t.RoundTripper
	if base == nil {
		base = http.DefaultTransport
	}
	if isDownload(req) && t.paused() {
		return nil, fserrors.NoRetryError(errPaused)
	}
	if !ok || req.Body == nil {
		res, err := base.RoundTrip(req)
		// OneDrive sends files from another address, known only by the answer.
		if err == nil && req.Method == http.MethodGet && !strings.Contains(res.Header.Get("Content-Type"), "json") {
			res.Body = receiving{res.Body, t.paused}
		}
		return res, err
	}
	u := t.m.open(req.URL.String(), size)
	r := *req
	r.Body = &sending{req.Body, t.m, u, from}
	res, err := base.RoundTrip(&r)
	if err == nil && (res.StatusCode == http.StatusOK || res.StatusCode == http.StatusCreated) {
		t.m.close(u)
	}
	return res, err
}

func (m *meter) open(url string, size int64) *upload {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.live {
		if u.url == url {
			return u
		}
	}
	u := &upload{url: url, size: size}
	if len(m.live) >= 64 { // given up long ago
		m.live = m.live[1:]
	}
	m.live = append(m.live, u)
	return u
}

func (m *meter) close(u *upload) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, x := range m.live {
		if x == u {
			m.live = append(m.live[:i], m.live[i+1:]...)
			return
		}
	}
}

type sending struct {
	io.ReadCloser
	m  *meter
	u  *upload
	at int64
}

func (s *sending) Read(b []byte) (int, error) {
	n, err := s.ReadCloser.Read(b)
	s.at += int64(n)
	s.m.mu.Lock()
	s.u.sent = max(s.u.sent, s.at) // a block that is sent again is no step back
	s.m.mu.Unlock()
	return n, err
}

// correct replaces what was read by what was sent. The requests don't name
// their file, so its size connects the two.
func (m *meter) correct(ts []Transfer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	used := map[*upload]bool{}
next:
	for i := range ts {
		t := &ts[i]
		if t.Direction != "up" || t.Size <= 0 {
			continue
		}
		for _, u := range m.live {
			if u.size == t.Size && !used[u] {
				used[u] = true
				t.Done = min(t.Done, u.sent)
				continue next
			}
		}
		if t.Done < t.Size {
			t.Done = 0 // the first block is still being read
		}
	}
}
