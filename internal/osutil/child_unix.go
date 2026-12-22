//go:build unix && !linux

package osutil

import (
	"os/exec"
	"syscall"
)

// ConfigureChild puts cmd in its own process group, so a Ctrl-C in the
// terminal reaches only the supervisor.
func ConfigureChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
