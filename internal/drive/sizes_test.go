package drive

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFolderSizes(t *testing.T) {
	m := newMac(t)
	for _, p := range []string{"a/b/c", "empty"} {
		if err := os.MkdirAll(filepath.Join(m.cloud, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(m.cloud, "top"), "1")
	put(t, filepath.Join(m.cloud, "a/x"), "12")
	put(t, filepath.Join(m.cloud, "a/b/y"), "123")
	put(t, filepath.Join(m.cloud, "a/b/c/z"), "1234")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.d.mu.Lock()
	m.d.running = ctx
	m.d.mu.Unlock()
	want := func(p string, sizes map[string]int64) {
		t.Helper()
		var got map[string]int64
		for range 100 {
			es, err := m.d.ListSizes(p)
			if err != nil {
				t.Fatal(err)
			}
			got = map[string]int64{}
			same := true
			for _, e := range es {
				got[e.Path] = e.Size
				same = same && sizes[e.Path] == e.Size
			}
			if same && len(got) == len(sizes) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s: %v, want %v", p, got, sizes)
	}
	want("", map[string]int64{"a": 9, "empty": 0, "top": 1})
	want("a", map[string]int64{"a/b": 7, "a/x": 2})
	want("a/b", map[string]int64{"a/b/c": 4, "a/b/y": 3})
}
