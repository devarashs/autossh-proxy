package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

	"github.com/devarashs/autossh-proxy/internal/osutil"
	"github.com/devarashs/autossh-proxy/internal/profile"
)

// sshOptions come before anything in the user's own ssh configuration, which
// still applies to the rest.
var sshOptions = []string{
	// The failures below are recognised by messages of this level.
	"LogLevel=INFO",
	// Nobody can answer a prompt.
	"BatchMode=yes",
	// A shared connection would live in another process, out of our control.
	"ControlMaster=no",
	"ControlPath=none",
}

// timingOptions decide how soon ssh gives up on a silent server. It asks the
// server for a sign of life in intervals, and ends after three without one.
// This is the health check of the path to the server. If another server can
// take over, that should happen soon. Otherwise, waiting longer keeps open
// connections alive through a short outage.
func timingOptions(hasAlternative bool) []string {
	if hasAlternative {
		return []string{"ServerAliveInterval=10", "ServerAliveCountMax=3", "ConnectTimeout=10"}
	}
	return []string{"ServerAliveInterval=60", "ServerAliveCountMax=3", "ConnectTimeout=15"}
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
	cmd := exec.Command(ssh, append([]string{"-G"}, sshArgs(listen, server, nil)...)...)
	var output, problems bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &problems
	cmd.WaitDelay = time.Second
	osutil.ConfigureChild(cmd)
	exited, err := startLocked(cmd)
	if err == nil {
		select {
		case err = <-exited:
		case <-ctx.Done():
			osutil.Kill(cmd) // With everything that a Match exec has started
			<-exited
			return nil, ctx.Err()
		}
	}
	if err != nil && problems.Len() > 0 {
		return nil, errors.New("ssh does not accept its configuration: " + printable(problems.String()))
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the ssh configuration: %w", err)
	}
	settings := map[string]string{}
	for line := range strings.Lines(output.String()) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		settings[name] = value
	}
	return extraOptions(settings, knownHosts), nil
}

// requireKnownKey changes options so that the key of a new server is refused.
func requireKnownKey(options []string) []string {
	changed := slices.Clone(options)
	for i, option := range changed {
		if option == acceptNewKey {
			changed[i] = "StrictHostKeyChecking=yes"
		}
	}
	return changed
}

const acceptNewKey = "StrictHostKeyChecking=accept-new"

func extraOptions(settings map[string]string, knownHosts string) []string {
	var options []string
	// Record the key of a new server, and refuse a key that changed. A user
	// who only accepts known servers keeps that setting.
	if strict := settings["stricthostkeychecking"]; strict != "true" && strict != "yes" {
		options = append(options, acceptNewKey)
	}
	// A changed key can only be noticed if ssh records keys, which it does in
	// the first file. The other files stay, because their keys count as well.
	discarded := func(file string) bool { return file == "/dev/null" || file == "none" }
	files := strings.Fields(settings["userknownhostsfile"])
	if len(files) == 0 || discarded(files[0]) {
		option := `UserKnownHostsFile="` + strings.ReplaceAll(knownHosts, "%", "%%") + `"`
		for _, file := range files {
			if !discarded(file) {
				option += ` "` + file + `"`
			}
		}
		options = append(options, option)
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
	failureOther      failureKind = iota // Worth another try
	failureForward                       // A local port that ssh should open is taken
	failureLogin                         // The server refused the key
	failureServerKey                     // The server's key was refused
	failureUnknownKey                    // The server's key is not recorded, and must be
	failureConfig                        // ssh does not accept its configuration
)

// These are fixed messages of OpenSSH, which are never translated. A server
// can make ssh print other text, so they have to match as a whole line, or at
// its start, and most of them count only as the last line.
var (
	loginRefused    = regexp.MustCompile(`^\S+@\S+: Permission denied \([a-z,-]*\)\.$`)
	tooManyFailures = regexp.MustCompile(`^Received disconnect from \S+ port \d+:2: Too many authentication failures`)
	keyChanged      = regexp.MustCompile(`^Host key for (\S+) has changed and you have requested strict checking\.$`)
	offendingKey    = regexp.MustCompile(`^Offending \S+ key in (.+):\d+$`)
	unknownKey      = regexp.MustCompile(`^No \S+ host key is known for `)
	keyAdded        = regexp.MustCompile(`^Warning: Permanently added `)
	fingerprint     = regexp.MustCompile(`^debug1: Server host key: \S+ (SHA256:[A-Za-z0-9+/=]+)$`)
	keyNotRecorded  = regexp.MustCompile(`^Failed to add the host to the list of known hosts`)
	// ssh prints this for each connection of the user that a server cannot make.
	// It says nothing about the tunnel, and does not belong in a log.
	connectionFailed = regexp.MustCompile(`^channel \d+: open failed: `)
	safeHostName     = regexp.MustCompile(`^[\]\[A-Za-z0-9._:%-]+$`)
	explanatoryLines = regexp.MustCompile(`^Load key |are too open\.$|^No \S+ host key is known for |^bind \[`)
	// With a jump host, a second ssh makes the connection to it and prints why
	// that failed. Then the first ssh prints these.
	jumpEnded     = regexp.MustCompile(`^Connection (closed|reset) by UNKNOWN port 65535$`)
	jumpFollowUps = regexp.MustCompile(`^kex_exchange_identification: |^Connection (closed|reset) by UNKNOWN port 65535$`)
)

const (
	serverKeyRefused = "Host key verification failed."
	listenFailed     = "Could not request local forwarding."
)

// sshOutput logs what ssh prints and works out why it ended.
type sshOutput struct {
	log  *slog.Logger
	echo io.Writer // Also gets each line, unless it is nil

	mu      sync.Mutex
	partial []byte
	sshMessages
}

// sshMessages is what sshOutput remembers.
type sshMessages struct {
	last    string // Last line printed
	cause   string // Last line that does not merely follow from a failed jump
	note    string // Last line that explains the one after it
	tooMany bool
	changed string // Name under which a changed key is recorded
	keyFile string // File that has the recorded key
	unsaved string // Set if the key of a new server could not be recorded
	print   string // Fingerprint of the server's key
	added   bool   // The key was new and has been recorded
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

// printable replaces control characters and invisible ones. A server can send
// text for ssh to print, which must not steer the terminal that shows it later.
func printable(text string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, text))
}

