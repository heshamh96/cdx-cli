package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/menu"
	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

func menuOn() error {
	h, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if drive.Helper() != "" {
		return menu.Off(h) // Finder gets them from the app
	}
	cmd, err := service.HostCommand()
	if err != nil {
		return err
	}
	return menu.On(h, cmd, nautilusPython())
}

func nautilusPython() bool {
	return service.Host("sh", "-c", "ls /usr/lib*/nautilus/extensions-4/libnautilus-python.so /usr/lib/*/nautilus/extensions-4/libnautilus-python.so 2>/dev/null | grep -q .").Run() == nil
}

// menuRefresh picks up a new version of cdx, or an add-on installed since.
func menuRefresh() {
	if h, err := os.UserHomeDir(); err == nil && menu.Installed(h) {
		if err := menuOn(); err != nil {
			fmt.Fprintln(os.Stderr, "right-click menu:", err)
		}
	}
}

// filesReload quits GNOME Files if it started before its add-ons were last
// changed: it keeps running after its windows are closed, and reads them only
// when it starts. It is left alone while a window is open or it is busy with
// files, and prints "wait" then. Its list of open windows can't be used: it
// still names the last one after that is closed.
const filesReload = `p=$(pgrep -o -x -u "$(id -u)" nautilus) || exit 0
d=$HOME/.local/share/nautilus-python/extensions
changed=$(stat -c %Y "$d/cdx.py" "$d/cdx_markers.py" 2>/dev/null | sort -n | tail -1)
[ -n "$changed" ] || exit 0
age=$(ps -o etimes= -p "$p") || exit 0
[ $(($(date +%s) - age)) -lt "$changed" ] || exit 0
windows=$(gdbus call --session --dest org.gnome.Nautilus --object-path /org/gnome/Nautilus/window --method org.freedesktop.DBus.Introspectable.Introspect 2>/dev/null) || exit 0
busy=$(gdbus call --session --dest org.gnome.SessionManager --object-path /org/gnome/SessionManager --method org.gnome.SessionManager.IsInhibited 1 2>/dev/null)
case "$busy$windows" in "(false,)"*'node name="'[0-9]*) echo wait ;; "(false,)"*) nautilus -q 2>/dev/null ;; *) echo wait ;; esac`

