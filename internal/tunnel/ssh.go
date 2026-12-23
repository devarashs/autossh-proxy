package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/devarashs/autossh-proxy/internal/profile"
)

// sshOptions come before anything in the user's own ssh configuration, which
// still applies to the rest.
var sshOptions = []string{
	// The failures below are recognised by messages of this level.
	"LogLevel=INFO",
	// Notice a dead connection after three minutes.
	"ServerAliveInterval=60",
	"ServerAliveCountMax=3",
	"ConnectTimeout=15",
	// Without this, ssh stays connected when it cannot open the port.
	"ExitOnForwardFailure=yes",
	// Nobody can answer a prompt.
	"BatchMode=yes",
	// A shared connection would live in another process, out of our control.
	"ControlMaster=no",
	"ControlPath=none",
}

// sshArgs builds the ssh command line, except for settings that depend on
// what the user configured. extra is for those.
func sshArgs(listen string, server profile.Server, extra []string) []string {
	args := []string{"-N", "-T", "-D", listen, "-p", strconv.Itoa(server.Port)}
	for _, option := range slices.Concat(sshOptions, extra) {
		args = append(args, "-o", option)
	}
	if server.Identity != "" {
		args = append(args, "-i", server.Identity)
	}
	return append(args, server.User+"@"+server.Host)
}

// configuredOptions asks ssh for the settings in effect for the server, and
// returns the options that have to be added to them. An error means that ssh
// does not accept its configuration.
func configuredOptions(ctx context.Context, ssh, listen string, server profile.Server, knownHosts string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ssh, append([]string{"-G"}, sshArgs(listen, server, nil)...)...)
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return nil, errors.New("ssh does not accept its configuration: " + printable(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("cannot read the ssh configuration: %w", err)
	}
	settings := map[string]string{}
	for line := range strings.Lines(string(output)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		settings[name] = value
	}
	return extraOptions(settings, knownHosts), nil
}

func extraOptions(settings map[string]string, knownHosts string) []string {
	var options []string
	// Record the key of a new server, and refuse a key that changed. A user
	// who only accepts known servers keeps that setting.
	if strict := settings["stricthostkeychecking"]; strict != "true" && strict != "yes" {
		options = append(options, "StrictHostKeyChecking=accept-new")
	}
	// A changed key can only be noticed if keys are kept somewhere.
	discarded := func(file string) bool { return file == "/dev/null" || file == "none" }
	if files := strings.Fields(settings["userknownhostsfile"]); !slices.ContainsFunc(files, func(f string) bool { return !discarded(f) }) {
		options = append(options, `UserKnownHostsFile="`+strings.ReplaceAll(knownHosts, "%", "%%")+`"`)
	}
	// In the background, ssh would be out of our control. Versions before 8.7
	// do not know this option, and refuse to start if it is given.
	if _, known := settings["forkafterauthentication"]; known {
		options = append(options, "ForkAfterAuthentication=no")
	}
	return options
}

// failureKind groups the reasons for which ssh ends.
type failureKind int

const (
	failureOther     failureKind = iota // Worth another try
	failureListen                       // The local address cannot be used
	failureLogin                        // The server refused the key
	failureServerKey                    // The server's key was refused
	failureConfig                       // ssh does not accept its configuration
)

// These are fixed messages of OpenSSH, which are never translated. A server
// can make ssh print other text, so they have to match as a whole line, or at
// its start, and most of them count only as the last line.
var (
	loginRefused     = regexp.MustCompile(`^\S+@\S+: Permission denied \([a-z,-]*\)\.$`)
	tooManyFailures  = regexp.MustCompile(`^Received disconnect from \S+ port \d+:2: Too many authentication failures`)
	keyChanged       = regexp.MustCompile(`^Host key for (\S+) has changed and you have requested strict checking\.$`)
	offendingKey     = regexp.MustCompile(`^Offending \S+ key in (.+):\d+$`)
	keyNotRecorded   = regexp.MustCompile(`^Failed to add the host to the list of known hosts`)
	explanatoryLines = regexp.MustCompile(`^Load key |are too open\.$|^No \S+ host key is known for |^bind \[|^channel_setup_fwd_listener`)
)

const (
	serverKeyRefused = "Host key verification failed."
	listenFailed     = "Could not request local forwarding."
)

// sshOutput logs what ssh prints and works out why it ended.
type sshOutput struct {
	log *slog.Logger

	mu      sync.Mutex
	partial []byte
	sshMessages
}

// sshMessages is what sshOutput remembers.
type sshMessages struct {
	last    string // Last line printed
	note    string // Last line that explains the one after it
	tooMany bool
	changed string // Name under which a changed key is recorded
	keyFile string // File that has the recorded key
	unsaved string // Set if the key of a new server could not be recorded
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

// printable replaces control characters. A server can send text for ssh to
// print, which must not steer the terminal that shows it later.
func printable(text string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text))
}

func (o *sshOutput) line(line string) {
	line = printable(line)
	if line == "" {
		return
	}
	o.log.Info("ssh: " + line)
	o.last = line
	if explanatoryLines.MatchString(line) {
		o.note = line
	}
	if tooManyFailures.MatchString(line) {
		o.tooMany = true
	}
	if match := keyChanged.FindStringSubmatch(line); match != nil {
		o.changed = match[1]
	}
	if match := offendingKey.FindStringSubmatch(line); match != nil {
		o.keyFile = match[1]
	}
	if keyNotRecorded.MatchString(line) {
		o.unsaved = line
	}
}

// established forgets all messages so far. Once ssh has logged in, neither the
// login nor the server's key can be why it ends.
func (o *sshOutput) established() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sshMessages = sshMessages{}
}

// keyUnsaved returns ssh's message if it could not record a new server's key.
func (o *sshOutput) keyUnsaved() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.unsaved
}

// explain returns why ssh ended, as text for the user.
func (o *sshOutput) explain(waitErr error, listen string) (failureKind, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.partial) > 0 {
		o.line(string(o.partial))
		o.partial = nil
	}
	withNote := func(text string) string {
		if o.note != "" {
			text += " (" + o.note + ")"
		}
		return text
	}
	switch {
	case o.last == serverKeyRefused && o.changed != "":
		return failureServerKey, fmt.Sprintf("the server's key is not the one recorded for %s in %s, so the connection was refused. "+
			"Someone may be intercepting it, or the server was reinstalled. If you are sure that the key was changed, "+
			"remove the old one with: ssh-keygen -f '%s' -R '%s'", o.changed, o.keyFile, o.keyFile, o.changed)
	case o.last == serverKeyRefused:
		return failureServerKey, withNote("the server's key was refused: " + o.last)
	case o.last == listenFailed:
		return failureListen, withNote("ssh cannot listen on " + listen)
	case o.tooMany, loginRefused.MatchString(o.last):
		return failureLogin, withNote("the server refused the login: " + o.last)
	case o.last != "":
		return failureOther, o.last
	case waitErr != nil:
		return failureOther, "ssh ended: " + waitErr.Error()
	}
	return failureOther, "ssh ended without a message"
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
