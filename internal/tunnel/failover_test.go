package tunnel

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/devarashs/autossh-proxy/internal/fakessh"
	"github.com/devarashs/autossh-proxy/internal/profile"
)

// newFailoverSupervisor has the servers "first", "second" and so on.
func newFailoverSupervisor(t *testing.T, fake *fakessh.Fake, hosts ...string) *Supervisor {
	base := newTestSupervisor(t, fake)
	p := base.Profile
	p.Servers = nil
	for _, host := range hosts {
		p.Servers = append(p.Servers, profile.Server{Host: host, Port: 22, User: "alice"})
	}
	s := NewSupervisor(p, base.SSH, base.KnownHosts, base.Log)
	s.MinDelay, s.MaxDelay = base.MinDelay, base.MaxDelay
	s.CheckInterval = 30 * time.Millisecond
	return s
}

func upOn(s *Supervisor, host string) func() bool {
	return func() bool {
		status := s.Status()
		return status.State == StateUp && status.Server == "alice@"+host+":22"
	}
}

func hosts(fake *fakessh.Fake) string {
	var names []string
	for _, call := range fake.Calls() {
		names = append(names, call.Host())
	}
	return strings.Join(names, " ")
}

func TestFailoverKeepsTheAddressAndStays(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second")
	run(t, s)
	eventually(t, "the first server is up", upOn(s, "first"))
	if got := s.Status().Servers; got[0].Role != "active" || got[1].Role != "standby" {
		t.Errorf("servers are %+v", got)
	}

	fake.SetHostMode("first", fakessh.Refused)
	killProcess(t, s.Status().SSHPID)
	eventually(t, "the second server is up", upOn(s, "second"))
	calls := fake.Calls()
	if got := calls[len(calls)-1].Args; !strings.Contains(strings.Join(got, " "), "-D "+s.Profile.Listen+" ") {
		t.Errorf("the local address changed: %q", got)
	}
	if status := s.Status(); status.Servers[0].Detail == "" || status.Servers[1].Role != "active" {
		t.Errorf("servers are %+v", status.Servers)
	}

	// The first server recovers, but that is no reason to cut connections.
	fake.SetHostMode("first", fakessh.Up)
	before := len(calls)
	time.Sleep(10 * s.MaxDelay)
	if !upOn(s, "second")() || len(fake.Calls()) != before {
		t.Errorf("left a healthy server: %+v, calls %s", s.Status(), hosts(fake))
	}

	fake.SetHostMode("second", fakessh.Refused)
	killProcess(t, s.Status().SSHPID)
	eventually(t, "the first server is up again", upOn(s, "first"))
}

func TestFailoverSkipsServersThatCannotBeUsed(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetHostMode("first", fakessh.ChangedKey)
	fake.SetHostMode("second", fakessh.Hang)
	s := newFailoverSupervisor(t, fake, "first", "second", "third")
	s.StartTimeout = 500 * time.Millisecond
	run(t, s)
	eventually(t, "the third server is up", upOn(s, "third"))
	status := s.Status()
	if first := status.Servers[0]; first.Role != "failed" || !strings.Contains(first.Detail, "is not the one recorded") {
		t.Errorf("the first server is %+v", first)
	}
	if second := status.Servers[1]; !strings.Contains(second.Detail, "was not up after") {
		t.Errorf("the second server is %+v", second)
	}

	// A server that failed for good is not tried again.
	fake.SetHostMode("third", fakessh.Refused)
	fake.SetHostMode("second", fakessh.Up)
	killProcess(t, status.SSHPID)
	eventually(t, "the second server is up", upOn(s, "second"))
	if got := strings.Count(hosts(fake), "first"); got != 1 {
		t.Errorf("the first server was tried %d times", got)
	}
}

func TestFailoverGivesUpWhenNoServerCanBeUsed(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetHostMode("first", fakessh.ChangedKey)
	fake.SetHostMode("second", fakessh.Login)
	err := newFailoverSupervisor(t, fake, "first", "second").Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "alice@first:22: the server's key") || !strings.Contains(err.Error(), "alice@second:22: the server refused the login") {
		t.Errorf("Run = %v, want the reason for each server", err)
	}
}

