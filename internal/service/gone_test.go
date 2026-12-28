package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStopsWhenTheAppIsDeleted(t *testing.T) {
	app := filepath.Join(t.TempDir(), "cdx")
	put := func() {
		if err := os.WriteFile(app, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	put()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go whenGone(ctx, app, 20*time.Millisecond, 20, func() { close(stopped) })
	still := func(what string, d time.Duration) {
		t.Helper()
		select {
		case <-stopped:
			t.Fatal("stopped", what)
		case <-time.After(d):
		}
	}
	still("while the app is there", 600*time.Millisecond)
	os.Remove(app)
	still("during an update", 100*time.Millisecond)
	put()
	still("after an update", 600*time.Millisecond)
	os.Remove(app)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("still running after the app was deleted")
	}
}
