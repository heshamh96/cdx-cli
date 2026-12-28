package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/rest"
)

// blockSize is what one request carries. Google wants multiples of 256 KiB and
// OneDrive of 320 KiB, at most 60 MiB.
const blockSize = 20 << 20

// uploader sends one file in blocks. The cloud remembers how much it has under
// an address that stays valid for days, so the file can be continued after an
// interruption or a restart. rclone forgets that address when it fails.
type uploader interface {
	// begin returns the address. id is the file to replace, or "".
	begin(ctx context.Context, dir, leaf, id string, size int64, mod time.Time, mime string) (string, error)
	// send adds n bytes at from. The file is complete once it returns a sent.
	send(ctx context.Context, addr string, body io.Reader, from, n, size int64) (*sent, error)
	// position is how much the cloud has.
	position(ctx context.Context, addr string, size int64) (int64, *sent, error)
	abandon(ctx context.Context, addr string)
}

// sent is what the cloud says about a finished file.
type sent struct {
	id       string
	size     int64
	md5      string
	quickXor string
}

// matches tells whether the file arrived as it was sent, and if that could be
// checked at all.
func (r *sent) matches(s *sums) (ok, checked bool) {
	switch {
	case r.size != s.n:
		return false, true
	case r.md5 != "":
		return r.md5 == s.MD5(), true
	case r.quickXor != "":
		return r.quickXor == s.QuickXor(), true
	}
	return true, false
}

var errGone = errors.New("the cloud no longer knows this upload")

// refused is an answer that is not a success.
type refused struct {
	Status      int
	Reason, Msg string
	After       time.Duration
}

func (e *refused) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return fmt.Sprintf("the cloud answered %d %s", e.Status, http.StatusText(e.Status))
}

func refusal(res *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	var v struct {
		Error struct {
			Code    any
			Message string
			Errors  []struct{ Reason string }
		}
	}
	_ = json.Unmarshal(b, &v)
	e := &refused{Status: res.StatusCode, Msg: v.Error.Message}
	if s, ok := v.Error.Code.(string); ok {
		e.Reason = s
	}
	if len(v.Error.Errors) > 0 {
		e.Reason = v.Error.Errors[0].Reason
	}
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil {
		e.After = time.Duration(s) * time.Second
	}
	return e
}

func newUploader(f fs.Fs, provider, root string) uploader {
	enc := func(name string) string {
		if o := fs.FindFromFs(f); o != nil {
			if e, ok := o.Options.Get("encoding").Default.(encoder.MultiEncoder); ok {
				return e.FromStandardName(name)
			}
		}
		return name
	}
	switch provider {
	case "google":
		if c, ok := peek[*http.Client](f, "client"); ok {
			return &googleUpload{c, enc, "https://www.googleapis.com/upload/drive/v3/files"}
		}
	case "onedrive":
		srv, ok := peek[*rest.Client](f, "srv")
		plain, ok2 := peek[*rest.Client](f, "unAuth")
		if ok && ok2 {
			if c, ok := peek[*http.Client](plain, "c"); ok {
				id, _ := peek[string](f, "driveID")
				return &oneDriveUpload{srv, c, enc, "https://graph.microsoft.com/v1.0/drives", id}
			}
		}
	case "local":
		return &devUpload{root}
	}
	return nil
}

func (m *move) dirs() (*dircache.DirCache, bool) { return peek[*dircache.DirCache](m.dst, "dirCache") }

type googleUpload struct {
	c    *http.Client
	enc  func(string) string
	base string
}

const googleFields = "id,size,md5Checksum"

func (g *googleUpload) begin(ctx context.Context, dir, leaf, id string, size int64, mod time.Time, mime string) (string, error) {
	meta := map[string]any{"modifiedTime": mod.UTC().Format("2006-01-02T15:04:05.000Z")}
	method, u := "POST", g.base
	if id != "" {
		method, u = "PATCH", u+"/"+url.PathEscape(realID(id))
	} else {
		meta["name"], meta["parents"] = g.enc(leaf), []string{realID(dir)}
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, method, u+"?uploadType=resumable&supportsAllDrives=true&fields="+googleFields, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
	if mime != "" {
		req.Header.Set("X-Upload-Content-Type", mime)
	}
	res, err := g.c.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Location") == "" {
		return "", refusal(res)
	}
	return res.Header.Get("Location"), nil
}

