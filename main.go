// cdx shows Google Drive and OneDrive as folders on Linux and macOS.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

var (
	version = "dev"
	asJSON  bool
)

func main() {
	state.Version = version
	root := newRoot()
	if err := root.Execute(); err != nil {
		if asJSON {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"error": err.Error()})
		} else {
			fmt.Fprintln(os.Stderr, "Error:", err)
		}
		os.Exit(1)
	}
}

func say(v any, format string, args ...any) error {
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(v)
	}
	fmt.Printf(format+"\n", args...)
	return nil
}

func size(n int64) string {
	if n < 0 {
		return "?"
	}
	return fs.SizeSuffix(n).ByteUnit()
}

func table(rows [][]string) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	w.Flush()
}

// target accepts account:path or any path inside a drive folder.
func target(s string) (string, string, error) {
	st, err := state.Load()
	if err != nil {
		return "", "", err
	}
	if n, p, ok := strings.Cut(s, ":"); ok {
		if _, err := st.Get(n); err == nil {
			p = strings.Trim(filepath.ToSlash(filepath.Clean("/"+p)), "/")
			return n, p, nil
		}
	}
	abs, err := filepath.Abs(s)
	if err != nil {
		return "", "", err
	}
	for _, a := range st.Accounts {
		for _, root := range []string{a.Mountpoint, a.Native} {
			if r, err := filepath.Rel(root, abs); root != "" && err == nil && r != ".." && !strings.HasPrefix(r, "../") {
				if r == "." {
					r = ""
				}
				return a.Name, filepath.ToSlash(r), nil
			}
		}
	}
	if _, err := st.Get(s); err == nil {
		return s, "", nil
	}
	return "", "", fmt.Errorf("%q is not in a cdx drive; use account:path or a path inside a drive folder", s)
}

var errNoAccounts = errors.New("no accounts yet; add one with: cdx login google  or  cdx login onedrive")

func pick(args []string) ([]*state.Account, error) {
	st, err := state.Load()
	if err != nil {
		return nil, err
	}
	if len(args) == 0 {
		if len(st.Accounts) == 0 {
			return nil, errNoAccounts
		}
		return st.Accounts, nil
	}
	a, err := st.Get(args[0])
	return []*state.Account{a}, err
}

func each(use, short, done string, fn func(string) error) *cobra.Command {
	return &cobra.Command{Use: use + " [account]", Short: short, Args: cobra.MaximumNArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		as, err := pick(args)
		if err != nil {
			return err
		}
		var errs []error
		names := []string{}
		for _, a := range as {
			if err := fn(a.Name); err != nil {
				errs = append(errs, err)
				continue
			}
			names = append(names, a.Name)
			if !asJSON {
				fmt.Printf(done+"\n", a.Name)
			}
		}
		if len(errs) == 0 && asJSON {
			return say(names, "")
		}
		return errors.Join(errs...)
	}}
}

func pathCmd(use, short string, fn func(name, p string) error) *cobra.Command {
	return &cobra.Command{Use: use + " <path>", Short: short, Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		n, p, err := target(args[0])
		if err != nil {
			return err
		}
		return fn(n, p)
	}}
}

type accountView struct {
	*state.Account
	pauseView
	Running bool          `json:"running"`
	Live    *drive.Status `json:"live"`
}

func views(args []string) ([]accountView, error) {
	as, err := pick(args)
	if err != nil {
		return nil, err
	}
	out := make([]accountView, len(as))
	var g sync.WaitGroup // one slow drive doesn't hold up the others
	for i, a := range as {
		g.Go(func() {
			v := accountView{Account: a, pauseView: pauseOf(a), Running: service.Running(a.Name)}
			if v.Running {
				v.Live = &drive.Status{}
				if err := service.Call(a.Name, "GET", "/status", "", v.Live); errors.Is(err, service.ErrNotRunning) {
					v.Running, v.Live = false, nil // it stopped just now
				} else if err != nil {
					v.Live.Name, v.Live.Error = a.Name, err.Error() // the other drives still show
				}
			}
			out[i] = v
		})
	}
	g.Wait()
	return out, nil
}

