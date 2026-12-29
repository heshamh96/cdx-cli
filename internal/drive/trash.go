package drive

import (
	"bytes"
	"cmp"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// Trashed is one deleted file or folder that is still in the trash online.
type Trashed struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Folder  string    `json:"folder"` // where it was, if known
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"` // -1 if not known
	Deleted time.Time `json:"deleted,omitzero"`
	Parent  string    `json:"parent,omitempty"` // its folder's id
}

type Trash struct {
	Items []Trashed `json:"items"`
	// Whether the cloud lets apps restore, and lists all or only what was deleted here.
	Restores bool   `json:"restores"`
	All      bool   `json:"all"`
	Web      string `json:"web"` // the trash on the cloud's website
}

// Microsoft and Google empty their trash by then.
const trashDays = 30

const googleFiles = "https://www.googleapis.com/drive/v3/files"

// bin remembers what was deleted through this drive. Google can list its trash,
// but not say when things got there; OneDrive gives apps no list at all.
type bin struct {
	mu   sync.Mutex
	file string
	list []Trashed
	read bool
}

func binFile(name string) string { return filepath.Join(state.Home(), "trash", name+".json") }

// known returns what is remembered. Callers hold the lock.
func (b *bin) known(name string) []Trashed {
	if !b.read {
		b.read, b.file = true, binFile(name)
		if data, err := os.ReadFile(b.file); err == nil {
			_ = json.Unmarshal(data, &b.list)
		}
	}
	oldest := time.Now().AddDate(0, 0, -trashDays)
	b.list = slices.DeleteFunc(b.list, func(t Trashed) bool { return t.Deleted.Before(oldest) })
	return b.list
}

func (b *bin) put(name string, t Trashed) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.list = append(slices.DeleteFunc(b.known(name), func(o Trashed) bool { return o.ID == t.ID }), t)
	if n := len(b.list) - 5000; n > 0 {
		b.list = slices.Delete(b.list, 0, n)
	}
	b.save()
}

func (b *bin) take(name, id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.list = slices.DeleteFunc(b.known(name), func(o Trashed) bool { return o.ID == id })
	b.save()
}

func (b *bin) save() {
	if err := writeSafe(b.file, b.list); err != nil {
		fs.Errorf(nil, "cdx: trash: %v", err)
	}
}

// passing tells names of files that programs make for a moment while saving.
func passing(name string) bool {
	for _, p := range []string{"~$", ".~lock.", ".goutputstream-", "._", ".DS_Store", ".fuse_hidden"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return strings.HasSuffix(name, ".swp") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".kate-swp")
}

// deleting looks at a request before it is sent. If it moves something to the
// trash, call the result once that has worked.
func (d *Drive) deleting(req *http.Request, send func(*http.Request) (*http.Response, error)) func() {
	switch {
	case d.provider == "google" && req.Method == http.MethodPatch && strings.HasPrefix(req.URL.Path, "/drive/v3/files/") && req.Body != nil && req.ContentLength > 0 && req.ContentLength < 4096:
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(b))
		var v struct{ Trashed bool }
		if err != nil || json.Unmarshal(b, &v) != nil || !v.Trashed {
			return nil
		}
		id := path.Base(req.URL.Path)
		return func() { d.bin.put(d.Name, Trashed{ID: id, Deleted: time.Now()}) }
	case d.provider == "onedrive" && req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "/items/"):
		ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
		defer cancel()
		ask, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL.String(), nil)
		if err != nil {
			return nil
		}
		ask.Header = req.Header.Clone()
		res, err := send(ask)
		if err != nil {
			return nil
		}
		defer res.Body.Close()
		var v oneItem
		if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&v) != nil || v.ID == "" || passing(v.Name) {
			return nil
		}
		_, folder, _ := strings.Cut(v.Parent.Path, "root:")
		if f, err := url.PathUnescape(folder); err == nil {
			folder = f
		}
		t := Trashed{ID: v.ID, Name: v.Name, Folder: strings.Trim(folder, "/"), Dir: v.Folder != nil, Size: v.Size, Parent: v.Parent.ID}
		return func() { t.Deleted = time.Now(); d.bin.put(d.Name, t) }
	}
	return nil
}

