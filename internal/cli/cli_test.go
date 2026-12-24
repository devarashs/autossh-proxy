package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devarashs/autossh-proxy/internal/fakessh"
	"github.com/devarashs/autossh-proxy/internal/profile"
	"github.com/devarashs/autossh-proxy/internal/tunnel"
)

func TestMain(m *testing.M) {
	fakessh.Main()
	// 'start' runs its own executable again, which here is the test binary.
	if len(os.Args) > 1 && os.Args[1] == "run" {
		os.Exit(Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// box is an isolated installation: its own home directory and a fake ssh.
type box struct {
	t      *testing.T
	home   string
	key    string
	fake   *fakessh.Fake
	stdout string
	stderr string
}

func newBox(t *testing.T) *box {
	t.Helper()
	// t.TempDir can be too long for a unix socket.
	home, err := os.MkdirTemp("", "ap")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	b := &box{t: t, home: home, fake: fakessh.Install(t)}
	t.Setenv("HOME", b.home)
	t.Setenv("USERPROFILE", b.home)
	t.Setenv(homeVariable, "")
	b.key = filepath.Join(b.home, "my key")
	if err := os.WriteFile(b.key, []byte("not a real key"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, p := range b.profiles() {
			b.run("stop", p.Name)
		}
	})
	return b
}

// run executes a command without a terminal and returns its exit code.
func (b *box) run(args ...string) int {
	b.t.Helper()
	stdin, input, err := os.Pipe()
	if err != nil {
		b.t.Fatal(err)
	}
	defer stdin.Close()
	input.Close()
	var stdout, stderr strings.Builder
	code := Run(args, stdin, &stdout, &stderr)
	b.stdout, b.stderr = stdout.String(), stderr.String()
	return code
}

func (b *box) want(code int, args ...string) {
	b.t.Helper()
	if got := b.run(args...); got != code {
		b.t.Fatalf("%q exited with %d, want %d\nstdout: %s\nstderr: %s", args, got, code, b.stdout, b.stderr)
	}
}

func (b *box) wantText(where, text string) {
	b.t.Helper()
	if !strings.Contains(where, text) {
		b.t.Errorf("%q is missing from:\n%s", text, where)
	}
}

func (b *box) profiles() []profile.Profile {
	b.t.Helper()
	profiles, err := profile.Store{Dir: filepath.Join(b.home, ".autossh-proxy")}.Load()
	if err != nil {
		b.t.Fatal(err)
	}
	return profiles
}

func (b *box) status(name string) tunnel.Status {
	b.t.Helper()
	b.run("status", "-json", name)
	var statuses []tunnel.Status
	if err := json.Unmarshal([]byte(b.stdout), &statuses); err != nil || len(statuses) != 1 {
		b.t.Fatalf("status printed %q, %q: %v", b.stdout, b.stderr, err)
	}
	return statuses[0]
}

// addHome saves a profile named home and returns its local address.
func (b *box) addHome() string {
	b.t.Helper()
	listen := freeAddress(b.t)
	b.want(exitOK, "add", "home", "-host", "vps.example.com", "-user", "alice", "-port", "2222", "-key", b.key, "-listen", listen)
	return listen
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

var lastDialError error

func canConnect(address string) bool {
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		lastDialError = err
	}
	if err == nil {
		conn.Close()
	}
	return err == nil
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

func TestUsage(t *testing.T) {
	b := newBox(t)
	b.want(exitUsage)
	b.wantText(b.stderr, "Usage:")
	b.want(exitOK, "help")
	b.wantText(b.stdout, "Usage:")
	b.want(exitOK, "add", "-h")
	b.want(exitOK, "version")
	b.want(exitUsage, "frobnicate")
	b.wantText(b.stderr, `unknown command "frobnicate"`)
	b.want(exitUsage, "start")
	b.want(exitUsage, "start", "a", "b")
	b.want(exitUsage, "start", "-frobnicate", "a")
	for _, command := range []string{"edit", "remove", "start", "stop", "status", "logs", "run"} {
		if b.run(command, "nobody", "-h") != exitOK {
			t.Errorf("%s -h failed", command)
		}
		args := []string{command, "nobody"}
		if command == "edit" {
			args = append(args, "-port", "1")
		}
		if command == "run" {
			b.want(exitPermanent, args...)
		} else {
			b.want(exitError, args...)
		}
		b.wantText(b.stderr, `no such profile: "nobody"`)
	}
}

func TestNullDeviceIsNotATerminal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not identify its null device")
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if isTerminal(null) {
		t.Error("the null device counts as a terminal")
	}
}

func TestAddUsesDefaults(t *testing.T) {
	b := newBox(t)
	b.want(exitOK, "add", "home", "-host", "vps.example.com", "-user", "alice")
	want := profile.Profile{Name: "home", Listen: "127.0.0.1:1080", Servers: []profile.Server{{Host: "vps.example.com", Port: 22, User: "alice"}}}
	if got := b.profiles(); len(got) != 1 || fmt.Sprint(got[0]) != fmt.Sprint(want) {
		t.Errorf("saved %+v, want %+v", got, want)
	}
	b.want(exitError, "add", "home", "-host", "other", "-user", "bob")
	b.wantText(b.stderr, "already exists")
}

func TestAddRefusesInvalidValues(t *testing.T) {
	b := newBox(t)
	valid := []string{"-host", "vps", "-user", "alice"}
	for _, args := range [][]string{
		{"-listen", "70000"}, {"-port", "abc"}, {"-key", "/no/such/key"}, {"-key", b.home}, {"-host", "-oX"}, {"-user", ""},
	} {
		b.want(exitError, slices.Concat([]string{"add", "home"}, valid, args)...)
	}
	b.want(exitError, append([]string{"add", "bad name"}, valid...)...)
	b.want(exitUsage, "add", "home", "-host", "vps")
	b.wantText(b.stderr, "-user is required")
	if got := b.profiles(); len(got) != 0 {
		t.Errorf("saved %+v", got)
	}
}

func TestAddExpandsTilde(t *testing.T) {
	b := newBox(t)
	b.want(exitOK, "add", "home", "-host", "vps", "-user", "alice", "-key", "~/my key")
	if got := b.profiles()[0].Servers[0].Identity; got != b.key {
		t.Errorf("the key path is %q, want %q", got, b.key)
	}
}

func TestWarnings(t *testing.T) {
	b := newBox(t)
	b.want(exitOK, "add", "open", "-host", "vps", "-user", "alice", "-listen", "0.0.0.0:1080")
	b.wantText(b.stderr, "warning: 0.0.0.0:1080 can be reached from other computers")
	b.want(exitOK, "add", "local", "-host", "vps", "-user", "alice", "-listen", "1081")
	if b.stderr != "" {
		t.Errorf("unexpected warning: %s", b.stderr)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(b.key, 0o644); err != nil {
			t.Fatal(err)
		}
		b.want(exitOK, "edit", "local", "-key", b.key)
		b.wantText(b.stderr, "chmod 600")
	}
}

func TestWarnsAboutASharedPort(t *testing.T) {
	b := newBox(t)
	b.want(exitOK, "add", "one", "-host", "vps", "-user", "alice")
	b.want(exitOK, "add", "two", "-host", "vps", "-user", "alice")
	b.wantText(b.stderr, "two uses the same local address as one")
}

// The names of two profiles are never taken for one another as numbers.
func TestNamesAreComparedAsText(t *testing.T) {
	b := newBox(t)
	for _, name := range []string{"10", "010"} {
		b.want(exitOK, "add", name, "-host", "vps", "-user", "alice", "-listen", freeAddress(t))
		b.want(exitOK, "start", name)
	}
	b.want(exitOK, "stop", "010")
	b.want(exitOK, "status", "10")
	b.want(exitNotUp, "status", "010")
}

func TestRunTellsPermanentFailuresApart(t *testing.T) {
	b := newBox(t)
	b.want(exitPermanent, "run", "nobody")
	b.addHome()
	b.fake.SetMode(fakessh.Login)
	b.want(exitPermanent, "run", "home")
	b.wantText(b.stderr, "refused the login")
	// Something that may be gone next time.
	run := filepath.Join(b.home, ".autossh-proxy", "run")
	if err := os.RemoveAll(run); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.want(exitError, "run", "home")
	if err := os.Remove(run); err != nil {
		t.Fatal(err)
	}
}

func TestPrompts(t *testing.T) {
	b := newBox(t)
	ask := func(input string, args ...string) (string, error) {
		var stdout, stderr strings.Builder
		a := &app{stdin: bufio.NewReader(strings.NewReader(input)), interactive: true, stdout: &stdout, stderr: &stderr}
		err := a.run(args)
		return stdout.String() + stderr.String(), err
	}
	// Empty and invalid answers are asked again.
	output, err := ask("\nvps.example.com\n\nalice\nabc\n2222\n~/my key\n70000\n41080\n", "add", "home")
	if err != nil {
		t.Fatal(err, output)
	}
	b.wantText(output, "host cannot be empty")
	b.wantText(output, "user cannot be empty")
	b.wantText(output, `port "abc" is not a number`)
	want := profile.Profile{Name: "home", Listen: "127.0.0.1:41080", Servers: []profile.Server{{Host: "vps.example.com", Port: 2222, User: "alice", Identity: b.key}}}
	if got := b.profiles()[0]; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("saved %+v, want %+v", got, want)
	}

	// Editing shows the current values, and an empty answer keeps them.
	output, err = ask("\nbob\n\n-\n\n", "edit", "home")
	if err != nil {
		t.Fatal(err, output)
	}
	b.wantText(output, "[vps.example.com]")
	want.Servers = []profile.Server{{Host: "vps.example.com", Port: 2222, User: "bob"}}
	if got := b.profiles()[0]; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("saved %+v, want %+v", got, want)
	}

	if _, err := ask("vps\n", "add", "other"); err == nil || len(b.profiles()) != 1 {
		t.Errorf("input that ends early was saved: %v", err)
	}
}

func TestEditChangesOnlyTheGivenValues(t *testing.T) {
	b := newBox(t)
	listen := b.addHome()
	b.want(exitOK, "add", "other", "-host", "vps", "-user", "carol")
	b.want(exitUsage, "edit", "home")
	b.want(exitError, "edit", "home", "-port", "0")
	b.want(exitOK, "edit", "-user", "bob", "home")
	got := b.profiles()
	if s := got[0].Servers[0]; s.User != "bob" || s.Host != "vps.example.com" || s.Port != 2222 || s.Identity != b.key || got[0].Listen != listen {
		t.Errorf("the profile is %+v", got[0])
	}
	if got[1].Servers[0].User != "carol" {
		t.Errorf("another profile changed: %+v", got[1])
	}
}

func TestServers(t *testing.T) {
	b := newBox(t)
	b.addHome()
	b.want(exitUsage, "add-server", "home")
	b.want(exitOK, "add-server", "home", "-host", "backup.example.com")
	b.want(exitError, "add-server", "home", "-host", "backup.example.com")
	b.wantText(b.stderr, "listed twice")
	b.want(exitOK, "add-server", "home", "-host", "third.example.com", "-user", "bob", "-port", "22", "-key", "-")
	servers := b.profiles()[0].Servers
	if want := (profile.Server{Host: "backup.example.com", Port: 2222, User: "alice", Identity: b.key}); len(servers) != 3 || servers[1] != want {
		t.Errorf("servers are %+v, want %+v second", servers, want)
	}
	if want := (profile.Server{Host: "third.example.com", Port: 22, User: "bob"}); servers[2] != want {
		t.Errorf("the third server is %+v, want %+v", servers[2], want)
	}

	b.want(exitUsage, "edit", "home", "-server", "2")
	b.want(exitUsage, "edit", "home", "-server", "4", "-user", "x")
	b.want(exitOK, "edit", "home", "-server", "2", "-user", "carol")
	b.want(exitOK, "list")
	b.wantText(b.stdout, "carol@backup.example.com:2222")

	b.want(exitUsage, "remove-server", "home", "0")
	b.want(exitUsage, "remove-server", "home", "x")
	b.want(exitOK, "remove-server", "home", "1")
	b.want(exitOK, "remove-server", "home", "2")
	if servers := b.profiles()[0].Servers; len(servers) != 1 || servers[0].User != "carol" {
		t.Errorf("left with %+v", servers)
	}
	b.want(exitError, "remove-server", "home", "1")
	b.wantText(b.stderr, "only server")
}

func TestCheckURL(t *testing.T) {
	b := newBox(t)
	b.addHome()
	for _, address := range []string{"example.com", "ftp://example.com", "http://", "http://user:secret@example.com"} {
		b.want(exitError, "edit", "home", "-check", address)
	}
	b.want(exitOK, "edit", "home", "-check", "https://example.com/")
	if got := b.profiles()[0].CheckURL; got != "https://example.com/" {
		t.Errorf("the check URL is %q", got)
	}
	b.want(exitOK, "edit", "home", "-check", "-")
	if got := b.profiles()[0].CheckURL; got != "" {
		t.Errorf("the check URL is still %q", got)
	}
}

func TestStatusShowsTheServers(t *testing.T) {
	b := newBox(t)
	b.addHome()
	b.want(exitOK, "add-server", "home", "-host", "backup.example.com")
	b.fake.SetHostMode("vps.example.com", fakessh.Refused)
	b.want(exitOK, "start", "home")
	b.wantText(b.stdout, "through alice@backup.example.com:2222")
	b.want(exitOK, "status", "home")
	b.wantText(b.stdout, "1. alice@vps.example.com:2222: ")
	b.wantText(b.stdout, "Connection refused")
	b.wantText(b.stdout, "2. alice@backup.example.com:2222: active")
}

func TestTrust(t *testing.T) {
	b := newBox(t)
	b.addHome()
	b.want(exitOK, "add-server", "home", "-host", "backup.example.com")
	b.wantText(b.stdout, "autossh-proxy trust home")
	b.want(exitOK, "trust", "home")
	b.wantText(b.stdout, "alice@backup.example.com:2222: connected, and its key is recorded")
	for _, call := range b.fake.Calls() {
		if !slices.Contains(call.Args, "BatchMode=yes") || !slices.Contains(call.Args, "StrictHostKeyChecking=accept-new") || call.Args[len(call.Args)-1] != "true" {
			t.Errorf("ssh got %q", call.Args)
		}
	}

	if strings.Contains(b.stderr, "without being confirmed") || !slices.Contains(b.fake.Calls()[0].Args, "RemoteCommand=none") {
		t.Errorf("trust printed %q, and ssh got %q", b.stderr, b.fake.Calls()[0].Args)
	}
	b.fake.SetHostMode("backup.example.com", fakessh.NewKey)
	b.want(exitOK, "trust", "home")
	b.wantText(b.stderr, "the key of alice@backup.example.com:2222 was new, and was recorded without being confirmed")
	b.wantText(b.stderr, "provider: SHA256:abc+/1\n")
	if strings.Contains(b.stderr, ". o .") {
		t.Errorf("trust shows the picture of the key: %s", b.stderr)
	}

	b.fake.SetHostMode("backup.example.com", fakessh.ChangedKey)
	b.want(exitError, "trust", "home")
	b.wantText(b.stderr, "alice@backup.example.com:2222: the server's key is not the one recorded")
	b.wantText(b.stderr, "1 of 2 servers")
}

func TestStartWarnsAboutAServerThatIsNotUsed(t *testing.T) {
	b := newBox(t)
	b.addHome()
	b.want(exitOK, "add-server", "home", "-host", "backup.example.com")
	b.fake.SetHostMode("vps.example.com", fakessh.ChangedKey)
	b.want(exitOK, "start", "home")
	b.wantText(b.stderr, "warning: alice@vps.example.com:2222 is not used: the server's key is not the one recorded")
}

// systemd must not try again and again next to a tunnel started by hand.
func TestRunNextToARunningTunnel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("locking is not supported on Windows")
	}
	b := newBox(t)
	b.addHome()
	b.want(exitOK, "start", "home")
	b.want(exitPermanent, "run", "home")
	b.wantText(b.stderr, "stop it first with: autossh-proxy stop home")
}

