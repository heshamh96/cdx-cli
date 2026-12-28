// Package menu adds cdx actions to the right-click menus of file managers.
package menu

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type Action struct{ ID, Label string }

var Actions = []Action{
	{"free", "Free up space"},
	{"keep", "Always keep on this device"},
	{"unkeep", "Stop keeping on this device"},
	{"link", "Copy sharing link"},
	{"copy", "Copy to another drive..."},
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func shell(cmd []string, id string) string {
	q := make([]string, len(cmd))
	for i, c := range cmd {
		q[i] = quote(c)
	}
	return strings.Join(q, " ") + " menu run " + id + " \"$@\""
}

//go:embed markers.py
var markers string

// icons are the markers' pictures: a cloud, a check, a filled check when kept, and an arrow.
var icons = map[string]string{
	"online":    `<circle cx="8" cy="8" r="8" fill="#fff"/><path d="M4.6 11.5a2.3 2.3 0 0 1-.2-4.6 3.4 3.4 0 0 1 6.6-.5 2.6 2.6 0 0 1 .3 5.1z" fill="none" stroke="#1a73e8" stroke-width="1.4"/>`,
	"partial":   `<circle cx="8" cy="8" r="8" fill="#fff"/><path d="M4.6 11.5a2.3 2.3 0 0 1-.2-4.6 3.4 3.4 0 0 1 6.6-.5 2.6 2.6 0 0 1 .3 5.1z" fill="#1a73e8"/>`,
	"local":     `<circle cx="8" cy="8" r="7.5" fill="#fff" stroke="#1e8e3e"/><path d="M4.5 8.3 7 10.8l4.6-5" fill="none" stroke="#1e8e3e" stroke-width="1.8"/>`,
	"kept":      `<circle cx="8" cy="8" r="8" fill="#1e8e3e"/><path d="M4.5 8.3 7 10.8l4.6-5" fill="none" stroke="#fff" stroke-width="1.8"/>`,
	"uploading": `<circle cx="8" cy="8" r="8" fill="#1a73e8"/><path d="M8 12V4.5M4.8 7.6 8 4.4l3.2 3.2" fill="none" stroke="#fff" stroke-width="1.6"/>`,
}

type file struct {
	path, body string
	mode       os.FileMode
}

// files lists everything to install. cmd is how the host starts cdx.
func files(home string, cmd []string, nautilusPython bool) []file {
	var out []file
	add := func(mode os.FileMode, body string, parts ...string) {
		out = append(out, file{filepath.Join(append([]string{home}, parts...)...), body, mode})
	}
	if runtime.GOOS == "darwin" {
		for _, a := range Actions {
			dir := []string{"Library", "Services", "cdx " + strings.TrimSuffix(a.Label, "...") + ".workflow", "Contents"}
			add(0o644, macInfo(a), append(dir, "Info.plist")...)
			add(0o644, macWorkflow(shell(cmd, a.ID)), append(dir, "document.wflow")...)
		}
		return out
	}
	share := []string{".local", "share"}
	at := func(p ...string) []string { return append(append([]string{}, share...), p...) }
	if nautilusPython {
		add(0o644, nautilusExtension(cmd), at("nautilus-python", "extensions", "cdx.py")...)
	}
	// Each file manager loads these only if its Python support is installed.
	for dir, fm := range map[string]string{"nautilus-python": "Nautilus", "nemo-python": "Nemo", "caja-python": "Caja"} {
		add(0o644, strings.ReplaceAll(markers, "@FM@", fm), at(dir, "extensions", "cdx_markers.py")...)
	}
	for name, body := range icons {
		add(0o644, `<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 16 16">`+body+"</svg>\n", at("icons", "hicolor", "scalable", "emblems", "emblem-cdx-"+name+".svg")...)
	}
	kde := "[Desktop Entry]\nType=Service\nMimeType=all/all;\nX-KDE-Submenu=cdx\nX-KDE-ServiceTypes=KonqPopupMenu/Plugin\nActions="
	var kdeActions string
	for _, a := range Actions {
		script := "#!/bin/sh\nexec " + shell(cmd, a.ID) + "\n"
		run := filepath.Join(home, ".local", "share", "cdx", "menu", a.ID)
		add(0o755, script, at("cdx", "menu", a.ID)...)
		label := strings.TrimSuffix(a.Label, "...")
		if !nautilusPython {
			add(0o755, script, at("nautilus", "scripts", "cdx", label)...)
		}
		add(0o755, script, ".config", "caja", "scripts", "cdx", label)
		add(0o644, fmt.Sprintf("[Nemo Action]\nName=cdx: %s\nExec=\"%s\" %%F\nSelection=notnone\nExtensions=any;\nQuote=double\n", a.Label, run), at("nemo", "actions", "cdx-"+a.ID+".nemo_action")...)
		kde += a.ID + ";"
		kdeActions += fmt.Sprintf("\n[Desktop Action %s]\nName=%s\nExec=\"%s\" %%F\n", a.ID, a.Label, run)
	}
	add(0o755, kde+"\n"+kdeActions, at("kio", "servicemenus", "cdx.desktop")...)
	return out
}

func On(home string, cmd []string, nautilusPython bool) error {
	if err := Off(home); err != nil {
		return err
	}
	for _, f := range files(home, cmd, nautilusPython) {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(f.path, []byte(f.body), f.mode); err != nil {
			return err
		}
	}
	return nil
}

func Off(home string) error {
	var errs []error
	for _, np := range []bool{true, false} {
		for _, f := range files(home, nil, np) {
			if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			// Drop folders made only for cdx; Remove refuses if not empty.
			for d := filepath.Dir(f.path); strings.Contains(filepath.Base(d), "cdx") || filepath.Base(d) == "Contents" || filepath.Base(d) == "menu"; d = filepath.Dir(d) {
				_ = os.Remove(d)
			}
		}
	}
	return errors.Join(errs...)
}

func Installed(home string) bool {
	for _, np := range []bool{true, false} {
		if _, err := os.Stat(files(home, nil, np)[0].path); err == nil {
			return true
		}
	}
	return false
}

// nautilusExtension shows the menu only inside cdx drives.
func nautilusExtension(cmd []string) string {
	var items, py []string
	for _, a := range Actions {
		items = append(items, fmt.Sprintf("(%q, %q)", a.ID, a.Label))
	}
	for _, c := range cmd {
		py = append(py, fmt.Sprintf("%q", c))
	}
	return `import json, os, subprocess
from gi.repository import GObject, Nautilus

CMD = [` + strings.Join(py, ", ") + `]
ACTIONS = [` + strings.Join(items, ", ") + `]


def drives():
    try:
        with open(os.path.expanduser("~/.config/cdx/state.json")) as f:
            return [a["mountpoint"] for a in json.load(f)["accounts"]]
    except (OSError, ValueError, KeyError):
        return []


class CdxMenu(GObject.GObject, Nautilus.MenuProvider):
    def get_file_items(self, *args):
        paths = [f.get_location().get_path() for f in args[-1]]
        roots = drives()
        if not paths or not all(p and any(p == r or p.startswith(r + "/") for r in roots) for p in paths):
            return []
        top = Nautilus.MenuItem(name="Cdx::top", label="cdx")
        sub = Nautilus.Menu()
        top.set_submenu(sub)
        for action, label in ACTIONS:
            item = Nautilus.MenuItem(name="Cdx::" + action, label=label)
            item.connect("activate", lambda _, a=action: subprocess.Popen(CMD + ["menu", "run", a] + paths))
            sub.append_item(item)
        return [top]
`
}

var xml = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

const plistHead = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
`

func macInfo(a Action) string {
	return plistHead + `<dict><key>NSServices</key><array><dict>
<key>NSMenuItem</key><dict><key>default</key><string>cdx: ` + xml.Replace(a.Label) + `</string></dict>
<key>NSMessage</key><string>runWorkflowAsService</string>
<key>NSRequiredContext</key><dict><key>NSApplicationIdentifier</key><string>com.apple.finder</string></dict>
<key>NSSendFileTypes</key><array><string>public.item</string></array>
</dict></array></dict></plist>
`
}

func macWorkflow(script string) string {
	return plistHead + `<dict>
<key>AMApplicationBuild</key><string>523</string><key>AMApplicationVersion</key><string>2.10</string><key>AMDocumentVersion</key><string>2</string>
<key>actions</key><array><dict><key>action</key><dict>
<key>AMAccepts</key><dict><key>Container</key><string>List</string><key>Optional</key><true/><key>Types</key><array><string>com.apple.cocoa.string</string></array></dict>
<key>AMActionVersion</key><string>2.0.3</string>
<key>AMProvides</key><dict><key>Container</key><string>List</string><key>Types</key><array><string>com.apple.cocoa.string</string></array></dict>
<key>ActionBundlePath</key><string>/System/Library/Automator/Run Shell Script.action</string>
<key>ActionName</key><string>Run Shell Script</string>
<key>ActionParameters</key><dict><key>COMMAND_STRING</key><string>` + xml.Replace(script) + `</string><key>CheckedForUserDefaultShell</key><true/><key>inputMethod</key><integer>1</integer><key>shell</key><string>/bin/sh</string><key>source</key><string></string></dict>
<key>BundleIdentifier</key><string>com.apple.RunShellScript</string><key>CFBundleVersion</key><string>2.0.3</string>
<key>Class Name</key><string>RunShellScriptAction</string>
<key>InputUUID</key><string>7B0C6E0B-6C1B-4A7E-9C55-0D1E6B7C1A01</string><key>OutputUUID</key><string>7B0C6E0B-6C1B-4A7E-9C55-0D1E6B7C1A02</string><key>UUID</key><string>7B0C6E0B-6C1B-4A7E-9C55-0D1E6B7C1A03</string>
</dict></dict></array>
<key>connectors</key><dict/>
<key>workflowMetaData</key><dict>
<key>serviceInputTypeIdentifier</key><string>com.apple.Automator.fileSystemObject</string>
<key>serviceApplicationBundleID</key><string>com.apple.finder</string>
<key>serviceOutputTypeIdentifier</key><string>com.apple.Automator.nothing</string>
<key>workflowTypeIdentifier</key><string>com.apple.Automator.servicesMenu</string>
</dict></dict></plist>
`
}