type oneItem struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Size   int64     `json:"size"`
	Folder *struct{} `json:"folder"`
	WebURL string    `json:"webUrl"`
	Parent struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	} `json:"parentReference"`
}

// Trash lists what can be restored, newest first.
func (d *Drive) Trash(ctx context.Context) (*Trash, error) {
	d.bin.mu.Lock()
	known := slices.Clone(d.bin.known(d.Name))
	d.bin.mu.Unlock()
	switch d.provider {
	case "google":
		return d.googleTrash(ctx, known)
	case "onedrive":
		t := &Trash{Items: outermost(known), Restores: d.personal(), Web: "https://onedrive.live.com/?v=recyclebin"}
		if !t.Restores {
			t.Web = "https://www.office.com/launch/onedrive"
			var v struct{ WebURL string }
			if err := d.ask(ctx, http.MethodGet, d.graph(), nil, &v); err == nil && strings.HasPrefix(v.WebURL, "https://") {
				t.Web = v.WebURL[:strings.LastIndex(v.WebURL, "/")] + "/_layouts/15/onedrive.aspx?view=5"
			}
		}
		return t, nil
	}
	return nil, errors.New("this drive has no trash")
}

// outermost leaves out what is inside a folder that was deleted too: file
// managers delete a folder one file after the other, then the folder.
func outermost(list []Trashed) []Trashed {
	in := map[string]bool{}
	for _, t := range list {
		in[t.ID] = true
	}
	out := []Trashed{}
	for _, t := range list {
		if !in[t.Parent] {
			out = append(out, t)
		}
	}
	slices.SortStableFunc(out, func(x, y Trashed) int { return y.Deleted.Compare(x.Deleted) })
	return out
}

func (d *Drive) googleTrash(ctx context.Context, known []Trashed) (*Trash, error) {
	at := map[string]time.Time{}
	for _, t := range known {
		at[t.ID] = t.Deleted
	}
	var items []Trashed
	parents := map[string]string{}
	for page, n := "", 0; n < 5; n++ { // 5000 are enough for anyone to look through
		var v struct {
			Next  string `json:"nextPageToken"`
			Files []struct {
				ID, Name, MimeType, Size string
				ExplicitlyTrashed        bool
				TrashedTime              time.Time
				Parents                  []string
			}
		}
		q := url.Values{"q": {"trashed = true and 'me' in owners"}, "pageSize": {"1000"}, "pageToken": {page}, "orderBy": {"modifiedTime desc"},
			"fields": {"nextPageToken,files(id,name,mimeType,size,explicitlyTrashed,trashedTime,parents)"}}
		if err := d.ask(ctx, http.MethodGet, d.googleBase()+"?"+q.Encode(), nil, &v); err != nil {
			return nil, err
		}
		for _, f := range v.Files {
			if !f.ExplicitlyTrashed || passing(f.Name) {
				continue
			}
			t := Trashed{ID: f.ID, Name: f.Name, Dir: f.MimeType == "application/vnd.google-apps.folder", Size: -1, Deleted: f.TrashedTime}
			if s, err := strconv.ParseInt(f.Size, 10, 64); err == nil {
				t.Size = s
			}
			if when, ok := at[f.ID]; ok {
				t.Deleted = when
			}
			if len(f.Parents) > 0 {
				t.Parent = f.Parents[0]
				parents[t.Parent] = ""
			}
			items = append(items, t)
		}
		if page = v.Next; page == "" {
			break
		}
	}
	items = outermost(items)
	d.nameFolders(ctx, parents)
	for i := range items {
		items[i].Folder = parents[items[i].Parent]
	}
	return &Trash{Items: items, Restores: true, All: true, Web: "https://drive.google.com/drive/trash"}, nil
}

// nameFolders finds the names of some folders, a few at a time.
func (d *Drive) nameFolders(ctx context.Context, names map[string]string) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	turn := make(chan struct{}, 6)
	ids := []string{}
	for id := range names {
		ids = append(ids, id)
	}
	for _, id := range ids[:min(len(ids), 60)] {
		wg.Go(func() {
			turn <- struct{}{}
			defer func() { <-turn }()
			var v struct {
				Name    string
				Parents []string
			}
			if d.ask(ctx, http.MethodGet, d.googleBase()+"/"+url.PathEscape(id)+"?fields=name,parents", nil, &v) == nil && len(v.Parents) > 0 { // the top has none
				mu.Lock()
				names[id] = v.Name
				mu.Unlock()
			}
		})
	}
	wg.Wait()
}

