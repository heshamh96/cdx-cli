// Package state stores cdx settings shared by the CLI, the background
// workers and the Cloud-Drive-X GUI. Sign-in tokens live separately in
// accounts.conf, which rclone writes with owner-only permissions.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

type Account struct {
	Name       string    `json:"name"`
	Provider   string    `json:"provider"`
	Email      string    `json:"email"`
	Mountpoint string    `json:"mountpoint"`
	Native     string    `json:"native,omitempty"` // where Finder's Locations keeps it; Mountpoint links there
	CacheLimit int64     `json:"cacheLimit"`       // bytes, 0 = unlimited
	Autostart  bool      `json:"autostart"`
	PausedTo   time.Time `json:"pausedTo,omitzero"` // no syncing until then; Forever: until resumed
	Kept       []string  `json:"kept"`
	Fetch      []string  `json:"fetch,omitempty"`   // to download once, until they are here
	Resting    []string  `json:"resting,omitempty"` // downloads the user paused one by one
	Full       bool      `json:"full"`              // OneDrive: folders of other people were allowed too
	Root       string    `json:"root,omitempty"`    // development provider only
}

type State struct {
	Accounts []*Account `json:"accounts"`
	// For all drives together.
	Parallel int   `json:"parallel,omitempty"` // files downloaded at once, 0 = usual
	MaxDown  int64 `json:"maxDown,omitempty"`  // bytes a second, 0 = no limit
	MaxUp    int64 `json:"maxUp,omitempty"`
	// Days that finished uploads and downloads stay listed, 0 = usual.
	HistoryDays int `json:"historyDays,omitempty"`
}

const (
	usualParallel = 3
	MostParallel  = 10
)

const (
	UsualHistoryDays = 3
	MostHistoryDays  = 30
)

func (s *State) DaysOfHistory() int {
	if s.HistoryDays < 1 {
		return UsualHistoryDays
	}
	return min(s.HistoryDays, MostHistoryDays)
}

// AtOnce is how many files may be downloaded at the same time.
func (s *State) AtOnce() int {
	if s.Parallel < 1 {
		return usualParallel
	}
	return min(s.Parallel, MostParallel)
}

// Home does not follow XDG_CONFIG_HOME: inside Flatpak that is private to each
// app, and the GUI and the CLI must see the same accounts.
func Home() string {
	if h := os.Getenv("CDX_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "cdx")
}

func CacheDir() string {
	if h := os.Getenv("CDX_HOME"); h != "" {
		return filepath.Join(h, "cache")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".cache", "cdx")
}

func ConfigFile() string         { return filepath.Join(Home(), "accounts.conf") }
func Socket(name string) string  { return filepath.Join(Home(), "run", name+".sock") }
func LogFile(name string) string { return filepath.Join(Home(), "run", name+".log") }
func stateFile() string          { return filepath.Join(Home(), "state.json") }

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func ValidName(n string) error {
	if !nameRE.MatchString(n) {
		return fmt.Errorf("account name %q must be 1-32 lowercase letters, digits, - or _", n)
	}
	return nil
}

func Load() (*State, error) {
	s := &State{Accounts: []*Account{}}
	b, err := os.ReadFile(stateFile())
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", stateFile(), err)
	}
	return s, nil
}

func (s *State) Get(name string) (*Account, error) {
	for _, a := range s.Accounts {
		if a.Name == name {
			return a, nil
		}
	}
	return nil, fmt.Errorf("no account called %q (see: cdx accounts)", name)
}

// Update applies fn under a file lock and replaces the file atomically, since
// several cdx processes can change settings at once.
func Update(fn func(*State) error) error {
	if err := os.MkdirAll(filepath.Join(Home(), "run"), 0o700); err != nil {
		return err
	}
	l, err := os.OpenFile(filepath.Join(Home(), "run", "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	s, err := Load()
	if err != nil {
		return err
	}
	if err := fn(s); err != nil {
		return err
	}
	old, _ := os.ReadFile(stateFile())
	b, err := encode(old, s)
	if err != nil {
		return err
	}
	tmp := stateFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, stateFile())
}

func UpdateAccount(name string, fn func(*Account) error) error {
	return Update(func(s *State) error {
		a, err := s.Get(name)
		if err != nil {
			return err
		}
		return fn(a)
	})
}

// Under reports whether p is dir or inside it. "" is the drive root.
func Under(p, dir string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}

// Forever is a pause that ends only when the user resumes.
var Forever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func (a *Account) IsPaused() bool { return time.Now().Round(0).Before(a.PausedTo) }

// PauseEnds is nil without a pause, or for one without an end.
func (a *Account) PauseEnds() *time.Time {
	if !a.IsPaused() || a.PausedTo.Equal(Forever) {
		return nil
	}
	return &a.PausedTo
}

// IsWanted tells whether a file should be on this device: kept, or asked for once.
func (a *Account) IsWanted(p string) bool {
	return a.IsKept(p) || a.IsFetched(p)
}

// IsFetched tells whether a file waits for a download the user asked for.
func (a *Account) IsFetched(p string) bool {
	return slices.ContainsFunc(a.Fetch, func(f string) bool { return Under(p, f) })
}

func (a *Account) IsKept(p string) bool {
	for _, k := range a.Kept {
		if Under(p, k) {
			return true
		}
	}
	return false
}
