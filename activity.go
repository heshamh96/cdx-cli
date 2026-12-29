package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/service"
)

type activityView struct {
	Running bool `json:"running"`
	pauseView
	Provider string `json:"provider"`
	Email    string `json:"email"`
	drive.Activity
}

func activities(args []string) ([]activityView, error) {
	as, err := pick(args)
	if err == errNoAccounts && asJSON {
		return []activityView{}, nil // the app shows its own welcome
	}
	if err != nil {
		return nil, err
	}
	out := make([]activityView, len(as))
	var g sync.WaitGroup
	for i, a := range as {
		g.Go(func() {
			v := &out[i]
			v.Provider, v.Email, v.pauseView = a.Provider, a.Email, pauseOf(a)
			v.Activity = drive.Activity{Name: a.Name, Transfers: []drive.Transfer{}, Recent: []drive.Transfer{}, Moves: []drive.Job{}}
			v.Running = service.Running(a.Name) && service.Call(a.Name, "GET", "/activity", "", &v.Activity) == nil
		})
	}
	g.Wait()
	return out, nil
}

// outcome says how a transfer ended.
func outcome(t drive.Transfer) string {
	what := map[string]string{"up": "uploaded", "down": "downloaded"}[t.Direction]
	if t.Error != "" {
		what = "could not finish " + map[string]string{"up": "uploading", "down": "downloading"}[t.Direction]
	} else if t.Partial {
		what = fmt.Sprintf("partly downloaded (%s of %s)", size(t.Done), size(t.Size))
	}
	return what + " " + t.Path
}

func describe(vs []activityView) string {
	var b strings.Builder
	word := map[string]string{"up": "uploading", "down": "downloading"}
	for _, v := range vs {
		if !v.Running {
			fmt.Fprintf(&b, "%s: stopped\n", v.Name)
			continue
		}
		offline := ""
		if v.Offline {
			offline = "no internet; changes are sent when it is back"
		}
		if len(v.Transfers) == 0 {
			fmt.Fprintf(&b, "%s: %s\n", v.Name, cmp.Or(v.pauseView.String(), offline, "nothing on the way"))
		} else if v.Paused {
			fmt.Fprintf(&b, "%s: %s\n", v.Name, v.pauseView)
		}
		for _, t := range v.Transfers {
			what := word[t.Direction]
			if t.Paused {
				what = "paused " + what
			} else if t.Waiting {
				what = "waiting to go on " + what
			}
			fmt.Fprintf(&b, "%s: %s %s, %s of %s\n", v.Name, what, t.Path, size(t.Done), size(t.Size))
		}
		for _, j := range v.Moves {
			if !j.Finished() {
				fmt.Fprintf(&b, "%s: moving %s here, %s\n", v.Name, j.From, progressLine(&j))
			}
		}
		if v.Waiting > 0 {
			fmt.Fprintf(&b, "%s: %d more waiting\n", v.Name, v.Waiting)
		}
		for _, t := range v.Recent[:min(len(v.Recent), 10)] {
			fmt.Fprintf(&b, "%s: %s at %s\n", v.Name, outcome(t), t.Ended.Local().Format("15:04"))
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func activityCmd() *cobra.Command {
	var watch bool
	c := &cobra.Command{Use: "activity [account]", Short: "Show files being uploaded and downloaded", Args: cobra.MaximumNArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		parent, last := os.Getppid(), ""
		for {
			vs, err := activities(args)
			if err != nil && (!watch || len(args) > 0) {
				return err
			}
			if vs == nil {
				vs = []activityView{} // nobody signed in yet
			}
			b, err := json.Marshal(vs)
			if err != nil {
				return err
			}
			if string(b) != last {
				last = string(b)
				if err := say(vs, "%s", describe(vs)); err != nil {
					return err
				}
			}
			// Stop with the program that asked, such as the desktop app.
			if !watch || os.Getppid() != parent {
				return nil
			}
			// Often enough for bars that move evenly, but only while they move.
			wait := time.Second
			for _, v := range vs {
				if slices.ContainsFunc(v.Transfers, func(t drive.Transfer) bool { return !t.Paused && !t.Waiting }) {
					wait = 250 * time.Millisecond
				}
			}
			time.Sleep(wait)
		}
	}}
	c.Flags().BoolVarP(&watch, "watch", "w", false, "keep showing changes")
	return c
}
