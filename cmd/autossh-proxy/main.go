// Command autossh-proxy keeps SSH SOCKS proxies running.
//
// All behaviour is in internal packages. This file only passes on the
// arguments and standard streams, so tests can run the whole program.
package main

import (
	"os"

	"github.com/devarashs/autossh-proxy/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
