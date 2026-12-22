//go:build unix

package tunnel

import (
	"syscall"
	"testing"

	"github.com/devarashs/autossh-proxy/internal/fakessh"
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
