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
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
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
	// StateUp means that ssh is running and answers on the local port.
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
	// Unconfirmed is set for a tunnel that is up on a system where the program
	// cannot tell whether the port belongs to ssh.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

// Active reports whether a supervisor works on the tunnel.
func (s Status) Active() bool { return s.State != StateStopped && s.State != StateFailed }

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
	configTimeout = 10 * time.Second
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
	KnownHosts string // Records server keys if the user's configuration would discard them
	Log        *slog.Logger

	// The delay before a server is tried again grows from MinDelay to
	// MaxDelay. It starts over after a connection that lasted StableAfter.
	MinDelay, MaxDelay, StableAfter time.Duration
	// LoginGrace is how long after a working connection a refused login still
	// counts as temporary. A server that restarts may refuse logins for a while.
	LoginGrace time.Duration
	// LoginDelay is the least time between two such attempts. Servers often
	// block an address that fails to log in several times in a short while.
	LoginDelay time.Duration
	// StartTimeout is how long a new connection may take to be up.
	StartTimeout time.Duration
	// CheckInterval is the time between health checks.
	CheckInterval time.Duration
	// RecheckAfter is the time between searches for a better server while the
	// check page cannot be reached.
	RecheckAfter time.Duration

	// These are used only by Run and what it calls.
	servers       []*candidate
	next          *candidate // A server that was found to be better
	knownKeysOnly bool       // Do not accept the key of a new server

	mu     sync.Mutex
	status Status
}

// candidate is what the supervisor knows about one server.
type candidate struct {
	profile.Server
	options []string // Extra ssh options, read once per start
	delays  backoff
	lastUp  time.Time
	retryAt time.Time // Not to be tried before this moment
	problem string
	blocked bool // Trying again would not help
}

// NewSupervisor returns a Supervisor with the default timing.
func NewSupervisor(p profile.Profile, ssh, knownHosts string, log *slog.Logger) *Supervisor {
	s := &Supervisor{
		Profile: p, SSH: ssh, KnownHosts: knownHosts, Log: log,
		MinDelay: time.Second, MaxDelay: time.Minute, StableAfter: time.Minute, LoginGrace: 10 * time.Minute, LoginDelay: 2 * time.Minute,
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
	if status.State == StateUp {
		works, confirmed := probe(status.Listen, status.SSHPID, probeTimeout)
		status.Unconfirmed = works && !confirmed
		if !works {
			status.State = StateSilent
		}
	}
	return status
}

// probe reports whether the proxy answers and, where the system tells, belongs
// to the ssh process. Otherwise the result is unconfirmed.
func probe(listen string, sshPID int, timeout time.Duration) (works, confirmed bool) {
	_, portText, _ := net.SplitHostPort(listen)
	port, _ := strconv.Atoi(portText)
	owner := osutil.ListenerOwner(sshPID, port)
	if owner == osutil.NotOwned || !answers(probeAddress(listen), timeout) {
		return false, false
	}
	return true, owner == osutil.Owned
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

		// Otherwise another program could be taken for our tunnel. This is not
		// the server's fault. After a drop, the port may still be on its way to
		// being free.
		if err := checkListen(s.Profile.Listen); err != nil {
			reason = err.Error()
			if !hasBeenUp {
				return s.fail(reason)
			}
			s.setState(StateRetrying, reason)
			sleep(ctx, portDelays.next())
			continue
		}
		portDelays.reset()

		upFor, failed := s.attempt(ctx, c)
		if ctx.Err() != nil {
			break
		}
		s.Log.Warn("connection lost", "server", c.String(), "reason", failed.reason)
		if upFor > 0 {
			hasBeenUp, c.lastUp = true, time.Now()
		}
		if upFor >= s.StableAfter {
			c.delays.reset()
		}
		s.record(c, failed)
		reason = c.problem
		s.publish(nil)
	}
	s.Log.Info("stopped")
	s.setState(StateStopped, "")
	return nil
}

// failure is why a server could not be used, or stopped working.
type failure struct {
	kind   failureKind
	reason string
}

