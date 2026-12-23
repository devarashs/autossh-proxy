// Package tunnel runs one ssh process per profile and keeps it running.
//
// A Supervisor starts ssh, watches it, and restarts it after a failure. Host
// wraps a Supervisor with a lock, a log file and a control socket, through
// which other processes ask for its status or tell it to stop.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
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
	// StateUnhealthy means that the tunnel works, but the profile's check URL
	// cannot be reached through it, and no better server is available.
	StateUnhealthy State = "unhealthy"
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
	// Server is the one in use, or the one tried last.
	Server string `json:"server"`
	// Since is when the state began. It is nil for a stopped tunnel.
	Since    *time.Time `json:"since,omitempty"`
	SSHPID   int        `json:"ssh_pid,omitempty"`
	Restarts int        `json:"restarts"`
	// Detail is the most recent problem.
	Detail string `json:"detail,omitempty"`
	// Servers has the state of every server, in order of preference. It is
	// empty for a tunnel that is not running.
	Servers []ServerStatus `json:"servers,omitempty"`
}

// ServerStatus describes one server of a running tunnel.
type ServerStatus struct {
	Server string `json:"server"`
	// Role is "active", "standby", "waiting" after a failure, or "failed" if
	// it will not be tried again.
	Role   string `json:"role"`
	Detail string `json:"detail,omitempty"`
}

// PermanentError is a failure that another attempt would only repeat.
type PermanentError struct{ Reason string }

func (e *PermanentError) Error() string { return e.Reason }

const (
	probeInterval = 100 * time.Millisecond
	probeTimeout  = time.Second
	stopTimeout   = 5 * time.Second
	checkTimeout  = 5 * time.Second
	// checkLimit is how many checks in a row must fail before it counts.
	checkLimit = 3
)

// Supervisor keeps the tunnel of one profile running. When a server fails, it
// moves on to the next one that is not known to be failing, and stays there
// until that one fails too. It does not return to a preferred server by
// itself, because every change cuts the connections that are open.
type Supervisor struct {
	Profile    profile.Profile
	SSH        string // Path of the ssh program
	KnownHosts string // File that records server keys
	Log        *slog.Logger

	// The delay before a server is tried again grows from MinDelay to
	// MaxDelay. It starts over after a connection that lasted StableAfter.
	MinDelay, MaxDelay, StableAfter time.Duration
	// StartTimeout is how long a new connection may take to be up.
	StartTimeout time.Duration
	// CheckInterval is the time between health checks.
	CheckInterval time.Duration
	// RecheckAfter is how long to stay on an unhealthy server, when the check
	// failed on all others as well, before trying those again.
	RecheckAfter time.Duration

	servers []*candidate // Used only by Run

	mu     sync.Mutex
	status Status
}

// candidate is what the supervisor knows about one server.
type candidate struct {
	profile.Server
	delays      backoff
	retryAt     time.Time // Not to be tried before this moment
	problem     string
	blocked     bool // Trying again would not help
	checkFailed bool // The check URL failed here since it last worked anywhere
}

// NewSupervisor returns a Supervisor with the default timing.
func NewSupervisor(p profile.Profile, ssh, knownHosts string, log *slog.Logger) *Supervisor {
	s := &Supervisor{
		Profile: p, SSH: ssh, KnownHosts: knownHosts, Log: log,
		MinDelay: time.Second, MaxDelay: time.Minute, StableAfter: time.Minute,
		StartTimeout: 30 * time.Second, CheckInterval: 10 * time.Second, RecheckAfter: 5 * time.Minute,
	}
	for _, server := range p.Servers {
		s.servers = append(s.servers, &candidate{Server: server})
	}
	s.status = Status{Name: p.Name, Listen: p.Listen, Server: p.Servers[0].String()}
	s.setState(StateConnecting, "")
	return s
}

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

