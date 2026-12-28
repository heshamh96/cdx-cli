package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

// jobs lists all moves. One whose drive is not running shows as stopped.
func jobs() ([]drive.Job, error) {
	saved, err := drive.Jobs()
	if err != nil {
		return nil, err
	}
	live := map[string][]drive.Job{}
	for i, j := range saved {
		n, _, _ := strings.Cut(j.To, ":")
		if _, asked := live[n]; !asked {
			var now []drive.Job
			if service.Running(n) {
				_ = service.Call(n, "GET", "/migrate", "", &now)
			}
			live[n] = now
		}
		found := false
		for _, l := range live[n] {
			if l.ID == j.ID {
				saved[i], found = l, true
			}
		}
		if !found && j.State != "done" && j.State != "paused" {
			saved[i].State = "stopped"
		}
	}
	return saved, nil
}

func jobByID(id string) (*drive.Job, error) {
	js, err := jobs()
	if err != nil {
		return nil, err
	}
	for _, j := range js {
		if j.ID == id {
			return &j, nil
		}
	}
	return nil, fmt.Errorf("no move called %q (see: cdx migrate status)", id)
}

// inMove refuses to sign out of a drive in the middle of a move.
func inMove(account string) error {
	js, err := jobs()
	if err != nil {
		return err
	}
	for _, j := range js {
		if !j.Finished() && (strings.HasPrefix(j.From, account+":") || strings.HasPrefix(j.To, account+":")) {
			return fmt.Errorf("%s is part of a move that has not finished; end it first with: cdx migrate cancel %s", account, j.ID)
		}
	}
	return nil
}

func progressLine(j *drive.Job) string {
	pct := 0
	if j.Bytes > 0 {
		pct = int(100 * float64(j.BytesDone) / float64(j.Bytes))
	}
	amount := fmt.Sprintf("%d of %d files, %s of %s (%d%%)", j.FilesDone, j.Files, size(j.BytesDone), size(j.Bytes), min(pct, 100))
	switch j.State {
	case "looking":
		return "Looking through the files..."
	case "held":
		return amount + ". Syncing is paused"
	case "waiting":
		return amount + ". " + j.Message
	case "moving":
		if j.Speed > 0 {
			left := time.Duration((j.Bytes-j.BytesDone)/j.Speed) * time.Second
			return fmt.Sprintf("%s, %s/s, about %s left", amount, size(j.Speed), rough(left))
		}
	}
	return amount
}

func rough(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24+.5))
	case d >= 90*time.Minute:
		return fmt.Sprintf("%d hours", int(d.Hours()+.5))
	case d >= 90*time.Second:
		return fmt.Sprintf("%d minutes", int(d.Minutes()+.5))
	}
	return "a minute"
}

func result(j *drive.Job) string {
	var b strings.Builder
	switch j.State {
	case "paused":
		fmt.Fprintf(&b, "Paused. %s", progressLine(j))
		if j.Message != "" {
			fmt.Fprintf(&b, "\n%s", j.Message)
		}
		fmt.Fprintf(&b, "\nGo on with: cdx migrate continue %s", j.ID)
	case "stopped":
		n, _, _ := strings.Cut(j.To, ":")
		fmt.Fprintf(&b, "Waits for its drive. %s\nGo on with: cdx up %s", progressLine(j), n)
	case "done":
		fmt.Fprintf(&b, "Finished. %d of %d files (%s) are in %s", j.FilesDone, j.Files, size(j.BytesDone), j.To)
	default:
		b.WriteString(progressLine(j))
	}
	if j.Unchecked > 0 {
		fmt.Fprintf(&b, "\n%d files arrived in full, but the cloud gave no checksum to compare", j.Unchecked)
	}
	if j.Kept > 0 {
		fmt.Fprintf(&b, "\n%d originals were not deleted, because they changed or their copy could not be checked", j.Kept)
	}
	for i, p := range j.Problems {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", j.Failed-10)
			break
		}
		fmt.Fprintf(&b, "\n  %s: %s", p.Path, p.Error)
	}
	if j.Failed > 0 && j.State == "done" {
		fmt.Fprintf(&b, "\nTry these again with: cdx migrate continue %s", j.ID)
	}
	return b.String()
}

