package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

var versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

const (
	releases = "https://github.com/heshamh96/"
	appID    = "net.meta_thinking.CloudDriveX"
	// Only an app signed by Meta Thinking's Apple account may replace this one.
	ourApp = `anchor apple generic and identifier "net.meta-thinking.cloud-drive-x" and certificate leaf[subject.OU] = "8F8J75N967"`
)

// updateInfo is what the app shows. How says who can install a new version:
// "app", "flatpak" and "self" (the single program) are done here, "brew" by
// Homebrew, "" by hand.
type updateInfo struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
	How       string `json:"how"`
	News      string `json:"news"`
}

// bundle is the Mac app this program is part of, or "".
func bundle(exe string) string {
	if app, _, ok := strings.Cut(exe, ".app/Contents/"); ok {
		return app + ".app"
	}
	return ""
}

func installedBy() (how, repo, exe string, err error) {
	if id := os.Getenv("FLATPAK_ID"); id != "" {
		if id == appID {
			return "flatpak", "Cloud-Drive-X", "", nil
		}
		return "flatpak", "cdx-cli", "", nil
	}
	if exe, err = os.Executable(); err != nil {
		return
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if app := bundle(exe); app != "" {
		for _, p := range []string{"/opt/homebrew", "/usr/local"} {
			if _, err := os.Stat(p + "/Caskroom/cloud-drive-x"); err == nil && filepath.Dir(app) == "/Applications" {
				return "brew", "Cloud-Drive-X", exe, nil
			}
		}
		return "app", "Cloud-Drive-X", exe, nil
	}
	switch {
	case strings.Contains(exe, "/Cellar/"):
		how = "brew"
	case !strings.HasPrefix(exe, "/nix/"): // Nix keeps its programs read-only
		how = "self"
	}
	return how, "cdx-cli", exe, nil
}

// latest reads the version from the address that GitHub sends visitors to.
func latest(ctx context.Context, repo string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "HEAD", releases+repo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		return "", errors.New("can't look for a new version; check your internet connection")
	}
	res.Body.Close()
	v := strings.TrimPrefix(path.Base(res.Header.Get("Location")), "v")
	if !versionRE.MatchString(v) {
		return "", errors.New("can't look for a new version right now; try again later")
	}
	return v, nil
}

func checkUpdate(ctx context.Context) (u updateInfo, err error) {
	how, repo, _, err := installedBy()
	if err != nil {
		return u, err
	}
	v, err := latest(ctx, repo)
	if err != nil {
		return u, err
	}
	u = updateInfo{Current: version, Latest: v, How: how, News: releases + repo + "/releases/tag/v" + v, Available: version != "dev" && state.Older(version, v)}
	// The update address gets a version a little after GitHub shows it.
	if u.Available && how == "flatpak" {
		if in, there, err := flatpakVersions(); err != nil {
			return u, err
		} else if in == there {
			u.Available = false
		}
	}
	return u, nil
}

// flatpakPlace is where this Flatpak is installed and where it came from.
func flatpakPlace() (scope, origin string, err error) {
	id := os.Getenv("FLATPAK_ID")
	for _, scope := range []string{"--user", "--system"} {
		if out, err := service.Host("flatpak", "info", scope, "--show-origin", id).Output(); err == nil {
			return scope, strings.TrimSpace(string(out)), nil
		}
	}
	return "", "", errors.New("Flatpak doesn't know where this app came from; install it again from the website")
}

func flatpakVersions() (installed, offered string, err error) {
	scope, origin, err := flatpakPlace()
	if err != nil {
		return "", "", err
	}
	id := os.Getenv("FLATPAK_ID")
	a, err := service.Host("flatpak", "info", scope, "--show-commit", id).Output()
	if err != nil {
		return "", "", errors.New("Flatpak could not tell the installed version")
	}
	b, err := service.Host("flatpak", "remote-info", scope, "--show-commit", origin, id).Output()
	if err != nil {
		return "", "", errors.New("can't reach the update address; try again later")
	}
	return strings.TrimSpace(string(a)), strings.TrimSpace(string(b)), nil
}

