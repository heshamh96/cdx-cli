package drive

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

const rootID = "root"

// node is one online file or folder as macOS knows it.
type node struct {
	ID     string    `json:"id"`
	Parent string    `json:"parent"`
	Name   string    `json:"name"`
	Dir    bool      `json:"dir"`
	Size   int64     `json:"size"` // -1 when the service doesn't say
	Mod    time.Time `json:"mod"`
	Ver    string    `json:"ver"`    // changes with the contents
	Seq    int64     `json:"seq"`    // changes with anything
	Listed bool      `json:"listed"` // its children are known
	Gone   bool      `json:"gone,omitempty"`
	Full   bool      `json:"full"` // a folder with everything in it on this Mac
	Part   bool      `json:"part"` // a folder with some of it on this Mac
}

// index remembers every item macOS has been told about, with a stable ID that
// survives renames, and numbers all changes so macOS can ask what is new.
type index struct {
	mu    sync.Mutex
	db    *bolt.DB
	epoch string
	seq   int64
	nodes map[string]*node
	kids  map[string]map[string]string // parent: name: id
}

var nodesKey, infoKey = []byte("nodes"), []byte("info")

func openIndex(p string) (*index, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(p, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	x := &index{db: db, nodes: map[string]*node{}, kids: map[string]map[string]string{}}
	err = db.Update(func(tx *bolt.Tx) error {
		info, err := tx.CreateBucketIfNotExists(infoKey)
		if err != nil {
			return err
		}
		if x.epoch = string(info.Get([]byte("epoch"))); x.epoch == "" {
			x.epoch = fmt.Sprintf("%x", time.Now().UnixNano())
			if err := info.Put([]byte("epoch"), []byte(x.epoch)); err != nil {
				return err
			}
		}
		b, err := tx.CreateBucketIfNotExists(nodesKey)
		if err != nil {
			return err
		}
		return b.ForEach(func(_, v []byte) error {
			n := &node{}
			if err := json.Unmarshal(v, n); err != nil {
				return err
			}
			x.nodes[n.ID] = n
			x.seq = max(x.seq, n.Seq)
			if !n.Gone {
				x.link(n)
			}
			return nil
		})
	})
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if x.nodes[rootID] == nil {
		err = x.save(&node{ID: rootID, Dir: true})
	}
	return x, err
}

func (x *index) link(n *node) {
	if n.ID == rootID {
		return
	}
	if x.kids[n.Parent] == nil {
		x.kids[n.Parent] = map[string]string{}
	}
	x.kids[n.Parent][n.Name] = n.ID
}

func (x *index) unlink(n *node) {
	if x.kids[n.Parent][n.Name] == n.ID {
		delete(x.kids[n.Parent], n.Name)
	}
}

// apply records changes in memory under new change numbers.
func (x *index) apply(ns ...*node) {
	for _, n := range ns {
		x.seq++
		n.Seq = x.seq
		if old := x.nodes[n.ID]; old != nil {
			x.unlink(old)
		}
		x.nodes[n.ID] = n
		if !n.Gone {
			x.link(n)
		}
	}
}

func (x *index) flush(ns ...*node) error {
	if len(ns) == 0 {
		return nil
	}
	return x.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(nodesKey)
		for _, n := range ns {
			v, err := json.Marshal(n)
			if err != nil {
				return err
			}
			if err := b.Put([]byte(n.ID), v); err != nil {
				return err
			}
		}
		return nil
	})
}

// save applies and stores changes. Callers hold mu, except while opening.
func (x *index) save(ns ...*node) error {
	x.apply(ns...)
	return x.flush(ns...)
}

func (x *index) get(id string) *node {
	if n := x.nodes[id]; n != nil && !n.Gone {
		return n
	}
	return nil
}

func (x *index) path(n *node) string {
	p := ""
	for n != nil && n.ID != rootID {
		p = path.Join(n.Name, p)
		n = x.nodes[n.Parent]
	}
	return p
}

// find returns the deepest known item on the way to p, and what is left of p.
func (x *index) find(p string) (*node, string) {
	n := x.nodes[rootID]
	for p != "" {
		name, rest, _ := strings.Cut(p, "/")
		k := x.get(x.kids[n.ID][name])
		if k == nil {
			return n, p
		}
		n, p = k, rest
	}
	return n, ""
}

