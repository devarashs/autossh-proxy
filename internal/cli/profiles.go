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
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/devarashs/autossh-proxy/internal/profile"
)

// field is one setting that a user can give as a flag or type at a prompt.
type field struct {
	flag, usage string
	prompt      string // Empty if the program never asks for it
	required    bool
	get         func(p profile.Profile, server int) string
	set         func(p *profile.Profile, server int, text string) error
}

var fields = []field{
	{
		flag: "host", usage: "server host `name` or IP address", prompt: "Server host (name or IP address)", required: true,
		get: func(p profile.Profile, n int) string { return p.Servers[n].Host },
		set: func(p *profile.Profile, n int, text string) error {
			p.Servers[n].Host = text
			return profile.ValidateHost(text)
		},
	},
	{
		flag: "user", usage: "SSH `user` name", prompt: "SSH user", required: true,
		get: func(p profile.Profile, n int) string { return p.Servers[n].User },
		set: func(p *profile.Profile, n int, text string) error {
			p.Servers[n].User = text
			return profile.ValidateUser(text)
		},
	},
	{
		flag: "port", usage: "SSH `port` (default 22)", prompt: "SSH port",
		get: func(p profile.Profile, n int) string { return strconv.Itoa(p.Servers[n].Port) },
		set: func(p *profile.Profile, n int, text string) (err error) {
			p.Servers[n].Port, err = profile.ParsePort(text)
			return err
		},
	},
	{
		flag: "key", usage: "`path` of the private key (default: let ssh choose)", prompt: "Private key path (- to let ssh choose)",
		get: func(p profile.Profile, n int) string {
			if p.Servers[n].Identity == "" {
				return "-"
			}
			return p.Servers[n].Identity
		},
		set: setKey,
	},
	{
		flag: "listen", usage: "local SOCKS `address`, as a port or host:port (default 127.0.0.1:1080)", prompt: "Local SOCKS port",
		get: func(p profile.Profile, _ int) string { return p.Listen },
		set: func(p *profile.Profile, _ int, text string) (err error) {
			p.Listen, err = profile.ParseListen(text)
			return err
		},
	},
	{
		flag: "check", usage: "web `address` that must be reachable through the tunnel (- for none)",
		set: func(p *profile.Profile, _ int, text string) error {
			if text == "-" {
				text = ""
			}
			p.CheckURL = text
			if text == "" {
				return nil
			}
			return profile.ValidateCheckURL(text)
		},
	},
}

// serverFields are the ones that belong to a server, not to the profile.
var serverFields = fields[:4]

func setKey(p *profile.Profile, n int, text string) error {
	if text == "" || text == "-" {
		p.Servers[n].Identity = ""
		return nil
	}
	path, err := profile.ExpandPath(text)
	if err != nil {
		return err
	}
	p.Servers[n].Identity = path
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
	for _, server := range p.Servers {
		key := server.Identity
		if info, err := os.Stat(key); err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			a.warn("other users can access the private key %s, so ssh will not use it. Run: chmod 600 '%s'", key, key)
		}
	}
	if profiles, err := a.store.Load(); err == nil {
		for _, other := range profiles {
			if other.Name != p.Name && profile.Overlaps(p.Listen, other.Listen) {
				a.warn("%s uses the same local address as %s, so only one of them can run at a time", p.Name, other.Name)
			}
		}
	}
}

