package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/devarashs/autossh-proxy/internal/profile"
)

// Trust connects to a server once, so that ssh records its key. With a
// terminal, ssh shows the fingerprint of a new key and asks whether to accept
// it. Without one, a new key is accepted, and unconfirmed is its fingerprint,
// even if the login fails after that.
// What ssh prints goes to messages.
func Trust(ctx context.Context, ssh, knownHosts string, server profile.Server, terminal *os.File, messages io.Writer) (unconfirmed string, err error) {
	configCtx, cancel := context.WithTimeout(ctx, configTimeout)
	defer cancel()
	options, err := configuredOptions(configCtx, ssh, profile.DefaultListen, server, knownHosts)
	if err != nil {
		return "", err
	}
	level := "LogLevel=INFO"
	if terminal == nil {
		// For a new key, ssh prints the fingerprint only at this level.
		level = "LogLevel=DEBUG1"
		options = append(options, "BatchMode=yes")
	} else if i := slices.Index(options, acceptNewKey); i >= 0 {
		options[i] = "StrictHostKeyChecking=ask"
	}
	args := []string{"-T", "-p", strconv.Itoa(server.Port)}
	for _, option := range slices.Concat([]string{
		level, "ConnectTimeout=15", "ServerAliveInterval=10", "ServerAliveCountMax=3",
		"ControlMaster=no", "ControlPath=none", "ClearAllForwardings=yes",
		"RemoteCommand=none", // It cannot be combined with a command
	}, options) {
		args = append(args, "-o", option)
	}
	if server.Identity != "" {
		args = append(args, "-i", server.Identity)
	}
	args = append(args, server.User+"@"+server.Host, "true")

	output := &sshOutput{log: slog.New(slog.DiscardHandler), echo: messages}
	// Not in a process group of its own, which could not read the terminal.
	cmd := exec.CommandContext(ctx, ssh, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = 2 * time.Second
	cmd.Stderr = output
	if terminal != nil {
		cmd.Stdin = terminal
	}
	err = cmd.Run()
	if message := output.keyUnsaved(); message != "" {
		return "", fmt.Errorf("%w: %s", errKeyUnsaved, message)
	}
	if terminal == nil {
		unconfirmed = output.unconfirmedKey()
	}
	// Any other code comes from the server, which may not allow commands.
	var exit *exec.ExitError
	if err == nil || errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() != 255 {
		return unconfirmed, nil
	}
	_, reason := output.explain(err)
	return unconfirmed, errors.New(reason)
}
