package tunnel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/devarashs/autossh-proxy/internal/osutil"
	"github.com/devarashs/autossh-proxy/internal/profile"
)

// ErrAlreadyRunning means that another process supervises the profile.
var ErrAlreadyRunning = errors.New("the tunnel is already running")

// ErrAlreadyStarting means that another process is starting the tunnel.
var ErrAlreadyStarting = errors.New("the tunnel is already starting")

// Runtime is the directory that holds the files of running tunnels: for each
// profile a lock, a control socket, a log, and the reason of the last failure.
type Runtime struct{ Dir string }

func (r Runtime) file(name, extension string) string { return filepath.Join(r.Dir, name+extension) }

// LogPath is the log file of a profile.
func (r Runtime) LogPath(name string) string { return r.file(name, ".log") }

// maxSocketPath is the limit for unix socket paths on macOS. Linux allows a few
// more bytes.
const maxSocketPath = 103

// Prepare creates the directory and checks that the profile can run in it.
func (r Runtime) Prepare(name string) error {
	if socket := r.file(name, ".sock"); len(socket) > maxSocketPath {
		return fmt.Errorf("the path %s is longer than the %d bytes that the system allows for a socket; "+
			"use a shorter profile name, or set AUTOSSH_PROXY_HOME to a shorter directory", socket, maxSocketPath)
	}
	return os.MkdirAll(r.Dir, 0o700)
}

// Forget deletes the files of a profile that is not running.
func (r Runtime) Forget(name string) {
	for _, extension := range []string{".sock", ".log", ".log.1", ".failed", ".lock", ".start"} {
		os.Remove(r.file(name, extension))
	}
}

// LockStart keeps other processes from starting the same tunnel. It returns
// ErrAlreadyStarting if another process is doing so.
func (r Runtime) LockStart(name string) (unlock func(), err error) {
	unlock, err = osutil.Lock(r.file(name, ".start"), false)
	if errors.Is(err, osutil.ErrLocked) {
		return nil, ErrAlreadyStarting
	}
	return unlock, err
}

// AwaitExit waits for a supervisor that is about to end, so that its socket and
// lock do not get in the way of the next one. It returns ErrAlreadyRunning if
// the supervisor is not about to end.
func (r Runtime) AwaitExit(name string) error {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if status, running, err := r.ask(name, requestStatus, time.Second); err != nil {
			return err
		} else if running && status.Active() {
			return ErrAlreadyRunning
		} else if running {
			continue
		}
		unlock, err := osutil.Lock(r.file(name, ".lock"), false)
		if err == nil {
			unlock()
			return nil
		}
		if !errors.Is(err, osutil.ErrLocked) {
			return err
		}
	}
	return errors.New("the supervisor of the tunnel is still running")
}

// ClearFailure forgets why the last run of a profile failed.
func (r Runtime) ClearFailure(name string) error {
	err := os.Remove(r.file(name, ".failed"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Host runs a supervisor for the profile until ctx ends, someone calls Stop,
// or the tunnel fails for good. The log also goes to extra, unless that is nil.
func (r Runtime) Host(ctx context.Context, p profile.Profile, ssh, knownHosts string, extra io.Writer) error {
	if err := r.Prepare(p.Name); err != nil {
		return err
	}
	unlock, err := osutil.Lock(r.file(p.Name, ".lock"), false)
	if errors.Is(err, osutil.ErrLocked) {
		return ErrAlreadyRunning
	}
	if err != nil {
		return err
	}
	defer unlock()

	logFile := &rotatingFile{path: r.LogPath(p.Name)}
	defer logFile.Close()
	var logTo io.Writer = logFile
	if extra != nil {
		logTo = io.MultiWriter(logFile, extra)
	}
	supervisor := NewSupervisor(p, ssh, knownHosts, slog.New(slog.NewTextHandler(logTo, nil)))

	// We hold the lock, so a socket that exists was left by a crash.
	socket := r.file(p.Name, ".sock")
	os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("cannot open the control socket: %w", err)
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		listener.Close()
		return err
	}
	if err := r.ClearFailure(p.Name); err != nil {
		listener.Close()
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	var handlers sync.WaitGroup
	handlers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Go(func() { serveControl(conn, supervisor, cancel, done) })
		}
	})

	err = supervisor.Run(ctx)
	if err != nil {
		// Write this first, so that the reason is never missing.
		if writeErr := osutil.WriteFileAtomic(r.file(p.Name, ".failed"), []byte(err.Error())); writeErr != nil {
			supervisor.Log.Error("cannot save the reason", "error", writeErr)
		}
	}
	close(done)
	listener.Close()
	handlers.Wait()
	return err
}

const (
	requestStatus = "status"
	requestStop   = "stop"
)

// serveControl answers one request: a line of text, answered by a Status.
func serveControl(conn net.Conn, s *Supervisor, stop func(), done <-chan struct{}) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	request, err := bufio.NewReader(io.LimitReader(conn, 64)).ReadString('\n')
	if err != nil {
		return
	}
	switch strings.TrimSpace(request) {
	case requestStop:
		stop()
		<-done
	case requestStatus:
	default:
		return
	}
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	json.NewEncoder(conn).Encode(s.Status())
}

// ask sends a request to the supervisor of a profile. The result is false if
// none is running.
func (r Runtime) ask(name, request string, timeout time.Duration) (Status, bool, error) {
	conn, err := net.DialTimeout("unix", r.file(name, ".sock"), time.Second)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return Status{}, false, err
		}
		return Status{}, false, nil
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	var status Status
	if _, err = io.WriteString(conn, request+"\n"); err == nil {
		err = json.NewDecoder(conn).Decode(&status)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return Status{}, false, errors.New("the running tunnel does not answer")
	}
	if err != nil {
		return Status{}, false, nil // It ended while we were asking
	}
	return status, true, nil
}

// Status returns the state of a profile's tunnel. For a tunnel that is not
// running, this is StateFailed with the reason, or StateStopped.
func (r Runtime) Status(p profile.Profile) (Status, error) {
	status, running, err := r.ask(p.Name, requestStatus, 5*time.Second)
	if err != nil || running {
		return status, err
	}
	status = Status{Name: p.Name, State: StateStopped, Listen: p.Listen, Server: p.Servers[0].String()}
	reason, err := os.ReadFile(r.file(p.Name, ".failed"))
	if err == nil {
		status.State, status.Detail = StateFailed, string(reason)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return status, err
	}
	return status, nil
}

// Stop ends a tunnel and returns once its ssh process is gone. The result is
// false if it was not running. A saved failure is forgotten.
func (r Runtime) Stop(name string) (bool, error) {
	_, running, err := r.ask(name, requestStop, 2*stopTimeout)
	if err != nil {
		return false, err
	}
	if err := r.ClearFailure(name); err != nil {
		return running, err
	}
	if !running {
		return false, nil
	}
	return true, r.AwaitExit(name) // It has answered, but may not be gone yet
}