func TestSystemdUnit(t *testing.T) {
	b := newBox(t)
	b.want(exitOK, "systemd-unit")
	b.wantText(b.stdout, " run %i\n")
	b.wantText(b.stdout, "RestartPreventExitStatus=2 4\n")
	if strings.Contains(b.stdout, homeVariable) {
		t.Errorf("the unit sets the default directory:\n%s", b.stdout)
	}
	t.Setenv(homeVariable, filepath.Join(b.home, "100% mine"))
	b.want(exitOK, "systemd-unit")
	b.wantText(b.stdout, `Environment="`+homeVariable+`=`)
	b.wantText(b.stdout, `100%% mine"`)
}

func TestListAndRemove(t *testing.T) {
	b := newBox(t)
	b.want(exitOK, "list")
	b.wantText(b.stdout, "No profiles.")
	b.want(exitOK, "list", "-json")
	if strings.TrimSpace(b.stdout) != "[]" {
		t.Errorf("an empty list prints %q", b.stdout)
	}
	for _, name := range []string{"first", "second", "third"} {
		b.want(exitOK, "add", name, "-host", "vps", "-user", "alice")
	}
	b.want(exitOK, "remove", "second")
	b.want(exitOK, "list")
	b.wantText(b.stdout, "alice@vps:22")
	if got := b.profiles(); len(got) != 2 || got[0].Name != "first" || got[1].Name != "third" {
		t.Errorf("left with %+v", got)
	}
}

