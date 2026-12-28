package drive

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// The limits are for the whole computer, but every drive runs in a process of
// its own. They agree through small files, which a crash leaves free.

var turnstile = make(chan struct{}, 1) // one of those who wait here looks for a place

// place waits until fewer files than the settings allow are being downloaded.
func place(ctx context.Context) (leave func(), err error) {
	select {
	case turnstile <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-turnstile }()
	if err := os.MkdirAll(filepath.Join(state.Home(), "run"), 0o700); err != nil {
		return nil, err
	}
	for {
		st, err := state.Load()
		if err != nil {
			return nil, err
		}
		for i := range st.AtOnce() {
			f, err := os.OpenFile(filepath.Join(state.Home(), "run", fmt.Sprintf("download-%d", i+1)), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return nil, err
			}
			if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				return func() { _ = f.Close() }, nil
			}
			_ = f.Close()
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// lane is a direction with a speed limit.
type lane struct {
	name string
	max  int64 // for all processes together; 0 = none
	busy bool
}

// share is what this process may use now: all of the limit, divided by those
// who send or receive at the moment.
func (l lane) share() int64 {
	mine := filepath.Join(state.Home(), "run", fmt.Sprintf("speed-%s-%d", l.name, os.Getpid()))
	if l.busy && l.max > 0 {
		now := time.Now()
		if os.Chtimes(mine, now, now) != nil {
			_ = os.WriteFile(mine, nil, 0o600)
		}
	} else {
		_ = os.Remove(mine)
	}
	if l.max <= 0 {
		return -1
	}
	n := int64(1) // counted even when idle, as it may begin any time
	all, _ := filepath.Glob(filepath.Join(state.Home(), "run", "speed-"+l.name+"-*"))
	for _, f := range all {
		if f == mine {
			continue
		}
		if i, err := os.Stat(f); err == nil && time.Since(i.ModTime()) < 4*time.Second {
			n++
		} else if err == nil && time.Since(i.ModTime()) > time.Minute {
			_ = os.Remove(f) // its process is gone
		}
	}
	return max(l.max/n, 1)
}

// Throttle holds this process to the speed limits until ctx ends. moving tells
// whether it downloads or uploads.
func Throttle(ctx context.Context, moving func() (down, up bool)) {
	now := fs.BwPair{Tx: -1, Rx: -1}
	for {
		if st, err := state.Load(); err == nil {
			var down, up bool
			if st.MaxDown > 0 || st.MaxUp > 0 {
				down, up = moving()
			}
			want := fs.BwPair{
				Rx: fs.SizeSuffix(lane{"down", st.MaxDown, down}.share()),
				Tx: fs.SizeSuffix(lane{"up", st.MaxUp, up}.share()),
			}
			if want != now {
				accounting.TokenBucket.SetBwLimit(want)
				now = want
			}
		}
		select {
		case <-ctx.Done():
			lane{name: "down"}.share()
			lane{name: "up"}.share()
			return
		case <-time.After(time.Second):
		}
	}
}

// moving tells whether anything is on its way down or up.
func (d *Drive) moving() (down, up bool) {
	a := d.Activity()
	for _, t := range a.Transfers {
		down = down || t.Direction == "down" && !t.Paused
		up = up || t.Direction == "up"
	}
	for _, j := range a.Moves {
		if strings.EqualFold(j.State, "moving") {
			down, up = true, true
		}
	}
	return down, up
}