func TestFailoverSlowsDownWhenNoServerLasts(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetMode(fakessh.Refused)
	s := newFailoverSupervisor(t, fake, "first", "second")
	s.MinDelay, s.MaxDelay = 200*time.Millisecond, 10*time.Second
	run(t, s)
	time.Sleep(2 * time.Second)
	// Each server waits 0.1 to 0.2 seconds, then 0.2 to 0.4 and so on.
	if calls := len(fake.Calls()); calls < 3 || calls > 12 {
		t.Errorf("%d attempts in 2 seconds: %s", calls, hosts(fake))
	}
}

// page is a check target that can be switched off.
func page(t *testing.T) (address string, works *atomic.Bool) {
	works = new(atomic.Bool)
	works.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !works.Load() {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, works
}

// tunnelRuns lists the servers of the runs that used the tunnel's own address,
// so without those of a search.
func tunnelRuns(fake *fakessh.Fake, s *Supervisor) string {
	var names []string
	for _, call := range fake.Calls() {
		if slices.Contains(call.Args, s.Profile.Listen) {
			names = append(names, call.Host())
		}
	}
	return strings.Join(names, " ")
}

func TestCheckURLFindsAServerWithoutInternet(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second", "third")
	s.Profile.CheckURL, _ = page(t)
	fake.SetHostMode("first", fakessh.NoExit) // Connects, but leads nowhere
	fake.SetHostMode("second", fakessh.NoExit)
	run(t, s)
	eventually(t, "the third server is up", upOn(s, "third"))
	if detail := s.Status().Servers[0].Detail; !strings.Contains(detail, "cannot reach "+s.Profile.CheckURL) {
		t.Errorf("the first server's problem is %q", detail)
	}
	time.Sleep(10 * s.CheckInterval)
	if got := tunnelRuns(fake, s); got != "first third" {
		t.Errorf("the tunnel used the servers %s, want only one change", got)
	}
}

func TestABrokenCheckTargetCutsNothing(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second")
	s.RecheckAfter = 50 * time.Millisecond // Search again and again
	address, works := page(t)
	s.Profile.CheckURL = address
	run(t, s)
	eventually(t, "the first server is up", upOn(s, "first"))
	pid := s.Status().SSHPID

	works.Store(false)
	eventually(t, "the tunnel is unhealthy", func() bool { return s.Status().State == StateUnhealthy })
	eventually(t, "several searches", func() bool { return strings.Count(hosts(fake), "second") >= 3 })
	works.Store(true)
	eventually(t, "the tunnel is healthy again", upOn(s, "first"))
	if status := s.Status(); status.SSHPID != pid || tunnelRuns(fake, s) != "first" {
		t.Errorf("the tunnel was cut: %+v, runs %s", status, tunnelRuns(fake, s))
	}
}

func TestAnUnhealthyTunnelLooksForABetterServerLater(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second")
	s.RecheckAfter = 300 * time.Millisecond
	s.Profile.CheckURL, _ = page(t)
	fake.SetMode(fakessh.NoExit)
	run(t, s)
	eventually(t, "the tunnel is unhealthy", func() bool { return s.Status().State == StateUnhealthy })
	fake.SetHostMode("second", fakessh.Up)
	eventually(t, "the second server is up", upOn(s, "second"))
}

func TestStoppingEndsASearch(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second")
	s.Profile.CheckURL, _ = page(t)
	fake.SetHostMode("first", fakessh.NoExit)
	fake.SetHostMode("second", fakessh.Hang)
	stop := run(t, s)
	eventually(t, "a search is under way", func() bool { return strings.Contains(hosts(fake), "second") })
	if err := stop(); err != nil {
		t.Errorf("Run = %v", err)
	}
	for _, call := range fake.Calls() {
		if process, err := os.FindProcess(call.PID); err == nil && runtime.GOOS != "windows" && process.Signal(syscall.Signal(0)) == nil {
			t.Errorf("ssh for %s still runs", call.Host())
		}
	}
}

func TestASingleServerStaysWhenTheCheckFails(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "only")
	s.RecheckAfter = 0
	address, works := page(t)
	works.Store(false)
	s.Profile.CheckURL = address
	run(t, s)
	eventually(t, "the tunnel is unhealthy", func() bool { return s.Status().State == StateUnhealthy })
	time.Sleep(10 * s.CheckInterval)
	if got := hosts(fake); got != "only" {
		t.Errorf("the tunnel was restarted: %s", got)
	}
	if detail := s.Status().Detail; !strings.HasSuffix(detail, "answers with HTTP status 502") {
		t.Errorf("the reason is %q", detail)
	}
}

