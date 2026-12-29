package drive

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/heshamh96/cdx-cli/internal/state"
)

const historyMost = 2000 // files, whatever the number of days

// history keeps what was uploaded and downloaded for some days, also while the
// drive is stopped.
type history struct {
	mu   sync.Mutex
	file string
	list []Transfer // newest first
}

func historyFile(name string) string { return filepath.Join(state.Home(), "history", name+".json") }

func openHistory(name string) *history {
	h := &history{file: historyFile(name)}
	b, err := os.ReadFile(h.file)
	if err == nil {
		err = json.Unmarshal(b, &h.list)
	}
	if err != nil && !os.IsNotExist(err) {
		fs.Errorf(nil, "cdx: the activity history starts again: %v", err)
	}
	h.list = recentEnough(h.list)
	return h
}

// History is what an account did lately, also when its drive is stopped.
func History(name string) []Transfer {
	return append([]Transfer{}, openHistory(name).list...)
}

func recentEnough(list []Transfer) []Transfer {
	days := state.UsualHistoryDays
	if st, err := state.Load(); err == nil {
		days = st.DaysOfHistory()
	}
	oldest := time.Now().AddDate(0, 0, -days)
	list = slices.DeleteFunc(list, func(t Transfer) bool { return t.Ended.Before(oldest) })
	return list[:min(len(list), historyMost)]
}

// add takes in what has ended, and returns all of it. A file is listed once for
// each direction, as it ended last.
func (h *history) add(ended []Transfer) []Transfer {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := func(t Transfer) string { return t.Direction + t.Path }
	old := map[string]Transfer{}
	for _, t := range h.list {
		old[key(t)] = t
	}
	changed := false
	for _, t := range ended {
		if o, ok := old[key(t)]; !ok || t.Ended.After(o.Ended) || t.Ended.Equal(o.Ended) && (t.Done != o.Done || t.Partial != o.Partial) {
			old[key(t)], changed = t, true
		}
	}
	if changed {
		h.list = h.list[:0]
		for _, t := range old {
			h.list = append(h.list, t)
		}
		slices.SortFunc(h.list, func(x, y Transfer) int { return y.Ended.Compare(x.Ended) })
	}
	n := len(h.list)
	h.list = recentEnough(h.list)
	if changed || len(h.list) != n {
		if err := writeSafe(h.file, h.list); err != nil {
			fs.Errorf(nil, "cdx: activity history: %v", err)
		}
	}
	return slices.Clone(h.list)
}

// writeSafe replaces a file at once, so that a crash leaves the old or the new.
func writeSafe(file string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(file+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(file+".new", file)
}
