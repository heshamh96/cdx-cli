package drive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heshamh96/cdx-cli/internal/state"
)

type fakeMac struct {
	t      *testing.T
	d      *Drive
	srv    *httptest.Server
	cloud  string
	helper string
	action []string
}

// newMac runs a drive against a helper that agrees to everything.
func newMac(t *testing.T) *fakeMac {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CDX_HOME", filepath.Join(home, "c"))
	m := &fakeMac{t: t, cloud: t.TempDir(), helper: filepath.Join(home, "helper")}
	script := "#!/bin/sh\ncase $1 in add) echo '" + filepath.Join(home, "Locations") + "';; signal) echo s >> $0.signals;; here) cat $0.here || exit 1;; evict|download) echo \"$*\" >> $0.log; shift 2; for i; do echo \"$i\"; done;; esac\n"
	if err := os.WriteFile(m.helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &state.Account{Name: "d", Provider: "local", Root: m.cloud, Mountpoint: filepath.Join(home, "cdx-me")}
	if err := state.Update(func(s *state.State) error { s.Accounts = append(s.Accounts, a); return nil }); err != nil {
		t.Fatal(err)
	}
	// Helpers that still run write here until it is gone.
	t.Cleanup(func() {
		for range 100 {
			if os.RemoveAll(home) == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	m.start(a)
	return m
}

func (m *fakeMac) start(a *state.Account) {
	d, err := Open(context.Background(), a)
	if err != nil {
		m.t.Fatal(err)
	}
	if ok, err := d.Attach(m.helper, a, "cdx-me"); !ok || err != nil {
		m.t.Fatal(ok, err)
	}
	mux := http.NewServeMux()
	d.Routes(mux, func(name string, paths []string) error { m.action = append([]string{name}, paths...); return nil })
	m.d, m.srv = d, httptest.NewServer(mux)
	m.t.Cleanup(m.srv.Close)
}

func (m *fakeMac) call(method, route, body string, q ...string) (int, map[string]any) {
	m.t.Helper()
	v := url.Values{}
	for i := 0; i < len(q); i += 2 {
		v.Set(q[i], q[i+1])
	}
	req, _ := http.NewRequest(method, m.srv.URL+route+"?"+v.Encode(), strings.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		m.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	out := map[string]any{"raw": string(b)}
	_ = json.Unmarshal(b, &out)
	return res.StatusCode, out
}

func (m *fakeMac) ok(method, route, body string, q ...string) map[string]any {
	m.t.Helper()
	code, out := m.call(method, route, body, q...)
	if code != 200 {
		m.t.Fatal(route, q, out)
	}
	return out
}

func (m *fakeMac) children(id string) map[string]map[string]any {
	m.t.Helper()
	out := map[string]map[string]any{}
	for _, i := range m.ok("GET", "/fp/children", "", "id", id)["items"].([]any) {
		n := i.(map[string]any)
		out[n["name"].(string)] = n
	}
	return out
}

func (m *fakeMac) cloudHas(name, want string) {
	m.t.Helper()
	b, err := os.ReadFile(filepath.Join(m.cloud, name))
	if err != nil || string(b) != want {
		m.t.Fatalf("%s online: %q %v, want %q", name, b, err, want)
	}
}

func s(v any) string { return v.(string) }

func TestNativeFiles(t *testing.T) {
	m := newMac(t)
	put(t, filepath.Join(m.cloud, "a.txt"), "hello")
	a := m.children("root")["a.txt"]
	if r := m.ok("GET", "/fp/contents", "", "id", s(a["id"])); r["raw"] != "hello" {
		t.Fatal(r)
	}

	dir := m.ok("POST", "/fp/create", "", "parent", "root", "name", "dir", "dir", "1")
	f := m.ok("POST", "/fp/create", "new", "parent", s(dir["id"]), "name", "n.txt", "mod", "1700000000000")
	m.cloudHas("dir/n.txt", "new")
	if fi, _ := os.Stat(filepath.Join(m.cloud, "dir/n.txt")); fi.ModTime().UnixMilli() != 1700000000000 {
		t.Fatal("date lost", fi.ModTime())
	}

	// A second file with the same name must not replace the first.
	if code, p := m.call("POST", "/fp/create", "other", "parent", s(dir["id"]), "name", "N.txt"); code == 200 || p["code"] != "exists" {
		t.Fatal(p)
	}
	m.cloudHas("dir/n.txt", "new")

	// The identity survives renaming the file and its folder.
	r := m.ok("POST", "/fp/modify", "", "id", s(f["id"]), "name", "z.txt")["item"].(map[string]any)
	if r["id"] != f["id"] || r["name"] != "z.txt" {
		t.Fatal(r)
	}
	m.ok("POST", "/fp/modify", "", "id", s(dir["id"]), "name", "moved")
	m.cloudHas("moved/z.txt", "new")
	r = m.ok("POST", "/fp/modify", "edited", "id", s(f["id"]), "contents", "1", "base", s(r["ver"]))["item"].(map[string]any)
	m.cloudHas("moved/z.txt", "edited")

	m.ok("POST", "/fp/delete", "", "id", s(f["id"]), "base", s(r["ver"]))
	if _, err := os.Stat(filepath.Join(m.cloud, "moved/z.txt")); !os.IsNotExist(err) {
		t.Fatal("still online")
	}
	m.ok("POST", "/fp/delete", "", "id", s(f["id"])) // twice is fine
}

// Both sides change a file: nothing may be lost.
func TestNativeConflicts(t *testing.T) {
	m := newMac(t)
	put(t, filepath.Join(m.cloud, "a.txt"), "one")
	a := m.children("root")["a.txt"]
	time.Sleep(20 * time.Millisecond)
	put(t, filepath.Join(m.cloud, "a.txt"), "online edit")
	r := m.ok("POST", "/fp/modify", "mac edit", "id", s(a["id"]), "contents", "1", "base", s(a["ver"]))
	if r["refetch"] != true {
		t.Fatal(r)
	}
	if got := contents(t, m.cloud); got != "mac edit,online edit" {
		t.Fatal(got)
	}
	// Deleting an old version of a file must not delete the new one.
	if code, p := m.call("POST", "/fp/delete", "", "id", s(a["id"]), "base", s(a["ver"])); code == 200 || p["code"] != "changed" {
		t.Fatal(p)
	}
	m.cloudHas("a.txt", "online edit")
}

func TestNativeChanges(t *testing.T) {
	m := newMac(t)
	put(t, filepath.Join(m.cloud, "a"), "1")
	put(t, filepath.Join(m.cloud, "b"), "1")
	a := m.children("root")["a"]
	at := s(m.ok("GET", "/fp/changes", "")["anchor"])
	if err := os.Remove(filepath.Join(m.cloud, "a")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(m.cloud, "b"), "22")
	put(t, filepath.Join(m.cloud, "c"), "3")
	if news, err := m.d.native.refresh(context.Background(), "root"); !news || err != nil {
		t.Fatal(news, err)
	}
	c := m.ok("GET", "/fp/changes", "", "since", at)
	if g := c["gone"].([]any); len(g) != 1 || g[0] != a["id"] || len(c["items"].([]any)) != 2 {
		t.Fatal(c)
	}
	if news, _ := m.d.native.refresh(context.Background(), "root"); news {
		t.Fatal("nothing changed, but it said so")
	}

	// A restart knows the same items and numbers.
	at = s(c["anchor"])
	ids := m.children("root")
	if err := m.d.native.close(); err != nil {
		t.Fatal(err)
	}
	acc, _ := m.d.account()
	m.start(acc)
	if c := m.ok("GET", "/fp/changes", "", "since", at); len(c["items"].([]any)) != 0 {
		t.Fatal(c)
	}
	if m.children("root")["c"]["id"] != ids["c"]["id"] {
		t.Fatal("identity lost")
	}
	if code, p := m.call("GET", "/fp/changes", "", "since", "old.5"); code == 200 || p["code"] != "expired" {
		t.Fatal(p)
	}
}

func TestNativeKeepFree(t *testing.T) {
	m := newMac(t)
	if err := os.Mkdir(filepath.Join(m.cloud, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(m.cloud, "d", "x"), "12345")
	put(t, filepath.Join(m.cloud, "y"), "1")
	status := func(p, want string) {
		t.Helper()
		es, err := m.d.List(p)
		if err != nil || len(es) != 1 || es[0].Status != want {
			t.Fatal(p, es, err, "want", want)
		}
	}
	status("d", "online")
	d := m.children("root")["d"]
	x := m.children(s(d["id"]))["x"]
	m.ok("GET", "/fp/contents", "", "id", s(x["id"]))
	status("d/x", "local")
	if err := m.d.Keep("d"); err != nil {
		t.Fatal(err)
	}
	if m.children("root")["d"]["kept"] != true {
		t.Fatal("macOS is not told to keep it")
	}
	put(t, filepath.Join(m.cloud, "d", "new"), "1")
	if _, err := m.d.native.refresh(context.Background(), s(d["id"])); err != nil {
		t.Fatal(err)
	}
	for range 2 { // asked once, not again and again
		if err := m.d.maintain(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	n := m.children(s(d["id"]))["new"]
	if log, _ := os.ReadFile(m.helper + ".log"); string(log) != "download d "+s(d["id"])+" "+s(n["id"])+"\n" {
		t.Fatalf("%s", log)
	}
	if r, err := m.d.Free("d/x"); err != nil || r.Files != 1 {
		t.Fatal("a kept file was not freed", r, err)
	}
	status("d/x", "online")
	if a, _ := m.d.account(); !slices.Equal(a.Kept, []string{"d/new"}) {
		t.Fatal(a.Kept)
	}
	if err := m.d.Keep("d"); err != nil {
		t.Fatal(err)
	}
	m.ok("GET", "/fp/contents", "", "id", s(x["id"]))
	m.ok("POST", "/fp/modify", "", "id", s(d["id"]), "name", "e")
	if m.children("root")["e"]["kept"] != true {
		t.Fatal("rename lost the mark")
	}
	r, err := m.d.Free("e")
	if err != nil || r.Files != 1 || r.Freed != 5 {
		t.Fatal(r, err)
	}
	status("e/x", "online")
	m.cloudHas("e/x", "12345")
	m.ok("POST", "/fp/present", `["`+s(x["id"])+`","unknown"]`)
	status("e/x", "local")
	if m.children(s(d["id"]))["x"]["here"] != true {
		t.Fatal("no badge")
	}
	full := func(want bool) {
		t.Helper()
		for range 40 {
			if m.children("root")["e"]["full"] == want {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("folder badge is not", want)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go m.d.native.badges(ctx)
	full(false)
	for i := 0; m.children("root")["e"]["part"] != true; i++ {
		if i > 40 {
			t.Fatal("a folder with one of its files here is not marked as partly here")
		}
		time.Sleep(100 * time.Millisecond)
	}
	put(t, filepath.Join(m.cloud, "late"), "1")
	log := func() string { b, _ := os.ReadFile(m.helper + ".signals"); return string(b) }
	for { // Finder catches up
		if _, err := m.d.native.changes(anchor(m.d.native.idx.epoch, 0)); err != nil {
			t.Fatal(err)
		}
		before := len(log())
		if time.Sleep(1500 * time.Millisecond); len(log()) == before {
			break
		}
	}
	before := len(log())
	m.children("root") // finds the file, as when Finder opens a folder
	for i := 0; len(log()) == before; i++ {
		if i > 50 {
			t.Fatal("macOS was never told")
		}
		time.Sleep(100 * time.Millisecond)
	}
	m.ok("GET", "/fp/contents", "", "id", s(n["id"]))
	full(true)
	m.ok("POST", "/fp/action", `["`+s(x["id"])+`"]`, "name", "link")
	if got := strings.Join(m.action, " "); got != "link d:e/x" {
		t.Fatal(got)
	}
}

// Opening a file that can't be reached must not stop the drive from answering.
func TestNativeOpenFails(t *testing.T) {
	m := newMac(t)
	put(t, filepath.Join(m.cloud, "a.txt"), "hello")
	put(t, filepath.Join(m.cloud, "b.txt"), "still here")
	c := m.children("root")
	if err := os.Remove(filepath.Join(m.cloud, "a.txt")); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, auto := range []string{"0", "1"} {
			if code, r := m.call("GET", "/fp/contents", "", "id", s(c["a.txt"]["id"]), "auto", auto); code == 200 {
				t.Error("a missing file was sent", r)
			}
		}
		if r := m.ok("GET", "/fp/contents", "", "id", s(c["b.txt"]["id"])); r["raw"] != "still here" {
			t.Error(r)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the drive hangs")
	}
}
