package drive

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heshamh96/cdx-cli/internal/state"
)

func atOnce(t *testing.T, n int) {
	t.Helper()
	if err := state.Update(func(s *state.State) error { s.Parallel = n; return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestPlace(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	ctx := context.Background()
	var leave []func()
	for range 3 { // the usual number
		l, err := place(ctx)
		if err != nil {
			t.Fatal(err)
		}
		leave = append(leave, l)
	}
	short, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if _, err := place(short); err == nil {
		t.Fatal("a fourth began")
	}
	leave[1]()
	l, err := place(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A new number counts for those who wait already.
	got := make(chan func(), 1)
	go func() { l, _ := place(ctx); got <- l }()
	time.Sleep(150 * time.Millisecond)
	atOnce(t, 4)
	select {
	case more := <-got:
		more()
	case <-time.After(3 * time.Second):
		t.Fatal("the new number was not used")
	}
	leave[0]()
	leave[2]()
	l()
}

func TestShare(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	run := filepath.Join(state.Home(), "run")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	if n := (lane{"down", 0, true}).share(); n != -1 {
		t.Fatal("limited without a limit:", n)
	}
	l := lane{"down", 1000, true}
	if n := l.share(); n != 1000 {
		t.Fatal("alone:", n)
	}
	other := filepath.Join(run, "speed-down-1")
	put(t, other, "")
	if n := l.share(); n != 500 {
		t.Fatal("with another:", n)
	}
	if n := (lane{"up", 1000, true}).share(); n != 1000 {
		t.Fatal("the other direction:", n)
	}
	old := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(other, old, old); err != nil {
		t.Fatal(err)
	}
	if n := l.share(); n != 1000 {
		t.Fatal("after the other ended:", n)
	}
}

func TestEach(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	var now, most atomic.Int32
	err := (&Drive{}).each(context.Background(), make([]string, 12), func(context.Context, string) error {
		most.Store(max(most.Load(), now.Add(1)))
		time.Sleep(10 * time.Millisecond)
		now.Add(-1)
		return nil
	})
	if err != nil || most.Load() != 3 {
		t.Fatal(err, most.Load())
	}
}

// macOS is asked for a few files of a big folder at a time, and only the
// allowed number is on its way. An opened file does not wait for them.
func TestTurns(t *testing.T) {
	m := newMac(t)
	big := strings.Repeat("0123456789abcdef", 24<<20/16)
	if err := os.Mkdir(filepath.Join(m.cloud, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		put(t, filepath.Join(m.cloud, "dir", fmt.Sprintf("%02d", i)), big)
	}
	put(t, filepath.Join(m.cloud, "open"), big)
	atOnce(t, 1)
	root := m.children("root")
	dir := s(root["dir"]["id"])
	kids := m.children(dir)
	if err := state.UpdateAccount("d", func(a *state.Account) error { a.Kept = []string{"dir"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := m.d.native.bring(context.Background(), "dir"); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(m.helper + ".log")
	if n := len(strings.Fields(string(log))) - 3; n != 1+spare { // download, d and the folder
		t.Fatalf("asked for %d files: %s", n, log)
	}
	if w := m.d.Activity().Waiting; w != 20-1-spare {
		t.Fatal("waiting:", w)
	}
	first, _ := m.slow(s(kids["00"]["id"]), "auto", "1")
	defer first.Body.Close()
	second := make(chan struct{})
	go func() {
		res, _ := m.slow(s(kids["01"]["id"]), "auto", "1")
		defer res.Body.Close()
		close(second)
	}()
	opened, _ := m.slow(s(root["open"]["id"])) // fails if it has to wait
	opened.Body.Close()
	select {
	case <-second:
		t.Fatal("two at once")
	case <-time.After(300 * time.Millisecond):
	}
	if w := m.d.Activity().Waiting; w != 20-1-spare+1 {
		t.Fatal("waiting with one in line:", w)
	}
	first.Body.Close()
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("the next did not begin")
	}
}
