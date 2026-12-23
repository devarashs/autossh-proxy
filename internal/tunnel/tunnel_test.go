package tunnel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/devarashs/autossh-proxy/internal/fakessh"
	"github.com/devarashs/autossh-proxy/internal/profile"
)

func TestMain(m *testing.M) {
	fakessh.Main()
	os.Exit(m.Run())
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

func testProfile(t *testing.T) profile.Profile {
	return profile.Profile{Name: "home", Listen: freeAddress(t), Servers: []profile.Server{
		{Host: "vps.example.com", Port: 2222, User: "alice"},
	}}
}

func newTestSupervisor(t *testing.T, fake *fakessh.Fake) *Supervisor {
	s := NewSupervisor(testProfile(t), fake.Path, filepath.Join(t.TempDir(), "ssh", "known_hosts"), slog.New(slog.DiscardHandler))
	s.MinDelay, s.MaxDelay = 10*time.Millisecond, 50*time.Millisecond
	return s
}

// run starts the supervisor and returns a function that stops it and gives
// the result of Run.
func run(t *testing.T, s *Supervisor) (stop func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- s.Run(ctx) }()
	stopped := false
	var err error
	stop = func() error {
		cancel()
		if !stopped {
			err, stopped = <-result, true
		}
		return err
	}
	t.Cleanup(func() { stop() })
	return stop
}

