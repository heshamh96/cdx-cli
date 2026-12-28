package drive

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/fserrors"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// slow starts a download, reads its first part and leaves the rest waiting.
func (m *fakeMac) slow(id string, q ...string) (*http.Response, []byte) {
	m.t.Helper()
	v := url.Values{"id": {id}}
	for i := 0; i < len(q); i += 2 {
		v.Set(q[i], q[i+1])
	}
	res, err := http.Get(m.srv.URL + "/fp/contents?" + v.Encode())
	if err != nil || res.StatusCode != 200 {
		m.t.Fatal(res, err)
	}
	b := make([]byte, 100000)
	if _, err := io.ReadFull(res.Body, b); err != nil {
		m.t.Fatal(err)
	}
	return res, b
}

func (m *fakeMac) status(p, want string) {
	m.t.Helper()
	var got string
	for range 100 {
		es, err := m.d.List(p)
		if err != nil || len(es) != 1 {
			m.t.Fatal(es, err)
		}
		if got = es[0].Status; got == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.t.Fatalf("%s is %q, want %q", p, got, want)
}

func (m *fakeMac) pause(on bool) {
	m.t.Helper()
	err := state.UpdateAccount("d", func(a *state.Account) error {
		a.PausedTo = time.Time{}
		if on {
			a.PausedTo = state.Forever
		}
		return nil
	})
	if err == nil {
		err = m.d.CheckPause()
	}
	if err != nil {
		m.t.Fatal(err)
	}
}

// A file is only here once all of it is. A pause ends its download, which goes
// on where it was.
func TestFetchPause(t *testing.T) {
	m := newMac(t)
	big := strings.Repeat("0123456789abcdef", 4<<20/16) + "the end"
	big = strings.Repeat(big, 6)
	put(t, filepath.Join(m.cloud, "big"), big)
	put(t, filepath.Join(m.cloud, "other"), "o")
	kids := m.children("root")
	id, other := s(kids["big"]["id"]), s(kids["other"]["id"])
	res, got := m.slow(id)
	m.status("big", "downloading")
	m.ok("POST", "/fp/present", `["`+id+`"]`) // macOS may count it too early
	m.status("big", "downloading")
	if m.children("root")["big"]["full"] != false {
		t.Fatal("marked before it is complete")
	}
	if a := m.d.Activity().Transfers; len(a) != 1 || !a[0].Cancelable || a[0].Paused {
		t.Fatal(a)
	}

	m.pause(true)
	defer m.pause(false)
	rest, err := io.ReadAll(res.Body)
	got = append(got, rest...)
	if err == nil || len(got) >= len(big) {
		t.Fatal("the pause did not stop it", len(got), err)
	}
	m.status("big", "online")
	a := m.d.Activity().Transfers
	if len(a) != 1 || !a[0].Paused || a[0].Done < int64(len(got)) || a[0].Done >= int64(len(big)) {
		t.Fatal(a)
	}
	for _, auto := range []string{"0", "1"} { // it stays stopped, whoever asks
		if code, p := m.call("GET", "/fp/contents", "", "id", id, "auto", auto); code == 200 || p["code"] != "paused" {
			t.Fatal(code, p["code"])
		}
	}
	if code, p := m.call("GET", "/fp/why", "", "id", id); code == 200 || p["code"] != "paused" {
		t.Fatal(code, p)
	}
	if code, p := m.call("GET", "/fp/contents", "", "id", other, "auto", "1"); code == 200 || p["code"] != "paused" {
		t.Fatal("macOS downloads during a pause", code, p)
	}
	if code, p := m.call("GET", "/fp/contents", "", "id", other); code == 200 || p["code"] != "paused" {
		t.Fatal("a file was opened during a pause", code, p)
	}

	m.pause(false)
	if a := m.d.Activity().Transfers; len(a) != 0 {
		t.Fatal(a)
	}
	if res.Header.Get("X-Ver") == "" {
		t.Fatal("no version")
	}
	from := []string{"id", id, "from", strconv.Itoa(len(got)), "ver"}
	if r := m.ok("GET", "/fp/contents", "", append(from, "old")...); r["raw"] != big {
		t.Fatal("joined parts of different versions")
	}
	if r := m.ok("GET", "/fp/contents", "", append(from, res.Header.Get("X-Ver"))...); string(got)+s(r["raw"]) != big {
		t.Fatal("did not go on where it was")
	}
	from[3] = strconv.Itoa(len(big))
	if r := m.ok("GET", "/fp/contents", "", append(from, res.Header.Get("X-Ver"))...); r["raw"] != "" {
		t.Fatal("nothing was missing")
	}
	m.status("big", "local")
}

func TestFetchCancel(t *testing.T) {
	m := newMac(t)
	if err := os.Mkdir(filepath.Join(m.cloud, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("0123456789abcdef", 24<<20/16)
	put(t, filepath.Join(m.cloud, "d", "big"), big)
	put(t, filepath.Join(m.cloud, "d", "small"), "1")
	id := s(m.children(s(m.children("root")["d"]["id"]))["big"]["id"])
	if err := m.d.Cancel("d/big"); err == nil {
		t.Fatal("nothing to cancel")
	}
	if err := m.d.Keep("d"); err != nil {
		t.Fatal(err)
	}
	for _, paused := range []bool{false, true} {
		res, _ := m.slow(id, "auto", "1")
		if paused {
			m.pause(true)
		}
		m.ok("GET", "/fp/children", "", "id", "root")
		if err := m.d.Cancel("d/big"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(res.Body); err == nil {
			t.Fatal("goes on")
		}
		m.status("d/big", "online")
		if a := m.d.Activity(); len(a.Transfers) != 0 || len(a.Recent) != 0 {
			t.Fatal(a)
		}
		if code, p := m.call("GET", "/fp/why", "", "id", id); code == 200 || p["code"] != "cancelled" {
			t.Fatal(code, p)
		}
		// Its folder stays kept but for this file, and macOS may not fetch it again.
		if a, _ := m.d.account(); a.IsKept("d/big") || !a.IsKept("d/small") {
			t.Fatal(a.Kept)
		}
		if paused {
			m.pause(false)
		}
		if code, p := m.call("GET", "/fp/contents", "", "id", id, "auto", "1"); code == 200 || p["code"] != "cancelled" {
			t.Fatal(code, p["code"])
		}
		if err := m.d.Keep("d/big"); err != nil {
			t.Fatal(err)
		}
	}
	if r := m.ok("GET", "/fp/contents", "", "id", id, "auto", "1"); r["raw"] != big {
		t.Fatal("cannot be downloaded any more")
	}
}

// Downloads and what else can happen to their files.
func TestFetchTogether(t *testing.T) {
	m := newMac(t)
	big := strings.Repeat("0123456789abcdef", 24<<20/16)
	for _, f := range []string{"open", "kept", "gone"} {
		put(t, filepath.Join(m.cloud, f), big)
	}
	kids := m.children("root")
	id := func(name string) string { return s(kids[name]["id"]) }
	paths := func(want ...string) {
		t.Helper()
		got := []string{}
		for _, x := range m.d.Activity().Transfers {
			got = append(got, x.Path)
		}
		if !slices.Equal(got, want) {
			t.Fatal(got, "want", want)
		}
	}

	// Renamed while it downloads: still one download, of the new name.
	res, _ := m.slow(id("open"))
	m.ok("POST", "/fp/modify", "", "id", id("open"), "name", "new")
	m.status("new", "downloading")
	m.pause(true)
	_, _ = io.ReadAll(res.Body)
	paths("new")
	// Not kept any more: it no longer waits for the end of the pause.
	if err := m.d.Keep("kept"); err != nil {
		t.Fatal(err)
	}
	m.call("GET", "/fp/contents", "", "id", id("kept"), "auto", "1")
	paths("kept", "new")
	if err := m.d.Unkeep("kept"); err != nil {
		t.Fatal(err)
	}
	paths("new")
	m.pause(false)

	// Deleted while it downloads.
	res, _ = m.slow(id("gone"))
	if err := m.d.Delete(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(res.Body); err == nil {
		t.Fatal("goes on")
	}
	paths()
}

// A mounted drive must not download in a pause either, whichever app reads.
func TestPausedTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/items/1/content":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/list", "/v1.0/items/1:/exports:":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		default:
			b := make([]byte, 1<<16)
			for range 100 {
				if _, err := w.Write(b); err != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()
	var on atomic.Bool
	// Every address leads to the server above.
	direct := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}}
	c := &http.Client{Transport: metered{direct, &meter{}, on.Load, &Drive{}}}
	const google, onedrive = "http://www.googleapis.com", "http://graph.microsoft.com"
	for _, u := range []string{google + "/files/1?alt=media", onedrive + "/v1.0/items/1/content", google + "/files/1/export?mimeType=x"} {
		on.Store(false)
		res, err := c.Get(u)
		if err != nil {
			t.Fatal(u, err)
		}
		if _, err := io.ReadFull(res.Body, make([]byte, 1000)); err != nil {
			t.Fatal(u, err)
		}
		on.Store(true)
		if _, err := io.ReadAll(res.Body); !strings.Contains(fmt.Sprint(err), "paused") {
			t.Fatal(u, "goes on in a pause:", err)
		}
		res.Body.Close()
		if _, err := c.Get(u); !strings.Contains(fmt.Sprint(err), "paused") || fserrors.ShouldRetry(err) {
			t.Fatal(u, "begins in a pause:", err)
		}
		for _, u := range []string{google + "/list", onedrive + "/v1.0/items/1:/exports:"} {
			res, err = c.Get(u)
			if err != nil {
				t.Fatal("folders cannot be listed:", err)
			}
			if b, _ := io.ReadAll(res.Body); string(b) != "{}" {
				t.Fatal("folders cannot be listed")
			}
		}
	}
}

// Freeing or cancelling one file must not wait for the others that are kept.
func TestFreeInterrupts(t *testing.T) {
	m := newMac(t)
	put(t, filepath.Join(m.cloud, "a"), "1")
	put(t, filepath.Join(m.cloud, "b"), "1")
	m.children("root")
	// Its downloads take a minute.
	if err := os.WriteFile(m.helper, []byte("#!/bin/sh\n[ $1 = download ] && exec sleep 60\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a", "b"} {
		if err := m.d.Keep(f); err != nil {
			t.Fatal(err)
		}
	}
	ended := make(chan error, 1)
	go func() { ended <- m.d.tend(t.Context()) }()
	time.Sleep(300 * time.Millisecond)
	began := time.Now()
	if _, err := m.d.Free("a"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 20*time.Second {
		t.Fatal("waited", took)
	}
	if err := <-ended; err != nil {
		t.Fatal("an interruption is no problem to show:", err)
	}
	if a, _ := m.d.account(); !slices.Equal(a.Kept, []string{"b"}) {
		t.Fatal(a.Kept)
	}
}

// Resuming and "check now" ask the service at once, then every minute again.
func TestLookNow(t *testing.T) {
	n := &native{look: make(chan struct{}, 1)}
	every := make(chan time.Duration)
	go n.poll(t.Context(), every)
	if first := <-every; first < 30*time.Second {
		t.Fatal(first)
	}
	(&Drive{native: n, kick: make(chan struct{}, 1)}).Check()
	select {
	case soon := <-every:
		if soon > time.Second {
			t.Fatal(soon)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not look")
	}
	if again := <-every; again < 30*time.Second {
		t.Fatal(again)
	}
}

// A pause breaks the connection, which may be noticed before the pause itself.
func TestFetchBroken(t *testing.T) {
	m := newMac(t)
	put(t, filepath.Join(m.cloud, "a"), "123456")
	w, over, _ := m.d.unpaused(t.Context()) // as in Run
	defer over()
	_, end, err := m.d.fetching(w, "a", 6, true)
	if err != nil {
		t.Fatal(err)
	}
	m.d.setHold(true)
	defer m.d.setHold(false)
	<-w.Done()
	if err := end(3, os.ErrInvalid); err != error(errPaused) {
		t.Fatal(err)
	}
	a := m.d.Activity()
	if len(a.Transfers) != 1 || !a.Transfers[0].Paused || a.Transfers[0].Done != 3 {
		t.Fatal(a.Transfers)
	}
}

// macOS says what is here when a drive starts, also deep in folders, and all of
// it is freed with the folder around it.
func TestFreeFolder(t *testing.T) {
	m := newMac(t)
	if err := os.MkdirAll(filepath.Join(m.cloud, "a", "b", "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(m.cloud, "a", "1"), "1")
	put(t, filepath.Join(m.cloud, "a", "b", "2"), "22")
	put(t, filepath.Join(m.cloud, "a", "b", "c", "3"), "333")
	put(t, filepath.Join(m.cloud, "a", "b", "c", "4"), "4444")
	a := m.children(s(m.children("root")["a"]["id"]))
	b := m.children(s(a["b"]["id"]))
	c := m.children(s(b["c"]["id"]))
	put(t, m.helper+".here", s(b["2"]["id"])+"\n"+s(c["3"]["id"])+"\n")
	if err := m.d.native.askHere(); err != nil {
		t.Fatal(err)
	}
	folder := func(want string) {
		t.Helper()
		if es, err := m.d.List(""); err != nil || es[0].Status != want {
			t.Fatal(es, err)
		}
	}
	folder("partial")
	r, err := m.d.Free("a")
	if err != nil || r.Freed != 5 || r.Files != 2 || len(r.Skipped) != 0 {
		t.Fatal(r, err)
	}
	put(t, m.helper+".here", "")
	folder("online")
}

// A file that is asked for once comes, survives a pause, and is not kept.
func TestDownloadOnce(t *testing.T) {
	m := newMac(t)
	put(t, filepath.Join(m.cloud, "f"), "123")
	id := s(m.children("root")["f"]["id"])
	m.pause(true)
	if err := m.d.Download("f"); err != nil {
		t.Fatal(err)
	}
	es, err := m.d.List("f")
	if err != nil || !es[0].Wanted || es[0].Kept {
		t.Fatal(es, err)
	}
	if err := m.d.Cancel("f"); err != nil {
		t.Fatal("a waiting download cannot be cancelled:", err)
	}
	if es, _ = m.d.List("f"); es[0].Wanted {
		t.Fatal("still wanted")
	}
	if err := m.d.Download("f"); err != nil {
		t.Fatal(err)
	}
	m.pause(false)
	if err := m.d.tend(t.Context()); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(m.helper + ".log"); !strings.Contains(string(log), "download d "+id) {
		t.Fatal("did not ask for it:", string(log))
	}
	m.ok("GET", "/fp/contents", "", "id", id)
	if err := m.d.tend(t.Context()); err != nil {
		t.Fatal(err)
	}
	if es, _ = m.d.List("f"); es[0].Wanted || es[0].Kept || es[0].Status != "local" {
		t.Fatal(es)
	}
}
