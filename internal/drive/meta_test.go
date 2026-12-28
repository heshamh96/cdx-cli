package drive

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// rclone writes these files in place. Reading one at that moment must not look
// like a file without changes.
func TestReadMetaWhileWritten(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m")
	body := []byte(`{"ModTime":"2026-01-01T00:00:00Z","Size":5,"Rs":[{"Pos":0,"Size":5}],"Dirty":true}`)
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	stop, ended := make(chan bool), make(chan bool)
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			default:
				_ = os.WriteFile(p, body, 0o600)
				time.Sleep(3 * time.Millisecond)
			}
		}
	}()
	bad, until := 0, time.Now().Add(2*time.Second)
	for time.Now().Before(until) {
		if m := readMeta(p); m == nil || !m.Dirty {
			bad++
		}
	}
	close(stop)
	<-ended
	if bad > 0 {
		t.Fatalf("missed a change %d times", bad)
	}
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if readMeta(p) != nil || readMeta(p+"x") != nil {
		t.Fatal("damaged and missing files have no answer")
	}
}
