package tunnel

import (
	"io"
	"net"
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

// portIsFree reports whether ssh could listen on the address.
func portIsFree(address string) bool {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return false
	}
	listener.Close()
	return true
}
