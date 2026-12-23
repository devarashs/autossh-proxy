package tunnel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

func TestCheckURLFindsAServerWithoutInternet(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second")
	s.Profile.CheckURL, _ = page(t)
	fake.SetHostMode("first", fakessh.NoExit) // Connects, but leads nowhere
	run(t, s)
	eventually(t, "the second server is up", upOn(s, "second"))
	if detail := s.Status().Servers[0].Detail; !strings.Contains(detail, "cannot reach "+s.Profile.CheckURL) {
		t.Errorf("the first server's problem is %q", detail)
	}
	time.Sleep(10 * s.CheckInterval)
	if got := hosts(fake); got != "first second" {
		t.Errorf("the servers were used in the order %s", got)
	}
}

func TestABrokenCheckTargetDoesNotCauseFlapping(t *testing.T) {
	fake := fakessh.Install(t)
	s := newFailoverSupervisor(t, fake, "first", "second")
	address, works := page(t)
	s.Profile.CheckURL = address
	run(t, s)
	eventually(t, "the first server is up", upOn(s, "first"))

	works.Store(false)
	eventually(t, "the tunnel is unhealthy", func() bool { return s.Status().State == StateUnhealthy })
	time.Sleep(20 * s.CheckInterval)
	// Each server got one chance. After that, the target is to blame.
	if got := hosts(fake); got != "first second" {
		t.Errorf("the servers were used in the order %s", got)
	}
	works.Store(true)
	eventually(t, "the tunnel is healthy again", upOn(s, "second"))
	if got := hosts(fake); got != "first second" {
		t.Errorf("recovering changed the server: %s", got)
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
	fake.SetHostMode("first", fakessh.Up)
	eventually(t, "the first server is up", upOn(s, "first"))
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
	if detail := s.Status().Detail; !strings.Contains(detail, "502 Bad Gateway") {
		t.Errorf("the reason is %q", detail)
	}
}