// realID drops the shortcut part that rclone adds to some Google IDs.
func realID(id string) string {
	id, _, _ = strings.Cut(id, "\t")
	return id
}

func (g *googleUpload) ask(ctx context.Context, addr, span string, body io.Reader, n int64) (int64, *sent, error) {
	req, err := http.NewRequestWithContext(ctx, "PUT", addr, body)
	if err != nil {
		return 0, nil, err
	}
	req.ContentLength = n
	req.Header.Set("Content-Range", span)
	res, err := g.c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusPermanentRedirect: // Google: more to come
		_, last, ok := strings.Cut(res.Header.Get("Range"), "-")
		if !ok {
			return 0, nil, nil
		}
		at, err := strconv.ParseInt(last, 10, 64)
		return at + 1, nil, err
	case http.StatusOK, http.StatusCreated:
		var v struct {
			ID, MD5Checksum string
			Size            int64 `json:"size,string"`
		}
		if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
			return 0, nil, err
		}
		return 0, &sent{id: v.ID, size: v.Size, md5: v.MD5Checksum}, nil
	case http.StatusNotFound, http.StatusGone:
		return 0, nil, errGone
	}
	return 0, nil, refusal(res)
}

func (g *googleUpload) send(ctx context.Context, addr string, body io.Reader, from, n, size int64) (*sent, error) {
	at, done, err := g.ask(ctx, addr, fmt.Sprintf("bytes %d-%d/%d", from, from+n-1, size), io.NopCloser(body), n)
	if err == nil && done == nil && at != from+n {
		err = errMoved
	}
	return done, err
}

func (g *googleUpload) position(ctx context.Context, addr string, size int64) (int64, *sent, error) {
	return g.ask(ctx, addr, fmt.Sprintf("bytes */%d", size), http.NoBody, 0)
}

func (g *googleUpload) abandon(ctx context.Context, addr string) { del(ctx, g.c, addr) }

func del(ctx context.Context, c *http.Client, addr string) {
	if req, err := http.NewRequestWithContext(ctx, "DELETE", addr, nil); err == nil {
		if res, err := c.Do(req); err == nil {
			res.Body.Close()
		}
	}
}

// errMoved means that the cloud is at another place in the file than we are.
var errMoved = errors.New("the cloud kept only part of a block")

type oneDriveUpload struct {
	srv   *rest.Client
	plain *http.Client // the address itself is the permission
	enc   func(string) string
	base  string
	drive string // for folder ids that don't name their drive
}

func (o *oneDriveUpload) begin(ctx context.Context, dir, leaf, id string, size int64, mod time.Time, mime string) (string, error) {
	drive, item, ok := strings.Cut(dir, "#")
	if !ok {
		drive, item = o.drive, dir
	}
	clash := "fail"
	if id != "" {
		clash = "replace"
	}
	t := mod.UTC().Format("2006-01-02T15:04:05.000Z")
	in := map[string]any{"item": map[string]any{"@microsoft.graph.conflictBehavior": clash,
		"fileSystemInfo": map[string]string{"createdDateTime": t, "lastModifiedDateTime": t}}}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	res, err := o.srv.Call(ctx, &rest.Opts{Method: "POST", RootURL: o.base, Path: "/" + drive + "/items/" + item + ":/" + rest.URLPathEscape(o.enc(leaf)) + ":/createUploadSession",
		ContentType: "application/json", Body: bytes.NewReader(b), IgnoreStatus: true})
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", refusal(res)
	}
	var v struct{ UploadURL string }
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return "", err
	}
	if v.UploadURL == "" {
		return "", errors.New("OneDrive gave no address for the upload")
	}
	return v.UploadURL, nil
}

