package cli

import (
	"fmt"
	"os"
	"strings"
)

// unitTemplate is a systemd user unit for any profile. Starting again does not
// help after exit code 2 or 4. KillMode=mixed lets the supervisor stop ssh by
// itself.
const unitTemplate = `[Unit]
Description=SSH SOCKS proxy %%i

[Service]
ExecStart=%s run %%i
%sRestart=on-failure
RestartPreventExitStatus=2 4
RestartSec=5
KillMode=mixed
TimeoutStopSec=20

[Install]
WantedBy=default.target
`

// systemdUnit only prints the unit. Installing it is up to the user.
func (a *app) systemdUnit(args []string) error {
	if _, err := parse(a.flags("systemd-unit"), args, 0, 0); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	environment := ""
	if os.Getenv(homeVariable) != "" {
		environment = "Environment=" + quoteForSystemd(homeVariable+"="+a.home) + "\n"
	}
	_, err = fmt.Fprintf(a.stdout, unitTemplate, quoteForSystemd(self), environment)
	return err
}

func quoteForSystemd(text string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(text) + `"`
}
