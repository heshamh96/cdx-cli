package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/menu"
	"github.com/heshamh96/cdx-cli/internal/service"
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

// menuHint says what GNOME Files needs before it can show markers.
func menuHint() string {
	if runtime.GOOS != "linux" || nautilusPython() || service.Host("sh", "-c", "command -v nautilus").Run() != nil {
		return ""
	}
	for _, p := range [][2]string{{"apt", "sudo apt install python3-nautilus"}, {"dnf", "sudo dnf install nautilus-python"}, {"pacman", "sudo pacman -S python-nautilus"}, {"zypper", "sudo zypper install python3-nautilus"}} {
		if service.Host("sh", "-c", "command -v "+p[0]).Run() == nil {
			return "To see which files are online in GNOME Files, run: " + p[1] + " - then: cdx menu on - and restart Files with: nautilus -q"
		}
	}
	return "To see which files are online in GNOME Files, install its Python extension support (nautilus-python)"
}

func menuCmd() *cobra.Command {
	c := &cobra.Command{Use: "menu <on|off|status>", Short: "Right-click actions in your file manager", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, args []string) error {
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
		case "status":
		default:
			err = errors.New("use on, off or status")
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
		return say(map[string]any{"menu": on, "hint": hint}, "%s", text)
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

func menuRun(ctx context.Context, action string, paths []string) (string, error) {
	into := ""
	if action == "copy" {
		var err error
		if into, err = askFolder(); err != nil || into == "" {
			return "", err
		}
		notify("Copying...")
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
		case "keep", "unkeep":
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
		return fmt.Sprintf("Freed %s. The files are still online.", size(freed)), nil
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
	if runtime.GOOS == "darwin" {
		_ = exec.Command("osascript", "-e", "on run argv", "-e", `display notification (item 1 of argv) with title "cdx"`, "-e", "end run", msg).Run()
		return
	}
	_ = service.Host("notify-send", "--app-name=cdx", "cdx", msg).Run()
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
