//go:build !unix

package osutil

import (
	"os"
	"os/exec"
)

// These stand-ins let the program build and its tests run on Windows during
// development. Windows is not a supported platform: nothing is locked, and
// ssh is stopped without a chance to clean up.

func lockFile(*os.File, bool) error { return nil }

func Detach(*exec.Cmd) {}

func ConfigureChild(*exec.Cmd) {}

func Terminate(cmd *exec.Cmd) error { return cmd.Process.Kill() }

func Kill(cmd *exec.Cmd) error { return cmd.Process.Kill() }