// publish makes what is known about the servers visible in Status. The active
// server may be nil.
func (s *Supervisor) publish(active *candidate) {
	servers := make([]ServerStatus, len(s.servers)) // A new slice: Status shares the old one
	for i, c := range s.servers {
		servers[i] = ServerStatus{Server: c.String(), Role: "standby", Detail: c.problem}
		switch {
		case c == active:
			servers[i].Role = "active"
		case c.blocked:
			servers[i].Role = "failed"
		case time.Now().Before(c.retryAt):
			servers[i].Role = "waiting"
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Servers = servers
	if active != nil {
		s.status.Server = active.String()
	}
}

// Run keeps the tunnel up until ctx ends, and then returns nil. It returns a
// *PermanentError when there is no point in trying again. In both cases ssh
// has ended when Run returns.
func (s *Supervisor) Run(ctx context.Context) error {
	if err := prepareKnownHosts(s.KnownHosts); err != nil {
		return s.fail(err.Error())
	}
	for _, c := range s.servers {
		c.delays = backoff{min: s.MinDelay, max: s.MaxDelay}
	}
	portDelays := backoff{min: s.MinDelay, max: s.MaxDelay}
	hasBeenUp, reason := false, ""
	for attempts := 0; ; attempts++ {
		c := s.choose(time.Now())
		if c == nil {
			return s.fail(s.problems())
		}
		if wait := time.Until(c.retryAt); wait > 0 {
			s.Log.Warn("no server is available", "retry_in", wait.Round(time.Millisecond))
			s.setState(StateRetrying, reason)
			sleep(ctx, wait)
		}
		if ctx.Err() != nil {
			break
		}
		if attempts > 0 {
			s.mu.Lock()
			s.status.Restarts++
			s.mu.Unlock()
		}
		// Keep the last problem visible until the tunnel is up again.
		s.setState(StateConnecting, reason)
		s.publish(c)

		var upFor time.Duration
		var kind failureKind
		upFor, kind, reason = s.attempt(ctx, c)
		if ctx.Err() != nil {
			break
		}
		s.Log.Warn("connection lost", "server", c.String(), "reason", reason)
		hasBeenUp = hasBeenUp || upFor > 0
		if kind == failurePort {
			// This is not the server's fault. After a drop, the port may
			// still be on its way to being free.
			if !hasBeenUp {
				return s.fail(reason)
			}
			s.setState(StateRetrying, reason)
			sleep(ctx, portDelays.next())
			continue
		}
		portDelays.reset()
		if upFor >= s.StableAfter {
			c.delays.reset()
		}
		c.problem = reason
		c.blocked = kind != failureOther
		c.retryAt = time.Now().Add(c.delays.next())
		s.publish(nil)
	}
	s.Log.Info("stopped")
	s.setState(StateStopped, "")
	return nil
}

func sleep(ctx context.Context, duration time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(duration):
	}
}

func (s *Supervisor) fail(reason string) error {
	s.Log.Error("giving up", "reason", reason)
	s.setState(StateFailed, reason)
	return &PermanentError{Reason: reason}
}

// choose returns the server for the next attempt: the first in order of
// preference that may be tried now, or else the one that may be tried soonest.
// Servers where the check URL failed come after the others. The result is nil
// if no server is worth another attempt.
func (s *Supervisor) choose(now time.Time) *candidate {
	var best *candidate
	better := func(a, b *candidate) bool {
		aReady, bReady := !a.retryAt.After(now), !b.retryAt.After(now)
		switch {
		case aReady != bReady:
			return aReady
		case !aReady:
			return a.retryAt.Before(b.retryAt)
		}
		return !a.checkFailed && b.checkFailed
	}
	for _, c := range s.servers {
		if !c.blocked && (best == nil || better(c, best)) {
			best = c
		}
	}
	return best
}

// problems is the reason to give up when every server is blocked.
func (s *Supervisor) problems() string {
	if len(s.servers) == 1 {
		return s.servers[0].problem
	}
	var problems []string
	for _, c := range s.servers {
		problems = append(problems, c.String()+": "+c.problem)
	}
	return "no server can be used: " + strings.Join(problems, "; ")
}

// attempt runs ssh once, until it ends, the tunnel turns out to be unhealthy,
// or ctx ends. It returns how long the tunnel was up, and why it ended.
func (s *Supervisor) attempt(ctx context.Context, c *candidate) (upFor time.Duration, kind failureKind, reason string) {
	listen := s.Profile.Listen
	// Otherwise the probe below could take another program for our tunnel.
	if !portIsFree(listen) {
		return 0, failurePort, "the local address " + listen + " is already in use"
	}

	output := &sshOutput{log: s.Log}
	cmd := exec.Command(s.SSH, sshArgs(listen, c.Server, s.KnownHosts, len(s.servers) > 1)...)
	cmd.Stderr = output
	cmd.Env = append(os.Environ(), "LC_ALL=C") // Failures are recognised by their text
	cmd.WaitDelay = 2 * time.Second            // A helper of ssh may keep stderr open
	osutil.ConfigureChild(cmd)

	s.Log.Info("connecting", "server", c.String(), "listen", listen)
	exited, err := startLocked(cmd)
	if err != nil {
		return 0, failureConfig, "cannot start ssh: " + err.Error()
	}
	s.setSSH(cmd.Process.Pid)
	defer s.setSSH(0)

	upSince, err := s.waitUntilUp(ctx, exited)
	if err == nil {
		err = s.watch(ctx, c, exited)
		upFor = max(time.Since(upSince), 1)
	}
	var ended *endedError
	if errors.As(err, &ended) {
		kind, reason := output.explain(ended.waitErr, listen, c.Server, s.KnownHosts)
		return upFor, kind, reason
	}
	s.stop(cmd, exited)
	return upFor, failureOther, err.Error()
}

// endedError means that ssh ended by itself.
type endedError struct{ waitErr error }

func (e *endedError) Error() string { return "ssh ended" }

// waitUntilUp returns nil once the proxy answers. ssh opens the port only
// after it has logged in.
func (s *Supervisor) waitUntilUp(ctx context.Context, exited <-chan error) (time.Time, error) {
	timeout := time.After(s.StartTimeout)
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		case err := <-exited:
			return time.Time{}, &endedError{err}
		case <-timeout:
			return time.Time{}, fmt.Errorf("the tunnel was not up after %v", s.StartTimeout)
		case <-ticker.C:
			if answers(probeAddress(s.Profile.Listen), probeTimeout) {
				return time.Now(), nil
			}
		}
	}
}

