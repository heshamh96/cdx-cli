package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

type pauseView struct {
	Paused bool       `json:"paused"`
	Until  *time.Time `json:"pausedUntil"` // null: until resumed
}

func pauseOf(a *state.Account) pauseView { return pauseView{a.IsPaused(), a.PauseEnds()} }

func (p pauseView) String() string {
	switch {
	case !p.Paused:
		return ""
	case p.Until == nil:
		return "paused until you resume"
	}
	t := p.Until.Local()
	if y, m, d := t.Date(); time.Date(y, m, d, 0, 0, 0, 0, t.Location()).After(time.Now()) {
		return "paused until " + t.Format("Mon 15:04")
	}
	return "paused until " + t.Format("15:04")
}

func setPause(name string, until time.Time) error {
	if err := state.UpdateAccount(name, func(a *state.Account) error { a.PausedTo = until; return nil }); err != nil {
		return err
	}
	// A drive that is stopped reads it when it starts.
	if err := service.Call(name, "POST", "/pause", "", nil); err != nil && !errors.Is(err, service.ErrNotRunning) {
		return err
	}
	return nil
}

func syncNow(name string) error {
	as, err := pick([]string{name})
	if err != nil {
		return err
	}
	if as[0].IsPaused() {
		return fmt.Errorf("%s is %s; go on now with: cdx resume %s", name, pauseOf(as[0]), name)
	}
	return service.Call(name, "POST", "/sync", "", nil)
}

// oneFile lets pause and resume also take a file that is being downloaded.
func oneFile(c *cobra.Command, route, done string) *cobra.Command {
	drives := c.RunE
	c.Use = strings.Replace(c.Use, "[account]", "[account or file]", 1)
	c.RunE = func(c *cobra.Command, args []string) error {
		if len(args) == 0 || state.ValidName(args[0]) == nil {
			return drives(c, args)
		}
		n, p, err := target(args[0])
		if err != nil {
			return err
		}
		if p == "" {
			return drives(c, []string{n})
		}
		if c.Flags().Changed("for") {
			return errors.New("--for is for whole drives; a file waits until: cdx resume")
		}
		if err := service.Call(n, "POST", route, p, nil); err != nil {
			return err
		}
		return say(map[string]bool{"ok": true}, done, p)
	}
	return c
}

func pauseCmd() *cobra.Command {
	var hold time.Duration
	c := each("pause", "Pause syncing for some time, or until you resume", "%s is paused", func(n string) error {
		if hold > 0 {
			return setPause(n, time.Now().Add(hold))
		}
		return setPause(n, state.Forever)
	})
	c.Long = `Pause syncing of one drive, or of all of them.

Changes on this device stay here and are sent after the pause. Moves, synced
folders and files to keep wait too. Nothing downloads in the meantime, so files
that are online only do not open. Commands such as ls, delete and free work.

Without --for, the pause lasts until: cdx resume

For a file that is being downloaded, only that download pauses. It goes on where
it was, and other files go first.`
	c.Example = "  cdx pause --for 2h\n  cdx pause google --for 24h\n  cdx pause\n  cdx pause google:Films/trip.mp4   only this download"
	c.Flags().DurationVar(&hold, "for", 0, "how long, such as 30m, 2h or 24h")
	c.PreRunE = func(c *cobra.Command, _ []string) error {
		if c.Flags().Changed("for") && hold < time.Second {
			return errors.New("use a time such as --for 2h")
		}
		return nil
	}
	return oneFile(c, "/rest", "%s is paused")
}
