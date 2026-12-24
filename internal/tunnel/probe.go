package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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

// errSilent means that the local proxy itself does not answer.
var errSilent = errors.New("the proxy stopped answering")

// checkPage reports whether a page can be fetched through the proxy at the
// address. Every reply counts, except a server error: the question is whether
// the page can be reached.
func checkPage(ctx context.Context, address, checkURL string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, checkURL, nil)
	if err != nil {
		return err
	}
	client := http.Client{
		Timeout: checkTimeout,
		// The host name is resolved by the server, not here.
		Transport:     &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: address}), DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		// The error can quote what the other side sent, so it is not shown.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("cannot reach %s through the tunnel", checkURL)
	}
	response.Body.Close()
	if response.StatusCode >= 500 {
		return fmt.Errorf("%s answers with HTTP status %d", checkURL, response.StatusCode)
	}
	return nil
}
