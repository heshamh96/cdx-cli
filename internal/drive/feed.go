package drive

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/dircache"
)

// feed reads OneDrive's list of changes as it passes by. rclone finds the changed
// folder by its path, but Microsoft sends no paths there, and at work and school
// not even the names of deleted files: changes inside folders stay unseen.
// Everything has an ID, so that is used here.
type feed struct {
	mu   sync.Mutex
	tell func(dir string, t fs.EntryType) // looks at a folder again
	lost bool                             // changes were missed: look at everything
}

type change struct {
	ID      string    `json:"id"`
	Deleted *struct{} `json:"deleted"`
	Parent  struct {
		ID    string `json:"id"`
		Drive string `json:"driveId"`
	} `json:"parentReference"`
}

// isFeed recognizes the question what changed. Folders may have any name, but
// behind a name there is always a colon.
func isFeed(r *http.Request) bool {
	p := r.URL.Path
	return r.Method == http.MethodGet && !strings.Contains(p, ":/") && (strings.HasSuffix(p, "/root/delta") || strings.Contains(p, "/root/delta("))
}

var oldToken = regexp.MustCompile(`/delta\(token='?([^')]+)'?\)`)

// heard takes in an answer about changes, which rclone then reads as usual.
func (d *Drive) heard(r *http.Request, res *http.Response) {
	if res.StatusCode == http.StatusGone {
		// After a long time Microsoft no longer knows where we were. rclone
		// would ask the same forever, so it starts anew from now.
		_ = res.Body.Close()
		d.feed.mu.Lock()
		d.feed.lost = true
		d.feed.mu.Unlock()
		b, _ := json.Marshal(map[string]any{"value": []any{}, "@odata.deltaLink": r.URL.Scheme + "://" + r.URL.Host + r.URL.Path + "?token=latest"})
		*res = *said(r, b)
		return
	}
	if res.StatusCode != http.StatusOK {
		return
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if at := oldToken.FindSubmatch(b); at != nil { // the older way to write it
		b = oldToken.ReplaceAll(b, []byte("/delta?token=$1"))
	}
	res.ContentLength = int64(len(b))
	res.Header.Del("Content-Length")
	res.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b), again{err}))
	if err != nil {
		return
	}
	latest := r.URL.Query().Get("token") == "latest"
	d.feed.mu.Lock()
	all := d.feed.lost && latest // asked after the new start, so nothing falls between
	if all {
		d.feed.lost = false
	}
	d.feed.mu.Unlock()
	if all {
		go d.Refresh(r.Context(), "")
		return
	}
	var a struct {
		Value []change `json:"value"`
	}
	if latest || json.Unmarshal(b, &a) != nil || len(a.Value) == 0 {
		return
	}
	if d.native != nil {
		d.native.changedIDs(a.Value)
		return
	}
	d.changedIDs(a.Value)
}

// changedIDs looks again at the folders around changes, for a mounted drive.
func (d *Drive) changedIDs(cs []change) {
	dirs, ok := peek[*dircache.DirCache](d.fs, "dirCache")
	d.feed.mu.Lock()
	tell := d.feed.tell
	d.feed.mu.Unlock()
	if !ok || tell == nil {
		return
	}
	known := func(drive, id string) (string, bool) {
		for _, try := range []string{drive + "#" + id, strings.ToLower(drive) + "#" + id, strings.ToUpper(drive) + "#" + id, id} {
			if dir, ok := dirs.GetInv(try); ok {
				return dir, true
			}
		}
		return "", false
	}
	look := map[string]bool{"": true}
	for _, c := range cs {
		at, isDir := known(c.Parent.Drive, c.ID)
		if isDir {
			look[at] = true // and the folder it is in
		}
		in, ok := known(c.Parent.Drive, c.Parent.ID)
		if ok {
			look[in] = true
		}
		if c.Deleted != nil && !isDir && !ok {
			d.relist() // no telling where it was
			d.Kick()
			return
		}
	}
	for dir := range look {
		tell(dir, fs.EntryDirectory)
	}
	d.Kick() // kept folders may have new files
}

// changedIDs looks again at the folders around changes.
func (n *native) changedIDs(cs []change) {
	item := func(id string) string {
		if _, i, ok := strings.Cut(id, "#"); ok {
			id = i
		}
		return strings.ToLower(id)
	}
	own, parent := map[string]bool{}, map[string]bool{}
	for _, c := range cs {
		own[item(c.ID)] = true
		if c.Parent.ID != "" {
			parent[item(c.Parent.ID)] = true
		}
	}
	ids := []string{rootID} // its ID online is another one
	n.idx.mu.Lock()
	for id, k := range n.idx.nodes {
		if k.Gone {
			continue
		}
		i := item(id)
		if k.Listed && (own[i] || parent[i]) {
			ids = append(ids, id)
		}
		if up := n.idx.get(k.Parent); own[i] && up != nil && up.Listed {
			ids = append(ids, up.ID)
		}
	}
	n.idx.mu.Unlock()
	n.mark(ids...)
}
