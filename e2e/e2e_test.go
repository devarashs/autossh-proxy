//go:build e2e && unix

// Package e2e runs the real program with the real ssh against a real sshd on
// this computer. Run it with: go test -tags e2e ./e2e
//
// It needs sshd, but no root rights. It uses temporary keys and directories,
// and does not touch the user's own ssh files.
package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func command(t *testing.T, name string, args ...string) {
	t.Helper()
	if output, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %q: %v\n%s", name, args, err, output)
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	within(t, 30*time.Second, what, condition)
}

func within(t *testing.T, limit time.Duration, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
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

// startServer runs sshd with the given host key until the test ends or the
// returned function is called.
func startServer(t *testing.T, address, hostKey, authorizedKeys string) (stop func()) {
	t.Helper()
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		sshd = "/usr/sbin/sshd" // Often not on the PATH of normal users
	}
	config := filepath.Join(t.TempDir(), "sshd_config")
	content := fmt.Sprintf("ListenAddress %s\nHostKey %s\nAuthorizedKeysFile %s\nPidFile none\nStrictModes no\nUsePAM no\n"+
		"PasswordAuthentication no\nKbdInteractiveAuthentication no\n", address, hostKey, authorizedKeys)
	if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sshd, "-D", "-e", "-f", config)
	var log strings.Builder
	cmd.Stderr = &log
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("sshd log:\n%s", log.String())
		}
	})
	t.Cleanup(stop)
	eventually(t, "sshd listens", func() bool {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			conn.Close()
		}
		return err == nil
	})
	return stop
}

// network stands between ssh and sshd, so a test can cut the connection.
type network struct {
	listener net.Listener
	target   string

	mu      sync.Mutex
	down    bool
	stalled atomic.Bool
	conns   []net.Conn
}

func startNetwork(t *testing.T, target string) *network {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	n := &network{listener: listener, target: target}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			n.connect(client)
		}
	}()
	return n
}

func (n *network) connect(client net.Conn) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down {
		client.Close()
		return
	}
	server, err := net.Dial("tcp", n.target)
	if err != nil {
		client.Close()
		return
	}
	n.conns = append(n.conns, client, server)
	for _, pair := range [][2]net.Conn{{client, server}, {server, client}} {
		go func() {
			io.Copy(lossy{pair[0], &n.stalled}, pair[1])
			client.Close()
			server.Close()
		}()
	}
}

// lossy loses everything written to it while the network is stalled.
type lossy struct {
	io.Writer
	stalled *atomic.Bool
}

func (l lossy) Write(data []byte) (int, error) {
	if l.stalled.Load() {
		return len(data), nil
	}
	return l.Writer.Write(data)
}

// cut drops all connections. While the network is down, new ones fail too.
func (n *network) cut(down bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.down = down
	for _, conn := range n.conns {
		conn.Close()
	}
	n.conns = nil
}

func (n *network) repair() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.down = false
}

// program is the built binary with its own home directory.
type program struct {
	t            *testing.T
	binary, home string
}

func (p program) run(args ...string) (output string, code int) {
	p.t.Helper()
	cmd := exec.Command(p.binary, args...)
	cmd.Env = append(os.Environ(), "HOME="+p.home, "SSH_AUTH_SOCK=")
	data, err := cmd.CombinedOutput()
	if _, exited := err.(*exec.ExitError); err != nil && !exited {
		p.t.Fatal(err)
	}
	return string(data), cmd.ProcessState.ExitCode()
}

func (p program) want(code int, args ...string) string {
	p.t.Helper()
	output, got := p.run(args...)
	if got != code {
		log, _ := p.run("logs", "home")
		p.t.Fatalf("%q exited with %d, want %d:\n%s\nlog:\n%s", args, got, code, output, log)
	}
	return output
}

type status struct {
	State    string `json:"state"`
	Server   string `json:"server"`
	SSHPID   int    `json:"ssh_pid"`
	Restarts int    `json:"restarts"`
	Detail   string `json:"detail"`
	// Unconfirmed must never be set on Linux.
	Unconfirmed bool `json:"unconfirmed"`
}

func (p program) status() status {
	p.t.Helper()
	output, _ := p.run("status", "-json", "home")
	var statuses []status
	if err := json.Unmarshal([]byte(output), &statuses); err != nil || len(statuses) != 1 {
		p.t.Fatalf("status printed %q: %v", output, err)
	}
	return statuses[0]
}

// useSSHConfig puts an ssh on PATH that reads its configuration from the
// temporary home directory. The settings are ones that the program must cope
// with.
func useSSHConfig(t *testing.T, home, extra string) {
	t.Helper()
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, "ssh_config")
	content := extra + "UserKnownHostsFile " + filepath.Join(home, "known_hosts") + "\nLogLevel QUIET\n"
	if output, err := exec.Command(ssh, "-G", "-F", "none", "x").Output(); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(output), "forkafterauthentication") {
		content += "ForkAfterAuthentication yes\n"
	}
	if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec '%s' -F '%s' \"$@\"\n", ssh, config)
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func isRunning(pid int) bool { return syscall.Kill(pid, 0) == nil }

