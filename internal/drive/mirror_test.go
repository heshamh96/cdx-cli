package drive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"

	"github.com/heshamh96/cdx-cli/internal/state"
)

func contents(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		out = append(out, string(b))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func put(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newMirror(t *testing.T) (cloud, local string, sync func() error) {
	t.Helper()
	t.Setenv("CDX_HOME", t.TempDir())
	root := t.TempDir()
	cloud, local = filepath.Join(root, "m"), t.TempDir()
	a := &state.Account{Name: "d", Provider: "local", Root: root, Mirrors: []state.Mirror{{Remote: "m", Local: local}}}
	if err := state.Update(func(s *state.State) error { s.Accounts = append(s.Accounts, a); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cloud, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a", "b", "c", "d"} {
		put(t, filepath.Join(cloud, f), "original "+f)
	}
	d := &Drive{Name: "d"}
	sync = func() error { return d.syncMirrors(context.Background()) }
	if err := errors.Join(sync(), sync()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	return cloud, local, sync
}

// Both sides edit the same file: neither edit may be lost.
func TestMirrorConflictKeepsBoth(t *testing.T) {
	cloud, local, sync := newMirror(t)
	put(t, filepath.Join(cloud, "a"), "cloud edit")
	put(t, filepath.Join(local, "a"), "local edit longer")
	if err := errors.Join(sync(), sync()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{cloud, local} {
		if c := contents(t, dir); !strings.Contains(c, "cloud edit") || !strings.Contains(c, "local edit longer") {
			t.Errorf("an edit was lost in %s: %s", dir, c)
		}
	}
}

func TestMirrorDeletes(t *testing.T) {
	cloud, local, sync := newMirror(t)
	_ = os.Remove(filepath.Join(local, "a"))
	_ = os.Remove(filepath.Join(cloud, "b"))
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	want := "original c,original d"
	if c, l := contents(t, cloud), contents(t, local); c != want || l != want {
		t.Fatalf("deletes did not carry over\n cloud: %s\n local: %s", c, l)
	}
}

func TestMirrorStopsMassDelete(t *testing.T) {
	cloud, local, sync := newMirror(t)
	for _, f := range []string{"a", "b", "c"} {
		_ = os.Remove(filepath.Join(local, f))
	}
	if sync() == nil {
		t.Error("expected an error")
	}
	if c := contents(t, cloud); strings.Count(c, "original") != 4 {
		t.Fatalf("mass delete reached the cloud: %s", c)
	}
}