func TestStartStopAndStatus(t *testing.T) {
	b := newBox(t)
	listen := b.addHome()
	b.want(exitNotUp, "status", "home")
	b.wantText(b.stdout, "stopped")

	b.want(exitOK, "start", "home")
	b.wantText(b.stdout, "home is up: SOCKS5 proxy on "+listen)
	if !canConnect(listen) {
		t.Error("start returned before the proxy accepted connections:", lastDialError)
	}
	args := strings.Join(b.fake.Calls()[0].Args, "\n") + "\n"
	for _, want := range []string{
		"-N\n", "-D\n" + listen + "\n", "-p\n2222\n", "ServerAliveInterval=60\n", "ServerAliveCountMax=3\n",
		"-i\n" + b.key + "\nalice@vps.example.com\n",
	} {
		b.wantText(args, want)
	}
	b.want(exitOK, "status", "home")
	b.wantText(b.stdout, "up")

	b.want(exitOK, "start", "home")
	b.wantText(b.stdout, "already running")
	if calls := b.fake.Calls(); len(calls) != 1 {
		t.Errorf("ssh ran %d times", len(calls))
	}
	b.want(exitOK, "edit", "home", "-port", "22")
	b.wantText(b.stdout, "keeps its old settings")

	b.want(exitOK, "stop", "home")
	b.wantText(b.stdout, "Stopped home.")
	if canConnect(listen) {
		t.Error("stop returned while the proxy still accepts connections")
	}
	b.want(exitOK, "stop", "home")
	b.wantText(b.stdout, "was not running")
	b.want(exitOK, "logs", "home", "-n", "2")
	if lines := strings.Split(strings.TrimSpace(b.stdout), "\n"); len(lines) != 2 || !strings.Contains(lines[1], "stopped") {
		t.Errorf("logs printed %q", lines)
	}
}

