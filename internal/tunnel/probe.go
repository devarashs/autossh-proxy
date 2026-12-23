package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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

// errSilent means that the local proxy itself does not answer.
var errSilent = errors.New("the proxy stopped answering")

// checkTunnel reports whether the proxy at the address answers and, if checkURL
// is set, whether it can fetch that page. Every reply counts, except a server
// error: the question is whether the page can be reached.
func checkTunnel(ctx context.Context, address, checkURL string) error {
	if !answers(address, checkTimeout) {
		return errSilent
	}
	if checkURL == "" {
		return nil
	}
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
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("cannot reach %s through the tunnel: %w", checkURL, err)
	}
	response.Body.Close()
	if response.StatusCode >= 500 {
		return fmt.Errorf("%s answers with %s", checkURL, response.Status)
	}
	return nil
}
