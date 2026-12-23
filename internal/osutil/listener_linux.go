package osutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ListenerOwner reports whether the process listens on the TCP port.
func ListenerOwner(pid, port int) Ownership {
	process := fmt.Sprintf("/proc/%d", pid)
	files, err := os.ReadDir(process + "/fd")
	if err != nil {
		return Unconfirmed
	}
	sockets := map[string]bool{}
	for _, file := range files {
		// The link of a socket reads "socket:[inode]".
		if target, err := os.Readlink(filepath.Join(process, "fd", file.Name())); err == nil {
			if inode, ok := strings.CutPrefix(target, "socket:["); ok {
				sockets[strings.TrimSuffix(inode, "]")] = true
			}
		}
	}

	const listening = "0A"
	suffix := fmt.Sprintf(":%04X", port)
	readable := false
	for _, table := range []string{"tcp", "tcp6"} {
		data, err := os.ReadFile(process + "/net/" + table)
		if err != nil {
			continue
		}
		readable = true
		for line := range strings.Lines(string(data)) {
			// Number, local address, remote address, state, five more, inode
			fields := strings.Fields(line)
			if len(fields) > 9 && strings.HasSuffix(fields[1], suffix) && fields[3] == listening && sockets[fields[9]] {
				return Owned
			}
		}
	}
	if !readable {
		return Unconfirmed
	}
	return NotOwned
}
