// Package fakessh stands in for the ssh program in tests. A test binary that
// calls Main from TestMain becomes the fake when it is copied and run as
// "ssh"; Install does this.
package fakessh

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const dirVariable = "FAKE_SSH_DIR"

// Modes of the fake, chosen with Fake.SetMode.
const (
	Up          = "up"            // Works as a SOCKS proxy until stopped
	NoExit      = "no-exit"       // Like Up, but nothing can be reached through it
	Hang        = "hang"          // Runs but never listens
	Deaf        = "deaf"          // Listens but never answers
	Refused     = "refused"       // The server cannot be reached
	Login       = "login"         // The server refuses the key
	JumpLogin   = "jump-login"    // A jump host refuses the key
	ChangedKey  = "changed-key"   // The server's key is not the recorded one
	Stubborn    = "stubborn"      // Like Up, but ignores a request to stop
	BusyPort    = "busy-port"     // A forward from the user's configuration cannot be opened
	NewKey      = "new-key"       // Like Up, unless only known keys are accepted
	NewKeyLogin = "new-key-login" // Records a new key, then refuses the login
	UnsavedKey  = "unsaved-key"   // Like Up, but the server's key cannot be recorded
)

// Main runs the fake and exits, if this process was started as ssh.
func Main() {
	if name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); name != "ssh" {
		return
	}
	dir := os.Getenv(dirVariable)
	if len(os.Args) > 1 && os.Args[1] == "-G" {
		config, err := os.ReadFile(filepath.Join(dir, "config"))
		if err != nil {
			fmt.Fprint(os.Stderr, "command-line: line 0: Bad configuration option: x\r\n")
			os.Exit(255)
		}
		if file, err := os.CreateTemp(dir, "settings-"); err == nil {
			file.Close()
		}
		os.Stdout.Write(config)
		os.Exit(0)
	}
	call := filepath.Join(dir, fmt.Sprintf("call-%020d-%d", time.Now().UnixNano(), os.Getpid()))
	if err := os.WriteFile(call+".tmp", []byte(strings.Join(os.Args[1:], "\n")), 0o600); err != nil {
		panic(err)
	}
	if err := os.Rename(call+".tmp", call); err != nil {
		panic(err)
	}
	host := hostIn(os.Args[1:])
	mode, err := os.ReadFile(filepath.Join(dir, "mode-"+host))
	if err != nil {
		mode, err = os.ReadFile(filepath.Join(dir, "mode"))
	}
	if err != nil {
		panic(err)
	}
	fail := func(message string) {
		fmt.Fprint(os.Stderr, message)
		os.Exit(255)
	}
	switch string(mode) {
	case Refused:
		fail("ssh: connect to host vps.example.com port 22: Connection refused\r\n")
	case Login:
		fail("alice@vps.example.com: Permission denied (publickey).\r\n")
	case BusyPort:
		fail("bind [127.0.0.1]:5432: Address already in use\r\nCould not request local forwarding.\r\n")
	case NewKey:
		if slices.Contains(os.Args, "StrictHostKeyChecking=yes") {
			fail("No ED25519 host key is known for " + host + " and you have requested strict checking.\r\nHost key verification failed.\r\n")
		}
	case JumpLogin:
		fail("bob@jump: Permission denied (publickey).\r\nConnection closed by UNKNOWN port 65535\r\n")
	case ChangedKey:
		fail("@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\r\n" +
			"Offending ED25519 key in /home/alice/.ssh/known_hosts:7\r\n" +
			"Host key for vps-alias has changed and you have requested strict checking.\r\nHost key verification failed.\r\n")
	case Hang:
		time.Sleep(time.Minute)
		fail("")
	case Stubborn:
		ignoreTerminate()
	case UnsavedKey:
		fmt.Fprint(os.Stderr, "Failed to add the host to the list of known hosts (/x).\r\n")
	}

	if !slices.Contains(os.Args, "-D") { // A single command
		if string(mode) == NewKey || string(mode) == NewKeyLogin {
			fmt.Fprint(os.Stderr, "Warning: Permanently added 'x' (ED25519) to the list of known hosts.\r\n"+
				"Host key fingerprint is SHA256:abc+/1\r\n+--[ED25519 256]--+\r\n|     . o .       |\r\n+----[SHA256]-----+\r\n"+
				"Host key fingerprint is SHA256:fromTheBanner\r\n")
		}
		if string(mode) == NewKeyLogin {
			fail("alice@vps: Permission denied (publickey).\r\n")
		}
		os.Exit(0)
	}
	address := os.Args[slices.Index(os.Args, "-D")+1]
	listener, err := net.Listen("tcp", address)
	if err != nil {
		fail("bind [" + address + "]: Address already in use\r\nCould not request local forwarding.\r\n")
	}
	time.AfterFunc(time.Minute, func() { os.Exit(1) }) // Never outlive the tests for long
	for {
		conn, err := listener.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer conn.Close()
			var greeting [3]byte
			if _, err := io.ReadFull(conn, greeting[:]); err != nil {
				return
			}
			if string(mode) == Deaf {
				time.Sleep(time.Minute)
			}
			conn.Write([]byte{5, 0})
			if string(mode) != NoExit {
				proxy(conn)
			}
		}()
	}
}

