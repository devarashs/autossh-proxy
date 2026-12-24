package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/devarashs/autossh-proxy/internal/osutil"
	"github.com/devarashs/autossh-proxy/internal/profile"
	"github.com/devarashs/autossh-proxy/internal/tunnel"
)

func (a *app) start(args []string) error {
	flags := a.flags("start")
	wait := flags.Duration("wait", 20*time.Second, "how long to wait for the tunnel to come up")
	names, err := parse(flags, args, 1, 1)
	if err != nil {
		return err
	}
	p, err := a.store.Get(names[0])
	if err != nil {
		return err
	}
	if err := a.checkKeys(p); err != nil {
		return err
	}
	a.warnAbout(p)

	if err := a.runtime.Prepare(p.Name); err != nil {
		return err
	}
	exited := make(chan error, 1)
	unlock, err := a.runtime.LockStart(p.Name)
	if err == nil {
		defer unlock()
		err = a.spawn(p.Name, exited)
	}
	switch {
	case errors.Is(err, tunnel.ErrAlreadyRunning), errors.Is(err, tunnel.ErrAlreadyStarting):
		fmt.Fprintf(a.stdout, "%s: %v.\n", p.Name, err)
	case err != nil:
		return err
	}
	return a.waitUntilUp(p, *wait, exited)
}

// checkKeys fails if no server has a usable key file. If only some lack one,
// the others can still carry the tunnel.
func (a *app) checkKeys(p profile.Profile) error {
	var problems []error
	for _, server := range p.Servers {
		if err := checkKey(server.Identity); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", server, err))
		}
	}
	if len(problems) == len(p.Servers) {
		return problems[0]
	}
	for _, problem := range problems {
		a.warn("%v", problem)
	}
	return nil
}

