package tunnel

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/devarashs/autossh-proxy/internal/fakessh"
)

// answerAsSOCKS is another program that looks like our proxy.
func answerAsSOCKS(t *testing.T, address string) (stop func()) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			io.ReadFull(conn, make([]byte, 3))
			conn.Write([]byte{5, 0})
			conn.Close()
		}
	}()
	return func() { listener.Close() }
}

func TestAnotherProxyOnThePortIsNotOurs(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetMode(fakessh.Hang) // ssh runs, but does not get the port
	s := newTestSupervisor(t, fake)
	run(t, s)
	eventually(t, "ssh runs", func() bool { return len(fake.Calls()) == 1 })
	defer answerAsSOCKS(t, s.Profile.Listen)()
	if !answers(s.Profile.Listen, time.Second) {
		t.Fatal("the other proxy does not answer")
	}
	time.Sleep(5 * probeInterval)
	if status := s.Status(); status.State != StateConnecting {
		t.Errorf("status is %+v, want connecting", status)
	}
}

func TestABusyPortEndsTheTunnelIfItWasNeverUp(t *testing.T) {
	fake := fakessh.Install(t)
	s := newTestSupervisor(t, fake)
	defer answerAsSOCKS(t, s.Profile.Listen)()
	if err := s.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Errorf("Run = %v", err)
	}
}

func TestUpIsConfirmedOnLinux(t *testing.T) {
	s := newTestSupervisor(t, fakessh.Install(t))
	run(t, s)
	eventually(t, "the tunnel is up", func() bool { return s.Status().State == StateUp })
	if s.Status().Unconfirmed {
		t.Error("the owner of the port is not confirmed")
	}
}
