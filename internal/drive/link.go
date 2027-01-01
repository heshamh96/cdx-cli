package drive

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/lib/dircache"
)

// link knows whether the cloud can be reached. Without the internet, questions
// fail at once instead of after many tries, and all that waits goes on the
// moment it is back.
type link struct {
	mu    sync.Mutex
	site  string        // "" for the local test drive, which is always there
	back  chan struct{} // closed while the cloud can be reached
	wake  chan struct{}
	probe func(ctx context.Context) bool
}

// errOffline tells macOS to keep a change and try again later.
var errOffline = &problem{Code: "offline", Msg: "no internet connection"}

var sites = map[string]string{
	"google":   "https://www.googleapis.com/",
	"onedrive": "https://graph.microsoft.com/",
}

func newLink(provider string) *link {
	l := &link{site: sites[provider], back: make(chan struct{}), wake: make(chan struct{}, 1)}
	close(l.back)
	l.probe = l.ask
	return l
}

// ask tells whether the cloud answers. What it says does not matter.
func (l *link) ask(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodHead, l.site, nil)
	if err != nil {
		return false
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true // an old connection may be dead by now
	res, err := t.RoundTrip(r)
	if err != nil {
		return false
	}
	_ = res.Body.Close()
	return true
}

func (l *link) offline() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.back:
		return false
	default:
		return true
	}
}

// online waits until the cloud can be reached.
func (l *link) online(ctx context.Context) bool {
	if l == nil {
		return ctx.Err() == nil
	}
	l.mu.Lock()
	back := l.back
	l.mu.Unlock()
	select {
	case <-back:
		return true
	case <-ctx.Done():
		return false
	}
}

// lost looks whether the internet is gone, after a question failed.
func (l *link) lost(ctx context.Context) bool {
	if l == nil || l.site == "" {
		return false
	}
	if l.offline() {
		return true
	}
	if l.probe(ctx) || ctx.Err() != nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.back:
		l.back = make(chan struct{})
		select {
		case l.wake <- struct{}{}:
		default:
		}
	default:
	}
	return true
}

// follow looks for the internet while it is gone, and then calls back.
func (l *link) follow(ctx context.Context, gone, back func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		}
		fs.Logf(nil, "cdx: no internet")
		gone()
		for !l.probe(ctx) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
		l.mu.Lock()
		close(l.back)
		l.mu.Unlock()
		fs.Logf(nil, "cdx: the internet is back")
		back()
	}
}

// unreachable tells whether err means that the cloud was not reached.
func unreachable(err error) bool {
	var n net.Error
	return errors.Is(err, errOffline) || errors.As(err, &n)
}

// Offline tells whether the drive waits for the internet.
func (d *Drive) Offline() bool { return d.link.offline() }

func (d *Drive) followLink(ctx context.Context) {
	d.link.follow(ctx, d.holdMoves, func() {
		if d.Paused() {
			return // resuming does the same
		}
		d.Check()
		if d.cache != nil {
			d.sendWaiting()
		}
		if d.native != nil {
			d.native.signal() // macOS tries again what was refused
		}
		d.releaseMoves()
	})
}

// waitToNotify starts asking for changes only once the cloud can be reached:
// OneDrive's part of rclone gives up for good when its first question fails.
// Nobody waits for that question: a drive must also start when the cloud is
// slow, or takes questions and says nothing.
func (d *Drive) waitToNotify() {
	ft := d.fs.Features()
	notify := ft.ChangeNotify
	if notify == nil {
		return
	}
	ft.ChangeNotify = func(ctx context.Context, fn func(string, fs.EntryType), every <-chan time.Duration) {
		d.feed.mu.Lock()
		d.feed.tell = fn
		d.feed.mu.Unlock()
		go func() {
			last, ok := <-every
			if !ok {
				return
			}
			d.link.mu.Lock()
			back := d.link.back
			d.link.mu.Unlock()
			for wait := true; wait; {
				select {
				case t, ok := <-every:
					if !ok {
						return
					}
					last = t
				case <-back:
					wait = false
				case <-ctx.Done():
					return
				}
			}
			inner := make(chan time.Duration)
			defer close(inner)
			notify(ctx, fn, inner)
			for {
				select {
				case inner <- last:
				case <-ctx.Done():
					return
				}
				t, ok := <-every
				if !ok {
					return
				}
				last = t
			}
		}()
	}
}

// rememberRoot saves the one thing that rclone asks the cloud at every start,
// so that a drive also starts without the internet.
func rememberRoot(ctx context.Context, name string, f fs.Fs) {
	if _, ok := config.FileGetValue(name, "root_folder_id"); ok {
		return
	}
	dc, ok := peek[*dircache.DirCache](f, "dirCache")
	if !ok {
		return
	}
	if id, err := dc.RootID(ctx, false); err == nil && id != "" && id != "root" {
		config.FileSetValue(name, "root_folder_id", id)
		config.SaveConfig()
	}
}
