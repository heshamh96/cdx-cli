package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	_ "github.com/rclone/rclone/backend/drive"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/onedrive"
	_ "github.com/rclone/rclone/cmd/mount"
	_ "github.com/rclone/rclone/cmd/nfsmount"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/lib/oauthutil"

	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

// Set at release time with -ldflags. Desktop app credentials identify the app;
// they are not confidential and grant no access without a user signing in.
var googleID, googleSecret, microsoftID, microsoftSecret string

type provider struct {
	backend, suffix, id, secret string
	userURL                     string // answers with the signed-in user
}

// signInPage is what the browser shows afterwards. It must stay on one line. The
// spaces at its end fill the server's buffer, so that the page itself is sent
// before rclone closes the server.
const signInPage = `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Cloud-Drive-X</title><style>:root{color-scheme:light dark}body{margin:0;min-height:100vh;display:grid;place-items:center;font:16px/1.5 system-ui,sans-serif;background:light-dark(#f4f4f2,#17191a);color:light-dark(#1c1e1f,#ececea)}main{box-sizing:border-box;width:min(27rem,calc(100vw - 2rem));padding:2.5rem 2rem;text-align:center;background:light-dark(#fff,#1d1f21);border:1px solid light-dark(#dededb,#34383a);border-radius:16px}svg{width:56px;height:56px}h1{font-size:1.4rem;margin:1.1rem 0 .4rem}p{margin:0;color:light-dark(#5f6568,#a1a7aa);overflow-wrap:anywhere}p+p{margin-top:.8rem}</style></head><body><main>{{if .OK}}<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="11" fill="#3b82f6"/><path d="m7 12.4 3.400 3.400 6.700-7.100" fill="none" stroke="#fff" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/></svg><h1>You're signed in</h1><p>Your drive is being set up. You can close this tab and go back to Cloud-Drive-X or your terminal.</p>{{else}}<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="11" fill="#c2410c"/><path d="M12 6.500v7M12 17v.1" fill="none" stroke="#fff" stroke-width="2.200" stroke-linecap="round"/></svg><h1>Sign-in didn't finish</h1><p>{{.Description}}</p><p>Close this tab and try again in Cloud-Drive-X or your terminal.</p>{{end}}</main></body></html>{{printf "%8000s" " "}}`

