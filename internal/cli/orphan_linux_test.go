package cli

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"syscall"
	"testing"

	"github.com/devarashs/autossh-proxy/internal/tunnel"
)

// parentOf returns the supervisor of an ssh process.
func parentOf(t *testing.T, pid int) int {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`(?m)^PPid:\s+(\d+)$`).FindSubmatch(data)
	if match == nil {
		t.Fatalf("no parent in %s", data)
	}
	parent, err := strconv.Atoi(string(match[1]))
	if err != nil {
		t.Fatal(err)
	}
	return parent
}

func TestNoSSHIsLeftBehind(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGKILL} {
		t.Run(signal.String(), func(t *testing.T) {
			b := newBox(t)
			listen := b.addHome()
			b.want(exitOK, "start", "home")
			ssh := b.status("home").SSHPID
			if err := syscall.Kill(parentOf(t, ssh), signal); err != nil {
				t.Fatal(err)
			}
			eventually(t, "ssh ends", func() bool { return !canConnect(listen) && syscall.Kill(ssh, 0) != nil })
			eventually(t, "the tunnel is stopped", func() bool { return b.status("home").State == tunnel.StateStopped })
			b.want(exitOK, "start", "home") // Leftover files do not get in the way
		})
	}
}
