package drive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/vfs"

	"github.com/heshamh96/cdx-cli/internal/state"
)

func guarded(t *testing.T) (d *Drive, cloud string, again func() *Drive) {
	t.Helper()
	t.Setenv("CDX_HOME", t.TempDir())
	cloud = t.TempDir()
	before := config.GetCacheDir()
	if err := config.SetCacheDir(state.CacheDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = config.SetCacheDir(before) })
	a := &state.Account{Name: "g", Provider: "local", Root: cloud, Mountpoint: t.TempDir()}
	if err := state.Update(func(s *state.State) error { s.Accounts = append(s.Accounts, a); return nil }); err != nil {
		t.Fatal(err)
	}
	again = func() *Drive {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		d, err := Open(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		d.mendAll()
		o := vfsOptions()
		if err := d.attach(vfs.New(ctx, d.fs, &o)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	return again(), cloud, again
}

func TestProgressSurvivesACrash(t *testing.T) {
	d, cloud, again := guarded(t)
	want := strings.Repeat("0123456789abcdef", 1<<20)
	put(t, filepath.Join(cloud, "big"), want)
	h, err := d.vfs.OpenFile("big", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4<<20)
	if _, err := h.Read(b); err != nil {
		t.Fatal(err)
	}
	d.WriteDown()
	had := d.have("big")
	d2 := again() // nothing was closed, as after a crash
	if m := d2.meta("big"); m == nil || m.present() < had || had == 0 {
		t.Fatalf("%+v of %d", m, had)
	}
	if !d2.isDoubted("big") {
		t.Fatal("nobody will check it")
	}
	if got, err := d2.vfs.ReadFile("big"); err != nil || string(got) != want {
		t.Fatal("different", err)
	}
	if err := d2.check(context.Background(), "big"); err != nil || d2.isDoubted("big") {
		t.Fatal(err)
	}
	_ = h.Close()
}

func TestDamagedCopyIsReplaced(t *testing.T) {
	d, cloud, _ := guarded(t)
	want := strings.Repeat("0123456789abcdef", 1<<18)
	put(t, filepath.Join(cloud, "f"), want)
	h, err := d.vfs.OpenFile("f", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.Read(make([]byte, 10))
	d.guard.open["f"] = &doubt{}
	if got, err := d.vfs.ReadFile("f"); err != nil || string(got) != want {
		t.Fatal(err)
	}
	data, _ := d.roots()
	f, err := os.OpenFile(filepath.Join(data, "f"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteAt([]byte("X"), 1000)
	_ = f.Close()
	if err := d.check(context.Background(), "f"); !errors.Is(err, errDifferent) {
		t.Fatal(err)
	}
	if d.fileStatus("f", int64(len(want))) == "local" {
		t.Fatal("still counts as here")
	}
	_ = h.Close()
	if got, err := d.vfs.ReadFile("f"); err != nil || string(got) != want {
		t.Fatal("damaged again", err)
	}
	if err := d.check(context.Background(), "f"); err != nil || d.isDoubted("f") {
		t.Fatal(err)
	}
}

func TestUnsentWorkSurvivesADamagedRecord(t *testing.T) {
	d, _, again := guarded(t)
	h, err := d.vfs.OpenFile("mine.txt", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.Write([]byte("only copy"))
	d.WriteDown()
	data, metas := d.roots()
	put(t, filepath.Join(metas, "mine.txt"), "{\"ModTi") // the power went while rclone wrote
	put(t, filepath.Join(data, "unknown.txt"), "somebody's")
	d2 := again()
	if m := d2.meta("mine.txt"); m == nil || !m.Dirty || m.Size != 9 {
		t.Fatalf("%+v", m)
	}
	if got, err := d2.vfs.ReadFile("mine.txt"); err != nil || string(got) != "only copy" {
		t.Fatal(string(got), err)
	}
	if b, err := os.ReadFile(filepath.Join(state.Home(), "recovered", "g", "unknown.txt")); err != nil || string(b) != "somebody's" {
		t.Fatal(err)
	}
}
