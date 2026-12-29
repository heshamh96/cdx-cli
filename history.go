package main

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/heshamh96/cdx-cli/internal/drive"
	"github.com/heshamh96/cdx-cli/internal/service"
	"github.com/heshamh96/cdx-cli/internal/state"
)

type historyView struct {
	Name     string           `json:"name"`
	Provider string           `json:"provider"`
	Days     int              `json:"days"`
	Files    []drive.Transfer `json:"files"`
}

func historyCmd() *cobra.Command {
	days := 0
	c := &cobra.Command{Use: "history [account]", Short: "Show what was uploaded and downloaded in the last days", Args: cobra.MaximumNArgs(1),
		Example: "  cdx history\n  cdx history --days 7   keep and show a week from now on",
		RunE: func(c *cobra.Command, args []string) error {
			if c.Flags().Changed("days") {
				if days < 1 || days > state.MostHistoryDays {
					return fmt.Errorf("use a number of days from 1 to %d", state.MostHistoryDays)
				}
				if err := state.Update(func(s *state.State) error { s.HistoryDays = days; return nil }); err != nil {
					return err
				}
			}
			st, err := state.Load()
			if err != nil {
				return err
			}
			as, err := pick(args)
			if err != nil && !errors.Is(err, errNoAccounts) {
				return err
			}
			vs, b := []historyView{}, strings.Builder{}
			for _, a := range as {
				v := historyView{a.Name, a.Provider, st.DaysOfHistory(), drive.History(a.Name)}
				vs = append(vs, v)
				for _, t := range v.Files {
					fmt.Fprintf(&b, "%s  %s: %s\n", t.Ended.Local().Format("Mon 2 Jan 15:04"), a.Name, outcome(t))
				}
			}
			return say(vs, "%s", cmp.Or(strings.TrimSuffix(b.String(), "\n"), fmt.Sprintf("Nothing in the last %d days", st.DaysOfHistory())))
		}}
	c.Flags().IntVar(&days, "days", 0, "for how many days it is kept, from now on")
	return c
}

type trashView struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	drive.Trash
}

func trashCmd() *cobra.Command {
	list := func(_ *cobra.Command, args []string) error {
		as, err := pick(args)
		if err != nil {
			return err
		}
		vs, b := []trashView{}, strings.Builder{}
		for _, a := range as {
			v := trashView{Name: a.Name, Provider: a.Provider}
			if err := service.Call(a.Name, "GET", "/trash", "", &v.Trash); err != nil {
				if len(as) > 1 && !asJSON {
					fmt.Fprintf(&b, "%s: %v\n", a.Name, err)
					continue
				}
				return err
			}
			vs = append(vs, v)
			for _, t := range v.Items {
				when, name := "               ", t.Name
				if !t.Deleted.IsZero() {
					when = t.Deleted.Local().Format("Mon 2 Jan 15:04")
				}
				if t.Folder != "" {
					name = t.Folder + "/" + name
				}
				if t.Dir {
					name += "/"
				}
				fmt.Fprintf(&b, "%-15s  %-10s  %s:%s\n", when, size(t.Size), a.Name, name)
			}
			if len(v.Items) == 0 {
				fmt.Fprintf(&b, "%s: nothing to show\n", a.Name)
			}
			switch {
			case !v.Restores:
				fmt.Fprintf(&b, "%s: Microsoft lets no app restore files in work and school accounts. Restore them here: %s\n", a.Name, v.Web)
			case !v.All:
				fmt.Fprintf(&b, "%s: this lists what was deleted with cdx on this device. Everything else: %s\n", a.Name, v.Web)
			}
		}
		return say(vs, "%s", strings.TrimSuffix(b.String(), "\n"))
	}
	c := &cobra.Command{Use: "trash [account]", Short: "Show deleted files, and restore them", Args: cobra.MaximumNArgs(1), RunE: list,
		Example: "  cdx trash\n  cdx trash restore google:Work/report.pdf"}
	c.AddCommand(&cobra.Command{Use: "restore <account>:<name>...", Short: "Bring deleted files or folders back", Args: cobra.MinimumNArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		var got []drive.Trashed
		for _, arg := range args {
			n, which, ok := strings.Cut(arg, ":")
			if !ok || which == "" {
				return fmt.Errorf("say which account it was in, such as google:%s", arg)
			}
			if _, err := pick([]string{n}); err != nil {
				return err
			}
			var t drive.Trashed
			if err := service.Call(n, "POST", "/restore", strings.Trim(which, "/"), &t); err != nil {
				return err
			}
			got = append(got, t)
		}
		if len(got) == 1 {
			return say(got, "%s is back in %s", got[0].Name, cmp.Or(got[0].Folder, "your drive"))
		}
		return say(got, "%d files and folders are back", len(got))
	}})
	return c
}