func updateFlatpak() error {
	scope, _, err := flatpakPlace()
	if err != nil {
		return err
	}
	out, err := service.Host("flatpak", "update", scope, "-y", "--noninteractive", os.Getenv("FLATPAK_ID")).CombinedOutput()
	if err != nil {
		return fmt.Errorf("Flatpak could not install the update: %s", lastLine(out))
	}
	in, there, err := flatpakVersions()
	if err == nil && in != there {
		err = errors.New("Flatpak did not install the update; try again later")
	}
	return err
}

func lastLine(b []byte) string {
	l := strings.Split(strings.TrimSpace(string(b)), "\n")
	return l[len(l)-1]
}

// updateApp puts the new version in the place of the app. Everything is
// prepared and checked beside it first, so the swap is two renames.
func updateApp(ctx context.Context, app, v string) error {
	if strings.Contains(app, "/AppTranslocation/") || strings.HasPrefix(app, "/Volumes/") {
		return errors.New("move Cloud-Drive-X to the Applications folder first, then open it from there")
	}
	dir, err := os.MkdirTemp(filepath.Dir(app), ".cloud-drive-x-update-")
	if err != nil {
		return errors.New("this Mac account may not change the app; ask its administrator, or download the new version from cdx.meta-thinking.net")
	}
	defer os.RemoveAll(dir)
	arch := "arm64"
	if runtime.GOARCH == "amd64" {
		arch = "x64"
	}
	zip := filepath.Join(dir, "new.zip")
	if err := fetch(ctx, fmt.Sprintf("%sCloud-Drive-X/releases/download/v%s/Cloud-Drive-X-%[2]s-mac-%s.zip", releases, v, arch), zip); err != nil {
		return err
	}
	fresh := filepath.Join(dir, "new")
	if err := exec.CommandContext(ctx, "/usr/bin/ditto", "-x", "-k", zip, fresh).Run(); err != nil {
		return errors.New("the download is damaged; try again")
	}
	next := filepath.Join(fresh, "Cloud-Drive-X.app")
	if err := checkApp(ctx, next, v); err != nil {
		return err
	}
	old := filepath.Join(dir, "old.app")
	if err := os.Rename(app, old); err != nil {
		return fmt.Errorf("macOS did not let the app be replaced: %w", err)
	}
	if err := os.Rename(next, app); err != nil {
		return errors.Join(fmt.Errorf("the update could not be put in place: %w", err), os.Rename(old, app))
	}
	return nil
}

// checkApp makes sure a download is ours, whole, and the version we asked for.
func checkApp(ctx context.Context, app, v string) error {
	if err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", "-R="+ourApp, app).Run(); err != nil {
		return errors.New("the download was not signed by Meta Thinking, so it was not installed")
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", filepath.Join(app, "Contents", "Info.plist")).Output()
	if err != nil || strings.TrimSpace(string(out)) != v {
		return errors.New("the download is not the expected version, so it was not installed")
	}
	return nil
}

// updateSelf replaces the single cdx program, such as on a server. The release's
// list of checksums tells whether the download is whole.
func updateSelf(ctx context.Context, exe, v string) error {
	dir, err := os.MkdirTemp(filepath.Dir(exe), ".cdx-update-")
	if err != nil {
		return fmt.Errorf("you may not change %s; run: sudo %[1]s update", exe)
	}
	defer os.RemoveAll(dir)
	name := fmt.Sprintf("cdx-%s-linux-%s.tar.gz", v, runtime.GOARCH)
	if runtime.GOOS == "darwin" {
		name = fmt.Sprintf("cdx-%s-mac-%s.zip", v, map[string]string{"arm64": "arm64", "amd64": "x64"}[runtime.GOARCH])
	}
	from, file, sums := releases+"cdx-cli/releases/download/v"+v+"/", filepath.Join(dir, name), filepath.Join(dir, "SHA256SUMS")
	if err := errors.Join(fetch(ctx, from+"SHA256SUMS", sums), fetch(ctx, from+name, file)); err != nil {
		return err
	}
	if err := checkSum(file, sums); err != nil {
		return err
	}
	// Both kinds have the program at the top. bsdtar on a Mac reads zip files too.
	if out, err := exec.CommandContext(ctx, "tar", "-xf", file, "-C", dir, "cdx").CombinedOutput(); err != nil {
		return fmt.Errorf("the download could not be opened: %s", lastLine(out))
	}
	next := filepath.Join(dir, "cdx")
	if out, err := exec.CommandContext(ctx, next, "--version").Output(); err != nil || strings.TrimSpace(string(out)) != "cdx version "+v {
		return errors.New("the download does not run on this computer, so it was not installed")
	}
	return os.Rename(next, exe)
}