const oneDriveURL = "https://graph.microsoft.com/v1.0/me/drive?$select=id,driveType"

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
	noBrowser, limited             bool
	again                          string // an account to sign in to once more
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
	a := &state.Account{Name: o.name, Provider: kind, Email: "me@example.com", CacheLimit: 10 << 30, Kept: []string{}, Root: o.root}
	if kind != "local" {
		if o.id == "" {
			o.id, o.secret = p.id, p.secret
		}
		if o.id == "" {
			return nil, errors.New("this copy of cdx was made for testing and can't sign in; install a released version, or use your own keys with --client-id and --client-secret (see docs/own-keys.md)")
		}
		params := rc.Params{"client_id": o.id, "client_secret": o.secret, "config_template": signInPage}
		opt := config.UpdateRemoteOpt{NoOutput: true}
		// Always ask which account: a browser with one account signed in would
		// otherwise use it silently.
		if kind == "onedrive" {
			// Stop after the token: rclone would take the first drive Microsoft
			// lists, which on personal accounts can be a hidden system one.
			opt.NonInteractive = true
			params["config_is_local"] = "true"
			params["auth_url"] = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize?prompt=select_account"
			// Everything this person can open, and User.Read to learn the email.
			// Some companies let only an admin approve a permission ending in
			// .All; there, --limited asks for the person's own files alone.
			a.Full = !o.limited
			params["access_scopes"] = "User.Read Files.ReadWrite.All offline_access"
			if o.limited {
				params["access_scopes"] = "User.Read Files.ReadWrite offline_access"
			}
		}
		if kind == "google" {
			params["auth_url"] = "https://accounts.google.com/o/oauth2/auth?prompt=select_account"
			params["scope"] = "drive"
			// Google Docs appear as links that open in the browser.
			params["export_formats"] = "desktop"
			if runtime.GOOS == "darwin" {
				params["export_formats"] = "webloc"
			}
		}
		fs.GetConfig(ctx).LogLevel = fs.LogLevelError // our own messages are enough
		openBrowser, finish := oauthutil.OpenURL, func(error) {}
		oauthutil.OpenURL = func(u string) error {
			finish = answerLate()
			fmt.Fprintln(os.Stderr, "cdx can see, change and delete the files in this drive, so that they work as a folder. Files and sign-in go only between this computer and the cloud service, never to us. Privacy policy: https://cdx.meta-thinking.net/privacy.html")
			if kind == "onedrive" && !o.limited {
				fmt.Fprintln(os.Stderr, "If Microsoft says that an admin must approve, press Ctrl+C and add --limited to the command: that asks for your own files only.")
			}
			if o.noBrowser || headless() {
				return signInElsewhere(u)
			}
			fmt.Fprintln(os.Stderr, "Sign in with your browser. If it doesn't open, go to:\n"+u)
			return openBrowser(u)
		}
		signedIn, err := claimSignIn(func() { config.DeleteRemote(o.name) })
		if err != nil {
			return nil, err
		}
		_, err = config.CreateRemote(ctx, o.name, p.backend, params, opt)
		signedIn()
		stopTyping()
		finish(err)
		if err != nil {
			config.DeleteRemote(o.name)
			return nil, fmt.Errorf("sign-in failed: %w", err)
		}
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		err = json.Unmarshal([]byte(config.GetValue(o.name, "token")), &tok)
		if err == nil {
			a.Email, err = fetchEmail(ctx, p.userURL, tok.AccessToken)
		}
		if err != nil {
			config.DeleteRemote(o.name)
			return nil, fmt.Errorf("signed in, but could not read the account's email: %w", err)
		}
		if kind == "onedrive" {
			var d struct{ ID, DriveType string }
			if err = getJSON(ctx, oneDriveURL, tok.AccessToken, &d); err == nil && d.ID == "" {
				err = errors.New("this account has no OneDrive")
			}
			if err != nil {
				config.DeleteRemote(o.name)
				return nil, fmt.Errorf("signed in, but could not find your OneDrive: %w", err)
			}
			config.FileSetValue(o.name, "drive_id", d.ID)
			config.FileSetValue(o.name, "drive_type", d.DriveType)
			config.SaveConfig()
		}
	}
	if o.again != "" {
		return a, nil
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

// answerLate shows the page once more. rclone closes its server the moment it
// has the answer, sometimes before the browser has the page; browsers then ask
// again at once, and would find nobody. Call it while rclone still listens: it
// takes over the port when that is free, and answers once the sign-in is over.
// finish says how that went, and waits a moment for a browser that asks late.
func answerLate() (finish func(error)) {
	var failed error
	over, quit := make(chan struct{}), make(chan struct{})
	page := template.Must(template.New("page").Parse(signInPage))
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-over:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = page.Execute(w, struct {
			OK          bool
			Description string
		}{failed == nil, "The answer was no, or it did not arrive."})
	})}
	go func() {
		for {
			if l, err := net.Listen("tcp", oauthutil.RedirectURL[len("http://"):len(oauthutil.RedirectURL)-1]); err == nil {
				_ = srv.Serve(l)
				return
			}
			select {
			case <-quit:
				return
			case <-time.After(3 * time.Millisecond):
			}
		}
	}()
	return func(err error) {
		failed = err
		close(over)
		time.Sleep(time.Second)
		close(quit)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

// loginAgain renews the sign-in of an account and keeps everything else.
func loginAgain(ctx context.Context, kind string, o loginOptions) error {
	st, err := state.Load()
	if err != nil {
		return err
	}
	old, err := st.Get(o.again)
	if err != nil {
		return err
	}
	if old.Provider != kind || kind == "local" {
		return fmt.Errorf("%s is not a %s account", o.again, kind)
	}
	o.name = "again-" + fmt.Sprint(os.Getpid())
	a, err := login(ctx, kind, o)
	if err != nil {
		return err
	}
	defer func() { config.DeleteRemote(o.name); config.SaveConfig() }()
	if a.Email != old.Email {
		return fmt.Errorf("you signed in as %s, but this drive belongs to %s; choose that account", a.Email, old.Email)
	}
	// A running drive holds the old sign-in and would write it back.
	was := service.Running(old.Name)
	if err := service.Down(old.Name); err != nil {
		return err
	}
	for _, k := range []string{"client_id", "client_secret", "access_scopes", "token"} {
		config.FileSetValue(old.Name, k, config.GetValue(o.name, k))
	}
	config.SaveConfig()
	if err := state.UpdateAccount(old.Name, func(b *state.Account) error { b.Full = a.Full; return nil }); err != nil {
		return err
	}
	if was {
		if err := service.Up(old.Name); err != nil {
			return err
		}
	}
	old.Full = a.Full
	return say(old, "Signed in to %s again", old.Name)
}

// claimSignIn makes this the only sign-in that waits for the browser: all use
// the same port. Older ones, also those left behind by an app that is gone,
// see the new claim, clean up and end. Call done once the browser has answered.
func claimSignIn(cleanup func()) (done func(), err error) {
	file := filepath.Join(state.Home(), "run", "login")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	mine := fmt.Sprint(os.Getpid(), " ", time.Now().UnixNano())
	if err := os.WriteFile(file, []byte(mine), 0o600); err != nil {
		return nil, err
	}
	for i := 0; ; i++ {
		l, err := net.Listen("tcp", oauthutil.RedirectURL[len("http://"):len(oauthutil.RedirectURL)-1])
		if err == nil {
			l.Close()
			break
		}
		if i == 25 {
			return nil, errors.New("another program is waiting for a sign-in; close it, then try again")
		}
		time.Sleep(200 * time.Millisecond)
	}
	parent := os.Getppid()
	var mu sync.Mutex // so that done never returns during a cleanup
	over := false
	go func() {
		for {
			time.Sleep(300 * time.Millisecond)
			mu.Lock()
			if over {
				mu.Unlock()
				return
			}
			now, err := os.ReadFile(file)
			newer := err == nil && string(now) != mine
			if newer || (asJSON && os.Getppid() != parent) {
				cleanup()
				stopTyping()
				fmt.Fprintln(os.Stderr, "Stopped waiting for the browser: another sign-in started, or the app was closed.")
				os.Exit(1)
			}
			mu.Unlock()
		}
	}()
	return func() { mu.Lock(); over = true; mu.Unlock() }, nil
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

func getJSON(ctx context.Context, url, token string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the service answered %s", res.Status)
	}
	return json.NewDecoder(res.Body).Decode(v)
}

func fetchEmail(ctx context.Context, url, token string) (string, error) {
	var v struct {
		User              struct{ EmailAddress string }
		Mail              string
		UserPrincipalName string
	}
	if err := getJSON(ctx, url, token, &v); err != nil {
		return "", err
	}
	for _, e := range []string{v.User.EmailAddress, v.Mail, v.UserPrincipalName} {
		if e != "" {
			return strings.ToLower(e), nil
		}
	}
	return "", errors.New("the service did not give an email")
}
