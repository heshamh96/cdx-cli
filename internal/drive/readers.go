package drive

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/ranges"
)

// Looking at a folder must not download it. File managers read the start of
// files to learn what they are, and other programs read whole files to draw a
// preview or to search in them, though nobody asked for the file.
type reader int

const (
	wants    reader = iota // opens the file for somebody
	manages                // a file manager: looks at the start, or copies all of it
	sniffs                 // only tells what kind of file it is
	previews               // draws small pictures or fills a search index
)

const (
	lookHead  = 256 << 10
	lookWhole = 8 << 20
)

// mayLook is how far into a file a reader gets without the file being
// downloaded. Some file managers draw previews themselves, of files that aren't
// big, which looks just like a copy. Both get such a file without it staying here.
func mayLook(kind reader, size int64) int64 {
	if kind == sniffs || size <= lookWhole {
		return lookWhole
	}
	return lookHead
}

var managers = []string{
	"nautilus", "org.gnome.nautilus", "nemo", "nemo-desktop", "caja", "thunar", "dolphin", "pcmanfm", "pcmanfm-qt",
	"kioworker", "kioslave", "kioslave5", "kdeinit5", "plasmashell", "krusader", "konqueror", "doublecmd", "spacefm",
	"io.elementary.files", "cosmic-files", "xdg-desktop-portal", "xdg-desktop-portal-gnome", "xdg-desktop-portal-gtk",
	"xdg-desktop-portal-kde", "gvfsd", "yazi", "ranger", "lf", "nnn", "vifm", "mc", "joshuto",
}

// kindOf judges a program by its command line. Names of files in it do not
// count, or a video called "thumbnail" could not be played.
func kindOf(args []string) reader {
	name := func(s string) string { // NixOS wraps programs: .nautilus-wrapped
		s = strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(path.Base(s)), "."), "-wrapped")
		return strings.TrimSuffix(s, "_")
	}
	if len(args) == 0 {
		return wants
	}
	names := []string{name(args[0])}
	if n := names[0]; len(args) > 1 && (strings.HasPrefix(n, "kio") || strings.HasPrefix(n, "python") || slices.Contains([]string{"sh", "bash", "perl", "kdeinit5"}, n)) {
		names = append(names, name(args[1])) // what it runs
	}
	kind := wants
	for _, n := range names {
		switch {
		case strings.Contains(n, "thumbnail"), strings.HasPrefix(n, "tumbler"), strings.HasPrefix(n, "tracker-"),
			strings.HasPrefix(n, "localsearch"), strings.HasPrefix(n, "baloo"), n == "updatedb", n == "recollindex":
			return previews
		case n == "file":
			kind = sniffs
		case slices.Contains(managers, n):
			kind = manages
		}
	}
	return kind
}

// drawsPreview knows the jobs desktops give to any program that can read a kind
// of file, such as ffmpeg, by where the picture goes or what the file is called.
func drawsPreview(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		for _, sign := range []string{"gnome-desktop-file-to-thumbnail", "desktop_thumbnail", "/.cache/thumbnails/"} {
			if strings.Contains(a, sign) {
				return true
			}
		}
		return false
	})
}

// commandLines gives those of a program and of the ones that started it. pid
// may be that of a thread. A Flatpak does not see the programs of the system.
const commandLines = `p=$1; for i in 1 2 3; do tr '\0' '\037' < /proc/$p/cmdline; echo; p=$(sed -n 's/^PPid:[^0-9]*//p' /proc/$p/status); [ "${p:-0}" -gt 1 ] || break; done`

