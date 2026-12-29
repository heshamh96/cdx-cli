// Package service starts cdx workers and talks to them over a private socket.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/state"
)

var (
	ErrNotRunning = errors.New("drive is not running")
	ErrSilent     = errors.New("the drive is busy and does not answer")
)

func label(a *state.Account) string { return filepath.Base(a.Mountpoint) }

// Serve runs one account in the foreground until it is told to stop.
func Serve(name string) error {
	st, err := state.Load()
	if err != nil {
		return err
	}
	a, err := st.Get(name)
	if err != nil {
		return err
	}
	if Running(name) {
		return fmt.Errorf("%s is already running", name)
	}
	sock := state.Socket(name)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return err
	}
	_ = os.Remove(sock)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := drive.Open(ctx, a)
	if err != nil {
		return err
	}
	// Finder puts "CDX - " before it.
	native, err := d.Attach(drive.Helper(), a, strings.TrimPrefix(label(a), "cdx-"))
	if err != nil {
		return err
	}
	if !native {
		if err := d.Mount(a.Mountpoint, label(a)); err != nil {
			return err
		}
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return errors.Join(err, d.Unmount())
	}
	_ = os.Chmod(sock, 0o600)
	defer os.Remove(sock)
	bookmark(a, !native) // Locations has it already
	defer bookmark(a, false)

	srv := &http.Server{Handler: handler(d, stop)}
	go srv.Serve(l)
	d.OnMove(func(account, p string) { _ = Call(account, "POST", "/refresh", p, nil) })
	ran := make(chan struct{})
	go func() { d.Run(ctx); close(ran) }()
	gone := make(chan error, 1)
	go func() { gone <- d.Wait() }()
	if exe, err := os.Executable(); err == nil && strings.Contains(exe, ".app/Contents/") {
		go whenGone(ctx, exe, 10*time.Second, 12, stop)
	}
	select {
	case <-ctx.Done():
		err = d.Unmount()
	case err = <-gone: // ejected from the file manager
	}
	d.WriteDown() // so the next start continues the downloads
	// Moves save where they are; the next start continues them.
	stop()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
	}
	_ = srv.Close()
	return err
}

// whenGone calls stop once a file has been missing for a number of looks in a
// row. People delete a Mac app by dragging it to the Trash, which must also end
// its drives; an update replaces the app within moments, and must not.
func whenGone(ctx context.Context, file string, every time.Duration, looks int, stop func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	for missing := 0; missing < looks; {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
			missing++
		} else {
			missing = 0
		}
	}
	stop()
}

// menuAction runs a right-click action. Apple's sandbox does not let the
// extension that offers them start cdx itself.
func menuAction(name string, paths []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(exe, append([]string{"menu", "run", name, "--"}, paths...)...)
	if err := c.Start(); err != nil {
		return err
	}
	go c.Wait()
	return nil
}

func handler(d *drive.Drive, stop func()) http.Handler {
	mux := http.NewServeMux()
	d.Routes(mux, menuAction)
	on := func(route string, fn func(r *http.Request, p string) (any, error)) {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			v, err := fn(r, r.URL.Query().Get("path"))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				v = map[string]string{"error": err.Error()}
			}
			_ = json.NewEncoder(w).Encode(v)
		})
	}
	ok := map[string]bool{"ok": true}
	on("GET /status", func(*http.Request, string) (any, error) { return d.Status(), nil })
	on("GET /ls", func(_ *http.Request, p string) (any, error) { return d.ListSizes(p) })
	on("POST /free", func(_ *http.Request, p string) (any, error) { return d.Free(p) })
	on("GET /exists", func(_ *http.Request, p string) (any, error) { return ok, d.Exists(p) })
	on("POST /delete", func(r *http.Request, p string) (any, error) { return ok, d.Delete(r.Context(), p) })
	on("POST /cancel", func(_ *http.Request, p string) (any, error) { return ok, d.Cancel(p) })
	on("POST /keep", func(_ *http.Request, p string) (any, error) { return ok, d.Keep(p) })
	on("POST /download", func(_ *http.Request, p string) (any, error) { return ok, d.Download(p) })
	on("POST /unkeep", func(_ *http.Request, p string) (any, error) { return ok, d.Unkeep(p) })
	on("POST /sync", func(*http.Request, string) (any, error) { d.Check(); return ok, nil })
	on("POST /rest", func(_ *http.Request, p string) (any, error) { return ok, d.PauseFile(p) })
	on("POST /unrest", func(_ *http.Request, p string) (any, error) { return ok, d.ResumeFile(p) })
	on("POST /pause", func(*http.Request, string) (any, error) { return ok, d.CheckPause() })
	on("POST /refresh", func(r *http.Request, p string) (any, error) { d.Refresh(r.Context(), p); return ok, nil })
	on("GET /trash", func(r *http.Request, _ string) (any, error) { return d.Trash(r.Context()) })
	on("POST /restore", func(r *http.Request, which string) (any, error) { return d.Restore(r.Context(), which) })
	on("GET /activity", func(*http.Request, string) (any, error) { return d.Activity(), nil })
	on("GET /migrate", func(*http.Request, string) (any, error) { return d.Moves(), nil })
	on("POST /migrate", func(_ *http.Request, job string) (any, error) { return d.AddMove(job) })
	on("POST /migrate/pause", func(_ *http.Request, id string) (any, error) { return ok, d.PauseMove(id) })
	on("POST /migrate/continue", func(_ *http.Request, id string) (any, error) { return ok, d.ContinueMove(id) })
	on("POST /migrate/cancel", func(_ *http.Request, id string) (any, error) { return ok, d.CancelMove(id) })
	on("POST /link", func(r *http.Request, p string) (any, error) {
		u, err := d.Link(r.Context(), p)
		return map[string]string{"url": u}, err
	})
	on("POST /stop", func(*http.Request, string) (any, error) {
		time.AfterFunc(100*time.Millisecond, stop)
		// Uploads get 30 seconds. A drive that hangs must not keep the user from
		// stopping it; what is not sent yet is on the disk and goes up later.
		time.AfterFunc(60*time.Second, func() { os.Exit(1) })
		return ok, nil
	})
	return mux
}