func (o *sshOutput) line(line string) {
	line = printable(line)
	if line == "" || connectionFailed.MatchString(line) {
		return
	}
	if strings.HasPrefix(line, "debug1: ") {
		if match := fingerprint.FindStringSubmatch(line); match != nil {
			if o.print != "" && o.print != match[1] {
				match[1] = ambiguous
			}
			o.print = match[1]
		}
		return
	}
	o.log.Info("ssh: " + line)
	if o.echo != nil {
		fmt.Fprintln(o.echo, line)
	}
	if keyAdded.MatchString(line) {
		o.added = true
	}
	o.last = line
	if !jumpFollowUps.MatchString(line) {
		o.cause = line
	}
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

// ambiguous stands in for a fingerprint if there is none, or more than one. A
// jump host can print a line that looks like ssh's own.
const ambiguous = "unknown, see 'ssh-keygen -l'"

// unconfirmedKey returns the fingerprint of a key that ssh has just recorded.
func (o *sshOutput) unconfirmedKey() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.added {
		return ""
	}
	if o.print == "" {
		return ambiguous
	}
	return o.print
}

// keyUnsaved returns ssh's message if it could not record a new server's key.
func (o *sshOutput) keyUnsaved() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.unsaved
}

// explain returns why ssh ended, as text for the user.
func (o *sshOutput) explain(waitErr error) (failureKind, string) {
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
	last := o.last
	viaJump := jumpEnded.MatchString(last) && o.cause != ""
	if viaJump {
		last = o.cause
	}
	switch {
	case last == serverKeyRefused && o.changed != "":
		const warning = "so the connection was refused. Someone may be intercepting it, or the server was reinstalled."
		// The user may copy the command into a shell. With a jump host, the lines
		// before the last one can be text that the jump host chose.
		if viaJump {
			return failureServerKey, "the recorded key of the server or its jump host does not match, " + warning +
				" Connect once with plain ssh to see which key it is"
		}
		if !safeHostName.MatchString(o.changed) {
			return failureServerKey, "the server's key is not the one that was recorded, " + warning
		}
		file := "'" + strings.ReplaceAll(o.keyFile, "'", `'\''`) + "'"
		return failureServerKey, fmt.Sprintf("the server's key is not the one recorded for %s in %s, %s "+
			"If you are sure that the key was changed, remove the old one with: ssh-keygen -f %s -R '%s'",
			o.changed, file, warning, file, o.changed)
	case last == serverKeyRefused && unknownKey.MatchString(o.note):
		return failureUnknownKey, "the server's key is not known yet: " + o.note
	case last == serverKeyRefused:
		return failureServerKey, withNote("the server's key was refused: " + last)
	case last == listenFailed:
		return failureForward, withNote("ssh cannot open all of its local ports")
	case o.tooMany, loginRefused.MatchString(last):
		return failureLogin, withNote("the server refused the login: " + last)
	case last != "":
		return failureOther, last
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
