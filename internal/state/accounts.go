package state

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
)

// Accounts keeps the sign-ins in rclone's file. Every drive is a program of its
// own and writes to it, such as a fresh token, and rclone alone writes back all
// it has read: two drives that start together then undo each other's changes, or
// a new sign-in. This one saves only what was changed here, under a lock.
type Accounts struct {
	configfile.Storage
	mu    sync.Mutex
	edits []edit // not saved yet
}

// edit sets a value, or deletes a key or a whole section.
type edit struct {
	section, key, value string
	del                 bool
}

func (a *Accounts) apply() {
	for _, e := range a.edits {
		switch {
		case !e.del:
			a.Storage.SetValue(e.section, e.key, e.value)
		case e.key == "":
			a.Storage.DeleteSection(e.section)
		default:
			a.Storage.DeleteKey(e.section, e.key)
		}
	}
}

func (a *Accounts) add(e edit) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.edits = append(a.edits, e)
	a.apply()
}

func (a *Accounts) SetValue(section, key, value string) {
	a.add(edit{section: section, key: key, value: value})
}
func (a *Accounts) DeleteSection(section string) { a.add(edit{section: section, del: true}) }
func (a *Accounts) DeleteKey(section, key string) bool {
	_, had := a.GetValue(section, key)
	a.add(edit{section: section, key: key, del: true})
	return had
}

// GetValue reads the file again if another drive has changed it, which drops
// what is not saved yet, so that is put back first.
func (a *Accounts) GetValue(section, key string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Storage.HasSection(section)
	a.apply()
	return a.Storage.GetValue(section, key)
}

// alone runs fn while no other program reads or writes the whole file.
func (a *Accounts) alone(fn func() error) error {
	if err := os.MkdirAll(filepath.Join(Home(), "run"), 0o700); err != nil {
		return err
	}
	l, err := os.OpenFile(filepath.Join(Home(), "run", "accounts.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return fn()
}

func (a *Accounts) Load() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.alone(a.Storage.Load)
}

func (a *Accounts) Save() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.alone(func() error {
		if err := a.Storage.Load(); err != nil && !errors.Is(err, config.ErrorConfigFileNotFound) {
			return err
		}
		a.apply()
		if err := a.Storage.Save(); err != nil {
			return err
		}
		a.edits = nil
		return nil
	})
}
