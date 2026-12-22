// Package tunnel runs one ssh process per profile and keeps it running.
//
// A Supervisor starts ssh, watches it, and restarts it after a failure. Host
// wraps a Supervisor with a lock, a log file and a control socket, through
// which other processes ask for its status or tell it to stop.
package tunnel

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/devarashs/autossh-proxy/internal/osutil"
	"github.com/devarashs/autossh-proxy/internal/profile"
)

// State says what a tunnel is doing.
type State string

const (
	StateStopped    State = "stopped"
	StateConnecting State = "connecting"
	// StateUp means that ssh is running and the local port answers.
	StateUp State = "up"
	// StateSilent means that ssh is running but its port stopped answering.
	StateSilent State = "not answering"
	// StateRetrying means that ssh ended and will be started again.
	StateRetrying State = "retrying"
	// StateFailed means that trying again would not help.
	StateFailed State = "failed"
)

// Status describes a tunnel at one moment.
type Status struct {
	Name   string `json:"name"`
	State  State  `json:"state"`
	Listen string `json:"listen"`
	Server string `json:"server"`
	// Since is when the state began. It is nil for a stopped tunnel.
	Since    *time.Time `json:"since,omitempty"`
	SSHPID   int        `json:"ssh_pid,omitempty"`
	Restarts int        `json:"restarts"`
	// Detail is the most recent problem.
	Detail string `json:"detail,omitempty"`
}

// PermanentError is a failure that another attempt would only repeat.
type PermanentError struct{ Reason string }

func (e *PermanentError) Error() string { return e.Reason }

const (
	probeInterval = 100 * time.Millisecond
	probeTimeout  = time.Second
	stopTimeout   = 5 * time.Second
)

// Supervisor keeps the tunnel of one profile running.
type Supervisor struct {
	Profile    profile.Profile
	SSH        string // Path of the ssh program
	KnownHosts string // File that records server keys
	Log        *slog.Logger

	// The delay between attempts grows from MinDelay to MaxDelay. It starts
	// over after a connection that lasted StableAfter.
	MinDelay, MaxDelay, StableAfter time.Duration

	mu     sync.Mutex
	status Status
}

// NewSupervisor returns a Supervisor with the default timing.
func NewSupervisor(p profile.Profile, ssh, knownHosts string, log *slog.Logger) *Supervisor {
	s := &Supervisor{
		Profile: p, SSH: ssh, KnownHosts: knownHosts, Log: log,
		MinDelay: time.Second, MaxDelay: time.Minute, StableAfter: time.Minute,
	}
	s.status = Status{Name: p.Name, Listen: p.Listen, Server: s.server().String()}
	s.setState(StateConnecting, "")
	return s
}

// server chooses the server for the next attempt. Failover would go here.
func (s *Supervisor) server() profile.Server { return s.Profile.Servers[0] }

// Status checks the tunnel now, instead of repeating what was last seen.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	status := s.status
	s.mu.Unlock()
	if status.State == StateUp && !answers(probeAddress(status.Listen), probeTimeout) {
		status.State = StateSilent
	}
	return status
}

func (s *Supervisor) setState(state State, detail string) {
	now := time.Now().Truncate(time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.State, s.status.Detail, s.status.Since = state, detail, &now
}

func (s *Supervisor) setSSH(pid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.SSHPID = pid
}

// Run keeps the tunnel up until ctx ends, and then returns nil. It returns a
// *PermanentError when there is no point in trying again. In both cases ssh
// has ended when Run returns.
func (s *Supervisor) Run(ctx context.Context) error {
	if err := prepareKnownHosts(s.KnownHosts); err != nil {
		return s.fail(err.Error())
	}
	delays := backoff{min: s.MinDelay, max: s.MaxDelay}
	hasBeenUp := false
	for ctx.Err() == nil {
		server := s.server()
		upFor, kind, reason := s.attempt(ctx, server)
		if ctx.Err() != nil {
			break
		}
		hasBeenUp = hasBeenUp || upFor > 0
		switch kind {
		case failureLogin, failureChangedKey, failureServerKey, failureConfig:
			return s.fail(reason)
		case failurePort:
			// After a drop, the port may still be on its way to being free.
			if !hasBeenUp {
				return s.fail(reason)
			}
		}
		if upFor >= s.StableAfter {
			delays.reset()
		}
		delay := delays.next()
		s.Log.Warn("connection lost", "reason", reason, "retry_in", delay.Round(time.Millisecond))
		s.setState(StateRetrying, reason)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
			s.mu.Lock()
			s.status.Restarts++
			s.mu.Unlock()
			// Keep the reason visible until the tunnel is up again.
			s.setState(StateConnecting, reason)
		}
	}
	s.Log.Info("stopped")
	s.setState(StateStopped, "")
	return nil
}

func (s *Supervisor) fail(reason string) error {
	s.Log.Error("giving up", "reason", reason)
	s.setState(StateFailed, reason)
	return &PermanentError{Reason: reason}
}

// attempt runs ssh once, until it ends or ctx does. It returns how long the
// tunnel was up, and why it ended.
func (s *Supervisor) attempt(ctx context.Context, server profile.Server) (upFor time.Duration, kind failureKind, reason string) {
	listen := s.Profile.Listen
	// Otherwise the probe below could take another program for our tunnel.
	if !portIsFree(listen) {
		return 0, failurePort, "the local address " + listen + " is already in use"
	}

	output := &sshOutput{log: s.Log}
	cmd := exec.Command(s.SSH, sshArgs(listen, server, s.KnownHosts)...)
	cmd.Stderr = output
	cmd.Env = append(os.Environ(), "LC_ALL=C") // Failures are recognised by their text
	cmd.WaitDelay = 2 * time.Second            // A helper of ssh may keep stderr open
	osutil.ConfigureChild(cmd)

	s.Log.Info("connecting", "server", server.String(), "listen", listen)
	exited, err := startLocked(cmd)
	if err != nil {
		return 0, failureConfig, "cannot start ssh: " + err.Error()
	}
	s.setSSH(cmd.Process.Pid)
	defer s.setSSH(0)

	var upSince time.Time
	ended := func(waitErr error) (time.Duration, failureKind, string) {
		if !upSince.IsZero() {
			upFor = max(time.Since(upSince), 1)
		}
		kind, reason := output.explain(waitErr, listen, server, s.KnownHosts)
		return upFor, kind, reason
	}

	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stop(cmd, exited)
			return ended(nil)
		case err := <-exited:
			return ended(err)
		case <-ticker.C:
			// ssh opens the port only after it has logged in.
			if !answers(probeAddress(listen), probeTimeout) {
				continue
			}
			ticker.Stop()
			upSince = time.Now()
			s.Log.Info("up", "server", server.String(), "listen", listen)
			s.setState(StateUp, "")
		}
	}
}

// startLocked starts cmd and returns a channel that delivers the result of
// Wait. Start and Wait share one locked thread, as ConfigureChild requires.
func startLocked(cmd *exec.Cmd) (<-chan error, error) {
	started := make(chan error)
	exited := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := cmd.Start()
		started <- err
		if err == nil {
			exited <- cmd.Wait()
		}
	}()
	return exited, <-started
}

func (s *Supervisor) stop(cmd *exec.Cmd, exited <-chan error) {
	if err := osutil.Terminate(cmd); err != nil && !errors.Is(err, os.ErrProcessDone) {
		s.Log.Warn("cannot stop ssh", "error", err)
	}
	select {
	case <-exited:
	case <-time.After(stopTimeout):
		s.Log.Warn("ssh did not stop in time and is killed")
		osutil.Kill(cmd)
		<-exited
	}
}
