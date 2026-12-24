//go:build unix

package tunnel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devarashs/autossh-proxy/internal/fakessh"
	"github.com/devarashs/autossh-proxy/internal/profile"
)

func TestSupervisorNoticesAFrozenSSH(t *testing.T) {
	s := newTestSupervisor(t, fakessh.Install(t))
	run(t, s)
	eventually(t, "the tunnel is up", func() bool { return s.Status().State == StateUp })
	pid := s.Status().SSHPID
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if got := s.Status().State; got != StateSilent {
		t.Errorf("state is %q, want not answering", got)
	}
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the tunnel answers again", func() bool { return s.Status().State == StateUp })
}

func TestSupervisorKillsAnSSHThatDoesNotStop(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetMode(fakessh.Stubborn)
	s := newTestSupervisor(t, fake)
	stop := run(t, s)
	eventually(t, "the tunnel is up", func() bool { return s.Status().State == StateUp })
	pid := s.Status().SSHPID
	if err := stop(); err != nil {
		t.Errorf("Run = %v", err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Error("ssh still runs")
	}
}

func TestASlowConfigurationIsStoppedCompletely(t *testing.T) {
	dir := t.TempDir()
	ssh, pidFile := filepath.Join(dir, "ssh"), filepath.Join(dir, "pid")
	// Like ssh with a Match exec command that hangs.
	script := "#!/bin/sh\nsleep 60 &\necho $! > '" + pidFile + "'\nwait\n"
	if err := os.WriteFile(ssh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	server := profile.Server{Host: "vps", Port: 22, User: "alice"}
	if _, err := configuredOptions(ctx, ssh, "127.0.0.1:1080", server, "/k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("configuredOptions = %v", err)
	}
	text, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the command ends", func() bool { return syscall.Kill(pid, 0) != nil })
}

func TestAFrozenSSHIsReplaced(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "only")
	s.CheckInterval = 10 * time.Millisecond
	run(t, s)
	eventually(t, "the tunnel is up", func() bool { return s.Status().State == StateUp })
	pid := s.Status().SSHPID
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second) // Three checks wait 5 seconds each
	for s.Status().SSHPID == pid || s.Status().State != StateUp {
		if time.Now().After(deadline) {
			t.Fatalf("status is %+v", s.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}
}