// follow shows a move until it ends. The move does not need this.
func follow(id string, tty bool) (*drive.Job, error) {
	if tty {
		defer fmt.Fprint(os.Stderr, "\r\033[K")
	}
	for {
		j, err := jobByID(id)
		if err != nil {
			return nil, err
		}
		switch j.State {
		case "done", "paused", "stopped":
			return j, nil
		}
		if tty {
			line := progressLine(j)
			if w, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && len(line) >= w && w > 4 {
				line = line[:w-4] + "..."
			}
			fmt.Fprintf(os.Stderr, "\r\033[K%s", line)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func startMove(ctx context.Context, from, into string, recursive, del, overwrite bool) (*drive.Job, error) {
	src, err := parsePlace(from)
	if err != nil {
		return nil, err
	}
	dst, err := parsePlace(into)
	if err != nil {
		return nil, err
	}
	if src.account == nil || dst.account == nil {
		return nil, errors.New("migrate works between two drives, such as google:Photos and onedrive:Backup; for this computer use: cdx copy")
	}
	if src.account.Name == dst.account.Name {
		return nil, errors.New("both places are in the same drive; move it there in your file manager, that takes no time")
	}
	if err := settle(src); err != nil {
		return nil, err
	}
	f, err := src.open(ctx)
	if err == nil {
		if _, err = f.List(ctx, ""); err == nil && !recursive {
			return nil, fmt.Errorf("%s is a folder; use: cdx migrate -r", src)
		}
	}
	if err != nil && !errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	if err := service.Up(dst.account.Name); err != nil {
		return nil, err
	}
	req, err := json.Marshal(drive.Job{From: src.String(), To: dst.String(), Delete: del, Overwrite: overwrite})
	if err != nil {
		return nil, err
	}
	var j drive.Job
	return &j, service.Call(dst.account.Name, "POST", "/migrate", string(req), &j)
}

func migrateCmd() *cobra.Command {
	var recursive, del, overwrite, background, yes bool
	c := &cobra.Command{Use: "migrate <file or folder> <target folder>", Short: "Move large folders between drives without using this device's disk", Args: cobra.ExactArgs(2),
		Long: `Bring a file or folder from one drive to another, however large it is.

The files go straight through, without being stored on this device. It runs in
the background: it waits when the internet is gone, and continues after a
restart, in the middle of a file too. Every file is checked when it arrives.

The originals stay, unless you add --delete-source. Then each one goes to the
trash of its drive once its copy has been checked.`,
		Example: "  cdx migrate -r google:Photos onedrive:Backup\n  cdx migrate -r --delete-source google:Archive onedrive:",
		RunE: func(c *cobra.Command, args []string) error {
			if del && !yes {
				if asJSON || !term.IsTerminal(int(os.Stdin.Fd())) {
					return errors.New("--delete-source deletes the originals after they arrived; add --yes to confirm")
				}
				fmt.Printf("Delete the originals in %s once each copy is checked? They go to the trash there. [y/N] ", args[0])
				var answer string
				_, _ = fmt.Scanln(&answer)
				if a := strings.ToLower(answer); a != "y" && a != "yes" {
					return errors.New("nothing was started")
				}
			}
			j, err := startMove(c.Context(), args[0], args[1], recursive, del, overwrite)
			if err != nil {
				return err
			}
			if background || asJSON {
				return say(j, "Started %s. It runs in the background; see: cdx migrate status", j.ID)
			}
			fi, err := os.Stderr.Stat()
			tty := err == nil && fi.Mode()&os.ModeCharDevice != 0
			if tty {
				fmt.Fprintf(os.Stderr, "Started %s. You can close this window; it goes on in the background.\n", j.ID)
			}
			if j, err = follow(j.ID, tty); err != nil {
				return err
			}
			fmt.Println(result(j))
			if j.State != "done" || j.Failed > 0 {
				return errors.New("not everything has arrived")
			}
			return nil
		}}
	f := c.Flags()
	f.BoolVarP(&recursive, "recursive", "r", false, "bring a folder and everything in it")
	f.BoolVar(&del, "delete-source", false, "delete each original once its copy is checked")
	f.BoolVar(&overwrite, "overwrite", false, "replace different files that have the same name")
	f.BoolVarP(&background, "background", "b", false, "do not wait until it is finished")
	f.BoolVarP(&yes, "yes", "y", false, "do not ask")

	act := func(use, short, route, msg string) *cobra.Command {
		return &cobra.Command{Use: use + " <id>", Short: short, Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, args []string) error {
			j, err := jobByID(args[0])
			if err != nil {
				return err
			}
			n, _, _ := strings.Cut(j.To, ":")
			if err := service.Up(n); err != nil {
				return err
			}
			if err := service.Call(n, "POST", "/migrate/"+route, j.ID, nil); err != nil {
				return err
			}
			return say(map[string]bool{"ok": true}, msg, j.ID)
		}}
	}
	c.AddCommand(
		&cobra.Command{Use: "status", Short: "Show all moves", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error {
			js, err := jobs()
			if err != nil {
				return err
			}
			if asJSON {
				return say(js, "")
			}
			if len(js) == 0 {
				fmt.Println("No moves. Start one with: cdx migrate -r google:Photos onedrive:Backup")
			}
			for _, j := range js {
				fmt.Printf("%s  %s -> %s\n  %s\n", j.ID, j.From, j.To, strings.ReplaceAll(result(&j), "\n", "\n  "))
			}
			return nil
		}},
		act("pause", "Pause a move", "pause", "%s is paused"),
		act("continue", "Go on with a paused move, and try failed files again", "continue", "%s goes on"),
		act("cancel", "End a move, or clear a finished one (files that arrived stay)", "cancel", "%s is off the list"),
	)
	return c
}

func forgetMoves(account string) {
	if st, err := state.Load(); err == nil {
		if _, err := st.Get(account); err != nil {
			drive.ForgetJobs(account)
		}
	}
}