// fill sets those of the fields that are given as flags, for the server at
// index n. With ask, it prompts for the others.
func (a *app) fill(p *profile.Profile, n int, fields []field, given map[string]string, ask bool) error {
	for _, f := range fields {
		text, ok := given[f.flag]
		switch {
		case ok:
			if err := f.set(p, n, text); err != nil {
				return err
			}
		case ask && f.prompt != "":
			if err := a.prompt(p, n, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// prompt asks for one field until the answer is valid. An empty answer keeps
// the current value.
func (a *app) prompt(p *profile.Profile, n int, f field) error {
	current := f.get(*p, n)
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
		if err := f.set(p, n, text); err != nil {
			fmt.Fprintln(a.stderr, "error:", err)
			continue
		}
		return nil
	}
}

// parseFields parses the arguments of a command that has the fields as flags.
func parseFields(flags *flag.FlagSet, fields []field, args []string) (name string, given map[string]string, err error) {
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
	name, given, err := parseFields(a.flags("add"), fields, args)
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
	if err := a.fill(&p, 0, fields, given, missing); err != nil {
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
	flags := a.flags("edit")
	number := flags.Int("server", 1, "`number` of the server to change, as shown by 'list'")
	name, given, err := parseFields(flags, fields, args)
	if err != nil {
		return err
	}
	p, err := a.store.Get(name)
	if err != nil {
		return err
	}
	delete(given, "server") // It says what to change, and is no change itself
	if err := checkServerNumber(p, *number); err != nil {
		return err
	}
	if len(given) == 0 && !a.interactive {
		return usageError{"nothing to change; give at least one flag"}
	}
	if err := a.fill(&p, *number-1, fields, given, len(given) == 0); err != nil {
		return err
	}
	return a.replace(p)
}

// replace saves a changed profile.
func (a *app) replace(p profile.Profile) error {
	err := a.store.Update(func(profiles []profile.Profile) ([]profile.Profile, error) {
		i := profile.Index(profiles, p.Name)
		if i < 0 {
			return nil, fmt.Errorf("%w: %q", profile.ErrNotFound, p.Name)
		}
		profiles[i] = p
		return profiles, nil
	})
	if err != nil {
		return err
	}
	a.warnAbout(p)
	fmt.Fprintf(a.stdout, "Saved %s.\n", p.Name)
	if status, err := a.runtime.Status(p); err == nil && status.Active() {
		fmt.Fprintf(a.stdout, "The running tunnel keeps its old settings until you stop and start it.\n")
	}
	return nil
}

func checkServerNumber(p profile.Profile, number int) error {
	if number < 1 || number > len(p.Servers) {
		return usageError{fmt.Sprintf("%s has no server number %d; it has %d", p.Name, number, len(p.Servers))}
	}
	return nil
}

// addServer appends a server. Whatever is not given is the same as for the
// first server.
func (a *app) addServer(args []string) error {
	name, given, err := parseFields(a.flags("add-server"), serverFields, args)
	if err != nil {
		return err
	}
	p, err := a.store.Get(name)
	if err != nil {
		return err
	}
	_, hasHost := given["host"]
	if !hasHost && !a.interactive {
		return usageError{"-host is required"}
	}
	server := p.Servers[0]
	server.Host = ""
	p.Servers = append(p.Servers, server)
	if err := a.fill(&p, len(p.Servers)-1, serverFields, given, !hasHost); err != nil {
		return err
	}
	if err := a.replace(p); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "On a network that you trust, record the keys of all servers with: autossh-proxy trust %s\n", name)
	return nil
}

func (a *app) removeServer(args []string) error {
	positional, err := parse(a.flags("remove-server"), args, 2, 2)
	if err != nil {
		return err
	}
	p, err := a.store.Get(positional[0])
	if err != nil {
		return err
	}
	number, err := strconv.Atoi(positional[1])
	if err != nil {
		return usageError{fmt.Sprintf("%q is not a server number", positional[1])}
	}
	if err := checkServerNumber(p, number); err != nil {
		return err
	}
	if len(p.Servers) == 1 {
		return errors.New("this is the only server; use 'remove' to delete the profile")
	}
	p.Servers = slices.Delete(p.Servers, number-1, number)
	return a.replace(p)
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
	fmt.Fprintln(table, "NAME\tLISTEN\t#\tSERVER\tKEY")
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
			fmt.Fprintf(table, "%s\t%s\t%d\t%s\t%s\n", name, listen, i+1, server, key)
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
