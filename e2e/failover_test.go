//go:build e2e && unix

package e2e

import (
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// startTwoServers runs two servers with different keys, each behind a network
// of its own, and saves a profile that uses both.
func startTwoServers(t *testing.T, p program, proxy string) (first, second *network) {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	var networks []*network
	for _, key := range []string{"host1", "host2"} {
		address := freeAddress(t)
		startServer(t, address, filepath.Join(p.home, key), filepath.Join(p.home, "client.pub"))
		networks = append(networks, startNetwork(t, address))
	}
	port := func(n *network) string { _, port, _ := net.SplitHostPort(n.listener.Addr().String()); return port }
	p.want(0, "add", "home", "-host", "127.0.0.1", "-user", me.Username, "-port", port(networks[0]),
		"-key", filepath.Join(p.home, "client"), "-listen", proxy)
	p.want(0, "add-server", "home", "-host", "127.0.0.1", "-port", port(networks[1]))
	t.Cleanup(func() { p.run("stop", "home") })
	return networks[0], networks[1]
}

func TestFailover(t *testing.T) {
	p := install(t, "")
	proxy := freeAddress(t)
	fetch := startWeb(t, proxy)
	first, second := startTwoServers(t, p, proxy)
	uses := func(n *network) func() bool {
		return func() bool {
			s := p.status()
			return s.State == "up" && strings.HasSuffix(s.Server, n.listener.Addr().String())
		}
	}
	check := func(when string) {
		t.Helper()
		if err := fetch(); err != nil {
			t.Errorf("fetching %s: %v", when, err)
		}
	}

	p.want(0, "start", "home")
	if !uses(first)() {
		t.Fatalf("status is %+v, want the first server", p.status())
	}
	check("through the first server")

	first.cut(true)
	begin := time.Now()
	eventually(t, "the second server takes over", uses(second))
	t.Logf("failover after a cut took %v", time.Since(begin).Round(100*time.Millisecond))
	check("at the same address through the second server")

	// The first server is back, but the tunnel stays where it works.
	first.repair()
	pid := p.status().SSHPID
	time.Sleep(5 * time.Second)
	if s := p.status(); s.SSHPID != pid {
		t.Errorf("the tunnel left a healthy server: %+v", s)
	}

	// Now the second server falls silent without closing the connection.
	second.stalled.Store(true)
	begin = time.Now()
	within(t, 90*time.Second, "the first server takes over", uses(first))
	t.Logf("failover after a silent failure took %v", time.Since(begin).Round(100*time.Millisecond))
	check("through the first server again")
	if isRunning(pid) {
		t.Error("the old ssh still runs")
	}
}

func TestUnknownServerAfterAChangedKey(t *testing.T) {
	p := install(t, "RemoteCommand exit 1\n") // Must not get in the way
	proxy := freeAddress(t)
	fetch := startWeb(t, proxy)
	first, _ := startTwoServers(t, p, proxy)
	p.want(0, "start", "home")
	p.want(0, "stop", "home")

	// Another server answers in place of the first one. The second server has
	// never been used, so its key is not known.
	other := freeAddress(t)
	startServer(t, other, filepath.Join(p.home, "stranger"), filepath.Join(p.home, "client.pub"))
	first.mu.Lock()
	first.target = other
	first.mu.Unlock()
	output := p.want(1, "start", "home")
	for _, text := range []string{"is not the one recorded", "is not known yet", "autossh-proxy trust home"} {
		if !strings.Contains(output, text) {
			t.Errorf("%q is missing from: %s", text, output)
		}
	}

	// Now the user records the key of the second server.
	output = p.want(1, "trust", "home")
	fingerprint, err := exec.Command("ssh-keygen", "-lf", filepath.Join(p.home, "host2.pub")).Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Fields(string(fingerprint))[1]; !strings.Contains(output, "without being confirmed") || !strings.Contains(output, "provider: "+want+"\n") {
		t.Errorf("the fingerprint %s is missing from: %s", want, output)
	}
	if !strings.Contains(output, "1 of 2 servers") {
		t.Errorf("trust printed: %s", output)
	}
	output = p.want(0, "start", "home")
	if !strings.Contains(output, "is not used: the server's key is not the one recorded") {
		t.Errorf("start printed: %s", output)
	}
	if err := fetch(); err != nil {
		t.Error(err)
	}
}

// TestSystemdUnit needs a user manager, so it has to be asked for.
func TestSystemdUnit(t *testing.T) {
	if os.Getenv("E2E_SYSTEMD") == "" {
		t.Skip("set E2E_SYSTEMD=1 to install a temporary systemd user unit")
	}
	p := install(t, "")
	proxy := freeAddress(t)
	fetch := startWeb(t, proxy)
	startTwoServers(t, p, proxy)

	const unit = "autossh-proxy-e2e@home.service"
	directory := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "systemd", "user")
	template := filepath.Join(directory, "autossh-proxy-e2e@.service")
	content := p.want(0, "systemd-unit")
	// Only for the test: its own home directory, and its own ssh.
	content = strings.Replace(content, "[Service]\n", "[Service]\nEnvironment=\"HOME="+p.home+"\" \"PATH="+os.Getenv("PATH")+"\"\n", 1)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(template, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		exec.Command("systemctl", "--user", "stop", unit).Run()
		os.Remove(template)
		exec.Command("systemctl", "--user", "daemon-reload").Run()
	})
	property := func(name string) string {
		t.Helper()
		output, err := exec.Command("systemctl", "--user", "show", "-P", name, unit).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(output))
	}
	isUp := func() bool { return p.status().State == "up" }

	command(t, "systemd-analyze", "--user", "verify", template)
	command(t, "systemctl", "--user", "daemon-reload")
	command(t, "systemctl", "--user", "start", unit)
	eventually(t, "the tunnel is up", isUp)
	if err := fetch(); err != nil {
		t.Error(err)
	}

	// systemd starts a killed supervisor again.
	pid := p.status().SSHPID
	command(t, "kill", "-KILL", property("MainPID"))
	eventually(t, "ssh ends with its supervisor", func() bool { return !isRunning(pid) })
	eventually(t, "the tunnel is up again", isUp)

	command(t, "systemctl", "--user", "stop", unit)
	if s := p.status(); s.State != "stopped" {
		t.Errorf("status after stopping is %+v", s)
	}

	// systemd leaves a tunnel alone that was started by hand.
	p.want(0, "start", "home")
	command(t, "systemctl", "--user", "start", unit)
	eventually(t, "the unit gives way", func() bool { return property("ActiveState") == "failed" })
	time.Sleep(7 * time.Second) // Longer than RestartSec
	if state := property("ActiveState"); state != "failed" || !isUp() {
		t.Errorf("the unit is %s, and the tunnel is %+v", state, p.status())
	}
	p.want(0, "stop", "home")

	// Starting again would not help when all servers refuse the key.
	for _, number := range []int{1, 2} {
		p.want(0, "edit", "home", "-server", strconv.Itoa(number), "-key", filepath.Join(p.home, "stranger"))
	}
	command(t, "systemctl", "--user", "start", unit)
	eventually(t, "the unit fails", func() bool { return property("ActiveState") == "failed" })
	time.Sleep(7 * time.Second) // Longer than RestartSec
	if state, code := property("ActiveState"), property("ExecMainStatus"); state != "failed" || code != "4" {
		t.Errorf("the unit is %s with exit code %s, want failed with 4", state, code)
	}
}