func (x *index) children(id string) []*node {
	out := make([]*node, 0, len(x.kids[id]))
	for _, k := range x.kids[id] {
		out = append(out, x.nodes[k])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (x *index) walk(n *node, fn func(*node)) {
	fn(n)
	for _, k := range x.children(n.ID) {
		x.walk(k, fn)
	}
}

// tombs marks a whole tree as deleted, children first.
func (x *index) tombs(n *node) (out []*node) {
	x.walk(n, func(k *node) {
		c := *k
		c.Gone, c.Listed = true, false
		out = append([]*node{&c}, out...)
	})
	return out
}

type entry struct {
	id, name, ver string
	dir           bool
	size          int64
	mod           time.Time
}

// match finds the node for an online entry. Services without IDs (only used in
// tests) are matched by name.
func (x *index) match(parent string, e entry) *node {
	if e.id != "" {
		return x.get(e.id)
	}
	if k := x.get(x.kids[parent][e.name]); k != nil && k.Dir == e.dir {
		return k
	}
	return nil
}

// put records one online entry and returns its node and whatever it changed.
func (x *index) put(parent string, e entry) (*node, []*node) {
	var changed []*node
	old := x.match(parent, e)
	if other := x.get(x.kids[parent][e.name]); other != nil && other != old {
		changed = append(changed, x.tombs(other)...) // replaced by another item
	}
	n := &node{ID: e.id, Parent: parent, Name: e.name, Dir: e.dir, Size: e.size, Mod: e.mod.UTC(), Ver: e.ver}
	if old != nil {
		n.ID, n.Listed, n.Full, n.Part = old.ID, old.Listed, old.Full, old.Part
		if e.dir {
			n.Mod = old.Mod // folder dates change with every file; not worth a sync
		}
		if n.Parent == old.Parent && n.Name == old.Name && n.Ver == old.Ver && n.Size == old.Size && n.Mod.Equal(old.Mod) {
			return old, changed
		}
	} else if n.ID == "" {
		n.ID = fmt.Sprintf("i%x-%x", time.Now().UnixNano(), len(x.nodes)+len(changed))
	}
	return n, append(changed, n)
}

// list replaces what is known about a folder. Items changed since the listing
// started (seq) are newer than it and left alone.
func (x *index) list(id string, es []entry, seq int64) (bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	dir := x.get(id)
	if dir == nil {
		return false, os.ErrNotExist
	}
	seen := map[string]bool{}
	var changed []*node
	set := func(ns []*node) { x.apply(ns...); changed = append(changed, ns...) }
	for _, e := range es {
		if seen[e.name] {
			continue // Google Drive allows two files with one name
		}
		seen[e.name] = true
		if o := x.match(id, e); o != nil && o.Seq > seq {
			continue
		}
		if o := x.get(x.kids[id][e.name]); o != nil && o.Seq > seq {
			continue
		}
		if t := x.nodes[e.id]; t != nil && t.Gone && t.Seq > seq {
			continue // deleted while we were listing
		}
		_, ns := x.put(id, e)
		set(ns)
	}
	for _, k := range x.children(id) {
		if !seen[k.Name] && k.Seq <= seq {
			set(x.tombs(k))
		}
	}
	news := len(changed) > 0
	if dir = x.get(id); !dir.Listed {
		c := *dir
		c.Listed = true
		set([]*node{&c})
	}
	return news, x.flush(changed...)
}

// since lists changes after a change number, oldest first.
func (x *index) since(seq int64, limit int) (out []*node, more bool) {
	for _, n := range x.nodes {
		if n.Seq > seq {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if len(out) > limit {
		return out[:limit], true
	}
	return out, false
}

func anchor(epoch string, seq int64) string {
	return epoch + "." + fmt.Sprint(seq)
}

// parseAnchor fails for anchors of an index that no longer exists.
func (x *index) parseAnchor(s string) (int64, bool) {
	e, n, ok := strings.Cut(s, ".")
	var seq int64
	_, err := fmt.Sscan(n, &seq)
	return seq, ok && err == nil && e == x.epoch && seq <= x.seq
}
