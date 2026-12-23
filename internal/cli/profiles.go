package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/devarashs/autossh-proxy/internal/profile"
	"github.com/devarashs/autossh-proxy/internal/tunnel"
)

// field is one setting that a user can give as a flag or type at a prompt.
type field struct {
	flag, usage, prompt string
	required            bool
	get                 func(profile.Profile) string
	set                 func(*profile.Profile, string) error
}

var fields = []field{
	{
		flag: "host", usage: "server host `name` or IP address", prompt: "Server host (name or IP address)", required: true,
		get: func(p profile.Profile) string { return p.Servers[0].Host },
		set: func(p *profile.Profile, text string) error {
			p.Servers[0].Host = text
			return profile.ValidateHost(text)
		},
	},
	{
		flag: "user", usage: "SSH `user` name", prompt: "SSH user", required: true,
		get: func(p profile.Profile) string { return p.Servers[0].User },
		set: func(p *profile.Profile, text string) error {
			p.Servers[0].User = text
			return profile.ValidateUser(text)
		},
	},
	{
		flag: "port", usage: "SSH `port` (default 22)", prompt: "SSH port",
		get: func(p profile.Profile) string { return strconv.Itoa(p.Servers[0].Port) },
		set: func(p *profile.Profile, text string) (err error) {
			p.Servers[0].Port, err = profile.ParsePort(text)
			return err
		},
	},
	{
		flag: "key", usage: "`path` of the private key (default: let ssh choose)", prompt: "Private key path (- to let ssh choose)",
		get: func(p profile.Profile) string {
			if p.Servers[0].Identity == "" {
				return "-"
			}
			return p.Servers[0].Identity
		},
		set: setKey,
	},
	{
		flag: "listen", usage: "local SOCKS `address`, as a port or host:port (default 127.0.0.1:1080)", prompt: "Local SOCKS port",
		get: func(p profile.Profile) string { return p.Listen },
		set: func(p *profile.Profile, text string) (err error) {
			p.Listen, err = profile.ParseListen(text)
			return err
		},
	},
}

func setKey(p *profile.Profile, text string) error {
	if text == "" || text == "-" {
		p.Servers[0].Identity = ""
		return nil
	}
	path, err := profile.ExpandPath(text)
	if err != nil {
		return err
	}
	p.Servers[0].Identity = path
	return checkKey(path)
}

// checkKey makes sure that a private key file exists.
func checkKey(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("private key %s does not exist", path)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("private key %s is not a file", path)
	}
	return nil
}

// warnAbout points out settings that work, but may not be intended.
func (a *app) warnAbout(p profile.Profile) {
	if !profile.IsLoopback(p.Listen) {
		a.warn("%s can be reached from other computers. The proxy asks for no password, so anyone who can connect to it can use your server.", p.Listen)
	}
	key := p.Servers[0].Identity
	if info, err := os.Stat(key); err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		a.warn("other users can access the private key %s, so ssh will not use it. Run: chmod 600 '%s'", key, key)
	}
	if profiles, err := a.store.Load(); err == nil {
		for _, other := range profiles {
			if other.Name != p.Name && profile.Overlaps(p.Listen, other.Listen) {
				a.warn("%s uses the same local address as %s, so only one of them can run at a time", p.Name, other.Name)
			}
		}
	}
	if len(p.Servers) > 1 {
		a.warn("the profile has %d servers, but only the first one is used", len(p.Servers))
	}
}

