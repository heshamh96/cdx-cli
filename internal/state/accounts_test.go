package state

import (
	"fmt"
	"sync"
	"testing"

	"github.com/rclone/rclone/fs/config"
)

// Drives that write at the same time keep each other's changes.
func TestAccountsTogether(t *testing.T) {
	t.Setenv("CDX_HOME", t.TempDir())
	if err := config.SetConfigPath(ConfigFile()); err != nil {
		t.Fatal(err)
	}
	const drives, times = 8, 15
	run := func(open func() config.Storage) (lost int) {
		var g sync.WaitGroup
		for d := range drives {
			g.Add(1)
			go func() {
				defer g.Done()
				s := open()
				_ = s.Load()
				for i := range times {
					s.SetValue(fmt.Sprint("drive", d), fmt.Sprint("a", i), "1")
					s.SetValue(fmt.Sprint("drive", d), fmt.Sprint("b", i), "2")
					if err := s.Save(); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		g.Wait()
		s := open()
		_ = s.Load()
		for d := range drives {
			lost += 2*times - len(s.GetKeyList(fmt.Sprint("drive", d)))
		}
		return lost
	}
	if n := run(func() config.Storage { return &Accounts{} }); n != 0 {
		t.Fatal(n, "values lost")
	}

	a, b := &Accounts{}, &Accounts{}
	_, _ = a.Load(), b.Load()
	a.SetValue("new", "type", "drive")
	b.DeleteSection("drive0")
	b.SetValue("drive1", "a0", "fresh")
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	if v, _ := a.GetValue("new", "type"); v != "drive" {
		t.Fatal("not saved yet, and gone")
	}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	c := &Accounts{}
	_ = c.Load()
	if v, _ := c.GetValue("drive1", "a0"); v != "fresh" || c.HasSection("drive0") || !c.HasSection("new") {
		t.Fatal(v, c.GetSectionList())
	}
}
