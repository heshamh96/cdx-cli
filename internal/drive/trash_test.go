package drive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
)

type fakeGoogle struct {
	fs.Fs
	client *http.Client
}

func TestGoogleTrash(t *testing.T) {
	gone := map[string]bool{"F": true, "in": true, "a": true, "b1": true, "b2": true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.Trim(r.URL.Path, "/")
		switch {
		case r.Method == http.MethodPatch:
			b, _ := io.ReadAll(r.Body)
			if string(b) != `{"trashed":false}` || !gone[id] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"message":"File not found"}}`)
				return
			}
			delete(gone, id)
			_, _ = io.WriteString(w, `{}`)
		case id == "P":
			_, _ = io.WriteString(w, `{"name":"Papers","parents":["root"]}`)
		case id == "":
			if q := r.URL.Query().Get("q"); !strings.Contains(q, "trashed = true") {
				t.Error(q)
			}
			all := []map[string]any{
				{"id": "F", "name": "Trip", "mimeType": "application/vnd.google-apps.folder", "explicitlyTrashed": true, "parents": []string{"root"}},
				{"id": "in", "name": "one.jpg", "size": "5", "explicitlyTrashed": false, "parents": []string{"F"}},
				{"id": "a", "name": "a.txt", "size": "12", "explicitlyTrashed": true, "parents": []string{"P"}},
				{"id": "b1", "name": "b", "explicitlyTrashed": true, "parents": []string{"root"}},
				{"id": "b2", "name": "b", "explicitlyTrashed": true, "parents": []string{"root"}},
			}
			var some []map[string]any
			for _, f := range all {
				if gone[f["id"].(string)] {
					some = append(some, f)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": some})
		default:
			_, _ = io.WriteString(w, `{"name":"My Drive"}`)
		}
	}))
	defer srv.Close()
	d, _, _ := guarded(t)
	d.fs, d.provider, d.cloudAt = &fakeGoogle{d.fs, srv.Client()}, "google", srv.URL
	ctx := context.Background()
	l, err := d.Trash(ctx)
	if err != nil || len(l.Items) != 4 || !l.All || !l.Restores {
		t.Fatalf("%+v %v", l, err)
	}
	for _, i := range l.Items {
		if i.ID == "a" && (i.Folder != "Papers" || i.Size != 12) || i.ID == "F" && (!i.Dir || i.Size != -1 || i.Folder != "") {
			t.Fatalf("%+v", i)
		}
	}
	if _, err := d.Restore(ctx, "Papers/a.txt"); err != nil || gone["a"] {
		t.Fatal(err)
	}
	if _, err := d.Restore(ctx, "b"); err == nil || !strings.Contains(err.Error(), "b1, b2") && !strings.Contains(err.Error(), "b2, b1") {
		t.Fatal(err)
	}
	if _, err := d.Restore(ctx, "b2"); err != nil || gone["b2"] || !gone["b1"] {
		t.Fatal(err)
	}
	if _, err := d.Restore(ctx, "nothing"); err == nil {
		t.Fatal("restored nothing")
	}
}
