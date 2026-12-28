package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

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

type provider struct {
	backend, suffix, id, secret string
	userURL                     string // answers with the signed-in user
}

func providers() map[string]provider {
	p := map[string]provider{
		"google":   {"drive", "Gdrive", googleID, googleSecret, "https://www.googleapis.com/drive/v3/about?fields=user(emailAddress)"},
		"onedrive": {"onedrive", "onedrive", microsoftID, microsoftSecret, "https://graph.microsoft.com/v1.0/me?$select=mail,userPrincipalName"},
	}
	if os.Getenv("CDX_DEV") != "" {
		p["local"] = provider{suffix: "local"}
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
	st, err := state.Load()
	if err != nil {
		return nil, err
	}
	if o.name == "" {
		// A second account of the same service becomes google2, and so on.
		o.name = kind
		for i := 2; ; i++ {
			if _, err := st.Get(o.name); err != nil {
				break
			}
			o.name = fmt.Sprint(kind, i)
		}
	}
	if err := state.ValidName(o.name); err != nil {
		return nil, err
	}
	if _, err := st.Get(o.name); err == nil {
		return nil, fmt.Errorf("account %q already exists; choose another --name", o.name)
	}
	a := &state.Account{Name: o.name, Provider: kind, Email: "me@example.com", CacheLimit: 10 << 30, Kept: []string{}, Mirrors: []state.Mirror{}, Root: o.root}
	if kind != "local" {
		if o.id == "" {
			o.id, o.secret = p.id, p.secret
		}
		if o.id == "" {
			return nil, errors.New("this build has no built-in sign-in keys; pass --client-id and --client-secret (see docs/own-keys.md)")
		}
		params := rc.Params{"client_id": o.id, "client_secret": o.secret}
		if kind == "onedrive" {
			// rclone's usual permissions plus User.Read, to learn the email.
			params["access_scopes"] = "User.Read Files.Read Files.ReadWrite Files.Read.All Files.ReadWrite.All Sites.Read.All offline_access"
		}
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
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		err := json.Unmarshal([]byte(config.GetValue(o.name, "token")), &tok)
		if err == nil {
			a.Email, err = fetchEmail(ctx, p.userURL, tok.AccessToken)
		}
		if err != nil {
			config.DeleteRemote(o.name)
			return nil, fmt.Errorf("signed in, but could not read the account's email: %w", err)
		}
	}
	if a.Mountpoint, err = driveFolder(o.folder, a.Email, p.suffix); err == nil {
		err = state.Update(func(s *state.State) error {
			for _, b := range s.Accounts {
				if b.Mountpoint == a.Mountpoint {
					return fmt.Errorf("%s is already used by the account %s", a.Mountpoint, b.Name)
				}
			}
			s.Accounts = append(s.Accounts, a)
			return nil
		})
	}
	if err != nil {
		config.DeleteRemote(o.name)
		return nil, err
	}
	return a, nil
}

// driveFolder names a drive cdx-<email>-<service>. The cdx- prefix is always
// there so it can't be mistaken for the official apps' folders.
func driveFolder(custom, email, suffix string) (string, error) {
	if custom == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		email = strings.Map(func(r rune) rune {
			if r == '/' || r == ':' || unicode.IsControl(r) {
				return '_'
			}
			return r
		}, email)
		return filepath.Join(h, "cdx-"+email+"-"+suffix), nil
	}
	p, err := filepath.Abs(custom)
	if err != nil {
		return "", err
	}
	if dir, base := filepath.Split(p); !strings.HasPrefix(base, "cdx-") {
		p = filepath.Join(dir, "cdx-"+base)
	}
	return p, nil
}

func fetchEmail(ctx context.Context, url, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the service answered %s", res.Status)
	}
	var v struct {
		User              struct{ EmailAddress string }
		Mail              string
		UserPrincipalName string
	}
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return "", err
	}
	for _, e := range []string{v.User.EmailAddress, v.Mail, v.UserPrincipalName} {
		if e != "" {
			return strings.ToLower(e), nil
		}
	}
	return "", errors.New("the service did not give an email")
}