// fill sets the fields given as flags. With ask, it prompts for the others.
func (a *app) fill(p *profile.Profile, given map[string]string, ask bool) error {
	for _, f := range fields {
		text, ok := given[f.flag]
		switch {
		case ok:
			if err := f.set(p, text); err != nil {
				return err
			}
		case ask:
			if err := a.prompt(p, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// prompt asks for one field until the answer is valid. An empty answer keeps
// the current value.
func (a *app) prompt(p *profile.Profile, f field) error {
	current := f.get(*p)
	for {
		if current == "" {
			fmt.Fprintf(a.stdout, "%s: ", f.prompt)
		} else {
			fmt.Fprintf(a.stdout, "%s [%s]: ", f.prompt, current)
		}
		line, err := a.stdin.ReadString('\n')
		if err != nil {
			fmt.Fprintln(a.stdout)
			if errors.Is(err, io.EOF) {
				return errors.New("the input ended, nothing was saved")
			}
			return err
		}
		text := strings.TrimSpace(line)
		if text == "" {
			text = current
		}
		if err := f.set(p, text); err != nil {
			fmt.Fprintln(a.stderr, "error:", err)
			continue
		}
		return nil
	}
}

// parseFields parses the arguments of add and edit.
func (a *app) parseFields(command string, args []string) (name string, given map[string]string, err error) {
	flags := a.flags(command)
	for _, f := range fields {
		flags.String(f.flag, "", f.usage)
	}
	names, err := parse(flags, args, 1, 1)
	if err != nil {
		return "", nil, err
	}
	given = map[string]string{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = f.Value.String() })
	return names[0], given, nil
}

func (a *app) add(args []string) error {
	name, given, err := a.parseFields("add", args)
	if err != nil {
		return err
	}
	if err := profile.ValidateName(name); err != nil {
		return err
	}
	taken := fmt.Errorf("profile %q already exists; use 'edit' to change it", name)
	if _, err := a.store.Get(name); err == nil {
		return taken
	} else if !errors.Is(err, profile.ErrNotFound) {
		return err
	}

	missing := false
	for _, f := range fields {
		if _, ok := given[f.flag]; f.required && !ok {
			missing = true
			if !a.interactive {
				return usageError{"-" + f.flag + " is required"}
			}
		}
	}
	p := profile.Profile{Name: name, Listen: profile.DefaultListen, Servers: []profile.Server{{Port: profile.DefaultSSHPort}}}
	if err := a.fill(&p, given, missing); err != nil {
		return err
	}
	err = a.store.Update(func(profiles []profile.Profile) ([]profile.Profile, error) {
		if profile.Index(profiles, name) >= 0 {
			return nil, taken
		}
		return append(profiles, p), nil
	})
	if err != nil {
		return err
	}
	a.warnAbout(p)
	fmt.Fprintf(a.stdout, "Saved %s. Start it with: autossh-proxy start %s\n", name, name)
	return nil
}

func (a *app) edit(args []string) error {
	name, given, err := a.parseFields("edit", args)
	if err != nil {
		return err
	}
	p, err := a.store.Get(name)
	if err != nil {
		return err
	}
	if len(given) == 0 && !a.interactive {
		return usageError{"nothing to change; give at least one flag"}
	}
	if err := a.fill(&p, given, len(given) == 0); err != nil {
		return err
	}
	err = a.store.Update(func(profiles []profile.Profile) ([]profile.Profile, error) {
		i := profile.Index(profiles, name)
		if i < 0 {
			return nil, fmt.Errorf("%w: %q", profile.ErrNotFound, name)
		}
		profiles[i] = p
		return profiles, nil
	})
	if err != nil {
		return err
	}
	a.warnAbout(p)
	fmt.Fprintf(a.stdout, "Saved %s.\n", name)
	if status, err := a.runtime.Status(p); err == nil && isRunning(status) {
		fmt.Fprintf(a.stdout, "The running tunnel keeps its old settings until you stop and start it.\n")
	}
	return nil
}

func isRunning(status tunnel.Status) bool {
	return status.State != tunnel.StateStopped && status.State != tunnel.StateFailed
}

func (a *app) list(args []string) error {
	flags := a.flags("list")
	asJSON := flags.Bool("json", false, "print JSON")
	if _, err := parse(flags, args, 0, 0); err != nil {
		return err
	}
	profiles, err := a.store.Load()
	if err != nil {
		return err
	}
	if *asJSON {
		if profiles == nil {
			profiles = []profile.Profile{}
		}
		return a.printJSON(profiles)
	}
	if len(profiles) == 0 {
		fmt.Fprintln(a.stdout, "No profiles. Create one with: autossh-proxy add NAME")
		return nil
	}
	table := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tLISTEN\tSERVER\tKEY")
	for _, p := range profiles {
		for i, server := range p.Servers {
			name, listen := p.Name, p.Listen
			if i > 0 {
				name, listen = "", ""
			}
			key := server.Identity
			if key == "" {
				key = "(chosen by ssh)"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", name, listen, server, key)
		}
	}
	return table.Flush()
}

func (a *app) remove(args []string) error {
	names, err := parse(a.flags("remove"), args, 1, 1)
	if err != nil {
		return err
	}
	name := names[0]
	if _, err := a.store.Get(name); err != nil {
		return err
	}
	stopped, err := a.runtime.Stop(name)
	if err != nil {
		return err
	}
	err = a.store.Update(func(profiles []profile.Profile) ([]profile.Profile, error) {
		i := profile.Index(profiles, name)
		if i < 0 {
			return profiles, nil
		}
		return append(profiles[:i], profiles[i+1:]...), nil
	})
	if err != nil {
		return err
	}
	a.runtime.Forget(name)
	if stopped {
		fmt.Fprintf(a.stdout, "Stopped and removed %s.\n", name)
	} else {
		fmt.Fprintf(a.stdout, "Removed %s.\n", name)
	}
	return nil
}

// importLegacy only ever opens the old file for reading.
func (a *app) importLegacy(args []string) error {
	paths, err := parse(a.flags("import"), args, 0, 1)
	if err != nil {
		return err
	}
	var path string
	if len(paths) == 1 {
		path = paths[0]
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path = filepath.Join(home, ".ssh_settings", "proxies.conf")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var profiles []profile.Profile
	var results []profile.ImportResult
	err = a.store.Update(func(existing []profile.Profile) ([]profile.Profile, error) {
		profiles, results = profile.MergeLegacy(existing, string(content))
		return profiles, nil
	})
	if err != nil {
		return err
	}
	failed := 0
	for _, result := range results {
		switch {
		case result.Err != nil:
			failed++
			fmt.Fprintf(a.stderr, "line %d: skipped: %v\n", result.Line, result.Err)
			continue
		case result.Existed:
			fmt.Fprintf(a.stdout, "%s: already saved\n", result.Name)
			continue
		case result.Name == result.Title:
			fmt.Fprintf(a.stdout, "%s: imported\n", result.Name)
		default:
			fmt.Fprintf(a.stdout, "%s: imported from %q\n", result.Name, result.Title)
		}
		p := profiles[profile.Index(profiles, result.Name)]
		if err := checkKey(p.Servers[0].Identity); err != nil {
			a.warn("%s: %v", result.Name, err)
		}
		a.warnAbout(p)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d lines could not be imported", failed, len(results))
	}
	if len(results) == 0 {
		fmt.Fprintf(a.stdout, "%s has no profiles.\n", path)
	}
	return nil
}
