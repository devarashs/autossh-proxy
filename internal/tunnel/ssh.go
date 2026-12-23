package tunnel

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/devarashs/autossh-proxy/internal/profile"
)

// sshArgs builds the ssh command line. The options come before anything in
// the user's own ssh configuration, which still applies to the rest.
//
// With hasAlternative, ssh gives up on a silent server sooner, because another
// server can take over.
func sshArgs(listen string, server profile.Server, knownHosts string, hasAlternative bool) []string {
	aliveInterval, connectTimeout := "60", "15"
	if hasAlternative {
		aliveInterval, connectTimeout = "10", "10"
	}
	args := []string{
		"-N", "-T",
		"-D", listen,
		"-p", strconv.Itoa(server.Port),
		// Notice a dead connection after three intervals without a reply.
		"-o", "ServerAliveInterval=" + aliveInterval,
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=" + connectTimeout,
		// Without this, ssh stays connected when it cannot open the port.
		"-o", "ExitOnForwardFailure=yes",
		// Record the key of a new server, and refuse a key that changed.
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", `UserKnownHostsFile="` + strings.ReplaceAll(knownHosts, "%", "%%") + `"`,
		// Nobody can answer a prompt.
		"-o", "BatchMode=yes",
		// A shared connection would live in another process, out of our control.
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
	}
	if server.Identity != "" {
		args = append(args, "-i", server.Identity)
	}
	return append(args, server.User+"@"+server.Host)
}

// prepareKnownHosts makes sure that server keys can be recorded. If they
// could not, ssh would connect anyway and never notice a changed key.
func prepareKnownHosts(path string) error {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		var file *os.File
		if file, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			err = file.Close()
		}
	}
	if err != nil {
		return fmt.Errorf("cannot record server keys: %w", err)
	}
	return nil
}

// failureKind groups the reasons for which ssh ends.
type failureKind int

const (
	failureOther      failureKind = iota // Worth another try
	failurePort                          // The local port is taken
	failureLogin                         // The server refused the key
	failureChangedKey                    // The server's key is not the recorded one
	failureServerKey                     // The server's key was refused for another reason
	failureConfig                        // ssh does not accept its configuration
)

// failureTexts are fixed messages of OpenSSH, which are never translated. The
// first kind that is seen counts.
var failureTexts = []struct {
	text string
	kind failureKind
}{
	{"REMOTE HOST IDENTIFICATION HAS CHANGED", failureChangedKey},
	{"Host key verification failed", failureServerKey},
	{"Permission denied (", failureLogin},
	{"Too many authentication failures", failureLogin},
	{"cannot listen to port", failurePort},
	{"Could not request local forwarding", failurePort},
	{"Bad configuration option", failureConfig},
	{"Bad owner or permissions on", failureConfig},
	{"unknown option --", failureConfig},
}

// sshOutput logs what ssh prints and works out why it ended.
type sshOutput struct {
	log *slog.Logger

	mu      sync.Mutex
	partial []byte
	kind    failureKind
	last    string // Last line printed
	keyNote string // Why ssh could not use the private key
}

func (o *sshOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.partial = append(o.partial, data...)
	for {
		end := bytes.IndexByte(o.partial, '\n')
		if end < 0 {
			break
		}
		o.line(string(o.partial[:end]))
		o.partial = o.partial[end+1:]
	}
	if len(o.partial) > 4096 { // Not a message of ssh
		o.line(string(o.partial))
		o.partial = nil
	}
	return len(data), nil
}

func (o *sshOutput) line(line string) {
	// A server can send text for ssh to print. Keep it from steering the
	// terminal that shows it later.
	line = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, line))
	if line == "" {
		return
	}
	o.log.Info("ssh: " + line)
	o.last = line
	if strings.HasPrefix(line, "Load key ") || strings.Contains(line, "are too open") {
		o.keyNote = line
	}
	for _, known := range failureTexts {
		if o.kind == failureOther && strings.Contains(line, known.text) {
			o.kind = known.kind
		}
	}
}

// explain returns why ssh ended, as text for the user.
func (o *sshOutput) explain(waitErr error, listen string, server profile.Server, knownHosts string) (failureKind, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.partial) > 0 {
		o.line(string(o.partial))
		o.partial = nil
	}
	switch o.kind {
	case failureChangedKey:
		name := server.Host
		if server.Port != profile.DefaultSSHPort {
			name = "[" + server.Host + "]:" + strconv.Itoa(server.Port)
		}
		return o.kind, fmt.Sprintf("the key of server %s is not the one recorded in %s, so the connection was refused. "+
			"Someone may be intercepting it, or the server was reinstalled. If you are sure that the key was changed, "+
			"remove the old one with: ssh-keygen -f '%s' -R '%s'", name, knownHosts, knownHosts, name)
	case failurePort:
		return o.kind, "the local address " + listen + " is already in use"
	case failureLogin:
		text := "the server refused the login: " + o.last
		if o.keyNote != "" {
			text += " (" + o.keyNote + ")"
		}
		return o.kind, text
	}
	if o.last != "" {
		return o.kind, o.last
	}
	if waitErr != nil {
		return o.kind, "ssh ended: " + waitErr.Error()
	}
	return o.kind, "ssh ended without a message"
}

// probeAddress is where to reach a listener from this computer.
func probeAddress(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	switch host {
	case "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}