func newRoot() *cobra.Command {
	root := &cobra.Command{Use: "cdx", Short: "Google Drive and OneDrive as folders on Linux and macOS", Version: version, SilenceUsage: true, SilenceErrors: true,
		PersistentPreRunE: func(*cobra.Command, []string) error { return initConfig() }}
	root.PersistentFlags().BoolVar(&asJSON, "json", false, "print machine-readable output")

	var lo loginOptions
	li := &cobra.Command{Use: "login <google|onedrive>", Short: "Sign in and add an account", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		if lo.again != "" {
			return loginAgain(c.Context(), args[0], lo)
		}
		a, err := login(c.Context(), args[0], lo)
		if err != nil {
			return err
		}
		// Right-click actions are part of the drive; never fail a sign-in over them.
		if err := menuOn(); err != nil && !asJSON {
			fmt.Fprintln(os.Stderr, "Right-click actions could not be added:", err)
		}
		return say(a, "Added %s. Start it with: cdx up %s\nIts folder will be %s", a.Name, a.Name, a.Mountpoint)
	}}
	f := li.Flags()
	f.StringVar(&lo.name, "name", "", "short name for this account in commands")
	f.StringVar(&lo.folder, "folder", "", "where the drive appears (its name always starts with cdx-)")
	f.StringVar(&lo.id, "client-id", "", "use your own app keys")
	f.StringVar(&lo.secret, "client-secret", "", "secret for --client-id")
	f.BoolVar(&lo.noBrowser, "no-browser", false, "sign in with a browser on this or another device (happens by itself on servers)")
	f.BoolVar(&lo.limited, "limited", false, "OneDrive: ask only for your own files, for companies that allow no more")
	f.StringVar(&lo.again, "again", "", "sign in again to this account, for example to allow shared folders")
	f.StringVar(&lo.root, "root", "", "")
	_ = f.MarkHidden("root")

	logout := &cobra.Command{Use: "logout <account>", Short: "Stop a drive and forget its sign-in (online files stay)", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		n := args[0]
		if _, err := pick(args); err != nil {
			return err
		}
		if err := inMove(n); err != nil {
			return err
		}
		if service.Running(n) {
			var s drive.Status
			if err := service.Call(n, "GET", "/status", "", &s); err != nil {
				return err
			}
			if s.Uploading > 0 {
				if a, err := pick(args); err == nil && a[0].IsPaused() {
					return fmt.Errorf("%d changes are not online yet, because syncing is paused; first run: cdx resume %s", s.Uploading, n)
				}
				return fmt.Errorf("%d changes are not online yet; try again when they are", s.Uploading)
			}
		}
		if err := service.Stop(n); err != nil {
			return err
		}
		if err := service.Autostart(n, false); err != nil {
			return err
		}
		st, err := state.Load()
		if err != nil {
			return err
		}
		a, err := st.Get(n)
		if err != nil {
			return err
		}
		left, err := drive.Forget(a)
		if err != nil {
			return err
		}
		config.DeleteRemote(n)
		err = state.Update(func(s *state.State) error {
			for i, a := range s.Accounts {
				if a.Name == n {
					s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
					break
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		forgetMoves(n)
		drive.ForgetListings(n)
		text := "Signed out of " + n
		if left != "" {
			text += "\nFiles that may not be online yet were kept in " + left
		}
		return say(map[string]any{"ok": true, "left": left}, "%s", text)
	}}

	upgrade := false
	up := each("up", "Start drives", "%s is running", func(n string) error {
		if upgrade && !service.Running(n) && !service.Moving(n) {
			return nil
		}
		return service.Up(n)
	})
	up.Flags().BoolVar(&upgrade, "running", false, "only drives that are running, to move them to this version")
	_ = up.Flags().MarkHidden("running")

	status := &cobra.Command{Use: "status [account]", Aliases: []string{"accounts"}, Short: "Show accounts, space and activity", Args: cobra.MaximumNArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		if st, err := state.Load(); err == nil && len(st.Accounts) == 0 && asJSON {
			return say([]accountView{}, "")
		}
		vs, err := views(args)
		if err != nil {
			return err
		}
		if asJSON {
			return say(vs, "")
		}
		rows := [][]string{{"ACCOUNT", "EMAIL", "STATE", "ON DEVICE", "CLOUD", "FOLDER"}}
		for _, v := range vs {
			r := []string{v.Name, v.Email, "stopped", "-", "-", v.Mountpoint}
			if v.Running {
				r[2], r[3], r[4] = "running", size(v.Live.Local), size(v.Live.Used)+" of "+size(v.Live.Total)
				if v.Live.Activity != "" {
					r[2] = v.Live.Activity
				}
				if v.Live.Moving > 0 {
					r[2] = fmt.Sprintf("uploading %d", v.Live.Moving)
				} else if v.Live.Uploading > 0 {
					r[2] = "syncing" // also small changes, such as dates
				}
				if v.Live.Offline {
					r[2] = "no internet"
					if v.Live.Uploading > 0 {
						r[2] += fmt.Sprintf(", %d waiting", v.Live.Uploading)
					}
				}
				if v.Paused {
					r[2] = v.pauseView.String()
				}
			}
			rows = append(rows, r)
		}
		table(rows)
		for _, v := range vs {
			if v.Running && v.Live.Error != "" {
				fmt.Printf("\n%s: %s\n", v.Name, v.Live.Error)
			}
		}
		return nil
	}}

	ls := pathCmd("ls", "List files and whether they are on this device", func(n, p string) error {
		var es []drive.Entry
		if err := service.Call(n, "GET", "/ls", p, &es); err != nil {
			return err
		}
		if asJSON {
			return say(es, "")
		}
		rows, unknown := [][]string{}, false
		for _, e := range es {
			k, s := "", size(e.Size)
			if e.Kept {
				k = "kept"
			}
			if e.Dir && e.Size < 0 {
				s, unknown = "...", true
			}
			rows = append(rows, []string{e.Status, k, s, e.ModTime.Format("2006-01-02 15:04"), e.Path})
		}
		table(rows)
		if unknown {
			fmt.Println("\nSizes with ... are still being added up. Run this again in a moment.")
		}
		return nil
	})
	free := pathCmd("free", "Free up space: remove local copies, keep files online", func(n, p string) error {
		var r drive.FreeResult
		if err := service.Call(n, "POST", "/free", p, &r); err != nil {
			return err
		}
		if !asJSON {
			for _, s := range r.Skipped {
				fmt.Println("In use or still uploading, left alone:", s)
			}
		}
		return say(r, "Freed %s from %d files. They are still online.", size(r.Freed), r.Files)
	})
	simple := func(route, msg string) func(n, p string) error {
		return func(n, p string) error {
			if err := service.Call(n, "POST", route, p, nil); err != nil {
				return err
			}
			return say(map[string]bool{"ok": true}, msg, n+":"+p)
		}
	}
	// download asks for something to be brought here, and says so if it has to wait.
	download := func(route, done string) func(n, p string) error {
		return func(n, p string) error {
			st, err := state.Load()
			if err != nil {
				return err
			}
			msg := done
			if a, err := st.Get(n); err == nil && a.IsPaused() {
				msg = "%s will be downloaded when syncing goes on"
			}
			return simple(route, msg)(n, p)
		}
	}
	yes := false
	del := &cobra.Command{Use: "delete <path>...", Aliases: []string{"rm"}, Short: "Delete from this device and from the cloud", Args: cobra.MinimumNArgs(1),
		Long: "Delete files or folders from this device and from the cloud. They go to the trash of Google Drive or the recycle bin of OneDrive. To see and restore them: cdx trash",
		RunE: func(c *cobra.Command, args []string) error {
			if !yes {
				if asJSON || !term.IsTerminal(int(os.Stdin.Fd())) {
					return errors.New("this deletes from the cloud too; add --yes to confirm")
				}
				fmt.Printf("Delete %s from this device and the cloud? [y/N] ", strings.Join(args, ", "))
				var answer string
				_, _ = fmt.Scanln(&answer)
				if a := strings.ToLower(answer); a != "y" && a != "yes" {
					return errors.New("nothing was deleted")
				}
			}
			where, err := deletePaths(args)
			if err != nil {
				return err
			}
			return say(map[string]bool{"ok": true}, "Deleted. You can restore it from %s.", where)
		}}
	del.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")

	link := pathCmd("link", "Create a sharing link (anyone with it can view)", func(n, p string) error {
		var r struct {
			URL string `json:"url"`
		}
		if err := service.Call(n, "POST", "/link", p, &r); err != nil {
			return err
		}
		return say(r, "%s", r.URL)
	})

	var recursive, overwrite bool
	cp := &cobra.Command{Use: "copy <file or folder> <target folder>", Aliases: []string{"cp"}, Short: "Copy between drives, or to and from this computer", Args: cobra.ExactArgs(2),
		Example: "  cdx copy google:report.pdf onedrive:Work\n  cdx copy -r google:Photos onedrive:Backup",
		RunE: func(c *cobra.Command, args []string) error {
			fi, err := os.Stderr.Stat()
			tty := err == nil && fi.Mode()&os.ModeCharDevice != 0
			r, err := copyTo(c.Context(), args[0], args[1], recursive, overwrite, tty && !asJSON)
			if err != nil {
				return err
			}
			return say(r, "Copied %d files (%s) to %s", r.Files, size(r.Bytes), r.Target)
		}}
	cp.Flags().BoolVarP(&recursive, "recursive", "r", false, "copy a folder and everything in it")
	cp.Flags().BoolVar(&overwrite, "overwrite", false, "replace different files that have the same name")

	limit := &cobra.Command{Use: "limit <account> <size|off>", Short: "Limit local space, e.g. 20G (kept files don't count as removable)", Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, args []string) error {
		var n fs.SizeSuffix
		if args[1] != "off" {
			if err := n.Set(args[1]); err != nil || n <= 0 {
				return fmt.Errorf("%q is not a size like 20G", args[1])
			}
		}
		if err := state.UpdateAccount(args[0], func(a *state.Account) error { a.CacheLimit = int64(n); return nil }); err != nil {
			return err
		}
		_ = service.Call(args[0], "POST", "/sync", "", nil)
		return say(map[string]int64{"cacheLimit": int64(n)}, "Limit for %s is now %s", args[0], args[1])
	}}
	parallel := &cobra.Command{Use: "parallel [number]", Short: "How many files are downloaded at the same time", Args: cobra.MaximumNArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		if len(args) > 0 {
			n, err := strconv.Atoi(args[0])
			if err != nil || n < 1 || n > state.MostParallel {
				return fmt.Errorf("use a number from 1 to %d", state.MostParallel)
			}
			if err := state.Update(func(s *state.State) error { s.Parallel = n; return nil }); err != nil {
				return err
			}
		}
		st, err := state.Load()
		if err != nil {
			return err
		}
		return say(map[string]int{"parallel": st.AtOnce()}, "Files downloaded at the same time: %d", st.AtOnce())
	}}
	var maxDown, maxUp string
	speed := &cobra.Command{Use: "speed", Short: "Limit the internet speed, e.g. --down 2M --up 500K", Long: `Limits how fast cdx downloads and uploads, for all drives together. Give a size
a second, such as 2M or 500K, or off. Without flags it shows the limits.`, Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		rate := func(flag, text string, to *int64) error {
			if !c.Flags().Changed(flag) {
				return nil
			}
			var n fs.SizeSuffix
			if text != "off" {
				if err := n.Set(text); err != nil || n < 50<<10 {
					return fmt.Errorf("%q is not a speed of at least 50K, such as 2M, or off", text)
				}
			}
			*to = int64(n)
			return nil
		}
		if maxDown != "" || maxUp != "" {
			if err := state.Update(func(s *state.State) error {
				return errors.Join(rate("down", maxDown, &s.MaxDown), rate("up", maxUp, &s.MaxUp))
			}); err != nil {
				return err
			}
		}
		st, err := state.Load()
		if err != nil {
			return err
		}
		word := func(n int64) string {
			if n == 0 {
				return "no limit"
			}
			return size(n) + " a second"
		}
		return say(map[string]int64{"down": st.MaxDown, "up": st.MaxUp}, "Downloads: %s\nUploads: %s", word(st.MaxDown), word(st.MaxUp))
	}}
	speed.Flags().StringVar(&maxDown, "down", "", "for downloads, such as 2M, or off")
	speed.Flags().StringVar(&maxUp, "up", "", "for uploads, such as 500K, or off")
	auto := &cobra.Command{Use: "autostart <account> <on|off>", Short: "Start a drive when you log in, or with the computer on a server", Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, args []string) error {
		if args[1] != "on" && args[1] != "off" {
			return errors.New("use on or off")
		}
		if _, err := pick(args[:1]); err != nil {
			return err
		}
		on := args[1] == "on"
		if err := service.Autostart(args[0], on); err != nil {
			return err
		}
		if err := state.UpdateAccount(args[0], func(a *state.Account) error { a.Autostart = on; return nil }); err != nil {
			return err
		}
		if on && headless() {
			// Without this, a server starts its drives only when somebody logs in.
			if err := service.Host("loginctl", "enable-linger").Run(); err != nil {
				return say(map[string]bool{"autostart": on}, "Autostart for %s is on, but only from your next login. To start it with the computer, run: sudo loginctl enable-linger %s", args[0], os.Getenv("USER"))
			}
			return say(map[string]bool{"autostart": on}, "Autostart for %s is on. It starts with the computer, also before you log in", args[0])
		}
		return say(map[string]bool{"autostart": on}, "Autostart for %s is %s", args[0], args[1])
	}}
	open := &cobra.Command{Use: "open <account>[:path]", Short: "Open a drive, folder or file", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		name, p := args[0], ""
		if strings.Contains(name, ":") {
			var err error
			if name, p, err = target(name); err != nil {
				return err
			}
		}
		as, err := pick([]string{name})
		if err != nil {
			return err
		}
		at := as[0].Mountpoint
		if !service.Running(name) { // its folder is empty then, as if the files were gone
			return fmt.Errorf("%s is not running; start it with: cdx up %s", name, name)
		}
		if p != "" {
			var es []drive.Entry
			if err := service.Call(name, "GET", "/ls", p, &es); err != nil {
				return err
			}
			// A file is listed as itself; opening it would fail with no reason.
			if len(es) == 1 && es[0].Path == p && !es[0].Dir && as[0].IsPaused() && es[0].Status != "local" && es[0].Status != "uploading" {
				return fmt.Errorf("syncing is paused, and this file is online only; resume syncing to open it")
			}
			at = filepath.Join(at, filepath.FromSlash(p))
		}
		bin := "xdg-open"
		if runtime.GOOS == "darwin" {
			bin = "open"
		}
		if err := exec.Command(bin, at).Run(); err != nil {
			return err
		}
		return say(map[string]bool{"ok": true}, "Opened %s", at)
	}}
	serve := &cobra.Command{Use: "serve <account>", Short: "Run a drive in the foreground (used by autostart)", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		menuRefresh()
		go menuReload(c.Context())
		drive.Notify = notify
		return service.Serve(args[0])
	}}

	root.AddCommand(li, logout, status, activityCmd(), ls, free,
		up,
		each("down", "Stop drives", "%s is stopped", service.Stop),
		each("sync", "Check for work now", "%s is checking", syncNow),
		pauseCmd(),
		oneFile(each("resume", "Go on syncing after a pause", "%s is syncing", func(n string) error { return setPause(n, time.Time{}) }), "/unrest", "%s goes on"),
		historyCmd(), trashCmd(),
		pathCmd("cancel", "Cancel a download; the file stays online", simple("/cancel", "%s is no longer downloading")),
		pathCmd("download", "Make a file or folder available offline", download("/download", "%s is being downloaded")),
		pathCmd("keep", "Always keep a file or folder on this device", download("/keep", "%s will stay on this device")),
		pathCmd("unkeep", "Stop always keeping a file or folder", simple("/unkeep", "%s may now be removed locally when space is needed")),
		link, del, cp, migrateCmd(), menuCmd(), limit, parallel, speed, auto, open, updateCmd(), serve)
	return root
}
