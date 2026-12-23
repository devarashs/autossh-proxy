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
	Up         = "up"          // Works as a SOCKS proxy until stopped
	NoExit     = "no-exit"     // Like Up, but nothing can be reached through it
	Hang       = "hang"        // Runs but never listens
	Deaf       = "deaf"        // Listens but never answers
	Refused    = "refused"     // The server cannot be reached
	Login      = "login"       // The server refuses the key
	ChangedKey = "changed-key" // The server's key is not the recorded one
	Stubborn   = "stubborn"    // Like Up, but ignores a request to stop
)

// Main runs the fake and exits, if this process was started as ssh.
func Main() {
	if name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); name != "ssh" {
		return
	}
	dir := os.Getenv(dirVariable)
	call := filepath.Join(dir, fmt.Sprintf("call-%020d-%d", time.Now().UnixNano(), os.Getpid()))
	if err := os.WriteFile(call+".tmp", []byte(strings.Join(os.Args[1:], "\n")), 0o600); err != nil {
		panic(err)
	}
	if err := os.Rename(call+".tmp", call); err != nil {
		panic(err)
	}
	_, host, _ := strings.Cut(os.Args[len(os.Args)-1], "@")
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
	case ChangedKey:
		fail("@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\r\nHost key verification failed.\r\n")
	case Hang:
		time.Sleep(time.Minute)
		fail("")
	case Stubborn:
		ignoreTerminate()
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
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	fake.SetMode(Up)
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

func (f *Fake) write(name, mode string) {
	f.t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path+".tmp", []byte(mode), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		f.t.Fatal(err)
	}
}

// Call is one run of the fake.
type Call struct {
	PID  int
	Args []string
}

// Host is the server that the run connected to.
func (c Call) Host() string {
	_, host, _ := strings.Cut(c.Args[len(c.Args)-1], "@")
	return host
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
