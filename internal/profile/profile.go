// Package profile defines the saved tunnel profiles, stores them, and imports
// them from the older proxies.conf format.
package profile

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	DefaultListen  = "127.0.0.1:1080"
	DefaultSSHPort = 22
)

// Profile is one local SOCKS address and the servers that can carry it.
type Profile struct {
	Name string `json:"name"`
	// Listen is the local SOCKS address, always as host:port.
	Listen string `json:"listen"`
	// Servers is a list in order of preference. When one fails, the next one
	// takes over.
	Servers []Server `json:"servers"`
	// CheckURL is a web page that must be reachable through the tunnel. When
	// empty, only the connection to the server is checked.
	CheckURL string `json:"check_url,omitempty"`
}

// Server is one SSH server to connect to.
type Server struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user"`
	// Identity is the absolute path of a private key. When empty, ssh picks
	// keys from its agent and its own configuration.
	Identity string `json:"identity,omitempty"`
}

// String is the server as user@host:port.
func (s Server) String() string {
	return s.User + "@" + net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
}

var (
	// Names become file names, and part of a unix socket path, which the
	// system limits to about 100 bytes.
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	zonePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,15}$`)
)

// Validate reports the first setting that cannot work.
func (p Profile) Validate() error {
	if err := ValidateName(p.Name); err != nil {
		return err
	}
	if listen, err := ParseListen(p.Listen); err != nil {
		return err
	} else if listen != p.Listen {
		return fmt.Errorf("local address %q must be written as %q", p.Listen, listen)
	}
	if len(p.Servers) == 0 {
		return errors.New("the profile has no server")
	}
	for i, server := range p.Servers {
		if err := server.Validate(); err != nil {
			return err
		}
		for _, earlier := range p.Servers[:i] {
			if server.String() == earlier.String() {
				return fmt.Errorf("server %s is listed twice", server)
			}
		}
	}
	if p.CheckURL != "" {
		return ValidateCheckURL(p.CheckURL)
	}
	return nil
}

// Validate reports the first setting that cannot work.
func (s Server) Validate() error {
	if err := ValidateHost(s.Host); err != nil {
		return err
	}
	if err := ValidateUser(s.User); err != nil {
		return err
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("SSH port %d is not between 1 and 65535", s.Port)
	}
	if s.Identity != "" && !filepath.IsAbs(s.Identity) {
		return fmt.Errorf("key path %q is not absolute", s.Identity)
	}
	return nil
}

// isAddress accepts IP addresses. An IPv6 zone is the name of a network
// interface, for which netip itself allows any characters.
func isAddress(text string) bool {
	addr, err := netip.ParseAddr(text)
	return err == nil && (addr.Zone() == "" || zonePattern.MatchString(addr.Zone()))
}

func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("name %q must be 1 to 32 letters, digits, dots, dashes or underscores, and start with a letter or digit", name)
	}
	return nil
}

func ValidateHost(host string) error {
	if host == "" {
		return errors.New("host cannot be empty")
	}
	if !isAddress(host) && !hostPattern.MatchString(host) {
		return fmt.Errorf("host %q is not a host name or IP address", host)
	}
	return nil
}

// ValidateUser accepts what ssh itself accepts on its command line.
func ValidateUser(user string) error {
	if user == "" {
		return errors.New("user cannot be empty")
	}
	invalid := func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("'`\"$;&<>|(){}", r)
	}
	if user[0] == '-' || strings.ContainsFunc(user, invalid) {
		return fmt.Errorf("user %q contains characters that ssh does not accept", user)
	}
	return nil
}

// ValidateCheckURL accepts web addresses without a user name or password,
// which would end up in logs.
func ValidateCheckURL(text string) error {
	address, err := url.Parse(text)
	if err != nil || address.Scheme != "http" && address.Scheme != "https" || address.Hostname() == "" || address.User != nil {
		return fmt.Errorf("check URL %q must be an http or https address without a user name", text)
	}
	return nil
}

// ParsePort reads a port number between 1 and 65535.
func ParsePort(text string) (int, error) {
	port, err := strconv.ParseUint(text, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("port %q is not a number between 1 and 65535", text)
	}
	return int(port), nil
}

// ParseListen reads a local address given as "port" or "host:port" and
// returns it as host:port. A port alone means the loopback address.
func ParseListen(text string) (string, error) {
	host, port := "127.0.0.1", text
	if strings.Contains(text, ":") {
		var err error
		if host, port, err = net.SplitHostPort(text); err != nil {
			return "", fmt.Errorf("local address %q must be a port or host:port", text)
		}
	}
	number, err := ParsePort(port)
	if err != nil {
		return "", fmt.Errorf("local address %q: %w", text, err)
	}
	if !isAddress(host) && host != "localhost" {
		return "", fmt.Errorf("local address %q must start with an IP address or localhost", text)
	}
	return net.JoinHostPort(host, strconv.Itoa(number)), nil
}

// IsLoopback reports whether only this computer can reach the address.
func IsLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && addr.Unmap().IsLoopback()
}

// Overlaps reports whether two local addresses cannot be used at once.
func Overlaps(a, b string) bool {
	hostA, portA, errA := net.SplitHostPort(a)
	hostB, portB, errB := net.SplitHostPort(b)
	any := func(host string) bool { return host == "0.0.0.0" || host == "::" }
	normal := func(host string) string {
		if host == "localhost" {
			return "127.0.0.1"
		}
		return host
	}
	return errA == nil && errB == nil && portA == portB && (any(hostA) || any(hostB) || normal(hostA) == normal(hostB))
}

// ExpandPath makes a key path absolute and replaces a leading ~ with the home
// directory. An empty path stays empty.
func ExpandPath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[1:])
	}
	return filepath.Abs(path)
}