func (o *oneDriveUpload) ask(req *http.Request) (int64, *sent, error) {
	res, err := o.plain.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusAccepted:
	case http.StatusNotFound, http.StatusGone:
		return 0, nil, errGone
	case http.StatusRequestedRangeNotSatisfiable:
		return 0, nil, errMoved
	default:
		return 0, nil, refusal(res)
	}
	var v struct {
		NextExpectedRanges []string
		ID                 string
		Size               int64
		File               struct {
			Hashes struct{ QuickXorHash string }
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return 0, nil, err
	}
	if v.ID != "" {
		return 0, &sent{id: v.ID, size: v.Size, quickXor: v.File.Hashes.QuickXorHash}, nil
	}
	if len(v.NextExpectedRanges) == 0 {
		return 0, nil, errGone
	}
	first, _, _ := strings.Cut(v.NextExpectedRanges[0], "-")
	at, err := strconv.ParseInt(first, 10, 64)
	return at, nil, err
}

func (o *oneDriveUpload) send(ctx context.Context, addr string, body io.Reader, from, n, size int64) (*sent, error) {
	req, err := http.NewRequestWithContext(ctx, "PUT", addr, io.NopCloser(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = n
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, from+n-1, size))
	at, done, err := o.ask(req)
	if err == nil && done == nil && at != from+n {
		err = errMoved
	}
	return done, err
}

func (o *oneDriveUpload) position(ctx context.Context, addr string, _ int64) (int64, *sent, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
	if err != nil {
		return 0, nil, err
	}
	return o.ask(req)
}

func (o *oneDriveUpload) abandon(ctx context.Context, addr string) { del(ctx, o.plain, addr) }

// devUpload plays a cloud with an ordinary folder, for the tests. While a file
// called <folder>.offline exists, it can't be reached.
type devUpload struct{ root string }

func (d *devUpload) begin(_ context.Context, dir, leaf, _ string, _ int64, mod time.Time, _ string) (string, error) {
	p := filepath.Join(d.root, dir, leaf)
	part := fmt.Sprintf("%s.parts/%d-%s", d.root, mod.UnixNano(), url.QueryEscape(path.Join(dir, leaf)))
	if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
		return "", err
	}
	// Like OneDrive, it shows an empty file until the upload is finished.
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL, 0o644); err == nil {
		_ = f.Close()
	}
	return part + "\n" + p + "\n" + strconv.FormatInt(mod.UnixNano(), 10), os.WriteFile(part, nil, 0o644)
}

func (d *devUpload) send(ctx context.Context, addr string, body io.Reader, from, n, size int64) (*sent, error) {
	at, _, err := d.position(ctx, addr, size)
	if err != nil {
		return nil, err
	}
	if at != from {
		return nil, errMoved
	}
	a := strings.Split(addr, "\n")
	f, err := os.OpenFile(a[0], os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rate, _ := strconv.Atoi(os.Getenv("CDX_DEV_RATE")) // bytes per second
	for rate > 0 && n > 0 {
		k, err := io.CopyN(f, body, min(n, int64(rate/20+1)))
		if n -= k; err != nil {
			return nil, err
		}
		if _, err := os.Stat(d.root + ".offline"); err == nil {
			return nil, io.ErrUnexpectedEOF
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if _, err := io.Copy(f, body); err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || fi.Size() < size {
		return nil, err
	}
	b, err := os.ReadFile(a[0])
	if err != nil {
		return nil, err
	}
	s := newSums()
	_, _ = s.Write(b)
	ns, _ := strconv.ParseInt(a[2], 10, 64)
	_ = os.Chtimes(a[0], time.Unix(0, ns), time.Unix(0, ns))
	return &sent{size: fi.Size(), md5: s.MD5()}, os.Rename(a[0], a[1])
}

func (d *devUpload) position(_ context.Context, addr string, _ int64) (int64, *sent, error) {
	if _, err := os.Stat(d.root + ".offline"); err == nil {
		return 0, nil, io.ErrUnexpectedEOF
	}
	part, _, _ := strings.Cut(addr, "\n")
	fi, err := os.Stat(part)
	if err != nil {
		return 0, nil, errGone
	}
	return fi.Size(), nil, nil
}

func (d *devUpload) abandon(_ context.Context, addr string) {
	a := strings.Split(addr, "\n")
	_ = os.Remove(a[0])
	if fi, err := os.Stat(a[1]); err == nil && fi.Size() == 0 {
		_ = os.Remove(a[1])
	}
}