// watch checks a tunnel that is up, and returns why it should be given up.
func (s *Supervisor) watch(ctx context.Context, c *candidate, exited <-chan error) error {
	s.Log.Info("up", "server", c.String(), "listen", s.Profile.Listen)
	c.problem = ""
	s.setState(StateUp, "")
	s.publish(c)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, 1)
	check := func() {
		go func() { results <- checkTunnel(ctx, probeAddress(s.Profile.Listen), s.Profile.CheckURL) }()
	}
	check()
	failures := 0
	var unhealthySince time.Time
	for {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-exited:
			return &endedError{err}
		case err = <-results:
			time.AfterFunc(s.CheckInterval, func() {
				if ctx.Err() == nil {
					check()
				}
			})
		}

		if err == nil {
			failures = 0
			for _, other := range s.servers {
				other.checkFailed = false
			}
			if !unhealthySince.IsZero() {
				s.Log.Info("healthy again", "server", c.String())
				unhealthySince, c.problem = time.Time{}, ""
				s.setState(StateUp, "")
				s.publish(c)
			}
			continue
		}
		failures++
		if failures < checkLimit {
			continue
		}
		if errors.Is(err, errSilent) {
			return err
		}
		// The tunnel works, but the check URL does not. Another server may do
		// better. If the check fails on all of them, then its target is the
		// likely cause, and changing servers would only cut connections.
		c.checkFailed = true
		if !unhealthySince.IsZero() && time.Since(unhealthySince) >= s.RecheckAfter {
			for _, other := range s.servers {
				other.checkFailed = other == c
			}
		}
		if next := s.choose(time.Now()); next != nil && next != c && !next.checkFailed && !next.retryAt.After(time.Now()) {
			return err
		}
		if unhealthySince.IsZero() {
			s.Log.Warn("unhealthy, but no better server is available", "server", c.String(), "reason", err.Error())
			unhealthySince, c.problem = time.Now(), err.Error()
			s.setState(StateUnhealthy, err.Error())
			s.publish(c)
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
