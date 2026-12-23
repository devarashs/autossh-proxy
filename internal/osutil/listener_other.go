//go:build !linux

package osutil

// ListenerOwner has no answer on this system.
func ListenerOwner(pid, port int) Ownership { return Unconfirmed }
