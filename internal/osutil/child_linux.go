package osutil

import (
	"os/exec"
	"syscall"
)

// ConfigureChild puts cmd in its own process group, so a Ctrl-C in the
// terminal reaches only the supervisor, and makes the kernel stop cmd if the
// supervisor is killed without a chance to clean up.
//
// The kernel ties the second part to the thread that started cmd, so the
// caller must hold runtime.LockOSThread from Start until Wait returns.
func ConfigureChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}
