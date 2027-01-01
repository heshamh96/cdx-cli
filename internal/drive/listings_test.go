package drive

import (
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// A cloud that takes a question and says nothing must not hold up the drive:
// it shows what it knew, and the new answer when that comes.
func TestSilentCloud(t *testing.T) {
	defer func(p time.Duration) { patience = p }(patience)
	patience = 80 * time.Millisecond
	db, err := bolt.Open(filepath.Join(t.TempDir(), "l.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucket(answersKey); return err }); err != nil {
		t.Fatal(err)
	}
	shown := make(chan bool, 9)
	l := &listings{db: db, save: make(chan answer, 9), stale: map[string]bool{}, sent: map[string]bool{}, late: map[string]answer{}, show: func() { shown <- true }}
	go l.write()
	speak, says := make(chan bool, 1), "new"
	silent := func(r *http.Request) (*http.Response, error) {
		select {
		case <-speak:
			return said(r, []byte(says)), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	at := "https://graph.microsoft.com/v1.0/drives/D/items/D%21FOLDER/children"
	ask := func(want string) time.Duration {
		t.Helper()
		r, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, at, nil)
		began := time.Now()
		res, err := l.ask(r, silent)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != want {
			t.Fatalf("got %q, want %q", b, want)
		}
		return time.Since(began)
	}
	l.save <- answer{at, "old"}
	for i := 0; l.recall(&http.Request{Method: http.MethodGet, URL: mustURL(t, at)}) == nil; i++ {
		if i == 100 {
			t.Fatal("not saved")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ask("old")
	if took := ask("old"); took > 60*time.Millisecond {
		t.Errorf("waited %v again for a cloud that is silent", took)
	}
	speak <- true // for one of the two questions
	select {
	case <-shown:
	case <-time.After(5 * time.Second):
		t.Fatal("the new answer was not shown")
	}
	ask("new")

	// A file was just sent to this folder. The old list would hide it.
	l.changed([]byte(`{"parentReference":{"driveId":"D","id":"D!FOLDER"}}`))
	l.timer.Stop()
	says = "with the file"
	go func() { time.Sleep(4 * patience); speak <- true; speak <- true }()
	ask("with the file")
}

func TestAbout(t *testing.T) {
	for _, c := range []struct {
		url, id string
		want    bool
	}{
		{"https://www.googleapis.com/drive/v3/files?q=trashed%3Dfalse+and+%28%27abc%27+in+parents%29", "abc", true},
		{"https://www.googleapis.com/drive/v3/files?q=%27abd%27+in+parents", "abc", false},
		{"https://graph.microsoft.com/v1.0/drives/D/items/d%21f1/children?$top=1000", "D#D!F1", true},
	} {
		r, _ := http.NewRequest(http.MethodGet, c.url, nil)
		if got := about(r, c.id); got != c.want {
			t.Errorf("%s about %s: %v", strings.TrimPrefix(c.url, "https://"), c.id, got)
		}
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