func killProcess(t *testing.T, pid int) {
	t.Helper()
	process, err := os.FindProcess(pid)
	if err == nil {
		err = process.Kill()
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestSSHArguments(t *testing.T) {
	server := profile.Server{Host: "vps.example.com", Port: 2222, User: "alice", Identity: "/keys/my key"}
	got := sshArgs("127.0.0.1:1080", server, "/home/a b/100%/known_hosts", false)
	want := []string{
		"-N", "-T", "-D", "127.0.0.1:1080", "-p", "2222",
		"-o", "ServerAliveInterval=60", "-o", "ServerAliveCountMax=3", "-o", "ConnectTimeout=15",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "StrictHostKeyChecking=accept-new", "-o", `UserKnownHostsFile="/home/a b/100%%/known_hosts"`,
		"-o", "BatchMode=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none",
		"-i", "/keys/my key", "alice@vps.example.com",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	server.Identity = ""
	if got := sshArgs("127.0.0.1:1080", server, "/k", false); strings.Contains(strings.Join(got, " "), " -i ") {
		t.Errorf("a key is named although the profile has none: %q", got)
	}
}

func TestSupervisorIsUpOnlyWhenThePortAnswers(t *testing.T) {
	fake := fakessh.Install(t)
	for _, mode := range []string{fakessh.Hang, fakessh.Deaf} {
		fake.SetMode(mode)
		before := len(fake.Calls())
		s := newTestSupervisor(t, fake)
		stop := run(t, s)
		eventually(t, "ssh runs", func() bool { return len(fake.Calls()) > before })
		time.Sleep(5 * probeInterval)
		if got := s.Status().State; got != StateConnecting {
			t.Errorf("mode %s: state is %q, want connecting", mode, got)
		}
		if err := stop(); err != nil {
			t.Errorf("mode %s: Run = %v", mode, err)
		}
	}

	fake.SetMode(fakessh.Up)
	s := newTestSupervisor(t, fake)
	stop := run(t, s)
	eventually(t, "the tunnel is up", func() bool { return s.Status().State == StateUp })
	if !answers(s.Profile.Listen, time.Second) {
		t.Error("the tunnel is reported as up, but does not answer")
	}
	if err := stop(); err != nil {
		t.Errorf("Run = %v", err)
	}
	if got := s.Status(); got.State != StateStopped || got.SSHPID != 0 {
		t.Errorf("status after stopping is %+v", got)
	}
	if !portIsFree(s.Profile.Listen) {
		t.Error("ssh still holds the port after Run returned")
	}
}

func TestSupervisorRestartsADroppedConnection(t *testing.T) {
	fake := fakessh.Install(t)
	s := newTestSupervisor(t, fake)
	run(t, s)
	eventually(t, "the tunnel is up", func() bool { return s.Status().State == StateUp })
	first := s.Status().SSHPID
	killProcess(t, first)
	eventually(t, "the tunnel is up again", func() bool {
		status := s.Status()
		return status.State == StateUp && status.SSHPID != first
	})
	if status := s.Status(); status.Restarts != 1 || status.Detail != "" {
		t.Errorf("status is %+v, want one restart and no problem", status)
	}
}

func TestSupervisorKeepsTryingWhenTheServerIsAway(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetMode(fakessh.Refused)
	s := newTestSupervisor(t, fake)
	run(t, s)
	eventually(t, "several attempts", func() bool { return len(fake.Calls()) >= 3 })
	if status := s.Status(); !strings.Contains(status.Detail, "Connection refused") {
		t.Errorf("the reason is missing from %+v", status)
	}
	fake.SetMode(fakessh.Up)
	eventually(t, "the tunnel is up", func() bool { return s.Status().State == StateUp })
}

func TestSupervisorGivesUpWhenRetryingCannotHelp(t *testing.T) {
	fake := fakessh.Install(t)
	for mode, want := range map[string]string{
		fakessh.Login:      "the server refused the login",
		fakessh.ChangedKey: "ssh-keygen -f '",
	} {
		fake.SetMode(mode)
		before := len(fake.Calls())
		s := newTestSupervisor(t, fake)
		var permanent *PermanentError
		if err := s.Run(t.Context()); !errors.As(err, &permanent) || !strings.Contains(err.Error(), want) {
			t.Errorf("mode %s: Run = %v, want a permanent error with %q", mode, err, want)
		}
		if calls := len(fake.Calls()) - before; calls != 1 {
			t.Errorf("mode %s: ssh ran %d times, want once", mode, calls)
		}
		if got := s.Status().State; got != StateFailed {
			t.Errorf("mode %s: state is %q, want failed", mode, got)
		}
	}
}

func TestSupervisorReportsABusyPort(t *testing.T) {
	fake := fakessh.Install(t)
	s := newTestSupervisor(t, fake)
	listener, err := net.Listen("tcp", s.Profile.Listen)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := s.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Errorf("Run = %v, want an error about the port", err)
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("ssh was started: %v", calls)
	}
}

func TestSupervisorNeedsAPlaceForServerKeys(t *testing.T) {
	fake := fakessh.Install(t)
	s := newTestSupervisor(t, fake)
	s.KnownHosts = t.TempDir() // A directory cannot be written like a file
	if err := s.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot record server keys") {
		t.Errorf("Run = %v, want an error about server keys", err)
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("ssh was started: %v", calls)
	}
}

func TestSSHOutputExplainsFailures(t *testing.T) {
	server := profile.Server{Host: "vps", Port: 22, User: "alice"}
	tests := []struct {
		output string
		kind   failureKind
		reason string
	}{
		{"ssh: connect to host vps port 22: Connection timed out\r\n", failureOther, "ssh: connect to host vps port 22: Connection timed out"},
		{"ssh: Could not resolve hostname vps: Name or service not known", failureOther, "Could not resolve hostname"},
		{"Permissions 0644 for '/k' are too open.\nLoad key \"/k\": bad permissions\nalice@vps: Permission denied (publickey).\n", failureLogin, "bad permissions"},
		{"Received disconnect from 192.0.2.1 port 22:2: Too many authentication failures\n", failureLogin, "Too many"},
		{"bind [127.0.0.1]:1080: Address already in use\ncannot listen to port: 1080\nCould not request local forwarding.\n", failurePort, "already in use"},
		{"@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @\nHost key verification failed.\n", failureChangedKey, "-R 'vps'"},
		{"Host key verification failed.\n", failureServerKey, "Host key verification failed."},
		{"command-line: line 0: Bad configuration option: x\n", failureConfig, "Bad configuration option"},
		{"banner \x1b[2J\x07end\n", failureOther, "banner  [2J end"},
		{"", failureOther, "ssh ended without a message"},
	}
	for _, test := range tests {
		o := &sshOutput{log: slog.New(slog.DiscardHandler)}
		for _, b := range []byte(test.output) { // Output can arrive in any pieces
			o.Write([]byte{b})
		}
		kind, reason := o.explain(nil, "127.0.0.1:1080", server, "/known")
		if kind != test.kind || !strings.Contains(reason, test.reason) {
			t.Errorf("output %q: got kind %d, %q; want kind %d, %q", test.output, kind, reason, test.kind, test.reason)
		}
	}
}

func TestBackoffGrowsToItsLimitAndStartsOver(t *testing.T) {
	b := backoff{min: time.Second, max: 10 * time.Second}
	for i, ceiling := range []time.Duration{1, 2, 4, 8, 10, 10} {
		ceiling *= time.Second
		if got := b.next(); got < ceiling/2 || got > ceiling {
			t.Errorf("delay %d is %v, want %v to %v", i, got, ceiling/2, ceiling)
		}
	}
	b.reset()
	if got := b.next(); got > time.Second {
		t.Errorf("the delay after a reset is %v", got)
	}
}

func TestProbeAddress(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:1080": "127.0.0.1:1080", "[::]:1080": "[::1]:1080", "192.0.2.1:1080": "192.0.2.1:1080",
	} {
		if got := probeAddress(listen); got != want {
			t.Errorf("probeAddress(%q) = %q, want %q", listen, got, want)
		}
	}
}

