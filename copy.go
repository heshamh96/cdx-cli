package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/sync"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

// place is one end of a copy: a folder in a drive or on this computer.
type place struct {
	account *state.Account // nil for this computer
	path    string
}

func parsePlace(s string) (place, error) {
	if n, p, err := target(s); err == nil {
		st, err := state.Load()
		if err != nil {
			return place{}, err
		}
		a, err := st.Get(n)
		return place{a, p}, err
	}
	// A mistyped account must not silently become a local folder.
	if n, _, ok := strings.Cut(s, ":"); ok && !strings.Contains(n, "/") {
		if _, err := os.Lstat(s); err != nil {
			return place{}, fmt.Errorf("no account called %q (see: cdx accounts)", n)
		}
	}
	p, err := filepath.Abs(s)
	return place{nil, p}, err
}

func (p place) join(name string) place { return place{p.account, path.Join(p.path, name)} }

func (p place) String() string {
	if p.account == nil {
		return p.path
	}
	return p.account.Name + ":" + p.path
}

func (p place) open(ctx context.Context) (fs.Fs, error) {
	if p.account == nil {
		return fs.NewFs(ctx, p.path)
	}
	return drive.Place(ctx, p.account, p.path)
}

// pausedPlace tells whether one of the drives is paused.
func pausedPlace(ps ...place) error {
	st, err := state.Load()
	if err != nil {
		return nil
	}
	for _, p := range ps {
		if p.account == nil {
			continue
		}
		if a, err := st.Get(p.account.Name); err == nil && a.IsPaused() {
			return fmt.Errorf("%s is paused; resume it first (cdx resume %s)", a.Name, a.Name)
		}
	}
	return nil
}

type copyResult struct {
	Files  int64  `json:"files"`
	Bytes  int64  `json:"bytes"`
	Target string `json:"target"`
}

func settle(p place) error {
	if p.account == nil || !service.Running(p.account.Name) {
		return nil
	}
	for i := 0; ; i++ {
		var s drive.Status
		if err := service.Call(p.account.Name, "GET", "/status", "", &s); err != nil {
			return err
		}
		if s.Uploading == 0 {
			return nil
		}
		if i == 600 {
			return fmt.Errorf("%s has %d changes that are not online yet; try again later", p.account.Name, s.Uploading)
		}
		time.Sleep(time.Second)
	}
}

func copyTo(ctx context.Context, from, into string, recursive, overwrite, progress bool) (*copyResult, error) {
	src, err := parsePlace(from)
	if err != nil {
		return nil, err
	}
	dst, err := parsePlace(into)
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	if err := pausedPlace(src, dst); err != nil {
		return nil, err
	}
	go func() { // a pause that begins now ends the copy too
		for ctx.Err() == nil {
			time.Sleep(time.Second)
			if err := pausedPlace(src, dst); err != nil {
				stop(fmt.Errorf("%w. Then copy again; finished files are skipped", err))
			}
		}
	}()
	// Recent edits must be online before they can be copied from there.
	if err := settle(src); err != nil {
		return nil, err
	}
	name := path.Base(src.path)
	fsrc, err := src.open(ctx)
	isFile := errors.Is(err, fs.ErrorIsFile)
	if err != nil && !isFile {
		return nil, err
	}
	if !isFile {
		if _, err := fsrc.List(ctx, ""); err != nil {
			return nil, fmt.Errorf("%s: %w", src, err)
		}
		if !recursive {
			return nil, fmt.Errorf("%s is a folder; use: cdx copy -r", src)
		}
		if name != "." && name != "/" && src.path != "" {
			dst = dst.join(name)
		}
		same := (src.account == nil && dst.account == nil) || (src.account != nil && dst.account != nil && src.account.Name == dst.account.Name)
		if same && state.Under(dst.path, src.path) {
			return nil, errors.New("a folder cannot be copied into itself")
		}
	}
	fdst, err := dst.open(ctx)
	if errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("%s is a file, not a folder", dst)
	}
	if err != nil {
		return nil, err
	}
	ctx, ci := fs.AddConfig(ctx)
	// Files already copied are skipped, so an interrupted copy can be repeated.
	// A different file with the same name is an error unless overwriting.
	ci.Immutable = !overwrite
	if st, err := state.Load(); err == nil {
		ci.Transfers = st.AtOnce()
	}
	fs.GetConfig(context.Background()).LogLevel = fs.LogLevelError // our own messages are enough
	go drive.Throttle(ctx, func() (down, up bool) { return true, true })
	ci.LowLevelRetries = 300 // rides out about ten minutes without a connection
	stats := accounting.Stats(ctx)
	if progress {
		stop := make(chan struct{})
		defer func() { close(stop); fmt.Fprint(os.Stderr, "\r\033[K") }()
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(500 * time.Millisecond):
					fmt.Fprintf(os.Stderr, "\r\033[KCopied %d files, %s", stats.GetTransfers(), size(stats.GetBytes()))
				}
			}
		}()
	}
	if isFile {
		err = operations.CopyFile(ctx, fdst, fsrc, name, name)
	} else {
		err = sync.CopyDir(ctx, fdst, fsrc, true)
	}
	if dst.account != nil && service.Running(dst.account.Name) {
		_ = service.Call(dst.account.Name, "POST", "/refresh", dst.path, nil)
	}
	// rclone can end without an error when it is interrupted.
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if errors.Is(err, fs.ErrorImmutableModified) {
		err = errors.New("different files with the same name are already there, and were left alone; use --overwrite to replace them")
	}
	return &copyResult{stats.GetTransfers(), stats.GetBytes(), dst.String()}, err
}