// install builds the program, and makes keys for two servers and two clients.
func install(t *testing.T, sshConfig string) program {
	t.Helper()
	home, err := os.MkdirTemp("", "e2e") // Short enough for a unix socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	p := program{t: t, binary: filepath.Join(home, "autossh-proxy"), home: home}
	command(t, "go", "build", "-race", "-o", p.binary, "../cmd/autossh-proxy")
	useSSHConfig(t, home, sshConfig)
	for _, name := range []string{"host1", "host2", "client", "stranger"} {
		command(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(home, name))
	}
	return p
}

// startWeb starts a web server and returns a function that fetches its page
// through the proxy.
func startWeb(t *testing.T, proxy string) (fetch func() error) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hello") }))
	t.Cleanup(web.Close)
	return func() error {
		transport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: proxy}), DisableKeepAlives: true}
		client := http.Client{Transport: transport, Timeout: 5 * time.Second}
		response, err := client.Get(web.URL)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if body, err := io.ReadAll(response.Body); err != nil || string(body) != "hello" {
			return fmt.Errorf("got %q, %v", body, err)
		}
		return nil
	}
}

func TestTunnel(t *testing.T) {
	p := install(t, "HostKeyAlias my-server\n")
	home := p.home

	serverAddress := freeAddress(t)
	stopServer := startServer(t, serverAddress, filepath.Join(home, "host1"), filepath.Join(home, "client.pub"))
	n := startNetwork(t, serverAddress)

	proxy := freeAddress(t)
	fetch := startWeb(t, proxy)

	// Start from a file of the older script.
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	port := func(address string) string { _, port, _ := net.SplitHostPort(address); return port }
	old := filepath.Join(home, "proxies.conf")
	line := strings.Join([]string{"home", port(proxy), me.Username, "127.0.0.1", port(n.listener.Addr().String()), "~/client"}, ":")
	if err := os.WriteFile(old, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.want(0, "import", old)
	t.Cleanup(func() { p.run("stop", "home") })

	// First use records the server's key, and traffic flows.
	p.want(0, "start", "home")
	if err := fetch(); err != nil {
		t.Fatalf("fetching through the proxy: %v", err)
	}
	known, err := os.ReadFile(filepath.Join(home, "known_hosts"))
	if err != nil || !strings.HasPrefix(string(known), "my-server ssh-ed25519") {
		t.Fatalf("the server's key was not recorded: %q, %v", known, err)
	}

	// A dropped connection is reported, and repaired once the network is back.
	first := p.status()
	if first.Unconfirmed && runtime.GOOS == "linux" {
		t.Error("the port is not confirmed to belong to ssh")
	}
	n.cut(true)
	eventually(t, "the drop is noticed", func() bool { s := p.status(); return s.State != "up" && s.Detail != "" })
	if fetch() == nil {
		t.Error("the proxy works without a network")
	}
	n.repair()
	eventually(t, "the tunnel is up again", func() bool { return p.status().State == "up" })
	if err := fetch(); err != nil {
		t.Errorf("fetching after the repair: %v", err)
	}
	if s := p.status(); s.SSHPID == first.SSHPID || s.Restarts == 0 {
		t.Errorf("status after the repair is %+v", s)
	}

	// Stopping leaves nothing behind.
	pid := p.status().SSHPID
	p.want(0, "stop", "home")
	if isRunning(pid) {
		t.Error("ssh runs after stop")
	}
	p.want(3, "status", "home")

	// Even a killed supervisor takes ssh with it.
	p.want(0, "start", "home")
	pid = p.status().SSHPID
	parent, err := exec.Command("ps", "-o", "ppid=", "-p", fmt.Sprint(pid)).Output()
	if err != nil {
		t.Fatal(err)
	}
	command(t, "kill", "-KILL", strings.TrimSpace(string(parent)))
	eventually(t, "ssh ends with its supervisor", func() bool { return !isRunning(pid) })
	p.want(0, "start", "home")

	// A key that changes while the tunnel runs ends it for good.
	stopServer()
	startServer(t, serverAddress, filepath.Join(home, "host2"), filepath.Join(home, "client.pub"))
	n.cut(false)
	eventually(t, "the changed key is refused", func() bool { return p.status().State == "failed" })
	if s := p.status(); !strings.Contains(s.Detail, "ssh-keygen -f") {
		t.Errorf("the changed key is not explained: %+v", s)
	}
	if fetch() == nil {
		t.Error("the proxy works in spite of the changed key")
	}
	output := p.want(1, "start", "home")
	if !strings.Contains(output, "is not the one recorded") {
		t.Errorf("start printed %q", output)
	}
	// The command in the message really removes the old key.
	_, fix, found := strings.Cut(strings.TrimSpace(output), "remove the old one with: ")
	if !found {
		t.Fatalf("no command in %q", output)
	}
	command(t, "sh", "-c", fix)
	p.want(0, "start", "home")
	p.want(0, "stop", "home")

	// A key that the server does not accept fails at once.
	p.want(0, "edit", "home", "-key", filepath.Join(home, "stranger"))
	if output := p.want(1, "start", "home"); !strings.Contains(output, "refused the login") {
		t.Errorf("start printed %q", output)
	}
	p.want(0, "edit", "home", "-key", filepath.Join(home, "client"))
	p.want(0, "start", "home")
	if err := fetch(); err != nil {
		t.Error(err)
	}
	p.want(0, "remove", "home")
}
