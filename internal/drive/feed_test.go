package drive

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestIsFeed(t *testing.T) {
	for at, want := range map[string]bool{
		"https://graph.microsoft.com/v1.0/drives/D/root/delta?token=x":        true,
		"https://graph.microsoft.com/v1.0/drives/D/root/delta(token='x')":     true,
		"https://graph.microsoft.com/v1.0/drives/D/items/I:/root/delta":       false,
		"https://graph.microsoft.com/v1.0/drives/D/root:/root/delta:/content": false,
	} {
		r, _ := http.NewRequest(http.MethodGet, at, nil)
		if isFeed(r) != want {
			t.Errorf("%s: %v", at, !want)
		}
	}
}

// When Microsoft has lost the place, rclone must go on from now and the drive
// must look at everything.
func TestLostPlace(t *testing.T) {
	d := &Drive{}
	r, _ := http.NewRequest(http.MethodGet, "https://graph.microsoft.com/v1.0/drives/D/root/delta?token=old", nil)
	res := said(r, nil)
	res.StatusCode = http.StatusGone
	d.heard(r, res)
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(b), "https://graph.microsoft.com/v1.0/drives/D/root/delta?token=latest") || !d.feed.lost {
		t.Errorf("%d %s %v", res.StatusCode, b, d.feed.lost)
	}
}

// The older way to write the link has no token that rclone would find.
func TestOldLink(t *testing.T) {
	d := &Drive{}
	r, _ := http.NewRequest(http.MethodGet, "https://graph.microsoft.com/v1.0/drives/D/root/delta?token=latest", nil)
	res := said(r, []byte(`{"value":[],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/drives/D/root/delta(token='a%2Fb')"}`))
	d.heard(r, res)
	if b, _ := io.ReadAll(res.Body); !strings.Contains(string(b), `/root/delta?token=a%2Fb"`) {
		t.Errorf("%s", b)
	}
}