// record remembers a failure, and decides when to try the server again.
func (s *Supervisor) record(c *candidate, failed failure) {
	delay := c.delays.next()
	c.problem = failed.reason
	switch failed.kind {
	case failureServerKey:
		c.blocked = true
		// Someone may be intercepting connections right now. This is the wrong
		// moment to trust the key of a server that was never used before.
		if !s.knownKeysOnly && len(s.servers) > 1 {
			s.knownKeysOnly = true
			s.Log.Warn("from now on, only servers with a known key are used")
		}
	case failureUnknownKey:
		c.blocked = true
		if s.knownKeysOnly {
			c.problem += ". New keys are not accepted since the key of another server was refused. " +
				"On a network that you trust, run: autossh-proxy trust " + s.Profile.Name
		}
	case failureConfig:
		c.blocked = true
	case failureForward:
		c.blocked = c.lastUp.IsZero()
	case failureLogin:
		c.blocked = c.lastUp.IsZero() || time.Since(c.lastUp) > s.LoginGrace
		delay = max(delay, s.LoginDelay)
	}
	c.retryAt = time.Now().Add(delay)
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

// choose returns the server for the next attempt: the one that was found to be
// better, or the first in order of preference that may be tried now, or the
// one that may be tried soonest. The result is nil if no server is worth
// another attempt.
func (s *Supervisor) choose(now time.Time) *candidate {
	if next := s.next; next != nil {
		s.next = nil
		return next
	}
	var soonest *candidate
	for _, c := range s.servers {
		switch {
		case c.blocked:
		case !c.retryAt.After(now):
			return c
		case soonest == nil || c.retryAt.Before(soonest.retryAt):
			soonest = c
		}
	}
	return soonest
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

// session is one run of ssh.
type session struct {
	cmd    *exec.Cmd
	listen string
	output *sshOutput
	exited <-chan error
}

// launch starts ssh for a server.
func (s *Supervisor) launch(ctx context.Context, c *candidate, listen string, more ...string) (*session, *failure) {
	if c.options == nil {
		// Once is enough for each start. Reading the configuration can run
		// commands of the user.
		configCtx, cancel := context.WithTimeout(ctx, configTimeout)
		options, err := configuredOptions(configCtx, s.SSH, listen, c.Server, s.KnownHosts)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &failure{failureOther, "ssh took too long to read its configuration"}
		}
		if err != nil {
			return nil, &failure{failureConfig, err.Error()}
		}
		c.options = append(timingOptions(len(s.servers) > 1), options...)
	}
	options := slices.Concat(more, c.options)
	if s.knownKeysOnly {
		options = requireKnownKey(options)
	}

	output := &sshOutput{log: s.Log}
	cmd := exec.Command(s.SSH, sshArgs(listen, c.Server, options)...)
	cmd.Stderr = output
	cmd.Env = append(os.Environ(), "LC_ALL=C") // Failures are recognised by their text
	cmd.WaitDelay = 2 * time.Second            // A helper of ssh may keep stderr open
	osutil.ConfigureChild(cmd)

	s.Log.Info("connecting", "server", c.String(), "listen", listen)
	exited, err := startLocked(cmd)
	if err != nil {
		return nil, &failure{failureConfig, "cannot start ssh: " + err.Error()}
	}
	return &session{cmd: cmd, listen: listen, output: output, exited: exited}, nil
}

// finish makes sure that ssh has ended, and explains err, which is why the
// session is over.
func (s *Supervisor) finish(run *session, err error) failure {
	var ended *endedError
	if errors.As(err, &ended) {
		kind, reason := run.output.explain(ended.waitErr)
		return failure{kind, reason}
	}
	s.stop(run.cmd, run.exited)
	if errors.Is(err, errKeyUnsaved) {
		return failure{failureServerKey, err.Error()}
	}
	return failure{failureOther, err.Error()}
}

// attempt runs ssh once, until it ends, the tunnel turns out to be unhealthy,
// or ctx ends. It returns how long the tunnel was up, and why it ended.
func (s *Supervisor) attempt(ctx context.Context, c *candidate) (upFor time.Duration, failed failure) {
	// Without this option, ssh stays connected when it cannot open the port.
	run, problem := s.launch(ctx, c, s.Profile.Listen, "ExitOnForwardFailure=yes")
	if problem != nil {
		return 0, *problem
	}
	s.setSSH(run.cmd.Process.Pid)
	defer s.setSSH(0)

	upSince, err := s.waitUntilUp(ctx, run)
	if err == nil {
		run.output.established()
		err = s.watch(ctx, c, run)
		upFor = max(time.Since(upSince), 1)
	}
	return upFor, s.finish(run, err)
}

// endedError means that ssh ended by itself.
type endedError struct{ waitErr error }

func (e *endedError) Error() string { return "ssh ended" }

// errKeyUnsaved means that ssh could not record the key of a new server. A
// changed key would go unnoticed next time.
var errKeyUnsaved = errors.New("the server's key cannot be recorded")

// waitUntilUp returns nil once the proxy answers. ssh opens the port only
// after it has logged in.
func (s *Supervisor) waitUntilUp(ctx context.Context, run *session) (time.Time, error) {
	timeout := time.After(s.StartTimeout)
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		case err := <-run.exited:
			return time.Time{}, &endedError{err}
		case <-timeout:
			return time.Time{}, fmt.Errorf("the tunnel was not up after %v", s.StartTimeout)
		case <-ticker.C:
			if message := run.output.keyUnsaved(); message != "" {
				return time.Time{}, fmt.Errorf("%w: %s", errKeyUnsaved, message)
			}
			if works, _ := probe(run.listen, run.cmd.Process.Pid, probeTimeout); works {
				return time.Now(), nil
			}
		}
	}
}