func identify(ctx context.Context, pid uint32) reader {
	args := []string{"/bin/sh", "-c", commandLines, "sh", strconv.Itoa(int(pid))}
	if _, err := os.Stat("/.flatpak-info"); err == nil {
		args = append([]string{"flatpak-spawn", "--host"}, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, args[0], args[1:]...).Output()
	kind := wants
	for i, line := range strings.Split(string(out), "\n") {
		args := strings.FieldsFunc(line, func(r rune) bool { return r == '\037' })
		k := kindOf(args)
		if drawsPreview(args) {
			k = previews
		}
		// What a file manager starts opens files for the user, but a helper of a
		// program that draws previews does the same as that program.
		if i == 0 || k == previews {
			kind = max(kind, k)
		}
	}
	return kind
}

type readers struct {
	mu     sync.Mutex
	known  map[uint32]known
	blocks map[looked][]byte
	order  []looked // oldest first
}

type known struct {
	kind reader
	at   time.Time
}

func (r *readers) who(ctx context.Context, pid uint32) reader {
	if pid == 0 {
		return wants
	}
	r.mu.Lock()
	k, ok := r.known[pid]
	r.mu.Unlock()
	if ok && time.Since(k.at) < 5*time.Second { // numbers are given out again
		return k.kind
	}
	k = known{identify(ctx, pid), time.Now()}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil || len(r.known) > 500 {
		r.known = map[uint32]known{}
	}
	r.known[pid] = k
	return k.kind
}

// looked is a piece of a file that was only looked at.
type looked struct {
	path    string
	modTime time.Time
	size, n int64
}

const (
	lookSize = 64 << 10
	maxLooks = 512
)

// look reads from an online file without downloading the file. It asks for as
// much as up to ahead at once, for what is read next.
func (d *Drive) look(ctx context.Context, o fs.Object, buf []byte, off, ahead int64) (int, error) {
	size := o.Size()
	if off >= size {
		return 0, io.EOF
	}
	buf = buf[:min(int64(len(buf)), size-off)]
	first, last := off/lookSize, (off+int64(len(buf))-1)/lookSize
	key := func(n int64) looked { return looked{o.Remote(), o.ModTime(ctx), size, n} }
	r := &d.readers
	have := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		for n := first; n <= last; n++ {
			b, ok := r.blocks[key(n)]
			if !ok {
				return false
			}
			if from := n * lookSize; from < off {
				copy(buf, b[off-from:])
			} else {
				copy(buf[from-off:], b)
			}
		}
		return true
	}
	if have() {
		return len(buf), nil
	}
	last = max(last, (min(ahead, size)-1)/lookSize)
	end := min((last+1)*lookSize, size)
	in, err := o.Open(ctx, &fs.RangeOption{Start: first * lookSize, End: end - 1})
	if err != nil {
		return 0, err
	}
	data := make([]byte, end-first*lookSize)
	_, err = io.ReadFull(in, data)
	if err := closing(in, err); err != nil {
		return 0, err
	}
	r.mu.Lock()
	if r.blocks == nil {
		r.blocks = map[looked][]byte{}
	}
	for n := first; n <= last; n++ {
		at := (n - first) * lookSize
		if _, ok := r.blocks[key(n)]; !ok {
			r.order = append(r.order, key(n))
		}
		r.blocks[key(n)] = data[at:min(at+lookSize, int64(len(data)))]
	}
	for len(r.order) > maxLooks {
		delete(r.blocks, r.order[0])
		r.order = r.order[1:]
	}
	r.mu.Unlock()
	return copy(buf, data[off-first*lookSize:]), nil
}

func closing(c io.Closer, err error) error {
	if e := c.Close(); err == nil {
		return e
	}
	return err
}

// here tells whether part of a file is on this device already.
func (d *Drive) here(p string, off, n, size int64) bool {
	n = min(n, size-off)
	return n <= 0 || d.cache.Exists(p) && d.cache.Item(p).HasRange(ranges.Range{Pos: off, Size: n})
}

// previewLater makes desktops try a refused preview again, once the file is
// here. They remember for good what failed, under a hash of the address.
func (d *Drive) previewLater(p string) {
	home, err := os.UserHomeDir()
	if err != nil || d.mnt == nil {
		return
	}
	time.AfterFunc(8*time.Second, func() { // after it was written
		failed, _ := filepath.Glob(filepath.Join(home, ".cache/thumbnails/fail/*", failedPreview(filepath.Join(d.mnt.MountPoint, p))))
		for _, f := range failed {
			_ = os.Remove(f)
		}
	})
}

func failedPreview(p string) string {
	var uri strings.Builder
	uri.WriteString("file://")
	for _, c := range []byte(p) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()&=+$,/:@", c) >= 0 {
			uri.WriteByte(c)
		} else {
			fmt.Fprintf(&uri, "%%%02X", c)
		}
	}
	return fmt.Sprintf("%x.png", md5.Sum([]byte(uri.String())))
}