func TestStartReportsFailures(t *testing.T) {
	b := newBox(t)
	listen := b.addHome()

	b.fake.SetMode(fakessh.Login)
	b.want(exitError, "start", "home")
	b.wantText(b.stderr, "refused the login")
	if status := b.status("home"); status.State != tunnel.StateFailed {
		t.Errorf("status is %+v", status)
	}

	b.fake.SetMode(fakessh.ChangedKey)
	b.want(exitError, "start", "home")
	b.wantText(b.stderr, "-f '/home/alice/.ssh/known_hosts' -R 'vps-alias'")

	b.fake.SetMode(fakessh.Up)
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	b.want(exitError, "start", "home")
	b.wantText(b.stderr, "already in use")
	listener.Close()

	b.want(exitOK, "start", "home")
	b.want(exitOK, "stop", "home")

	if err := os.Remove(b.key); err != nil {
		t.Fatal(err)
	}
	b.want(exitError, "start", "home")
	b.wantText(b.stderr, "does not exist")
}

func TestStartWaitsForAFailedSupervisorToEnd(t *testing.T) {
	b := newBox(t)
	b.addHome()
	// Stand in for a supervisor that has failed, but has not ended yet.
	run := filepath.Join(b.home, ".autossh-proxy", "run")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(run, "home.sock"))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(500*time.Millisecond, func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			bufio.NewReader(conn).ReadString('\n')
			io.WriteString(conn, `{"state": "failed", "detail": "an old failure"}`)
			conn.Close()
		}
	}()
	b.want(exitOK, "start", "home")
}

func TestTwoStartsAtOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("locking is not supported on Windows")
	}
	b := newBox(t)
	b.addHome()
	// Stand in for another start that is under way.
	r := tunnel.Runtime{Dir: filepath.Join(b.home, ".autossh-proxy", "run")}
	if err := r.Prepare("home"); err != nil {
		t.Fatal(err)
	}
	unlock, err := r.LockStart("home")
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	b.want(exitNotUp, "start", "home", "-wait", "300ms")
	b.wantText(b.stdout, "already starting")
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("start took %v", took)
	}
	if calls := b.fake.Calls(); len(calls) != 0 {
		t.Errorf("ssh was started: %v", calls)
	}
	unlock()
	b.want(exitOK, "start", "home")
}

func TestStartKeepsTryingInTheBackground(t *testing.T) {
	b := newBox(t)
	b.addHome()
	b.fake.SetMode(fakessh.Refused)
	b.want(exitNotUp, "start", "home", "-wait", "1s")
	b.wantText(b.stderr, "Connection refused")
	b.wantText(b.stderr, "keeps trying")
	b.fake.SetMode(fakessh.Up)
	b.want(exitOK, "start", "home")
	b.wantText(b.stdout, "already running")
	b.wantText(b.stdout, "is up")
}

func TestRemoveStopsTheTunnel(t *testing.T) {
	b := newBox(t)
	listen := b.addHome()
	b.want(exitOK, "start", "home")
	b.want(exitOK, "remove", "home")
	b.wantText(b.stdout, "Stopped and removed home.")
	if canConnect(listen) {
		t.Error("the tunnel still runs")
	}
	if files, _ := filepath.Glob(filepath.Join(b.home, ".autossh-proxy", "run", "*")); len(files) != 0 && runtime.GOOS != "windows" {
		t.Errorf("left behind %v", files)
	}
}