// watch checks a tunnel that is up, and returns why it should be given up.
//
// If the tunnel works but the check page cannot be reached, another server may
// do better. Changing servers cuts open connections, so watch first tries the
// others next to the running tunnel. If the page fails there too, then the page
// is the likely cause, and the tunnel stays.
func (s *Supervisor) watch(ctx context.Context, c *candidate, run *session) error {
	s.Log.Info("up", "server", c.String(), "listen", run.listen)
	c.problem = ""
	s.setState(StateUp, "")
	s.publish(c)

	ctx, cancel := context.WithCancel(ctx)
	var search chan searchResult // Nil unless a search is under way
	defer func() {
		cancel()
		if search != nil {
			<-search // It has its own ssh, which must end first
		}
	}()
	results := make(chan error, 1)
	check := func() {
		go func() { results <- s.check(ctx, run) }()
	}
	check()
	failures := 0
	var unhealthySince, lastSearch time.Time
	var pageErr error
	for {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-run.exited:
			return &endedError{err}
		case found := <-search:
			search, lastSearch = nil, time.Now()
			for other, failed := range found.failures {
				s.record(other, failed)
			}
			s.publish(c)
			if found.better != nil && !unhealthySince.IsZero() {
				s.next = found.better
				return pageErr
			}
			continue
		case err = <-results:
			time.AfterFunc(s.CheckInterval, func() {
				if ctx.Err() == nil {
					check()
				}
			})
		}

		if err == nil {
			failures = 0
			if !unhealthySince.IsZero() {
				s.Log.Info("healthy again", "server", c.String())
				unhealthySince, lastSearch, c.problem = time.Time{}, time.Time{}, ""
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
		pageErr = err
		if unhealthySince.IsZero() {
			s.Log.Warn("unhealthy", "server", c.String(), "reason", err.Error())
			unhealthySince, c.problem = time.Now(), err.Error()
			s.setState(StateUnhealthy, err.Error())
			s.publish(c)
		}
		if search == nil && len(s.servers) > 1 && (lastSearch.IsZero() || time.Since(lastSearch) >= s.RecheckAfter) {
			search = make(chan searchResult, 1)
			go func(result chan<- searchResult) { result <- s.search(ctx, c) }(search)
		}
	}
}

// searchResult is what a search for a better server found.
type searchResult struct {
	better   *candidate // Nil if there is none
	failures map[*candidate]failure
}

// search looks for a server through which the check page can be reached, while
// the tunnel through the current one stays up. Until it returns, it is the only
// one to use the options of the other servers.
func (s *Supervisor) search(ctx context.Context, current *candidate) searchResult {
	result := searchResult{failures: map[*candidate]failure{}}
	for _, c := range s.servers {
		if c == current || c.blocked || c.retryAt.After(time.Now()) || ctx.Err() != nil {
			continue
		}
		failed := s.try(ctx, c)
		if failed == nil {
			result.better = c
			break
		}
		if ctx.Err() != nil {
			break // The failure is not the server's
		}
		result.failures[c] = *failed
		if failed.kind == failureServerKey {
			break // Let record decide how to go on
		}
	}
	return result
}

// try connects to a server on a temporary local port and checks the page.
func (s *Supervisor) try(ctx context.Context, c *candidate) *failure {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return &failure{failureOther, err.Error()}
	}
	listen := listener.Addr().String()
	listener.Close()

	// ssh also opens the forwards from the user's configuration.
	// ClearAllForwardings would prevent that, but it removes our own -D as
	// well. Some may be in use by the running tunnel, which is no problem here.
	run, problem := s.launch(ctx, c, listen, "ExitOnForwardFailure=no")
	if problem != nil {
		return problem
	}
	if _, err = s.waitUntilUp(ctx, run); err == nil {
		err = checkPage(ctx, probeAddress(listen), s.Profile.CheckURL)
	}
	if err == nil {
		s.stop(run.cmd, run.exited)
		return nil
	}
	failed := s.finish(run, err)
	return &failed
}

// check tests a running tunnel: whether its proxy answers and, if the profile
// has a check page, whether that can be reached. The path to the server needs
// no test here, because ssh ends when the server stops responding.
func (s *Supervisor) check(ctx context.Context, run *session) error {
	if works, _ := probe(run.listen, run.cmd.Process.Pid, checkTimeout); !works {
		return errSilent
	}
	if s.Profile.CheckURL == "" {
		return nil
	}
	return checkPage(ctx, probeAddress(run.listen), s.Profile.CheckURL)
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