// menuReload brings the current menu into a GNOME Files that is running, as
// soon as that disturbs nobody.
func menuReload(ctx context.Context) {
	for runtime.GOOS == "linux" {
		out, err := service.Host("sh", "-c", filesReload).Output()
		if err != nil || strings.TrimSpace(string(out)) != "wait" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// addOns are the packages that let GNOME Files load markers, by package manager.
var addOns = [][]string{
	{"apt-get", "install", "-y", "python3-nautilus"},
	{"dnf", "install", "-y", "nautilus-python"},
	{"pacman", "-S", "--noconfirm", "python-nautilus"},
	{"zypper", "--non-interactive", "install", "python3-nautilus"},
}

// addOn is the command that installs what GNOME Files lacks, or nil.
func addOn() (cmd []string, missing bool) {
	if runtime.GOOS != "linux" || nautilusPython() || service.Host("sh", "-c", "command -v nautilus").Run() != nil {
		return nil, false
	}
	for _, c := range addOns {
		if service.Host("sh", "-c", "command -v "+c[0]).Run() == nil {
			return c, true
		}
	}
	return nil, true
}

func menuHint() string {
	cmd, missing := addOn()
	switch {
	case !missing:
		return ""
	case cmd == nil:
		return "GNOME Files needs its Python extension support (nautilus-python) to show which files are online"
	}
	return "GNOME Files needs a small add-on to show which files are online. Install it with: cdx menu setup"
}

// menuSetup installs the add-on, after the system has asked for the password.
func menuSetup() error {
	cmd, missing := addOn()
	if missing {
		if cmd == nil {
			return errors.New(menuHint())
		}
		how := "pkexec" // asks in a window
		if service.Host("sh", "-c", "command -v pkexec").Run() != nil {
			how = "sudo"
		}
		c := service.Host(append([]string{how}, cmd...)...)
		c.Stdin = os.Stdin
		var out strings.Builder
		c.Stdout, c.Stderr = &out, &out
		if err := c.Run(); err != nil {
			if code := c.ProcessState.ExitCode(); how == "pkexec" && (code == 126 || code == 127) {
				return errors.New("nothing was installed, because the password was not given")
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			return fmt.Errorf("could not install the add-on: %s", lines[len(lines)-1])
		}
		if !nautilusPython() {
			return errors.New("the add-on was installed, but GNOME Files does not have it")
		}
	}
	if err := menuOn(); err != nil {
		return err
	}
	if missing {
		_ = service.Host("nautilus", "-q").Run() // it loads add-ons only when it starts
	}
	return nil
}

func menuCmd() *cobra.Command {
	c := &cobra.Command{Use: "menu <on|off|status|setup>", Short: "Right-click actions in your file manager", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		switch args[0] {
		case "on":
			err = menuOn()
		case "off":
			if err = menu.Off(h); err == nil && drive.Helper() != "" {
				err = errors.New("on this Mac the actions are part of the drive and can't be turned off")
			}
		case "setup":
			err = menuSetup()
		case "status":
		default:
			err = errors.New("use on, off, status or setup")
		}
		if err != nil {
			return err
		}
		on := menu.Installed(h) || drive.Helper() != ""
		word := map[bool]string{true: "on", false: "off"}[on]
		hint := ""
		if on {
			hint = menuHint()
		}
		text := "Right-click actions are " + word
		if hint != "" {
			text += "\n" + hint
		}
		return say(map[string]any{"menu": on, "hint": hint, "setup": strings.HasSuffix(hint, "cdx menu setup"), "fixed": drive.Helper() != ""}, "%s", text)
	}}
	c.AddCommand(&cobra.Command{Use: "run <action> <path>...", Hidden: true, Args: cobra.MinimumNArgs(2), RunE: func(c *cobra.Command, args []string) error {
		msg, err := menuRun(c.Context(), args[0], args[1:])
		if err != nil {
			notify(err.Error())
			return err
		}
		if msg != "" {
			notify(msg)
			fmt.Println(msg)
		}
		return nil
	}})
	return c
}

// deletePaths removes files here and online, and says where they went. All
// paths are checked before the first one is deleted.
func deletePaths(paths []string) (string, error) {
	st, err := state.Load()
	if err != nil {
		return "", err
	}
	type item struct{ account, path string }
	var items []item
	where := ""
	for _, p := range paths {
		n, rel, err := target(p)
		if err != nil {
			return "", err
		}
		if rel == "" {
			return "", errors.New("the drive itself cannot be deleted")
		}
		if a, err := st.Get(n); err == nil {
			bin := map[string]string{"google": "the trash in Google Drive", "onedrive": "the recycle bin in OneDrive"}[a.Provider]
			if where != "" && !strings.Contains(where, bin) {
				bin = where + " or " + bin
			} else if where != "" {
				bin = where
			}
			where = bin
		}
		if err := service.Call(n, "GET", "/exists", rel, nil); err != nil {
			return "", err
		}
		items = append(items, item{n, rel})
	}
	for _, i := range items {
		if err := service.Call(i.account, "POST", "/delete", i.path, nil); err != nil {
			return "", err
		}
	}
	if where == "" {
		where = "the trash online"
	}
	return where, nil
}

// confirmDelete asks in a window. Without one, nothing may be deleted.
func confirmDelete(paths []string) (bool, error) {
	what := fmt.Sprintf("%d items", len(paths))
	if len(paths) == 1 {
		_, rel, err := target(paths[0])
		if err != nil {
			return false, err
		}
		what = "“" + filepath.Base(rel) + "”"
	}
	title, text := "Delete "+what+"?", "This deletes it from this device and from the cloud. You can restore it from the trash online."
	if len(paths) > 1 {
		text = "This deletes them from this device and from the cloud. You can restore them from the trash online."
	}
	if answer, ok, err := drive.Window("ask", title, text, "Delete"); ok {
		return answer == "yes", err
	}
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("osascript", "-e", "on run argv", "-e", "tell current application to activate",
			"-e", `display alert (item 1 of argv) message (item 2 of argv) as critical buttons {"Cancel", "Delete"} default button "Cancel" cancel button "Cancel"`, "-e", "end run", title, text).Output()
		return err == nil && strings.Contains(string(out), "Delete"), nil
	}
	for _, t := range [][]string{
		{"zenity", "--question", "--no-markup", "--icon=user-trash", "--title=Cloud-Drive-X", "--text=" + title + "\n\n" + text, "--ok-label=Delete", "--cancel-label=Cancel", "--default-cancel"},
		{"kdialog", "--title", "Cloud-Drive-X", "--warningcontinuecancel", title + "\n\n" + text, "--continue-label", "Delete"},
	} {
		if service.Host("sh", "-c", "command -v "+t[0]).Run() == nil {
			return service.Host(t...).Run() == nil, nil
		}
	}
	return false, errors.New("install zenity or kdialog to confirm, or use: cdx delete")
}

func menuRun(ctx context.Context, action string, paths []string) (string, error) {
	into := ""
	if action == "copy" {
		var err error
		if into, err = askFolder(); err != nil || into == "" {
			return "", err
		}
		notify("Copying...")
	}
	if action == "delete" {
		if yes, err := confirmDelete(paths); err != nil || !yes {
			return "", err
		}
		where, err := deletePaths(paths)
		if err != nil {
			return "", err
		}
		return "Deleted. You can restore it from " + where + ".", nil
	}
	var freed, files int64
	var links []string
	for _, p := range paths {
		if action == "copy" {
			r, err := copyTo(ctx, p, into, true, false, false)
			if err != nil {
				return "", err
			}
			files += r.Files
			continue
		}
		n, rel, err := target(p)
		if err != nil {
			return "", errors.New("this only works on files inside a cdx drive")
		}
		switch action {
		case "free":
			var r drive.FreeResult
			err = service.Call(n, "POST", "/free", rel, &r)
			freed += r.Freed
		case "download", "keep", "unkeep":
			err = service.Call(n, "POST", "/"+action, rel, nil)
		case "link":
			var r struct{ URL string }
			err = service.Call(n, "POST", "/link", rel, &r)
			links = append(links, r.URL)
		default:
			err = fmt.Errorf("unknown action %q", action)
		}
		if err != nil {
			return "", err
		}
	}
	switch action {
	case "free":
		if freed == 0 {
			return "Nothing to free here. It is online only already.", nil
		}
		return fmt.Sprintf("Freed %s. The files are still online.", size(freed)), nil
	case "download":
		return "Downloading. You can open this offline when it is done.", nil
	case "keep":
		return "This will stay on this device.", nil
	case "unkeep":
		return "This can be freed again.", nil
	case "copy":
		return fmt.Sprintf("Copied %d files to %s", files, into), nil
	}
	text := strings.Join(links, "\n")
	if err := clipboard(text); err != nil {
		return text, nil
	}
	return "Sharing link copied. Anyone with it can view.", nil
}

func notify(msg string) {
	if _, ok, _ := drive.Window("notify", msg); ok {
		return
	}
	if runtime.GOOS == "darwin" {
		_ = exec.Command("osascript", "-e", "on run argv", "-e", `display notification (item 1 of argv) with title "cdx"`, "-e", "end run", msg).Run()
		return
	}
	name, icon := "cdx", "folder-remote"
	if os.Getenv("FLATPAK_ID") == appID {
		name, icon = "Cloud-Drive-X", appID
	}
	_ = service.Host("notify-send", "--app-name="+name, "--icon="+icon, name, msg).Run()
}

func clipboard(s string) error {
	tools := [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "-ib"}}
	if runtime.GOOS == "darwin" {
		tools = [][]string{{"pbcopy"}}
	}
	err := errors.New("no clipboard tool")
	for _, t := range tools {
		c := service.Host(t...)
		c.Stdin = strings.NewReader(s)
		if err = c.Run(); err == nil {
			return nil
		}
	}
	return err
}

// askFolder returns "" when the person cancels.
func askFolder() (string, error) {
	if dir, ok, err := drive.Window("folder", "Copy to"); ok {
		return dir, err
	}
	tools := [][]string{{"zenity", "--file-selection", "--directory", "--title=Copy to"}, {"kdialog", "--getexistingdirectory", "."}}
	if runtime.GOOS == "darwin" {
		tools = [][]string{{"osascript", "-e", `POSIX path of (choose folder with prompt "Copy to")`}}
	}
	for _, t := range tools {
		if service.Host("sh", "-c", "command -v "+t[0]).Run() != nil {
			continue
		}
		out, err := service.Host(t...).Output()
		if err != nil {
			return "", nil
		}
		return strings.TrimSpace(string(out)), nil
	}
	return "", errors.New("install zenity or kdialog to choose a folder, or use: cdx copy")
}
