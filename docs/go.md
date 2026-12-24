# autossh-proxy in Go

One program that keeps SSH SOCKS proxies running. It starts the `ssh` that is already on your computer and needs nothing else, not even `autossh`.

It is meant to replace `start.sh`. Until then, both can be used side by side: they keep their files in different places.

## Install

You need Go 1.26 or later and OpenSSH 7.6 or later.

```bash
go install github.com/devarashs/autossh-proxy/cmd/autossh-proxy@latest
```

Linux is the supported system. The program also compiles for macOS, but is not tested there. The one known difference is that `ssh` keeps running on macOS if the supervisor is killed with `kill -9`. Windows is not supported.

## Moving from start.sh

1. Stop the running tunnels in `start.sh` (menu item 3), because both would need the same port.
2. Copy your profiles. This only reads the old file:
   ```bash
   autossh-proxy import
   autossh-proxy list
   ```
   Names with spaces or other special characters change, and the output says how.
3. On a network that you trust, record the server's key: `autossh-proxy trust home`. Keys that `start.sh` or `ssh` have already recorded are used as they are.
4. Start the tunnel: `autossh-proxy start home`.
5. If you want it to start by itself, see [Start with systemd](#start-with-systemd).

A key with a passphrase must be in `ssh-agent`, because the program never asks for it.

**To go back**, run `autossh-proxy stop home` and use `start.sh` again. If you set up the systemd unit, first run `systemctl --user disable --now autossh-proxy@home`. `start.sh` still has its own profiles in `~/.ssh_settings`. Changes made in one program do not appear in the other.

## Use

```bash
autossh-proxy add home       # asks for the server, user, key and local port
autossh-proxy start home     # returns once the proxy works
autossh-proxy status         # shows all tunnels
autossh-proxy stop home
```

Then set your browser to use the SOCKS5 proxy `127.0.0.1:1080`.

| Command | Purpose |
|---|---|
| `add NAME`, `edit NAME` | Save or change a profile |
| `add-server NAME`, `remove-server NAME NUMBER` | Change which servers a profile can use. `edit NAME -server NUMBER` changes one of them. |
| `trust NAME` | Connect to each server once and record its key |
| `list` | Show all profiles |
| `remove NAME` | Stop and delete a profile |
| `import [FILE]` | Copy profiles from `start.sh`, by default from `~/.ssh_settings/proxies.conf`. The file is only read. |
| `start NAME` | Start in the background and wait up to 20 seconds (`-wait`) until the tunnel is up |
| `stop NAME` | Stop, and return when `ssh` has ended |
| `status [NAME]` | Show the state of one tunnel or all of them |
| `logs NAME` | Show the last 50 log lines (`-n`), or where the file is (`-path`) |
| `run NAME` | Run in the foreground, for example under a service manager |
| `systemd-unit` | Print a systemd user unit |

### In scripts

Every value can be given as a flag, and nothing asks for input unless it runs in a terminal:

```bash
autossh-proxy add home -host vps.example.com -user alice -port 22 -key ~/.ssh/id_ed25519 -listen 1080
autossh-proxy status -json home
```

`list` and `status` print JSON with `-json`. The exit codes are 0 for success, 1 for an error, 2 for wrong usage, 3 when a tunnel is not up, and 4 when `run` ended because starting it again would not help or the tunnel is already running.

### States

| State | Meaning |
|---|---|
| `up` | `ssh` is running and its proxy answers. Outside Linux, `(unconfirmed)` says that the port answers, but the system does not tell whether it belongs to `ssh`. |
| `connecting` | `ssh` is running, but the proxy does not answer yet |
| `not answering` | The tunnel was up, but the proxy stopped answering |
| `unhealthy` | The tunnel is up, but the check page cannot be reached through it, and no better server is available |
| `retrying` | The connection was lost or failed. The next attempt follows after 1 second at first, and at most 1 minute. |
| `failed` | Another attempt would not help: the server refused the key, the server's key changed, the local address cannot be used, or `ssh` rejects its configuration |
| `stopped` | Not running |

Two of these are temporary once the tunnel has been up: a refused login for 10 minutes, with 2 minutes between attempts, because a server that restarts may refuse logins for a while, and a local port that is taken.

`up` does not say that the internet works beyond the server, unless you set a check page (see below). When a connection dies silently, it takes up to 40 seconds until this is noticed if the profile has several servers, and 4 minutes if it has one.

## Several servers

```bash
autossh-proxy add home -host one.example.com -user alice
autossh-proxy add-server home -host two.example.com
autossh-proxy trust home
```

When a server fails, the next one takes over. The local address stays the same, so your programs need no change. Connections that are open at that moment are cut, and new ones fail for a few seconds.

Run `trust` on a network that you trust. It connects to every server once and records its key. In a terminal, `ssh` shows each new fingerprint and asks whether to accept it. Compare it with the one from your hosting provider. Without a terminal, new keys are recorded without being confirmed, and their fingerprints are printed for you to compare.

**When a server counts as failed:**

- `ssh` ends, or cannot connect.
- The tunnel is not up 30 seconds after starting `ssh`.
- The server gives no sign of life for 30 seconds. `ssh` asks for one through the encrypted connection, so this tests the whole path to the server and contacts nobody else.
- The local proxy stops answering.
- Your check page cannot be reached three times in a row, but can be reached through another server.

**Which server is next:** the first in the list that is not known to be failing. A server that fails is left alone for 1 second, and longer after each further failure, up to 1 minute. This keeps the tunnel from jumping back and forth. A server with a changed key or a refused login is not used again until you restart the tunnel.

**After a changed key, new keys are refused.** Someone may be intercepting connections at that moment, so only servers whose key is already recorded take over. This is why `trust` is worth running when you set up a profile.

**There is no automatic return to the first server.** Every change cuts open connections, so a tunnel stays where it works. To go back, stop and start it.

### Check page

A server can be connected and still have no internet access. To notice this, name a web page that must be reachable through the tunnel:

```bash
autossh-proxy edit home -check https://example.com/
```

The page is fetched through the tunnel every 10 seconds, so its owner sees requests from your server. That is why there is no default. Choose a page of your own, or one whose owner does not mind. `-check -` turns it off.

When the check fails, the program tests the other servers next to the running tunnel. It changes to another server only if the page can be reached through that one. If not, the page itself is probably down: the tunnel stays up as `unhealthy`, no connection is cut, and the next test follows after 5 minutes. During a test, `ssh` also opens the forwards that your `~/.ssh/config` has for that server, for a few seconds.

## Start with systemd

```bash
mkdir -p ~/.config/systemd/user
autossh-proxy systemd-unit > ~/.config/systemd/user/autossh-proxy@.service
systemctl --user daemon-reload
systemctl --user enable --now autossh-proxy@home
```

The tunnel starts when you log in. To start it at boot, run `loginctl enable-linger`. systemd restarts it after a crash, but not after a failure that needs your attention. `autossh-proxy status`, `stop` and `logs` work as usual. If a tunnel was already started by hand, the unit fails and leaves it alone. To hand it over, run `autossh-proxy stop home` and then `systemctl --user start autossh-proxy@home`.

A service may not see your `ssh-agent`. Use a key without a passphrase, or set `SSH_AUTH_SOCK` in the unit.

## Keys

- **Your key:** `ssh` runs without a terminal, so it cannot ask for a passphrase. Load a key that has one into `ssh-agent`. Without `-key`, `ssh` chooses a key as usual.
- **The server's key** is recorded in your `known_hosts` file the first time you connect. If it is different later, the tunnel stops and explains what to do. Make the first connection from a network you trust, or connect once with plain `ssh` and compare the fingerprint.

Your `~/.ssh/config` applies as well, for example `ProxyJump`. Stricter settings, such as `StrictHostKeyChecking yes`, stay in force. The program always sets its own timeouts and log level, turns off connection sharing, and keeps `ssh` in the foreground. It is read when a tunnel starts, so restart the tunnel after changing it.

With `ProxyJump`, `ssh` starts a second `ssh` for the jump host, which these settings do not reach. Connect to the jump host once with plain `ssh` first, so that its key is known.

## Local address

The proxy listens on `127.0.0.1`, so only your computer can use it. You can choose another address with `-listen 0.0.0.0:1080`, but the proxy has no password: anyone who can connect to it can use your server. The program warns about this.

## Files

Everything is in `~/.autossh-proxy`, or in the directory named by `AUTOSSH_PROXY_HOME`. Only you can read it.

- `profiles.json`: the profiles. Each has a list of servers and, if set, a check page.
- `run/`: for each tunnel a log, a lock, a control socket, and the reason of the last failure.

## Design

- **One supervisor process per tunnel.** `start` runs the same program again in the background, as `run`. The supervisor starts `ssh`, watches it and restarts it.
- **Nothing depends on saved process IDs.** `status` and `stop` talk to the supervisor through a unix socket, so they cannot reach an unrelated process. A file lock, which the system releases when a process dies, prevents two supervisors for one profile.
- **`up` is measured.** `ssh` opens the local port only after logging in. The supervisor then sends a SOCKS greeting and waits for the reply, because the system accepts connections even for a program that hangs. On Linux, it also checks in `/proc` that the port belongs to its own `ssh`. `status` repeats this check each time.
- **`ssh` never outlives its supervisor.** It is stopped with its whole process group. On Linux, the kernel also stops it if the supervisor is killed.
- **Failures are recognised by the text `ssh` prints**, because its exit code is 255 for all of them. Text from the server's banner does not count, and an unknown text counts as temporary, so the worst outcome is a needless attempt.
- **Failover is part of the supervisor.** It keeps the delay and the last problem of each server, and chooses one for each attempt. The local address belongs to the profile, and only one `ssh` runs at a time. Standby servers are not contacted while the current one is healthy, so a problem with one shows only when it is needed. A key that was refused on one server makes all others need a recorded key.

Packages: `cli` (commands), `profile` (validation, storage, import), `tunnel` (supervisor, `ssh`, control socket), `osutil` (files, locks, processes). There are no dependencies outside the standard library.

## Tests

```bash
go test -race ./...            # with a fake ssh
go test -tags e2e -v ./e2e     # with real sshd servers on this computer
```