// proxy serves one SOCKS5 request for an IPv4 address, which is all that the
// tests need.
func proxy(client net.Conn) {
	var request [10]byte
	if _, err := io.ReadFull(client, request[:]); err != nil || request[3] != 1 {
		return
	}
	port := int(request[8])<<8 | int(request[9])
	server, err := net.Dial("tcp", net.JoinHostPort(net.IP(request[4:8]).String(), strconv.Itoa(port)))
	if err != nil {
		return
	}
	defer server.Close()
	client.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	go io.Copy(server, client)
	io.Copy(client, server)
}

// Fake controls the installed fake.
type Fake struct {
	Path string // Of the fake ssh program
	dir  string
	t    testing.TB
}

// Install puts the fake first on PATH, for this test only.
func Install(t testing.TB) *Fake {
	t.Helper()
	fake := &Fake{dir: t.TempDir(), t: t}
	bin := t.TempDir()
	fake.Path = filepath.Join(bin, "ssh")
	if runtime.GOOS == "windows" {
		fake.Path += ".exe"
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Link(self, fake.Path) != nil { // The temporary directory may be on another disk
		data, err := os.ReadFile(self)
		if err == nil {
			err = os.WriteFile(fake.Path, data, 0o700)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(dirVariable, fake.dir)
	// With the race detector, every process sleeps for a second when it ends.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	fake.SetMode(Up)
	fake.SetConfig("stricthostkeychecking ask\nuserknownhostsfile /home/alice/.ssh/known_hosts\nforkafterauthentication no\n")
	return fake
}

// SetMode decides what the next run of the fake does.
func (f *Fake) SetMode(mode string) {
	f.t.Helper()
	f.write("mode", mode)
}

// SetHostMode is like SetMode, for connections to one host.
func (f *Fake) SetHostMode(host, mode string) {
	f.t.Helper()
	f.write("mode-"+host, mode)
}

// SetConfig sets what the fake prints for 'ssh -G', the settings in effect. An
// empty text makes it fail, as for a configuration with mistakes.
func (f *Fake) SetConfig(settings string) {
	f.t.Helper()
	if settings == "" {
		os.Remove(filepath.Join(f.dir, "config"))
		return
	}
	f.write("config", settings)
}

func (f *Fake) write(name, content string) {
	f.t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path+".tmp", []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		f.t.Fatal(err)
	}
}

// SettingsRead is how often the settings were asked for with 'ssh -G'.
func (f *Fake) SettingsRead() int {
	f.t.Helper()
	files, err := filepath.Glob(filepath.Join(f.dir, "settings-*"))
	if err != nil {
		f.t.Fatal(err)
	}
	return len(files)
}

// Call is one run of the fake.
type Call struct {
	PID  int
	Args []string
}

// Host is the server that the run connected to.
func (c Call) Host() string {
	return hostIn(c.Args)
}

// hostIn finds the host in the user@host argument, which a command may follow.
func hostIn(args []string) string {
	for _, arg := range slices.Backward(args) {
		if _, host, found := strings.Cut(arg, "@"); found {
			return host
		}
	}
	return ""
}

// Calls returns all runs so far, oldest first.
func (f *Fake) Calls() []Call {
	f.t.Helper()
	var calls []Call
	entries, err := os.ReadDir(f.dir) // Sorted by name, so by time
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "call-") || strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(f.dir, entry.Name()))
		if err != nil {
			f.t.Fatal(err)
		}
		pid, err := strconv.Atoi(entry.Name()[strings.LastIndex(entry.Name(), "-")+1:])
		if err != nil {
			f.t.Fatal(err)
		}
		calls = append(calls, Call{PID: pid, Args: strings.Split(string(data), "\n")})
	}
	return calls
}
