# SSH SOCKS Proxy Manager

A Go version that also restarts tunnels and works in scripts is ready to try: see [docs/go.md](docs/go.md).

## Description

This script is a simple and user-friendly tool to manage SSH SOCKS proxy connections. It simplifies the process of creating and maintaining secure tunnels, allowing you to bypass certain network restrictions or improve your connection quality by routing your traffic through a remote server. It was primarily tested on Ubuntu.

**Key Features:**

- **Easy Setup:** Simplifies the process of establishing an SSH SOCKS proxy.
- **Configuration Management:** Saves proxy configurations for easy reuse.
- **Multiple Proxy Support:** Manage and switch between multiple proxy configurations.
- **Connection Management:** Start, stop, and list running proxy connections.
- **Dependency Installation:** Automatically installs required dependencies.
- **Proxy Editing and Deletion**: Allows users to modify and delete saved proxy configurations.
- **Tested on Ubuntu**: This script has been tested and is known to work well on Ubuntu systems. It _may_ work on other Linux distributions, but this is not guaranteed.

## Goal

The primary goal of this script is to provide a convenient way to:

- **Bypass Network Restrictions:** Access content or services that might be blocked by your local network.
- **Improve Network Quality:** Route your internet traffic through a server with a better connection to a specific destination.
- **Secure Your Connection:** Encrypt your internet traffic, protecting it from eavesdropping between you and your server on untrusted networks (like public Wi-Fi). See [Server keys](#server-keys).

## Use Cases

Here are a few examples of how this script can be used:

- Accessing region-restricted content.
- Bypassing firewalls or network filtering.
- Securing your connection when using public Wi-Fi.
- Improving network latency for specific online services.

## Important Disclaimer

**Use with care and for educational purposes only.**

This script is intended to be used for legitimate purposes, such as:

- **Educational exploration of network protocols.**
- **Accessing resources for which you have proper authorization.**
- **Improving your network security and privacy.**

**It is crucial to understand and respect the terms of service of any network or service you access.** Unauthorized use of this script to bypass restrictions or access resources without permission is strictly prohibited and may be illegal.

The author(s) of this script are not responsible for any misuse or illegal activities performed by users. This tool is provided "as is," without any warranty or guarantee of suitability for any specific purpose. Users are solely responsible for ensuring their use of this script complies with all applicable laws and regulations.

## Usage

1.  **Download the script:** Download the `start.sh` script to your local machine.
2.  **Make it executable:** `chmod +x start.sh`
3.  **Run the script:** `./start.sh`
4.  **Follow the prompts:** The script will guide you through the process of setting up and managing your SSH SOCKS proxy connections.

## Dependencies

The script requires the following dependencies:

- `autossh`: For creating and maintaining the SSH tunnel.
- `sed`: For text manipulation.
- `coreutils`: For checking key file permissions (`stat`).

The script includes a function to automatically install these dependencies if they are not already installed. It supports `apt-get`, `yum` and `pacman`. On RHEL and similar systems, enable the EPEL repository first, because it provides `autossh`.

## Configuration

Proxy configurations are saved in `$HOME/.ssh_settings/proxies.conf`. This file should not be manually edited. Use the script's menu options to manage your proxy configurations.

Starting a proxy waits until the tunnel accepts connections, for at most 20 seconds. On a slow connection, set another limit with `AUTOSSH_PROXY_START_TIMEOUT=25 ./start.sh`. Keep it below 30, the time after which `autossh` retries a failed first connection instead of stopping.

## Server keys

The first time you connect to a server, its key is recorded in `~/.ssh/known_hosts`, the file that plain `ssh` uses. After that, the script refuses to connect if the server presents a different key, because someone may be intercepting the connection.

The first connection is trusted without asking. Make it from a network you trust, or connect once with plain `ssh` and compare the fingerprint with the one from your hosting provider. Earlier versions of this script did not check server keys, so the first start after an update also counts as a first connection.

If you reinstalled the server, remove the old key with the `ssh-keygen` command that the script prints. This needs OpenSSH 7.6 or later.

## Support

This script is provided as-is. While I've done my best to make it user-friendly and robust, I cannot provide extensive support. If you encounter problems, please double-check your configuration and ensure you have all the necessary dependencies installed.

## Development

Run the tests with `tests/run.sh`. They use stand-ins for `autossh`, `ssh`, `sudo` and the package managers, and a temporary home directory, so they do not touch your system. CI also runs `shellcheck start.sh tests/run.sh tests/stubs/*`.
