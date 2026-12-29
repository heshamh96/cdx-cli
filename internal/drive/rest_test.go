package drive

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heshamh96/cdx-cli/internal/state"
)

func TestPauseFile(t *testing.T) {
	m := newMac(t)
	began := time.Now()
	big := strings.Repeat("0123456789abcdef", 24<<20/16)
	put(t, filepath.Join(m.cloud, "big"), big)
	id := s(m.children("root")["big"]["id"])
	if m.d.PauseFile("big") == nil || m.d.ResumeFile("none") == nil {
		t.Fatal("nothing to pause")
	}
	if err := m.d.Download("big"); err != nil {
		t.Fatal(err)
	}
	res, got := m.slow(id, "auto", "1")
	if err := m.d.PauseFile("big"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(res.Body); err == nil {
		t.Fatal("goes on")
	}
	_ = got
	a := since(m.d.Activity(), began)
	if len(a.Transfers) != 1 || !a.Transfers[0].Rested || !a.Transfers[0].Paused || len(a.Recent) != 0 {
		t.Fatalf("%+v", a)
	}
	if code, p := m.call("GET", "/fp/contents", "", "id", id, "auto", "1"); code == 200 || p["code"] != "paused" {
		t.Fatal("macOS goes on by itself", code)
	}
	if code, p := m.call("GET", "/fp/why", "", "id", id); code == 200 || p["code"] != "paused" {
		t.Fatal(code, p)
	}
	if acc, _ := m.d.account(); len(acc.Resting) != 1 || !acc.IsWanted("big") {
		t.Fatal("a restart would forget it")
	}
	if err := m.d.ResumeFile("big"); err != nil {
		t.Fatal(err)
	}
	if r := m.ok("GET", "/fp/contents", "", "id", id, "auto", "1"); r["raw"] != big {
		t.Fatal("different")
	}
	if a := since(m.d.Activity(), began); len(a.Transfers) != 0 || len(a.Recent) != 1 || a.Recent[0].Error != "" {
		t.Fatalf("%+v", a)
	}
	if acc, _ := m.d.account(); len(acc.Resting) != 0 {
		t.Fatal(acc.Resting)
	}
}

func TestCancelPausedFile(t *testing.T) {
	m := newMac(t)
	began := time.Now()
	put(t, filepath.Join(m.cloud, "big"), strings.Repeat("0123456789abcdef", 24<<20/16))
	id := s(m.children("root")["big"]["id"])
	_ = m.d.Download("big")
	res, _ := m.slow(id, "auto", "1")
	if err := m.d.PauseFile("big"); err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(res.Body)
	if err := m.d.Cancel("big"); err != nil {
		t.Fatal(err)
	}
	if a := since(m.d.Activity(), began); len(a.Transfers) != 0 || len(a.Recent) != 0 {
		t.Fatalf("%+v", a)
	}
	if acc, _ := m.d.account(); acc.IsWanted("big") {
		t.Fatal("comes back")
	}
}

func TestHistory(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	now := time.Now()
	h := openHistory("a")
	h.add([]Transfer{{Path: "old", Direction: "down", Ended: now.AddDate(0, 0, -4)}, {Path: "x", Direction: "down", Ended: now.Add(-time.Hour)}})
	h.add([]Transfer{{Path: "x", Direction: "down", Ended: now}, {Path: "x", Direction: "up", Ended: now.AddDate(0, 0, -2)}})
	if l := History("a"); len(l) != 2 || !l[0].Ended.Equal(now) || l[1].Direction != "up" {
		t.Fatalf("%+v", l)
	}
	if err := state.Update(func(s *state.State) error { s.HistoryDays = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	if l := History("a"); len(l) != 1 {
		t.Fatalf("%+v", l)
	}
}

func TestOutermost(t *testing.T) {
	now := time.Now()
	l := outermost([]Trashed{{ID: "1", Parent: "F", Deleted: now}, {ID: "F", Parent: "root", Deleted: now.Add(time.Second)}, {ID: "2", Parent: "root", Deleted: now.Add(time.Minute)}})
	if len(l) != 2 || l[0].ID != "2" || l[1].ID != "F" {
		t.Fatalf("%+v", l)
	}
}

// since leaves out what other tests downloaded; rclone counts for all.
func since(a *Activity, t time.Time) *Activity {
	a.Recent = slices.DeleteFunc(a.Recent, func(r Transfer) bool { return r.Ended.Before(t) })
	return a
}