// Call sends one request to a running worker and decodes its reply into out.
func Call(name, method, route, p string, out any) error {
	err := call(name, method, route, p, out)
	if !errors.Is(err, errOlder) {
		return err
	}
	// An update left it with the older program, which doesn't know this yet.
	if err := Up(name); err != nil {
		return err
	}
	if err = call(name, method, route, p, out); errors.Is(err, errOlder) {
		return fmt.Errorf("%s finishes sending files first and then moves to the new version; try again in a moment", name)
	}
	return err
}

var (
	errOlder = errors.New("this drive runs on another version of cdx")
	// How long a drive may take to say what it is doing, which needs no internet.
	answerIn = 10 * time.Second
)

func call(name, method, route, p string, out any) error {
	limit := time.Duration(0)
	if route == "/status" || route == "/activity" || route == "/stop" {
		limit = answerIn
	}
	c := http.Client{Timeout: limit, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", state.Socket(name))
		},
	}}
	req, err := http.NewRequest(method, "http://cdx"+route+"?path="+url.QueryEscape(p), nil)
	if err != nil {
		return err
	}
	res, err := c.Do(req)
	if err != nil {
		var ne *net.OpError
		if errors.As(err, &ne) && ne.Op == "dial" {
			return fmt.Errorf("%s: %w (start it with: cdx up %s)", name, ErrNotRunning, name)
		}
		var te net.Error
		if errors.As(err, &te) && te.Timeout() {
			return fmt.Errorf("%s: %w", name, ErrSilent)
		}
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		var e struct{ Error string }
		_ = json.Unmarshal(b, &e)
		if e.Error == "" {
			return errOlder
		}
		return errors.New(e.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func Running(name string) bool {
	c, err := net.DialTimeout("unix", state.Socket(name), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func flatpakID() string { return os.Getenv("FLATPAK_ID") }

// serveCommand starts a worker. A Flatpak sandbox dies with its main process,
// so there the worker gets a sandbox of its own.
func serveCommand(name string) ([]string, error) {
	c, err := HostCommand()
	return append(c, "serve", name), err
}

// HostCommand is how the host system starts this cdx.
func HostCommand() ([]string, error) {
	if id := flatpakID(); id != "" {
		return []string{"flatpak", "run", "--command=cdx", id}, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Homebrew's stable path survives upgrades, unlike the versioned one.
	for _, p := range []string{"/opt/homebrew/bin/cdx", "/usr/local/bin/cdx", "/home/linuxbrew/.linuxbrew/bin/cdx"} {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			if e, _ := filepath.EvalSymlinks(exe); e == r {
				exe = p
			}
		}
	}
	return []string{exe}, nil
}

// Host prepares a command to run outside any Flatpak sandbox.
func Host(args ...string) *exec.Cmd {
	if flatpakID() != "" {
		args = append([]string{"flatpak-spawn", "--host"}, args...)
	}
	return exec.Command(args[0], args[1:]...)
}

// Up starts a drive. One that an older version runs is restarted, unless it
// still has changes to send. The older program could be the app's or cdx's own.
//
// Changes that wait, for a pause to end or for the internet, stay on this device
// and are sent by the new one.
func Up(name string) error {
	if err := os.MkdirAll(filepath.Join(state.Home(), "run"), 0o700); err != nil {
		return err
	}
	// The app and cdx may both want to start it.
	l, err := os.OpenFile(filepath.Join(state.Home(), "run", name+".start"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if Running(name) {
		var s drive.Status
		err := call(name, "GET", "/status", "", &s)
		if errors.Is(err, ErrSilent) { // busy, or it hangs, as older versions could
			err = call(name, "GET", "/status", "", &s)
		}
		hangs := errors.Is(err, ErrSilent)
		if !hangs && (err != nil || s.Moving > 0 || !state.Older(s.Version, state.Version)) {
			_ = os.Remove(moving(name))
			return nil
		}
		// If this is cut short, Moving tells the next one to start it again.
		if err := os.WriteFile(moving(name), nil, 0o600); err != nil {
			return err
		}
		if err := Down(name); err != nil {
			return err
		}
	}
	repairAutostart(name)
	args, err := serveCommand(name)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(state.LogFile(name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	c := Host(args...)
	c.Stdout, c.Stderr = log, log
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	deadline := time.After(45 * time.Second)
	for {
		select {
		case <-done:
			return fmt.Errorf("%s could not start: %s", name, lastLine(state.LogFile(name)))
		case <-deadline:
			return fmt.Errorf("%s is taking too long to start; see %s", name, state.LogFile(name))
		case <-time.After(150 * time.Millisecond):
			if Running(name) {
				_ = os.Remove(moving(name))
				return nil
			}
		}
	}
}

func lastLine(p string) string {
	b, _ := os.ReadFile(p)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimPrefix(lines[len(lines)-1], "Error: ")
}

func moving(name string) string { return filepath.Join(state.Home(), "run", name+".moving") }

// Moving tells whether a drive was stopped only to start it with a new version.
func Moving(name string) bool {
	_, err := os.Stat(moving(name))
	return err == nil
}

// Stop stops a drive because the user wants it. It stays stopped.
func Stop(name string) error {
	_ = os.Remove(moving(name))
	return Down(name)
}

// Down stops a drive and waits until it has ended. One that hangs is ended by
// force: what is not online yet is on the disk, and goes up after the next start.
func Down(name string) error {
	wait := patience // uploads get 30s to finish
	if err := Call(name, "POST", "/stop", "", nil); errors.Is(err, ErrNotRunning) {
		return nil
	} else if errors.Is(err, ErrSilent) {
		wait = 0
	} else if err != nil {
		return err
	}
	if ended(name, wait) {
		return nil
	}
	_ = Host("pkill", "-KILL", "-f", "cdx serve "+name+"$").Run()
	if ended(name, 5*time.Second) {
		return nil
	}
	return fmt.Errorf("%s does not stop; restart this computer to end it", name)
}

var patience = 75 * time.Second

func ended(name string, wait time.Duration) bool {
	for end := time.Now().Add(wait); Running(name); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

func unit(name string) string { return "cdx-" + name }

// Autostart registers the drive with systemd or launchd to start at login.
func Autostart(name string, on bool) error {
	h, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	args, err := serveCommand(name)
	if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		p := filepath.Join(h, "Library", "LaunchAgents", "net.meta-thinking.cdx."+name+".plist")
		if !on {
			return ignoreMissing(os.Remove(p))
		}
		return write(p, launchAgent(name, args))
	}
	p := filepath.Join(h, ".config", "systemd", "user", unit(name)+".service")
	if !on {
		_ = Host("systemctl", "--user", "disable", unit(name)).Run()
		return ignoreMissing(os.Remove(p))
	}
	if err := write(p, systemdUnit(name, args)); err != nil {
		return err
	}
	for _, a := range [][]string{{"daemon-reload"}, {"enable", unit(name)}} {
		if out, err := Host(append([]string{"systemctl", "--user"}, a...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %s", a[0], bytes.TrimSpace(out))
		}
	}
	return nil
}

// repairAutostart takes over from a program that was uninstalled, such as the
// app when only the command line stays.
func repairAutostart(name string) {
	st, err := state.Load()
	if err != nil {
		return
	}
	a, err := st.Get(name)
	h, herr := os.UserHomeDir()
	if err != nil || herr != nil || !a.Autostart {
		return
	}
	p, start, end := filepath.Join(h, ".config", "systemd", "user", unit(name)+".service"), `ExecStart="`, `"`
	if runtime.GOOS == "darwin" {
		p, start, end = filepath.Join(h, "Library", "LaunchAgents", "net.meta-thinking.cdx."+name+".plist"), "<array>\n    <string>", "</string>"
	}
	b, _ := os.ReadFile(p)
	_, rest, _ := strings.Cut(string(b), start)
	program, rest, found := strings.Cut(rest, end)
	if found && program == "flatpak" {
		_, id, _ := strings.Cut(rest, `"--command=cdx" "`)
		id, _, _ = strings.Cut(id, `"`)
		if Host("flatpak", "info", id).Run() == nil {
			return
		}
	} else if found && Host("test", "-x", program).Run() == nil {
		return
	}
	if err := Autostart(name, true); err != nil {
		fmt.Fprintln(os.Stderr, "start at login:", err)
	}
}

func systemdUnit(name string, args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = `"` + strings.ReplaceAll(a, `"`, `\"`) + `"`
	}
	// systemd needs an absolute or PATH-resolvable program, unquoted is fine.
	return fmt.Sprintf(`[Unit]
Description=cdx cloud drive (%s)
After=graphical-session.target

[Service]
ExecStart=%s
Restart=on-failure
RestartSec=15

[Install]
WantedBy=default.target
`, name, strings.Join(q, " "))
}

func launchAgent(name string, args []string) string {
	var b strings.Builder
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	for _, a := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", esc.Replace(a))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>net.meta-thinking.cdx.%s</string>
  <key>ProgramArguments</key><array>
%s  </array>
  <key>RunAtLoad</key><true/>
  <key>AssociatedBundleIdentifiers</key><string>net.meta-thinking.cloud-drive-x</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, name, b.String(), esc.Replace(state.LogFile(name)))
}

func write(p, s string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(s), 0o644)
}

func ignoreMissing(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// finderSidebar adds or removes a folder in Finder's sidebar.
const finderSidebar = `ObjC.import("Foundation"); ObjC.import("CoreServices");
ObjC.bindFunction("LSSharedFileListCreate", ["void*", ["void*", "void*", "void*"]]);
ObjC.bindFunction("LSSharedFileListCopySnapshot", ["id", ["void*", "void*"]]);
ObjC.bindFunction("LSSharedFileListItemCopyResolvedURL", ["id", ["id", "unsigned int", "void*"]]);
ObjC.bindFunction("LSSharedFileListItemCopyDisplayName", ["id", ["id"]]);
ObjC.bindFunction("LSSharedFileListItemRemove", ["int", ["void*", "id"]]);
ObjC.bindFunction("LSSharedFileListInsertItemURL", ["void*", ["void*", "void*", "void*", "void*", "id", "void*", "void*"]]);
function run(argv) {
  const list = $.LSSharedFileListCreate(null, $.kLSSharedFileListFavoriteItems, null);
  const items = $.LSSharedFileListCopySnapshot(list, null);
  let found = false;
  for (let i = 0; i < items.count; i++) {
    const item = items.objectAtIndex(i);
    const url = $.LSSharedFileListItemCopyResolvedURL(item, 3, null); // no prompts, no mounting
    // An unmounted drive leads nowhere; then only its name tells.
    const name = ObjC.unwrap($.LSSharedFileListItemCopyDisplayName(item));
    if (url.isNil() ? name !== argv[1].split("/").pop() : ObjC.unwrap(url.path) !== argv[1]) continue;
    if (argv[0] === "on") found = true; else $.LSSharedFileListItemRemove(list, item);
  }
  if (argv[0] === "on" && !found)
    $.LSSharedFileListInsertItemURL(list, $.kLSSharedFileListItemLast, null, null, $.NSURL.fileURLWithPathIsDirectory(argv[1], true), null, null);
}`

// bookmark shows the drive in the sidebar of the file manager.
func bookmark(a *state.Account, on bool) {
	if runtime.GOOS == "darwin" {
		if os.Getenv("CDX_DEV") != "" {
			return // tests must not touch the real sidebar
		}
		word := map[bool]string{true: "on", false: "off"}[on]
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "osascript", "-l", "JavaScript", "-e", finderSidebar, word, a.Mountpoint).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "sidebar: %v %s\n", err, out)
		}
		return
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return
	}
	p := filepath.Join(h, ".config", "gtk-3.0", "bookmarks")
	uri := (&url.URL{Scheme: "file", Path: a.Mountpoint}).String()
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), uri) {
		return
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" && l != uri && !strings.HasPrefix(l, uri+" ") {
			lines = append(lines, l)
		}
	}
	// Linux file managers list mounted drives by themselves, so only entries
	// made by earlier versions are taken out here.
	_ = write(p, strings.Join(lines, "\n")+"\n")
}