func TestCheckPageShowsNothingFromTheServer(t *testing.T) {
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	for _, answer := range []string{"HTTP/1.1 503 INJECTED\r\nContent-Length: 0\r\n\r\n", "INJECTED\r\n\r\n", "HTTP/1.1 9x9 INJECTED\r\n\r\n"} {
		go func() {
			conn, err := proxy.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			io.ReadFull(conn, make([]byte, 3))
			conn.Write([]byte{5, 0})
			io.ReadFull(conn, make([]byte, 10))
			conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
			conn.Read(make([]byte, 4096))
			io.WriteString(conn, answer)
		}()
		err := checkPage(t.Context(), proxy.Addr().String(), "http://192.0.2.1/")
		if err == nil || strings.Contains(err.Error(), "INJECTED") || strings.Contains(err.Error(), "9x9") {
			t.Errorf("the answer %q gives %v", answer, err)
		}
	}
}

func TestOnlyKnownServersTakeOverAfterAChangedKey(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetHostMode("first", fakessh.ChangedKey)
	fake.SetHostMode("unknown", fakessh.NewKey)
	s := newFailoverSupervisor(t, fake, "first", "unknown", "known")
	run(t, s)
	eventually(t, "the known server is up", upOn(s, "known"))
	unknown := s.Status().Servers[1]
	if unknown.Role != "failed" || !strings.Contains(unknown.Detail, "is not known yet") || !strings.Contains(unknown.Detail, "autossh-proxy trust home") {
		t.Errorf("the unknown server is %+v", unknown)
	}
	for _, call := range fake.Calls()[1:] {
		if slices.Contains(call.Args, acceptNewKey) {
			t.Errorf("a new key of %s would be accepted", call.Host())
		}
	}
}

func TestANewServerIsAcceptedAfterAnOrdinaryFailure(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetHostMode("first", fakessh.Refused)
	fake.SetHostMode("second", fakessh.NewKey)
	s := newFailoverSupervisor(t, fake, "first", "second")
	run(t, s)
	eventually(t, "the second server is up", upOn(s, "second"))
}

func TestABusyForwardOfOneServerDoesNotStopTheOthers(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetHostMode("first", fakessh.BusyPort)
	s := newFailoverSupervisor(t, fake, "first", "second")
	run(t, s)
	eventually(t, "the second server is up", upOn(s, "second"))
	if got := hosts(fake); got != "first second" {
		t.Errorf("the servers were used in the order %s", got)
	}
	if detail := s.Status().Servers[0].Detail; !strings.Contains(detail, "[127.0.0.1]:5432: Address already in use") {
		t.Errorf("the first server's problem is %q", detail)
	}
}

func TestABusyForwardLaterHasTheUsualDelay(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second")
	run(t, s)
	eventually(t, "the first server is up", upOn(s, "first"))
	fake.SetHostMode("first", fakessh.BusyPort)
	fake.SetHostMode("second", fakessh.Refused)
	killProcess(t, s.Status().SSHPID)
	eventually(t, "both servers fail", func() bool { return len(fake.Calls()) >= 4 })
	fake.SetHostMode("second", fakessh.Up)
	eventually(t, "the second server is up", upOn(s, "second"))
}
