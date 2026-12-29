package drive

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/rc"
)

// Transfer is one file on its way to or from the cloud.
type Transfer struct {
	Path      string    `json:"path"`
	Direction string    `json:"direction"` // up, down
	Size      int64     `json:"size"`
	Done      int64     `json:"done"`
	Ended     time.Time `json:"ended,omitzero"`
	Error     string    `json:"error,omitempty"`
	// A download that a pause cut off, and one that Cancel can end.
	Paused     bool `json:"paused,omitempty"`
	Rested     bool `json:"rested,omitempty"`  // the user paused only this one
	Waiting    bool `json:"waiting,omitempty"` // it broke off, and goes on by itself
	Cancelable bool `json:"cancelable,omitempty"`
	// An app read only a part of it. Done says how much is on this device.
	Partial bool `json:"partial,omitempty"`
}

type Activity struct {
	Name      string     `json:"name"`
	Transfers []Transfer `json:"transfers"`
	Recent    []Transfer `json:"recent"`  // newest first
	Waiting   int        `json:"waiting"` // changes not started yet
	Moves     []Job      `json:"moves"`   // between drives, into this one
	Error     string     `json:"error"`
	Offline   bool       `json:"offline"`
}

const recentMax = 50

// remember writes down what was done, also when nobody looks at the activity.
func (d *Drive) remember(ctx context.Context) {
	var reading []Transfer
	for ctx.Err() == nil {
		reading = d.followReading(reading)
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	d.Activity()
}

// An app that jumps around in a video ends many transfers of one file. They
// must not push out what else has finished.
func init() { accounting.MaxCompletedTransfers = 500 }

// tracker follows the transfers cdx does itself, for the drive in Finder.
type tracker struct {
	mu     sync.Mutex
	live   []*tracked
	recent []Transfer
}

type tracked struct {
	Transfer
	t     *tracker
	exact bool // Done is what was sent, not what was read
	sent  bool // the answer has begun
}

func (x *tracked) done() int64 {
	x.t.mu.Lock()
	defer x.t.mu.Unlock()
	return x.Done
}

func (t *tracker) start(p, direction string, size int64) *tracked {
	x := &tracked{Transfer: Transfer{Path: p, Direction: direction, Size: size}, t: t}
	t.mu.Lock()
	t.live = append(t.live, x)
	t.mu.Unlock()
	return x
}

func (x *tracked) end(err error) {
	x.t.mu.Lock()
	defer x.t.mu.Unlock()
	x.t.live = slices.DeleteFunc(x.t.live, func(y *tracked) bool { return y == x })
	if errors.Is(err, context.Canceled) || errors.Is(err, errOffline) {
		return // it is sent again later
	}
	x.Ended = time.Now()
	if err != nil {
		x.Error = err.Error()
	}
	x.t.recent = append(x.t.recent, x.Transfer)
	if n := len(x.t.recent) - recentMax; n > 0 {
		x.t.recent = slices.Delete(x.t.recent, 0, n)
	}
}

// drop forgets a transfer that goes on later.
func (x *tracked) drop() {
	x.t.mu.Lock()
	defer x.t.mu.Unlock()
	x.t.live = slices.DeleteFunc(x.t.live, func(y *tracked) bool { return y == x })
}

func (x *tracked) set(n int64) {
	x.t.mu.Lock()
	x.Done = n
	x.t.mu.Unlock()
}

type counted struct {
	io.Reader
	x *tracked
}

func (c counted) Read(b []byte) (int, error) {
	n, err := c.Reader.Read(b)
	c.x.t.mu.Lock()
	c.x.Done += int64(n)
	c.x.t.mu.Unlock()
	return n, err
}

func (d *Drive) Activity() *Activity {
	a := &Activity{Name: d.Name, Offline: d.Offline(), Transfers: []Transfer{}, Recent: []Transfer{}, Moves: d.Moves()}
	var moved []Transfer // counted right already
	d.track.mu.Lock()
	for _, x := range d.track.live {
		if x.exact {
			moved = append(moved, x.Transfer)
		} else {
			a.Transfers = append(a.Transfers, x.Transfer)
		}
	}
	a.Recent = append(a.Recent, d.track.recent...)
	d.track.mu.Unlock()

	// The mounted drive goes through rclone.
	here := strings.TrimSuffix(fs.ConfigString(d.fs), "/")
	direction := func(dst string) string {
		if dst != "" && strings.HasPrefix(dst, here) {
			return "up"
		}
		return "down"
	}
	stats := accounting.GlobalStats()
	if s, err := stats.RemoteStats(false); err == nil {
		live, _ := s["transferring"].([]rc.Params)
		for _, p := range live {
			t := Transfer{}
			t.Path, _ = p["name"].(string)
			t.Size, _ = p["size"].(int64)
			t.Done, _ = p["bytes"].(int64)
			dst, _ := p["dstFs"].(string)
			t.Direction = direction(dst)
			if t.Cancelable = dst == "" && d.native == nil; t.Cancelable { // an app reads it
				t.Done = min(max(t.Done, d.have(t.Path)), t.Size) // with what came earlier
			}
			a.Transfers = append(a.Transfers, t)
		}
	}
	if d.metered {
		d.meter.correct(a.Transfers)
	}
	a.Transfers = append(a.Transfers, moved...)
	d.describeFetches(a)
	looked := map[string]bool{}
	ended := stats.Transferred()
	slices.SortStableFunc(ended, func(x, y accounting.TransferSnapshot) int { return y.CompletedAt.Compare(x.CompletedAt) })
	for _, s := range ended {
		if s.Checked || s.What != "transferring" {
			continue
		}
		t := Transfer{Path: s.Name, Direction: direction(s.DstFs), Size: s.Size, Done: s.Bytes, Ended: s.CompletedAt}
		stopped := errors.Is(s.Error, context.Canceled) || halted(s.Error)
		if s.DstFs == "" && d.native == nil && (stopped || s.Error == nil && s.Bytes < s.Size) {
			// It came in several parts, or an app needed only some of it.
			if looked[s.Name] {
				continue
			}
			looked[s.Name] = true
			m := d.meta(s.Name)
			if m == nil || m.present() == 0 || d.wasCancelled(s.Name) {
				continue
			}
			t.Size, t.Done = m.Size, min(m.present(), m.Size)
			t.Partial = t.Done < t.Size
		} else if stopped {
			continue
		} else if s.Error != nil {
			t.Error = s.Error.Error()
		}
		a.Recent = append(a.Recent, t)
	}
	if d.history != nil {
		a.Recent = d.history.add(a.Recent)
	}
	slices.SortStableFunc(a.Recent, func(x, y Transfer) int { return y.Ended.Compare(x.Ended) })
	seen := map[string]bool{}
	for _, t := range a.Transfers {
		seen[t.Direction+t.Path] = true // being tried again, so how it ended before no longer matters
	}
	a.Recent = slices.DeleteFunc(a.Recent, func(t Transfer) bool {
		k := t.Direction + t.Path
		if seen[k] {
			return true // a file can be fetched in several parts
		}
		seen[k] = true
		return false
	})
	a.Recent = a.Recent[:min(len(a.Recent), recentMax)]
	if d.native != nil {
		d.native.mu.Lock()
		a.Waiting += max(0, d.native.pending-len(d.native.busy))
		for _, n := range d.native.later {
			a.Waiting += n
		}
		d.native.mu.Unlock()
	}
	d.mu.Lock()
	a.Error = d.lastErr
	d.mu.Unlock()
	return a
}
