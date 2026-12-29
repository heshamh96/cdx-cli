package drive

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// New files online are found also while a file is open, as during a download.
func TestCheckWhileAFileIsOpen(t *testing.T) {
	d, cloud, _ := guarded(t)
	if err := os.Mkdir(filepath.Join(cloud, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(cloud, "dir", "open"), "1")
	names := func(p string) (out []string) {
		es, err := d.List(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			out = append(out, e.Path)
		}
		return out
	}
	names("dir")
	h, err := d.vfs.OpenFile("dir/open", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(cloud, "new"), "2")
	put(t, filepath.Join(cloud, "dir", "new"), "2")
	d.Check()
	if a, b := names(""), names("dir"); !slices.Contains(a, "new") || !slices.Contains(b, "dir/new") || !slices.Contains(b, "dir/open") {
		t.Fatal(a, b)
	}
}

type hangs struct{ after, hangUp chan struct{} }

func (h hangs) Read([]byte) (int, error) { close(h.after); <-h.hangUp; return 0, io.ErrClosedPipe }
func (h hangs) Close() error             { return nil }

// A connection that brings nothing is given up, and rclone may open another.
func TestSilentConnection(t *testing.T) {
	var s streams
	b := hangs{make(chan struct{}), make(chan struct{})}
	r := &receiving{ReadCloser: b, paused: func() bool { return false }, of: &s, hangUp: func() { close(b.hangUp) }}
	s.add(r)
	got := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 1)); got <- err }()
	<-b.after
	s.drop(time.Hour)
	select {
	case err := <-got:
		t.Fatal("given up too early", err)
	case <-time.After(20 * time.Millisecond):
	}
	s.drop(0)
	if err := <-got; err != io.ErrUnexpectedEOF {
		t.Fatal(err)
	}
}

// Freeing waits until a download that it ended has let go of its file.
func TestFreeWaitsForTheDownload(t *testing.T) {
	d, cloud, _ := guarded(t)
	put(t, filepath.Join(cloud, "f"), strings.Repeat("x", 1000))
	closed := d.opened("dir/f")
	go func() { time.Sleep(150 * time.Millisecond); closed() }()
	began := time.Now()
	d.settle("other")
	if time.Since(began) > 100*time.Millisecond {
		t.Fatal("waits for something else")
	}
	if d.settle("dir"); time.Since(began) < 140*time.Millisecond || time.Since(began) > 2*time.Second {
		t.Fatal(time.Since(began))
	}
}

// A folder that is all here says so after a restart, before anybody opens it.
func TestCompleteAfterRestart(t *testing.T) {
	d, cloud, again := guarded(t)
	for _, p := range []string{"full/a", "full/sub/b", "part/a", "part/later"} {
		if err := os.MkdirAll(filepath.Join(cloud, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(cloud, p), strings.Repeat(p, 1000))
	}
	if err := os.Mkdir(filepath.Join(cloud, "full", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"full/a", "full/sub/b", "part/a"} {
		h, err := d.vfs.OpenFile(p, os.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, h); err != nil {
			t.Fatal(err)
		}
		_ = h.Close()
	}
	d.WriteDown()
	d = again()
	for range 2 {
		es, err := d.List("")
		if err != nil || len(es) != 2 || es[0].Status != "local" || es[1].Status != "partial" {
			t.Fatalf("%v %+v", err, es)
		}
	}
}

// A file that the user resumes goes on at once, though others took its place.
func TestResumedFileGoesFirst(t *testing.T) {
	d, cloud, _ := guarded(t)
	put(t, filepath.Join(cloud, "f"), "1")
	put(t, filepath.Join(cloud, "other"), "1")
	atOnce(t, 1)
	leave, err := place(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	d.mu.Lock()
	d.rest(Transfer{Path: "f", Direction: "down"})
	d.mu.Unlock()
	if err := d.ResumeFile("f"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := d.turn(ctx, "f"); err != nil {
		t.Fatal("waits behind the others:", err)
	}
	if _, err := d.turn(ctx, "other"); err == nil {
		t.Fatal("more at once than the settings allow")
	}
}
