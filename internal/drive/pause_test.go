package drive

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscache/writeback"
	"github.com/rclone/rclone/vfs/vfscommon"
)

// A pause must cut off an upload of the mounted drive and send it afterwards.
func TestPauseUpload(t *testing.T) {
	opt := vfscommon.Opt
	opt.WriteBack = fs.Duration(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wb := writeback.New(ctx, &opt)
	started, cut := make(chan bool, 9), make(chan bool, 9)
	free := false
	id := wb.Add(0, "big", 1, true, func(ctx context.Context) error {
		started <- true
		if free {
			return nil
		}
		<-ctx.Done()
		cut <- true
		return ctx.Err()
	})
	wait := func(c chan bool, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(3 * time.Second):
			t.Fatal(what)
		}
	}
	d := &Drive{}
	defer d.setHold(false)
	wait(started, "the upload did not start")
	d.setHold(true)
	cancelUploads(wb)
	wait(cut, "the upload was not stopped")
	time.Sleep(200 * time.Millisecond)
	if up, waiting := wb.Stats(); len(started) != 0 || up != 0 || waiting != 1 {
		t.Fatalf("goes on during the pause: %d uploads, %d waiting", up, waiting)
	}
	free = true
	d.setHold(false)
	if err := wb.SetExpiry(id, time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	wait(started, "it did not go on")
}

func TestUnpaused(t *testing.T) {
	d := &Drive{}
	d.setHold(false)
	defer d.setHold(false)
	w, done, ok := d.unpaused(context.Background())
	defer done()
	if !ok || w.Err() != nil || !d.resumed(context.Background()) {
		t.Fatal("should not be paused")
	}
	d.setHold(true)
	select {
	case <-w.Done():
	case <-time.After(time.Second):
		t.Fatal("work goes on")
	}
	if _, _, ok := d.unpaused(context.Background()); ok {
		t.Fatal("work starts during a pause")
	}
	go func() { time.Sleep(20 * time.Millisecond); d.setHold(false) }()
	if !d.resumed(context.Background()) || d.Paused() {
		t.Fatal("does not go on")
	}
}