// Restore takes things out of the trash, each by its id, name or path.
func (d *Drive) Restore(ctx context.Context, which string) (*Trashed, error) {
	t, err := d.Trash(ctx)
	if err != nil {
		return nil, err
	}
	if !t.Restores {
		return nil, errors.New("Microsoft lets no app restore files in work and school accounts. Restore them in the recycle bin on its website")
	}
	var found []Trashed
	for _, i := range t.Items {
		if i.ID == which {
			found = []Trashed{i}
			break
		}
		if i.Name == which || path.Join(i.Folder, i.Name) == which {
			found = append(found, i)
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("%s is not in the trash", which)
	}
	if len(found) > 1 {
		ids := []string{}
		for _, i := range found {
			ids = append(ids, i.ID)
		}
		return nil, fmt.Errorf("the trash has %d called %s; use one of these ids instead of the name: %s", len(found), which, strings.Join(ids, ", "))
	}
	i := found[0]
	if d.provider == "google" {
		err = d.ask(ctx, http.MethodPatch, d.googleBase()+"/"+url.PathEscape(i.ID)+"?supportsAllDrives=true&fields=id", map[string]any{"trashed": false}, nil)
		if err == nil {
			d.bin.take(d.Name, i.ID)
		}
	} else {
		err = d.restoreOne(ctx, i, "")
	}
	if err == nil {
		d.Refresh(ctx, "")
		d.Kick()
	}
	return &i, err
}

// restoreOne also brings back what was deleted from a folder just before it.
func (d *Drive) restoreOne(ctx context.Context, i Trashed, into string) error {
	body := map[string]any{}
	if into != "" {
		body["parentReference"] = map[string]string{"id": into}
	}
	var got oneItem
	at := d.graph() + "/items/" + i.ID + "/restore"
	err := d.ask(ctx, http.MethodPost, at, body, &got)
	var e *answered
	if errors.As(err, &e) && e.code == http.StatusConflict { // there is a new file with this name
		ext := path.Ext(i.Name)
		if i.Dir {
			ext = ""
		}
		body["name"] = strings.TrimSuffix(i.Name, ext) + " (restored)" + ext
		err = d.ask(ctx, http.MethodPost, at, body, &got)
	}
	if errors.As(err, &e) && e.code == http.StatusNotFound {
		err = fmt.Errorf("%s is not in the recycle bin any more", i.Name)
	}
	if err != nil {
		return err
	}
	d.bin.mu.Lock()
	inside := slices.DeleteFunc(slices.Clone(d.bin.known(d.Name)), func(o Trashed) bool { return o.Parent != i.ID })
	d.bin.mu.Unlock()
	d.bin.take(d.Name, i.ID)
	for _, o := range inside {
		if err := d.restoreOne(ctx, o, cmp.Or(got.ID, i.ID)); err != nil {
			return fmt.Errorf("%s is back, but not everything in it: %w", i.Name, err)
		}
	}
	return nil
}

func (d *Drive) personal() bool {
	kind, _ := peek[string](d.fs, "driveType")
	return kind == "personal"
}

// graph is the address of this OneDrive; googleBase that of Google's files.
func (d *Drive) graph() string {
	id, _ := peek[string](d.fs, "driveID")
	return cmp.Or(d.cloudAt, "https://graph.microsoft.com/v1.0") + "/drives/" + id
}
func (d *Drive) googleBase() string { return cmp.Or(d.cloudAt, googleFiles) }

type answered struct {
	code int
	msg  string
}

func (a *answered) Error() string { return a.msg }

// ask sends one question to the cloud with the drive's own sign-in.
func (d *Drive) ask(ctx context.Context, method, u string, body, out any) error {
	cs := clients(d.fs)
	if len(cs) == 0 {
		return errors.New("not signed in")
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := cs[0].Do(req)
	if err != nil {
		if errors.Is(err, errOffline) {
			return errors.New("no internet connection")
		}
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		var v struct{ Error struct{ Message string } }
		_ = json.Unmarshal(b, &v)
		return &answered{res.StatusCode, cmp.Or(v.Error.Message, "the service answered "+res.Status)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
