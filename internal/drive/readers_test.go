package drive

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
)

func TestKindOf(t *testing.T) {
	for line, want := range map[string]reader{
		"/usr/bin/nautilus --gapplication-service":                            manages,
		"/nix/store/abc-nautilus-49/bin/.nautilus-wrapped":                    manages,
		"/usr/lib/thunar/Thunar --daemon":                                     manages,
		"/usr/lib/libexec/kf6/kioworker /usr/lib/qt6/plugins/kf6/kio/file.so": manages,
		"/usr/lib/libexec/kf6/kioworker /x/kf6/kio/thumbnail.so thumbnail":    previews,
		"/usr/bin/python3 /usr/bin/ranger":                                    manages,
		"python3 /usr/bin/my-thumbnailer a b":                                 previews,
		"/usr/bin/gdk-pixbuf-thumbnailer -s 256 file:///a /tmp/b":             previews,
		"/nix/store/abc/bin/.totem-video-thumbnailer-wrapped -s 256 a b":      previews,
		"/usr/lib/tumbler-1/tumblerd":                                         previews,
		"/usr/libexec/tracker-extract-3":                                      previews,
		"/usr/libexec/localsearch-3":                                          previews,
		"/usr/bin/baloo_file_extractor":                                       previews,
		"file -bL --mime-type a":                                              sniffs,
		"/usr/bin/vlc /home/me/thumbnail.mp4":                                 wants,
		"/usr/bin/eog /home/me/nautilus":                                      wants,
		"cat file":                                                            wants,
		"bash /home/me/run.sh /home/me/thumbnail.png":                         wants,
		"": wants,
	} {
		if got := kindOf(strings.Fields(line)); got != want {
			t.Errorf("%q: %d, want %d", line, got, want)
		}
	}
}

func TestDrawsPreview(t *testing.T) {
	for line, want := range map[string]bool{
		"/usr/bin/ffmpeg -i /tmp/gnome-desktop-file-to-thumbnail.mp4 -frames:v 1 /tmp/gnome-desktop-thumbnailer.png": true,
		"ffmpeg -i /home/me/a.mp4 /tmp/.gnome_desktop_thumbnail.AB12CD":                                              true,
		"ffmpeg -i /home/me/a.mp4 /home/me/.cache/thumbnails/large/x.png":                                            true,
		"ffmpeg -i /home/me/a.mp4 /home/me/thumbnails/b.mp4":                                                         false,
		"vlc /home/me/a.mp4": false,
	} {
		if got := drawsPreview(strings.Fields(line)); got != want {
			t.Errorf("%q: %v", line, got)
		}
	}
}

func TestLook(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	want := bytes.Repeat([]byte("0123456789abcdef"), 20000) // 320000 bytes
	if err := os.WriteFile(dir+"/a", want, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := fs.NewFs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	o, err := f.NewObject(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	for _, ahead := range []int64{0, 0, 200000, 1 << 30} {
		d := &Drive{}
		for _, r := range [][2]int{{0, 1}, {0, 4096}, {4096, 131072}, {65535, 2}, {65536, 65536}, {131072, 131072}, {319000, 131072}, {319999, 1}} {
			buf := make([]byte, r[1])
			n, err := d.look(ctx, o, buf, int64(r[0]), ahead)
			if w := want[r[0]:min(r[0]+r[1], len(want))]; err != nil || !bytes.Equal(buf[:n], w) {
				t.Errorf("%d+%d: %d bytes, %v", r[0], r[1], n, err)
			}
		}
	}
	if n, err := (&Drive{}).look(ctx, o, make([]byte, 10), 320000, 0); n != 0 || err == nil {
		t.Errorf("past the end: %d, %v", n, err)
	}
}
