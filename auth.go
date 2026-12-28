package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	_ "github.com/rclone/rclone/backend/drive"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/onedrive"
	_ "github.com/rclone/rclone/cmd/mount"
	_ "github.com/rclone/rclone/cmd/nfsmount"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/lib/oauthutil"

	"github.com/heshamh96/cdx-cli/internal/state"
)

// Set at release time with -ldflags. Desktop app credentials identify the app;
// they are not confidential and grant no access without a user signing in.
var googleID, googleSecret, microsoftID, microsoftSecret string

type provider struct{ backend, folder, id, secret string }

func providers() map[string]provider {
	p := map[string]provider{
		"google":   {"drive", "Google Drive Desktop", googleID, googleSecret},
		"onedrive": {"onedrive", "OneDrive Desktop", microsoftID, microsoftSecret},
	}
	if os.Getenv("CDX_DEV") != "" {
		p["local"] = provider{folder: "Local Desktop"}
	}
	return p
}

func initConfig() error {
	if err := os.MkdirAll(state.Home(), 0o700); err != nil {
		return err
	}
	if err := config.SetConfigPath(state.ConfigFile()); err != nil {
		return err
	}
	configfile.Install()
	return config.SetCacheDir(state.CacheDir())
}

type loginOptions struct {
	name, folder, id, secret, root string
	noBrowser                      bool
}

func login(ctx context.Context, kind string, o loginOptions) (*state.Account, error) {
	p, ok := providers()[kind]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q: use google or onedrive", kind)
	}
	if o.name == "" {
		o.name = kind
	}
	if err := state.ValidName(o.name); err != nil {
		return nil, err
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if o.folder == "" {
		folder := p.folder
		if o.name != kind {
			folder += " (" + o.name + ")"
		}
		o.folder = filepath.Join(h, folder)
	}
	if o.folder, err = filepath.Abs(o.folder); err != nil {
		return nil, err
	}
	st, err := state.Load()
	if err != nil {
		return nil, err
	}
	for _, a := range st.Accounts {
		if a.Name == o.name {
			return nil, fmt.Errorf("account %q already exists; add another with --name", o.name)
		}
		if a.Mountpoint == o.folder {
			return nil, fmt.Errorf("%s is already used by %s", o.folder, a.Name)
		}
	}
	a := &state.Account{Name: o.name, Provider: kind, Mountpoint: o.folder, CacheLimit: 10 << 30, Kept: []string{}, Mirrors: []state.Mirror{}, Root: o.root}
	if kind != "local" {
		if o.id == "" {
			o.id, o.secret = p.id, p.secret
		}
		if o.id == "" {
			return nil, errors.New("this build has no built-in sign-in keys; pass --client-id and --client-secret (see docs/own-keys.md)")
		}
		params := rc.Params{"client_id": o.id, "client_secret": o.secret}
		if kind == "google" {
			params["scope"] = "drive"
			// Google Docs appear as links that open in the browser.
			params["export_formats"] = "desktop"
			if runtime.GOOS == "darwin" {
				params["export_formats"] = "webloc"
			}
		}
		if o.noBrowser {
			oauthutil.OpenURL = func(u string) error {
				fmt.Fprintln(os.Stderr, "Open this address in a browser on this computer:\n"+u)
				return nil
			}
		}
		if _, err := config.CreateRemote(ctx, o.name, p.backend, params, config.UpdateRemoteOpt{NoOutput: true}); err != nil {
			config.DeleteRemote(o.name)
			return nil, fmt.Errorf("sign-in failed: %w", err)
		}
	}
	return a, state.Update(func(s *state.State) error {
		s.Accounts = append(s.Accounts, a)
		return nil
	})
}
