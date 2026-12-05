//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
)

// setProcAttrs puts the command in its own process group and kills the whole
// group on timeout/cancel, so child processes (npm, go test, ...) don't linger.
func setProcAttrs(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return nil
		}
		return syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
}