// checkSum compares a file with its line in a list made by sha256sum.
func checkSum(file, list string) error {
	b, err := os.ReadFile(list)
	if err != nil {
		return err
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if w := strings.Fields(l); len(w) == 2 && strings.TrimPrefix(w[1], "*") == filepath.Base(file) && w[0] == hex.EncodeToString(h.Sum(nil)) {
			return nil
		}
	}
	return errors.New("the download is damaged, so it was not installed; try again")
}

func fetch(ctx context.Context, url, to string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.New("the download didn't start; check your internet connection")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the download is not there yet (%s); try again later", res.Status)
	}
	f, err := os.Create(to)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, res.Body)
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.New("the download stopped before it was finished; try again")
	}
	return nil
}

// tell shows one message per new version, however often it is looked for.
func tell(v string) {
	file := filepath.Join(state.Home(), "run", "told-version")
	if b, _ := os.ReadFile(file); string(b) == v {
		return
	}
	if os.MkdirAll(filepath.Dir(file), 0o700) == nil && os.WriteFile(file, []byte(v), 0o600) == nil {
		notify("Version " + v + " is ready. Open Cloud-Drive-X to update.")
	}
}

func updateCmd() *cobra.Command {
	var only, message bool
	c := &cobra.Command{Use: "update", Short: "Install the newest version, or look for one with --check", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		u, err := checkUpdate(c.Context())
		if err != nil {
			return err
		}
		if !u.Available {
			return say(u, "cdx %s is up to date", version)
		}
		if only {
			if message && (u.How == "app" || u.How == "flatpak") {
				tell(u.Latest)
			}
			return say(u, "Version %s is ready; you have %s. Install it with: cdx update\nWhat's new: %s", u.Latest, version, u.News)
		}
		switch u.How {
		case "flatpak":
			err = updateFlatpak()
		case "app":
			var exe string
			if _, _, exe, err = installedBy(); err == nil {
				err = updateApp(c.Context(), bundle(exe), u.Latest)
			}
		case "self":
			var exe string
			if _, _, exe, err = installedBy(); err == nil {
				err = updateSelf(c.Context(), exe, u.Latest)
			}
		case "brew":
			if _, _, exe, _ := installedBy(); bundle(exe) != "" {
				return errors.New("this app came from Homebrew; update it with: brew upgrade --cask cloud-drive-x")
			}
			return errors.New("this came from Homebrew; update it with: brew upgrade cdx")
		default:
			return fmt.Errorf("version %s is ready; download it from https://cdx.meta-thinking.net/download", u.Latest)
		}
		if err != nil {
			return err
		}
		u.Available = false
		// The new version takes over the running drives: this one can't.
		if next, err := service.HostCommand(); err == nil {
			if out, err := service.Host(append(next, "up", "--running")...).CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "Some drives still run on the older version (%s). Move them with: cdx up\n", lastLine(out))
			}
		}
		return say(u, "Version %s is installed, and running drives use it", u.Latest)
	}}
	c.Flags().BoolVar(&only, "check", false, "only look for a new version")
	c.Flags().BoolVar(&message, "notify", false, "")
	_ = c.Flags().MarkHidden("notify")
	return c
}
