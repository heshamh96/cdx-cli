package drive

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
)

// peek reads an unexported field of a pinned library's struct, and tells
// whether it is there. TestWire fails if an update of rclone changes one.
func peek[T any](v any, name string) (out T, ok bool) {
	p, ok := inside[T](v, name)
	if ok {
		out = *p
	}
	return out, ok
}

func inside[T any](v any, name string) (*T, bool) {
	r := reflect.ValueOf(v)
	if r.Kind() != reflect.Pointer || r.Elem().Kind() != reflect.Struct {
		return nil, false
	}
	f := r.Elem().FieldByName(name)
	if !f.IsValid() || f.Type() != reflect.TypeFor[T]() {
		return nil, false
	}
	return (*T)(unsafe.Pointer(f.UnsafeAddr())), true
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

// receiving ends a download when a pause begins, and when its connection brings
// nothing any more.
type receiving struct {
	io.ReadCloser
	paused func() bool
	of     *streams
	hangUp context.CancelFunc
	since  time.Time // when it began to wait for data; zero when it doesn't
	over   bool      // hung up on
}

func (r *receiving) Read(b []byte) (int, error) {
	if r.paused() {
		return 0, fserrors.NoRetryError(errPaused)
	}
	r.of.waits(r, time.Now())
	n, err := r.ReadCloser.Read(b)
	if over := r.of.waits(r, time.Time{}); over && err != nil && err != io.EOF {
		err = io.ErrUnexpectedEOF // a broken connection, which rclone replaces
	}
	return n, err
}

func (r *receiving) Close() error {
	r.of.mu.Lock()
	delete(r.of.live, r)
	r.of.mu.Unlock()
	defer r.hangUp()
	return r.ReadCloser.Close()
}

// streams are the downloads' open connections.
type streams struct {
	mu   sync.Mutex
	live map[*receiving]bool
}

// silence is how long a connection may bring nothing. Then a new one goes on
// where it was. Without that, a download could hang for minutes.
const silence = 30 * time.Second

func (s *streams) add(r *receiving) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live = map[*receiving]bool{}
	}
	s.live[r] = true
}

func (s *streams) waits(r *receiving, since time.Time) (over bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.since = since
	return r.over
}

// drop hangs up on connections that have brought nothing for some time.
func (s *streams) drop(quiet time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for r := range s.live {
		if !r.since.IsZero() && time.Since(r.since) > quiet {
			r.over = true
			delete(s.live, r)
			r.hangUp()
		}
	}
}

// letGoOfSilent makes what the user just stopped end at once, even if its
// connection hangs. Another file's connection that hangs is replaced earlier.
func (d *Drive) letGoOfSilent() {
	go func() {
		for _, after := range []time.Duration{300 * time.Millisecond, time.Second, 2 * time.Second} {
			time.Sleep(after)
			d.streams.drop(time.Second)
		}
	}()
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
		ask := t.send
		if l := t.d.lists; l != nil {
			ask = func(r *http.Request) (*http.Response, error) { return l.ask(r, t.send) }
		}
		res, err := ask(req)
		if err == nil {
			if gone != nil && res.StatusCode/100 == 2 {
				gone()
			}
			if isFeed(req) {
				t.d.heard(req, res)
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
		if req.Method != http.MethodGet {
			return base.RoundTrip(req)
		}
		ctx, hangUp := context.WithCancel(req.Context())
		res, err := base.RoundTrip(req.WithContext(ctx))
		if err != nil {
			hangUp()
			return res, err
		}
		r := &receiving{ReadCloser: res.Body, paused: t.paused, of: &t.d.streams, hangUp: hangUp}
		// OneDrive sends files from another address, known only by the answer.
		if strings.Contains(res.Header.Get("Content-Type"), "json") {
			r.paused = func() bool { return false }
		}
		t.d.streams.add(r)
		res.Body = r
		return res, nil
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
