package tunnel

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"
	"time"
)

// answers reports whether a SOCKS5 proxy replies at the address. Connecting
// is not enough: the system accepts connections for a program that hangs.
func answers(address string, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	// Version 5, offering one method: no authentication.
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return false
	}
	var reply [2]byte
	_, err = io.ReadFull(conn, reply[:])
	return err == nil && reply == [2]byte{5, 0}
}

// checkListen makes sure that ssh could listen on the address. Without this,
// another program could be taken for our tunnel.
func checkListen(address string) error {
	listener, err := net.Listen("tcp", address)
	switch {
	case err == nil:
		return listener.Close()
	case isAddressInUse(err):
		return fmt.Errorf("the local address %s is already in use", address)
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return fmt.Errorf("this computer does not have the local address %s", address)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("no permission to listen on %s; ports below 1024 are often reserved", address)
	}
	return fmt.Errorf("cannot listen on %s: %w", address, err)
}

func isAddressInUse(err error) bool {
	const windows = syscall.Errno(10048) // WSAEADDRINUSE
	return errors.Is(err, syscall.EADDRINUSE) || runtime.GOOS == "windows" && errors.Is(err, windows)
}