// shortTempDir is like t.TempDir, but short enough for a unix socket.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ap")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestPrepareExplainsAPathThatIsTooLong(t *testing.T) {
	r := Runtime{Dir: filepath.Join(t.TempDir(), strings.Repeat("x", maxSocketPath))}
	if err := r.Prepare("home"); err == nil || !strings.Contains(err.Error(), "AUTOSSH_PROXY_HOME") {
		t.Errorf("Prepare = %v", err)
	}
}

// host runs Runtime.Host in the background.
func host(t *testing.T, r Runtime, p profile.Profile, ssh string) <-chan error {
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	done := make(chan struct{})
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	go func() {
		defer close(done)
		result <- r.Host(ctx, p, ssh, knownHosts, io.Discard)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return result
}

func stateOf(t *testing.T, r Runtime, p profile.Profile) Status {
	t.Helper()
	status, err := r.Status(p)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestHostAnswersAndStops(t *testing.T) {
	fake := fakessh.Install(t)
	r, p := Runtime{Dir: filepath.Join(shortTempDir(t), "run")}, testProfile(t)
	if got := stateOf(t, r, p).State; got != StateStopped {
		t.Fatalf("state before starting is %q", got)
	}
	if err := r.Prepare(p.Name); err != nil {
		t.Fatal(err)
	}
	// A crash can leave the socket file behind.
	if err := os.WriteFile(r.file(p.Name, ".sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	result := host(t, r, p, fake.Path)
	eventually(t, "the tunnel is up", func() bool { return stateOf(t, r, p).State == StateUp })

	if runtime.GOOS != "windows" {
		if err := r.Host(t.Context(), p, fake.Path, "", nil); !errors.Is(err, ErrAlreadyRunning) {
			t.Errorf("a second Host = %v, want ErrAlreadyRunning", err)
		}
		for path, mode := range map[string]os.FileMode{r.Dir: 0o700, r.file(p.Name, ".sock"): 0o600, r.LogPath(p.Name): 0o600} {
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
				t.Errorf("%s: %v, %v; want mode %o", path, info.Mode(), err, mode)
			}
		}
	}

	if stopped, err := r.Stop(p.Name); err != nil || !stopped {
		t.Errorf("Stop = %v, %v", stopped, err)
	}
	if !portIsFree(p.Listen) {
		t.Error("ssh still runs after Stop returned")
	}
	if err := <-result; err != nil {
		t.Errorf("Host = %v", err)
	}
	if got := stateOf(t, r, p).State; got != StateStopped {
		t.Errorf("state after stopping is %q", got)
	}
	if stopped, err := r.Stop(p.Name); err != nil || stopped {
		t.Errorf("a second Stop = %v, %v", stopped, err)
	}
	if lines, err := r.LogLines(p.Name, 1); err != nil || len(lines) != 1 || !strings.Contains(lines[0], "msg=stopped") {
		t.Errorf("the last log line is %q, %v", lines, err)
	}
}

func TestHostRemembersWhyItFailed(t *testing.T) {
	fake := fakessh.Install(t)
	fake.SetMode(fakessh.Login)
	r, p := Runtime{Dir: shortTempDir(t)}, testProfile(t)
	if err := <-host(t, r, p, fake.Path); err == nil {
		t.Fatal("Host returned no error")
	}
	if status := stateOf(t, r, p); status.State != StateFailed || !strings.Contains(status.Detail, "refused the login") {
		t.Errorf("status is %+v", status)
	}
	fake.SetMode(fakessh.Up)
	host(t, r, p, fake.Path)
	eventually(t, "the tunnel is up", func() bool { return stateOf(t, r, p).State == StateUp })
	if _, err := r.Stop(p.Name); err != nil {
		t.Fatal(err)
	}
	if status := stateOf(t, r, p); status.State != StateStopped || status.Detail != "" {
		t.Errorf("the old failure is still reported: %+v", status)
	}
}

func TestLogFileKeepsOneOlderFile(t *testing.T) {
	r := Runtime{Dir: t.TempDir()}
	file := &rotatingFile{path: r.LogPath("home")}
	defer file.Close()
	line := strings.Repeat("x", 999) + "\n"
	for range 3000 {
		if _, err := file.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(r.Dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("found %v, %v; want two files", entries, err)
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err != nil || info.Size() > maxLogSize {
			t.Errorf("%s has %d bytes", entry.Name(), info.Size())
		}
	}
	// More lines than the current file has, so the older one is needed too.
	if lines, err := r.LogLines("home", 1500); err != nil || len(lines) != 1500 {
		t.Errorf("LogLines returned %d lines, %v", len(lines), err)
	}
}
