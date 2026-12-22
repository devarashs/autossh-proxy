package profile

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
)

// ImportResult says what happened to one line of an imported file.
type ImportResult struct {
	Line  int
	Title string // As written in the file, when it could be read
	Name  string // Name of the profile it became
	// Existed is set when an identical profile was already saved.
	Existed bool
	Err     error
}

// MergeLegacy adds the profiles in a proxies.conf file to existing. Each line
// has the form title:port:user:host:sshport:keypath. A line that cannot be
// read is reported and skipped. A name that is taken by a different profile
// gets a number, so nothing is overwritten.
func MergeLegacy(existing []Profile, content string) ([]Profile, []ImportResult) {
	profiles := existing
	var results []ImportResult
	for i, line := range strings.Split(content, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		result := ImportResult{Line: i + 1}
		title, p, err := parseLegacyLine(line)
		if err != nil {
			result.Err = err
			results = append(results, result)
			continue
		}
		result.Title = title
		base := nameFromTitle(title)
		for number := 1; ; number++ {
			p.Name = base
			if number > 1 {
				suffix := "-" + strconv.Itoa(number)
				p.Name = base[:min(len(base), 32-len(suffix))] + suffix
			}
			at := Index(profiles, p.Name)
			if at < 0 {
				profiles = append(profiles, p)
				break
			}
			if reflect.DeepEqual(profiles[at], p) {
				result.Existed = true
				break
			}
		}
		result.Name = p.Name
		results = append(results, result)
	}
	return profiles, results
}

// parseLegacyLine reads one line. The format does not escape colons, which
// can occur in titles, IPv6 hosts and key paths. So every way to divide the
// line is tried, and the line is accepted only if exactly one makes sense.
func parseLegacyLine(line string) (title string, p Profile, err error) {
	fields := strings.Split(line, ":")
	join := func(from, to int) string { return strings.Join(fields[from:to], ":") }

	matches := 0
	// fields[:t] is the title, then port and user, then fields[t+2:h] is the
	// host, then the SSH port, and the rest is the key path.
	for t := 1; t+2 < len(fields); t++ {
		for h := t + 3; h+1 < len(fields); h++ {
			host := join(t+2, h)
			if strings.Contains(host, ":") {
				if _, err := netip.ParseAddr(host); err != nil {
					continue
				}
			}
			port, portErr := ParsePort(fields[t])
			sshPort, sshPortErr := ParsePort(fields[h])
			key := join(h+1, len(fields))
			if portErr != nil || sshPortErr != nil || !strings.HasPrefix(key, "/") && !strings.HasPrefix(key, "~/") {
				continue
			}
			identity, pathErr := ExpandPath(key)
			server := Server{Host: host, Port: sshPort, User: fields[t+1], Identity: identity}
			if pathErr != nil || server.Validate() != nil {
				continue
			}
			matches++
			title = join(0, t)
			p = Profile{
				Listen:  net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
				Servers: []Server{server},
			}
		}
	}
	switch matches {
	case 0:
		return "", Profile{}, errors.New("not a valid title:port:user:host:sshport:keypath line (the key path must start with / or ~/)")
	case 1:
		return title, p, nil
	}
	return "", Profile{}, fmt.Errorf("the colons can be read in %d ways; add this profile by hand", matches)
}

// nameFromTitle turns a free-form title into a valid profile name.
func nameFromTitle(title string) string {
	name := strings.Map(func(r rune) rune {
		if r < 128 && (r == '.' || r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return r
		}
		return '-'
	}, title)
	name = strings.TrimLeft(name, "-._")
	name = strings.TrimRight(name[:min(len(name), 32)], "-")
	if name == "" {
		return "proxy"
	}
	return name
}
