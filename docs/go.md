# autossh-proxy in Go

One program that keeps SSH SOCKS proxies running. It starts the `ssh` that is already on your computer and needs nothing else, not even `autossh`.

It is meant to replace `start.sh`. Until then, both can be used side by side: they keep their files in different places.

## Install

You need Go 1.26 or later and OpenSSH 7.6 or later.

```bash
go install github.com/devarashs/autossh-proxy/cmd/autossh-proxy@latest
```

Linux is the supported system. The program also compiles for macOS, but is not tested there. The one known difference is that `ssh` keeps running on macOS if the supervisor is killed with `kill -9`. Windows is not supported.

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
| `list` | Show all profiles |
| `remove NAME` | Stop and delete a profile |
| `import [FILE]` | Copy profiles from `start.sh`, by default from `~/.ssh_settings/proxies.conf`. The file is only read. |
| `start NAME` | Start in the background and wait up to 20 seconds (`-wait`) until the tunnel is up |
| `stop NAME` | Stop, and return when `ssh` has ended |
| `status [NAME]` | Show the state of one tunnel or all of them |
| `logs NAME` | Show the last 50 log lines (`-n`), or where the file is (`-path`) |
| `run NAME` | Run in the foreground, for example under a service manager |

### In scripts

Every value can be given as a flag, and nothing asks for input unless it runs in a terminal:

```bash
autossh-proxy add home -host vps.example.com -user alice -port 22 -key ~/.ssh/id_ed25519 -listen 1080
autossh-proxy status -json home
```

`list` and `status` print JSON with `-json`. The exit codes are 0 for success, 1 for an error, 2 for wrong usage, 3 when a tunnel is not up, and 4 when `run` ended because starting it again would not help.

### States

| State | Meaning |
|---|---|
| `up` | `ssh` is running and its proxy answers. Outside Linux, `(unconfirmed)` says that the port answers, but the system does not tell whether it belongs to `ssh`. |
| `connecting` | `ssh` is running, but the proxy does not answer yet |
| `not answering` | The tunnel was up, but the proxy stopped answering |
| `retrying` | The connection was lost or failed. The next attempt follows after 1 second at first, and at most 1 minute. |
| `failed` | Another attempt would not help: the server refused the key, the server's key changed, the local address cannot be used, or `ssh` rejects its configuration |
| `stopped` | Not running |

Two of these are temporary once the tunnel has been up: a refused login for 10 minutes, with 2 minutes between attempts, because a server that restarts may refuse logins for a while, and a local port that is taken.

`up` does not say that the internet works beyond the server. It can take three minutes until `ssh` notices that a connection has silently died.

## Keys

- **Your key:** `ssh` runs without a terminal, so it cannot ask for a passphrase. Load a key that has one into `ssh-agent`. Without `-key`, `ssh` chooses a key as usual.
- **The server's key** is recorded in your `known_hosts` file the first time you connect. If it is different later, the tunnel stops and explains what to do. Make the first connection from a network you trust, or connect once with plain `ssh` and compare the fingerprint.

Your `~/.ssh/config` applies as well, for example `ProxyJump`. Stricter settings, such as `StrictHostKeyChecking yes`, stay in force. The program always sets its own timeouts and log level, turns off connection sharing, and keeps `ssh` in the foreground. It is read when a tunnel starts, so restart the tunnel after changing it.

With `ProxyJump`, `ssh` starts a second `ssh` for the jump host, which these settings do not reach. Connect to the jump host once with plain `ssh` first, so that its key is known.

## Local address

The proxy listens on `127.0.0.1`, so only your computer can use it. You can choose another address with `-listen 0.0.0.0:1080`, but the proxy has no password: anyone who can connect to it can use your server. The program warns about this.

## Files

Everything is in `~/.autossh-proxy`, or in the directory named by `AUTOSSH_PROXY_HOME`. Only you can read it.

- `profiles.json`: the profiles. Each has a list of servers, of which only the first is used for now.
- `run/`: for each tunnel a log, a lock, a control socket, and the reason of the last failure.

## Design

- **One supervisor process per tunnel.** `start` runs the same program again in the background, as `run`. The supervisor starts `ssh`, watches it and restarts it.
- **Nothing depends on saved process IDs.** `status` and `stop` talk to the supervisor through a unix socket, so they cannot reach an unrelated process. A file lock, which the system releases when a process dies, prevents two supervisors for one profile.
- **`up` is measured.** `ssh` opens the local port only after logging in. The supervisor then sends a SOCKS greeting and waits for the reply, because the system accepts connections even for a program that hangs. On Linux, it also checks in `/proc` that the port belongs to its own `ssh`. `status` repeats this check each time.
- **`ssh` never outlives its supervisor.** It is stopped with its whole process group. On Linux, the kernel also stops it if the supervisor is killed.
- **Failures are recognised by the text `ssh` prints**, because its exit code is 255 for all of them. Text from the server's banner does not count, and an unknown text counts as temporary, so the worst outcome is a needless attempt.
- **Ready for several servers.** Profiles hold a list, and `Supervisor.server` chooses the server for each attempt. The local address belongs to the profile, so it does not change with the server.

Packages: `cli` (commands), `profile` (validation, storage, import), `tunnel` (supervisor, `ssh`, control socket), `osutil` (files, locks, processes). There are no dependencies outside the standard library.

## Tests

```bash
go test -race ./...            # with a fake ssh
go test -tags e2e -v ./e2e     # with a real sshd on this computer
```