// spawn starts this program again in the background, to run the tunnel.
func (a *app) spawn(name string, exited chan<- error) error {
	if _, err := exec.LookPath("ssh"); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// Otherwise the old failure could be taken for the result of this start.
	if err := a.runtime.ClearFailure(name); err != nil {
		return err
	}
	// A run that has just failed may still be ending, and save its failure.
	if err := a.runtime.AwaitExit(name); err != nil {
		return err
	}
	if err := a.runtime.ClearFailure(name); err != nil {
		return err
	}
	// The process logs to this file by itself. This catches a crash.
	log, err := os.OpenFile(a.runtime.LogPath(name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()

	cmd := exec.Command(self, "run", "-background", name)
	cmd.Dir = a.home // Do not keep the current directory in use
	cmd.Env = append(os.Environ(), homeVariable+"="+a.home)
	cmd.Stdout, cmd.Stderr = log, log
	osutil.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { exited <- cmd.Wait() }()
	return nil
}

func (a *app) waitUntilUp(p profile.Profile, wait time.Duration, exited <-chan error) error {
	deadline := time.Now().Add(wait)
	gone := false
	for {
		// Learn about the exit first: the status read after it is final.
		select {
		case <-exited:
			gone = true
		default:
		}
		status, err := a.runtime.Status(p)
		if err != nil {
			return err
		}
		switch {
		case status.State == tunnel.StateUp:
			fmt.Fprintf(a.stdout, "%s is up: SOCKS5 proxy on %s through %s\n", p.Name, status.Listen, status.Server)
			if status.Unconfirmed {
				a.warn("the port answers, but this system does not tell whether it belongs to ssh")
			}
			for _, server := range status.Servers {
				if server.Role == "failed" {
					a.warn("%s is not used: %s", server.Server, server.Detail)
				}
			}
			return nil
		case status.State == tunnel.StateFailed:
			return fmt.Errorf("%s failed: %s", p.Name, status.Detail)
		case gone && status.State == tunnel.StateStopped:
			return fmt.Errorf("%s stopped before it was up; see: autossh-proxy logs %s", p.Name, p.Name)
		case time.Now().After(deadline):
			reason := ""
			if status.Detail != "" {
				reason = ": " + status.Detail
			}
			fmt.Fprintf(a.stderr, "%s is not up yet%s\nIt keeps trying in the background. Check it with 'autossh-proxy status %s', or end it with 'autossh-proxy stop %s'.\n",
				p.Name, reason, p.Name, p.Name)
			return exitCode(exitNotUp)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (a *app) stop(args []string) error {
	names, err := parse(a.flags("stop"), args, 1, 1)
	if err != nil {
		return err
	}
	if _, err := a.store.Get(names[0]); err != nil {
		return err
	}
	stopped, err := a.runtime.Stop(names[0])
	if err != nil {
		return err
	}
	if stopped {
		fmt.Fprintf(a.stdout, "Stopped %s.\n", names[0])
	} else {
		fmt.Fprintf(a.stdout, "%s was not running.\n", names[0])
	}
	return nil
}

func (a *app) status(args []string) error {
	flags := a.flags("status")
	asJSON := flags.Bool("json", false, "print JSON")
	names, err := parse(flags, args, 0, 1)
	if err != nil {
		return err
	}
	var profiles []profile.Profile
	if len(names) == 1 {
		p, err := a.store.Get(names[0])
		if err != nil {
			return err
		}
		profiles = []profile.Profile{p}
	} else if profiles, err = a.store.Load(); err != nil {
		return err
	}

	statuses := []tunnel.Status{}
	for _, p := range profiles {
		status, err := a.runtime.Status(p)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
		statuses = append(statuses, status)
	}
	if *asJSON {
		if err := a.printJSON(statuses); err != nil {
			return err
		}
	} else if err := a.printStatuses(statuses); err != nil {
		return err
	}
	if len(names) == 1 && statuses[0].State != tunnel.StateUp {
		return exitCode(exitNotUp)
	}
	return nil
}

func (a *app) printStatuses(statuses []tunnel.Status) error {
	if len(statuses) == 0 {
		fmt.Fprintln(a.stdout, "No profiles. Create one with: autossh-proxy add NAME")
		return nil
	}
	table := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tSTATE\tFOR\tRESTARTS\tLISTEN\tSERVER")
	for _, s := range statuses {
		duration := "-"
		if s.Since != nil {
			duration = time.Since(*s.Since).Truncate(time.Second).String()
		}
		state := string(s.State)
		if s.Unconfirmed {
			state += " (unconfirmed)"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%d\t%s\t%s\n", s.Name, state, duration, s.Restarts, s.Listen, s.Server)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	for _, s := range statuses {
		if s.Detail != "" {
			fmt.Fprintf(a.stdout, "\n%s: %s\n", s.Name, s.Detail)
		}
		if len(s.Servers) < 2 {
			continue
		}
		fmt.Fprintf(a.stdout, "\nServers of %s:\n", s.Name)
		for i, server := range s.Servers {
			fmt.Fprintf(a.stdout, "  %d. %s: %s", i+1, server.Server, server.Role)
			if server.Detail != "" {
				fmt.Fprintf(a.stdout, " (%s)", server.Detail)
			}
			fmt.Fprintln(a.stdout)
		}
	}
	return nil
}

func (a *app) logs(args []string) error {
	flags := a.flags("logs")
	count := flags.Int("n", 50, "number of lines")
	path := flags.Bool("path", false, "print the path of the log file instead")
	names, err := parse(flags, args, 1, 1)
	if err != nil {
		return err
	}
	if *count < 0 {
		return usageError{"-n must not be negative"}
	}
	if _, err := a.store.Get(names[0]); err != nil {
		return err
	}
	if *path {
		fmt.Fprintln(a.stdout, a.runtime.LogPath(names[0]))
		return nil
	}
	lines, err := a.runtime.LogLines(names[0], *count)
	if err != nil {
		return err
	}
	for _, line := range lines {
		fmt.Fprintln(a.stdout, line)
	}
	return nil
}

// runForeground runs a tunnel until it fails for good or a signal arrives.
func (a *app) runForeground(args []string) error {
	flags := a.flags("run")
	background := flags.Bool("background", false, "write the log only to the log file")
	names, err := parse(flags, args, 1, 1)
	if err != nil {
		return err
	}
	p, err := a.store.Get(names[0])
	if errors.Is(err, profile.ErrNotFound) {
		fmt.Fprintln(a.stderr, "error:", err)
		return exitCode(exitPermanent)
	} else if err != nil {
		return err
	}
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		return err
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	var extra io.Writer
	if !*background {
		a.warnAbout(p)
		extra = a.stderr
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	err = a.runtime.Host(ctx, p, ssh, filepath.Join(userHome, ".ssh", "known_hosts"), extra)
	if errors.Is(err, tunnel.ErrAlreadyRunning) {
		fmt.Fprintf(a.stderr, "error: %s: %v; stop it first with: autossh-proxy stop %s\n", p.Name, err, p.Name)
		return exitCode(exitPermanent)
	}
	var permanent *tunnel.PermanentError
	if errors.As(err, &permanent) {
		return exitCode(exitPermanent) // The log has the reason
	}
	return err
}

// trust records the keys of all servers while the user is on a network that
// they trust. Otherwise, a standby server's key would be accepted unseen when
// it is needed for the first time.
func (a *app) trust(args []string) error {
	names, err := parse(a.flags("trust"), args, 1, 1)
	if err != nil {
		return err
	}
	p, err := a.store.Get(names[0])
	if err != nil {
		return err
	}
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		return err
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	var terminal *os.File
	if a.interactive {
		terminal = a.terminal
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	failed := 0
	for _, server := range p.Servers {
		fmt.Fprintf(a.stdout, "Connecting to %s\n", server)
		unconfirmed, err := tunnel.Trust(ctx, ssh, filepath.Join(userHome, ".ssh", "known_hosts"), server, terminal, a.stderr)
		if unconfirmed != "" {
			a.warn("the key of %s was new, and was recorded without being confirmed. Compare its fingerprint with the one from your hosting provider: %s", server, unconfirmed)
		}
		if err != nil {
			failed++
			fmt.Fprintf(a.stderr, "error: %s: %v\n", server, err)
			continue
		}
		fmt.Fprintf(a.stdout, "%s: connected, and its key is recorded\n", server)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d servers could not be checked", failed, len(p.Servers))
	}
	return nil
}
