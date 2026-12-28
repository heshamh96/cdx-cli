package drive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rclone/rclone/cmd/bisync"
	"github.com/rclone/rclone/fs"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// syncMirrors runs two-way sync for the folders that also exist as ordinary
// local folders. If both sides changed a file, both versions are kept, and a
// run that would delete over half of the files stops instead.
func (d *Drive) syncMirrors(ctx context.Context) error {
	a, err := d.account()
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range a.Mirrors {
		d.set("Syncing "+m.Local, nil)
		if err := d.syncMirror(ctx, a, m); err != nil {
			errs = append(errs, fmt.Errorf("syncing %s: %w", m.Local, err))
		}
	}
	return errors.Join(errs...)
}

func (d *Drive) syncMirror(ctx context.Context, a *state.Account, m state.Mirror) error {
	// A missing folder (unplugged disk) must not look like "everything deleted".
	if _, err := os.Stat(m.Local); err != nil {
		return err
	}
	root := Remote(a)
	if a.Provider == "local" {
		root += "/"
	}
	remote, err := fs.NewFs(ctx, root+m.Remote)
	if err != nil {
		return err
	}
	if err := remote.Mkdir(ctx, ""); err != nil {
		return err
	}
	local, err := fs.NewFs(ctx, m.Local)
	if err != nil {
		return err
	}
	opt := &bisync.Options{
		MaxDelete:          50,
		CheckSync:          bisync.CheckSyncTrue,
		CreateEmptySrcDirs: true,
		Resilient:          true,
		Recover:            true,
		ConflictResolve:    bisync.PreferNone,
		ConflictLoser:      bisync.ConflictLoserNumber,
		Workdir:            filepath.Join(state.CacheDir(), "mirrors", a.Name),
		Compare:            bisync.CompareOpt{Size: true, Modtime: true},
	}
	// Any resync mode makes rclone merge everything again with the newest file
	// winning, so it must only be set for the first run.
	if !m.Ready {
		opt.Resync, opt.ResyncMode = true, bisync.PreferNewer
	}
	if st, err := state.Load(); err == nil {
		var ci *fs.ConfigInfo
		ctx, ci = fs.AddConfig(ctx)
		ci.Transfers = st.AtOnce()
	}
	if err := bisync.Bisync(ctx, remote, local, opt); err != nil {
		return err
	}
	if m.Ready {
		return nil
	}
	return state.UpdateAccount(a.Name, func(a *state.Account) error {
		for i := range a.Mirrors {
			if a.Mirrors[i].Local == m.Local {
				a.Mirrors[i].Ready = true
			}
		}
		return nil
	})
}
