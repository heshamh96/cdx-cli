package drive

import (
	"os/exec"
	"runtime"
)

// stayAwake keeps the computer from falling asleep by itself during a move.
// Where that is not possible, the move continues after waking up.
func stayAwake() (stop func()) {
	c := exec.Command("systemd-inhibit", "--what=idle", "--who=Cloud-Drive-X", "--why=Moving files between drives", "sleep", "infinity")
	if runtime.GOOS == "darwin" {
		c = exec.Command("caffeinate", "-i")
	}
	if c.Start() != nil {
		return func() {}
	}
	return func() {
		_ = c.Process.Kill()
		_ = c.Wait()
	}
}
