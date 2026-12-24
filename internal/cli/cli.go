// Package cli is the command line of autossh-proxy.
package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"

	"github.com/devarashs/autossh-proxy/internal/profile"
	"github.com/devarashs/autossh-proxy/internal/tunnel"
)

// Exit codes, for scripts.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	exitNotUp = 3 // The tunnel is not up, but nothing went wrong with the command
	// exitPermanent is how 'run' ends if starting again would not help, so that
	// a service manager can tell.
	exitPermanent = 4
)

// homeVariable names the environment variable that moves all files of the
// program to another directory.
const homeVariable = "AUTOSSH_PROXY_HOME"

const usage = `autossh-proxy keeps SSH SOCKS proxies running.

Usage: autossh-proxy <command> [name] [flags]

Profiles:
  add NAME       save a new profile
  edit NAME      change a profile
  list           show all profiles
  remove NAME    stop and delete a profile
  add-server NAME          add a server that takes over when the others fail
  remove-server NAME N     remove server number N
  trust NAME     connect to each server once and record its key
  import [FILE]  copy profiles from a proxies.conf file

Tunnels:
  start NAME     start a tunnel in the background and wait until it is up
  stop NAME      stop a tunnel
  status [NAME]  show whether tunnels are up
  logs NAME      show the latest log lines
  run NAME       run a tunnel in the foreground
  systemd-unit   print a systemd user unit

Other:
  version        show the version

'add' and 'edit' ask for values that are not given as flags when used in a
terminal. Run 'autossh-proxy <command> -h' for the flags of a command.

Exit codes: 0 success, 1 error, 2 wrong usage, 3 the tunnel is not up,
4 'run' ended because starting it again would not help.
`

// app is one run of the program.
type app struct {
	stdin       *bufio.Reader
	terminal    *os.File // Input, if interactive
	interactive bool
	stdout      io.Writer
	stderr      io.Writer
	home        string
	store       profile.Store
	runtime     tunnel.Runtime
}

// exitCode is an error whose message, if any, has already been shown.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit code %d", int(e)) }

// usageError is a mistake in the arguments.
type usageError struct{ message string }

func (e usageError) Error() string { return e.message }

// Run executes one command and returns the exit code.
func Run(args []string, stdin *os.File, stdout, stderr io.Writer) int {
	a := &app{stdin: bufio.NewReader(stdin), terminal: stdin, interactive: isTerminal(stdin), stdout: stdout, stderr: stderr}
	err := a.run(args)

	var code exitCode
	var wrongUsage usageError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.As(err, &code):
		return int(code)
	case errors.As(err, &wrongUsage):
		fmt.Fprintf(stderr, "error: %v\nRun 'autossh-proxy help' for usage.\n", err)
		return exitUsage
	}
	fmt.Fprintln(stderr, "error:", err)
	return exitError
}

func (a *app) run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(a.stderr, usage)
		return exitCode(exitUsage)
	}
	name, args := args[0], args[1:]
	switch name {
	case "help", "-h", "-help", "--help":
		fmt.Fprint(a.stdout, usage)
		return nil
	case "version", "-version", "--version":
		fmt.Fprintln(a.stdout, "autossh-proxy", version())
		return nil
	}

	commands := map[string]func([]string) error{
		"add": a.add, "edit": a.edit, "list": a.list, "remove": a.remove, "import": a.importLegacy,
		"add-server": a.addServer, "remove-server": a.removeServer, "systemd-unit": a.systemdUnit, "trust": a.trust,
		"start": a.start, "stop": a.stop, "status": a.status, "logs": a.logs, "run": a.runForeground,
	}
	command, ok := commands[name]
	if !ok {
		return usageError{fmt.Sprintf("unknown command %q", name)}
	}
	if err := a.locate(); err != nil {
		return err
	}
	return command(args)
}

// locate finds the directory for profiles and running tunnels.
func (a *app) locate() error {
	home := os.Getenv(homeVariable)
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = filepath.Join(userHome, ".autossh-proxy")
	}
	home, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	a.home = home
	a.store = profile.Store{Dir: home}
	a.runtime = tunnel.Runtime{Dir: filepath.Join(home, "run")}
	return nil
}

func (a *app) flags(command string) *flag.FlagSet {
	flags := flag.NewFlagSet("autossh-proxy "+command, flag.ContinueOnError)
	flags.SetOutput(a.stderr)
	return flags
}

// parse reads flags that may come before or after the positional arguments,
// and checks how many of those there are.
func parse(flags *flag.FlagSet, args []string, atLeast, atMost int) ([]string, error) {
	var positional []string
	for {
		if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
			return nil, err
		} else if err != nil {
			return nil, exitCode(exitUsage) // flags has printed the message
		}
		if flags.NArg() == 0 {
			break
		}
		positional = append(positional, flags.Arg(0))
		args = flags.Args()[1:]
	}
	if len(positional) < atLeast {
		return nil, usageError{"not enough arguments"}
	}
	if len(positional) > atMost {
		return nil, usageError{fmt.Sprintf("unexpected argument %q", positional[atMost])}
	}
	return positional, nil
}

func (a *app) printJSON(value any) error {
	encoder := json.NewEncoder(a.stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func (a *app) warn(format string, args ...any) {
	fmt.Fprintf(a.stderr, "warning: "+format+"\n", args...)
}

// isTerminal is a good guess without a dependency: a character device that is
// not the null device, which scripts and cron jobs often have as input.
func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

// version is what `go install ...@v1.2.3` or a build in a git checkout
// records in the binary.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(unknown version)"
	}
	return info.Main.Version
}