func TestImportLeavesTheOldFileAlone(t *testing.T) {
	b := newBox(t)
	old := filepath.Join(b.home, ".ssh_settings", "proxies.conf")
	b.want(exitError, "import")
	if err := os.Mkdir(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "home:1080:alice:vps.example.com:22:~/my key\nMy VPS:1081:bob:192.0.2.7:2200:/no/such/key\ngarbage\n"
	if err := os.WriteFile(old, []byte(content), 0o400); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}

	b.want(exitError, "import")
	b.wantText(b.stdout, "home: imported\n")
	b.wantText(b.stdout, `My-VPS: imported from "My VPS"`)
	b.wantText(b.stderr, "line 3: skipped")
	b.wantText(b.stderr, "My-VPS: private key")
	b.wantText(b.stderr, "1 of 3 lines could not be imported")
	if got := b.profiles(); len(got) != 2 || got[0].Servers[0].Identity != b.key || got[1].Listen != "127.0.0.1:1081" {
		t.Errorf("imported %+v", got)
	}
	b.want(exitError, "import", old)
	b.wantText(b.stdout, "home: already saved")

	after, err := os.ReadFile(old)
	if err != nil || string(after) != content {
		t.Errorf("the old file now holds %q, %v", after, err)
	}
	if info, err := os.Stat(old); err != nil || !info.ModTime().Equal(past) {
		t.Errorf("the old file was touched: %v, %v", info.ModTime(), err)
	}
}
