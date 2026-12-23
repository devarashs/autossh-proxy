#!/bin/bash
# Behaviour tests for start.sh.
#
#   tests/run.sh             run everything
#   tests/run.sh edit        run the tests whose name contains "edit"
#   PROXY_BIN=./other tests/run.sh    test another implementation
#
# Each test drives the menu through stdin and checks what a user can observe:
# messages, saved files, and the arguments given to other programs. Every test
# has its own HOME, and a PATH that holds only stubs and a few basic tools, so
# nothing reaches the real ssh, sudo or package manager.

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROXY_BIN="${PROXY_BIN:-$TESTS_DIR/../start.sh}"
PORT=41080 # Unlikely to be in use on the machine running the tests

# --- Harness ---------------------------------------------------------------

setup() {
    BOX="$(mktemp -d)" || exit 1
    trap teardown EXIT
    export STUB_DIR="$BOX/stub"
    BIN="$BOX/bin"
    BOX_HOME="$BOX/home"
    CONFIG_DIR="$BOX_HOME/.ssh_settings"
    CONFIG="$CONFIG_DIR/proxies.conf"
    PIDS="$CONFIG_DIR/autossh_pids"
    KEY="$BOX_HOME/.ssh/id_rsa"
    HELPERS=()
    mkdir -p "$STUB_DIR/calls" "$BIN" "$BOX_HOME/.ssh"
    echo "not a real key" > "$KEY"
    chmod 600 "$KEY"

    local tool
    for tool in awk bash cat chmod mkdir mktemp mv perl readlink rm sed sleep stat tail touch tr; do
        printf '#!/bin/bash\nexec "%s" "$@"\n' "$(type -P "$tool")" > "$BIN/$tool"
    done
    install_stub autossh
    install_stub listen
    install_stub sudo
    install_stub ssh
    chmod +x "$BIN"/*
}

teardown() {
    local file
    for file in "$STUB_DIR"/calls/autossh.*; do
        [ -e "$file" ] && kill "${file##*.}" 2> /dev/null
    done
    # A tunnel that has only just started may not have recorded its call yet.
    [ -f "$PIDS" ] && sed "s/:.*//" "$PIDS" | while read -r file; do kill "$file" 2> /dev/null; done
    [ -f "$STUB_DIR/other_listener" ] && kill "$(cat "$STUB_DIR/other_listener")" 2> /dev/null
    [ ${#HELPERS[@]} -gt 0 ] && kill "${HELPERS[@]}" 2> /dev/null
    wait 2> /dev/null
    rm -rf "$BOX"
}

install_stub() { # <stub> [name]
    cp "$TESTS_DIR/stubs/$1" "$BIN/${2:-$1}"
    chmod +x "$BIN/${2:-$1}"
}

# Runs the program with one line of input per argument. Sets OUT and STATUS.
run() {
    # Output goes to a file: a tunnel that keeps running would hold a pipe open.
    printf '%s\n' "$@" |
        env HOME="$BOX_HOME" PATH="$BIN" "$(type -P timeout)" 60 "$BASH" "$PROXY_BIN" > "$BOX/output" 2>&1
    STATUS=$?
    OUT="$(cat "$BOX/output")"
}

save_profile() { # <title> [port] [key]
    mkdir -p "$CONFIG_DIR"
    echo "$1:${2:-$PORT}:alice:vps.example.com:2222:${3:-$KEY}" >> "$CONFIG"
}

occupy_port() {
    "$TESTS_DIR/stubs/listen" "127.0.0.1:$1" &
    HELPERS+=("$!")
    eventually can_connect "$1" || fail "the test listener did not start"
}

can_connect() { (exec 3<> "/dev/tcp/127.0.0.1/$1") 2> /dev/null; }
# False on Windows, where Git Bash ignores chmod.
can_change_modes() { [ "$(stat -c %a "$KEY")" = 600 ]; }
is_running() { kill -0 "$1" 2> /dev/null; }
is_stopped() { ! is_running "$1"; }

eventually() { # Retries a command for up to 10 seconds
    local deadline=$((SECONDS + 10))
    until "$@"; do
        [ "$SECONDS" -ge "$deadline" ] && return 1
        sleep 0.1
    done
}

fail() {
    echo "    $1"
    if [ -n "${OUT+set}" ]; then
        echo "    exit status $STATUS, output:"
        printf '%s\n' "$OUT" | sed 's/^/      | /'
    fi
    exit 1
}

assert_output() { [[ "$OUT" == *"$1"* ]] || fail "expected output: $1"; }
refute_output() { [[ "$OUT" != *"$1"* ]] || fail "unexpected output: $1"; }
assert_status() { [ "$STATUS" -eq "$1" ] || fail "expected exit status $1"; }

assert_file() { # <file> <exact content>
    local actual
    actual="$(cat "$1" 2>&1)"
    [ "$actual" = "$2" ] || fail "expected $1 to hold:
$2
    but it holds:
$actual"
}

# Only Linux tells which program owns a port. Git Bash does not.
can_confirm_owner() { [ -r /proc/net/tcp ]; }

assert_running() { # <port>
    if can_confirm_owner; then
        assert_output "SOCKS proxy running on 127.0.0.1:$1 (PID: "
    else
        assert_output "Port $1 is in use, but cannot confirm that it is by this proxy (PID: "
    fi
}

tunnel_count() {
    local files=("$STUB_DIR"/calls/autossh.*)
    [ -e "${files[0]}" ] || files=()
    echo "${#files[@]}"
}
tunnel_started() { [ "$(tunnel_count)" -gt 0 ]; }

# Checks that the values appear as consecutive arguments of the tunnel command.
assert_tunnel_args() {
    eventually tunnel_started || fail "no tunnel was started"
    local args wanted
    args=$'\n'"$(cat "$STUB_DIR"/calls/autossh.*)"$'\n'
    wanted=$'\n'"$(printf '%s\n' "$@")"$'\n'
    [[ "$args" == *"$wanted"* ]] || fail "expected arguments: $*
    but got:$args"
}

assert_call() { # <program> <exact argument line>
    grep -qxF -- "$2" "$STUB_DIR/calls/$1" 2> /dev/null ||
        fail "expected call: $1 $2
    but got: $(cat "$STUB_DIR/calls/$1" 2>&1)"
}

# --- Menu ------------------------------------------------------------------

test_menu_lists_actions_and_exits() {
    run 0
    assert_status 0
    assert_output "1 - Start a autossh proxy"
    assert_output "2 - List opened proxies"
    assert_output "3 - Close a proxy"
    assert_output "4 - Edit a proxy"
    assert_output "5 - Delete a proxy"
    assert_output "6 - Install dependencies"
    assert_output "Exiting..."
}

test_menu_rejects_unknown_choice() {
    run 9 0
    assert_status 0
    assert_output "Invalid choice."
}

# --- Adding ----------------------------------------------------------------

test_add_saves_profile_with_defaults() {
    mkdir -p "$CONFIG_DIR"
    run 1 0 home "" alice vps.example.com "" "" 0
    assert_output "Proxy 'home' added."
    assert_file "$CONFIG" "home:1080:alice:vps.example.com:22:$KEY"
}

test_add_saves_given_values() {
    local key="$BOX_HOME/my key"
    echo key > "$key"
    chmod 600 "$key"
    save_profile first
    run 1 0 work "$PORT" bob 192.0.2.7 2200 "$key" 0
    assert_file "$CONFIG" "first:$PORT:alice:vps.example.com:2222:$KEY
work:$PORT:bob:192.0.2.7:2200:$key"
    assert_tunnel_args -i "$key" bob@192.0.2.7
}

test_add_replaces_invalid_ports_with_defaults() {
    mkdir -p "$CONFIG_DIR"
    run 1 0 home 70000 alice vps.example.com abc "" 0
    assert_output "Invalid port number. Using default: 1080"
    assert_output "Invalid SSH port number. Using default: 22"
    assert_file "$CONFIG" "home:1080:alice:vps.example.com:22:$KEY"
}

test_add_asks_again_for_required_values() {
    mkdir -p "$CONFIG_DIR"
    run 1 0 "" home "$PORT" "" alice "" vps.example.com "" "" 0
    assert_output "Title cannot be empty."
    assert_output "Username cannot be empty."
    assert_output "Host cannot be empty."
    assert_file "$CONFIG" "home:$PORT:alice:vps.example.com:22:$KEY"
}

test_add_exits_when_key_is_missing() {
    mkdir -p "$CONFIG_DIR"
    run 1 0 home "" alice vps.example.com "" /no/such/key 0
    assert_status 1
    assert_output "Error: Private key file not found at '/no/such/key'."
    [ ! -e "$CONFIG" ] || fail "the profile should not be saved"
}

test_add_warns_about_open_key_permissions() {
    chmod 644 "$KEY"
    mkdir -p "$CONFIG_DIR"
    run 1 0 home "$PORT" alice vps.example.com "" "" 0
    assert_output "Warning: Private key file '$KEY' has incorrect permissions."
    assert_output "Proxy 'home' added."
}

test_add_saves_the_first_profile() {
    run 1 0 home "$PORT" alice vps.example.com "" "" 0
    assert_output "Proxy 'home' added."
    assert_file "$CONFIG" "home:$PORT:alice:vps.example.com:22:$KEY"
}

test_add_after_a_line_without_newline() {
    mkdir -p "$CONFIG_DIR"
    printf '%s' "first:$PORT:alice:vps.example.com:2222:$KEY" > "$CONFIG"
    run 1 0 home "$PORT" bob 192.0.2.7 "" "" 0
    assert_file "$CONFIG" "first:$PORT:alice:vps.example.com:2222:$KEY
home:$PORT:bob:192.0.2.7:22:$KEY"
}

test_add_keeps_profiles_private() {
    can_change_modes || return 0
    run 1 0 home "$PORT" alice vps.example.com "" "" 0
    [ "$(stat -c %a "$CONFIG_DIR")" = 700 ] || fail "the directory should have mode 700"
    [ "$(stat -c %a "$CONFIG")" = 600 ] || fail "the profile list should have mode 600"
}

test_add_expands_tilde() {
    # shellcheck disable=SC2088 # The program receives the tilde as typed
    run 1 0 home "$PORT" alice vps.example.com "" "~/.ssh/id_rsa" 0
    assert_file "$CONFIG" "home:$PORT:alice:vps.example.com:22:$KEY"
    assert_tunnel_args -i "$KEY"
}

test_add_reports_a_failed_save() {
    mkdir -p "$CONFIG" # A directory in the way makes the write fail
    run 1 0 home "$PORT" alice vps.example.com "" "" 0
    assert_output "Error: Could not save proxy 'home'"
    refute_output "added."
    [ "$(tunnel_count)" -eq 0 ] || fail "a tunnel was started"
}

# --- Starting --------------------------------------------------------------

test_start_passes_profile_to_tunnel() {
    save_profile home
    run 1 1 0
    assert_output "1 - home"
    assert_output "Selected proxy: home"
    assert_running "$PORT"
    assert_tunnel_args -N
    assert_tunnel_args -D "127.0.0.1:$PORT"
    assert_tunnel_args -p 2222
    assert_tunnel_args -o "ServerAliveInterval 60"
    assert_tunnel_args -o "ServerAliveCountMax 3"
    assert_tunnel_args -o "ExitOnForwardFailure=yes"
    assert_tunnel_args -o "ControlPath=none"
    assert_tunnel_args -o "StrictHostKeyChecking=accept-new"
    assert_tunnel_args -o "UserKnownHostsFile=\"$BOX_HOME/.ssh/known_hosts\""
    assert_tunnel_args -i "$KEY" alice@vps.example.com
}

test_start_turns_off_autossh_monitor_port() {
    save_profile home
    run 1 1 0
    assert_tunnel_args -M 0
}

test_start_uses_the_selected_profile() {
    save_profile first 41081
    save_profile second 41082
    run 1 2 0
    assert_output "Selected proxy: second"
    assert_tunnel_args -D 127.0.0.1:41082
}

test_start_records_process_and_title() {
    save_profile home
    run 1 1 0
    eventually tunnel_started || fail "no tunnel was started"
    local files=("$STUB_DIR"/calls/autossh.*)
    assert_file "$PIDS" "${files[0]##*.}:home"
}

test_start_waits_until_the_tunnel_listens() {
    save_profile home
    run 1 1 0
    assert_running "$PORT"
    can_connect "$PORT" || fail "the tunnel is not listening"
}

test_start_leaves_tunnel_running_after_exit() {
    save_profile home
    run 1 1 0
    can_connect "$PORT" || fail "the tunnel is not listening"
}

test_start_refuses_a_port_in_use() {
    save_profile home
    occupy_port "$PORT"
    run 1 1 0
    assert_output "Error: Port $PORT is already in use."
    assert_output "Failed to start proxy."
    [ "$(tunnel_count)" -eq 0 ] || fail "a tunnel was started"
}

test_start_allows_a_port_that_begins_like_a_used_one() {
    save_profile home 4108
    occupy_port 41080
    run 1 1 0
    assert_running 4108
}

test_start_rejects_unknown_profile_number() {
    save_profile home
    run 1 7 0
    assert_output "Invalid proxy number."
    [ "$(tunnel_count)" -eq 0 ] || fail "a tunnel was started"
}

test_start_exits_when_autossh_is_missing() {
    save_profile home
    rm "$BIN/autossh"
    run 1 1 0
    assert_status 1
    assert_output "Error: autossh is not installed. Please install it first."
}

test_start_reports_a_tunnel_that_fails() {
    save_profile home
    echo exit > "$STUB_DIR/autossh_mode"
    run 1 1 2 0
    assert_output "Permission denied"
    assert_output "Error: autossh stopped before the tunnel was ready."
    assert_output "Failed to start proxy."
    refute_output "SOCKS proxy running"
    assert_output "No running proxies."
}

test_start_refuses_a_changed_server_key() {
    save_profile home
    echo changed-key > "$STUB_DIR/autossh_mode"
    run 1 1 2 0
    assert_output "Error: The key of server 'vps-alias' is not the one recorded in /home/alice/.ssh/known_hosts."
    assert_output "ssh-keygen -f /home/alice/.ssh/known_hosts -R 'vps-alias'"
    assert_output "Failed to start proxy."
    refute_output "SOCKS proxy running"
    assert_output "No running proxies."
}

test_start_never_puts_server_text_in_a_command() {
    save_profile home
    echo hostile-banner > "$STUB_DIR/autossh_mode"
    run 1 1 0
    assert_output "Error: The server's key is not the one that was recorded."
    assert_output "Failed to start proxy."
    refute_output "ssh-keygen"
    refute_output $'\033'
    refute_output $'\007'
}

test_start_quotes_the_path_in_the_command() {
    save_profile home
    echo changed-key > "$STUB_DIR/autossh_mode"
    sed -i "s|/home/alice/.ssh/known_hosts:7|/tmp/a b\$(echo INJECTED):7|" "$BIN/autossh"
    run 1 1 0
    assert_output 'ssh-keygen -f /tmp/a\ b\$\(echo\ INJECTED\) -R'
}

test_start_needs_a_place_to_record_server_keys() {
    save_profile home
    mkdir "$BOX_HOME/.ssh/known_hosts"
    run 1 1 0
    assert_output "so the server's key cannot be checked."
    assert_output "Failed to start proxy."
    [ "$(tunnel_count)" -eq 0 ] || fail "a tunnel was started"
}

test_start_gives_up_on_a_tunnel_that_never_listens() {
    save_profile home
    echo hang > "$STUB_DIR/autossh_mode"
    AUTOSSH_PROXY_START_TIMEOUT=1 run 1 1 2 0
    assert_output "Error: The tunnel was not ready after 1 seconds."
    assert_output "Failed to start proxy."
    refute_output "SOCKS proxy running"
    assert_output "No running proxies."
    local files=("$STUB_DIR"/calls/autossh.*)
    eventually is_stopped "${files[0]##*.}" || fail "the tunnel is still running"
}

# --- Listing and closing ---------------------------------------------------

test_list_without_running_proxies() {
    run 2 0
    assert_output "No running proxies."
}

test_start_without_profiles_says_so() {
    run 1 5 0
    assert_output "No proxies configured."
}

test_list_shows_running_proxies() {
    save_profile home
    run 1 1 2 0
    local pid
    pid="$(sed 's/:.*//' "$PIDS")"
    assert_output "Running Proxies:"
    assert_output "1 - home (PID: $pid)"
}

test_start_does_not_trust_another_listener() {
    save_profile home
    echo taken > "$STUB_DIR/autossh_mode"
    AUTOSSH_PROXY_START_TIMEOUT=3 run 1 1 0
    refute_output "SOCKS proxy running"
    if can_confirm_owner; then
        assert_output "Failed to start proxy."
    else
        assert_output "cannot confirm"
    fi
}

test_start_reads_the_timeout_as_a_decimal_number() {
    save_profile home
    echo exit > "$STUB_DIR/autossh_mode"
    AUTOSSH_PROXY_START_TIMEOUT=08 run 1 1 0
    assert_output "Error: autossh stopped before the tunnel was ready."
    refute_output "value too great"
}

test_list_does_not_trust_another_listener() {
    occupy_port "$PORT"
    echo hang > "$STUB_DIR/autossh_mode"
    mkdir -p "$CONFIG_DIR"
    "$BIN/autossh" -M 0 -N -D "127.0.0.1:$PORT" alice@vps.example.com &
    local pid=$!
    eventually tunnel_started || fail "no tunnel was started"
    echo "$pid:home" > "$PIDS"
    run 2 0
    if can_confirm_owner; then
        assert_output "1 - home (PID: $pid) - not connected, another program uses port $PORT"
    else
        assert_output "1 - home (PID: $pid) - port $PORT is in use, but cannot confirm"
    fi
}

test_list_marks_a_tunnel_that_is_not_connected() {
    echo hang > "$STUB_DIR/autossh_mode"
    mkdir -p "$CONFIG_DIR"
    "$BIN/autossh" -M 0 -N -D "127.0.0.1:$PORT" alice@vps.example.com &
    local pid=$!
    eventually tunnel_started || fail "no tunnel was started"
    echo "$pid:home" > "$PIDS"
    run 2 0
    assert_output "1 - home (PID: $pid) - not connected, autossh is trying again"
}

test_list_explains_a_key_that_changed_later() {
    echo hang > "$STUB_DIR/autossh_mode"
    mkdir -p "$CONFIG_DIR"
    "$BIN/autossh" -M 0 -N -D "127.0.0.1:$PORT" alice@vps.example.com &
    local pid=$!
    eventually tunnel_started || fail "no tunnel was started"
    echo "$pid:home" > "$PIDS"
    printf 'Host key for vps-alias has changed and you have requested strict checking.\r\n' > "$CONFIG_DIR/autossh-$PORT.log"
    run 2 0
    assert_output "Messages of ssh: $CONFIG_DIR/autossh-$PORT.log"
    assert_output "-R 'vps-alias'"
}

test_start_empties_the_log() {
    save_profile home
    echo "an old message" > "$CONFIG_DIR/autossh-$PORT.log"
    echo exit > "$STUB_DIR/autossh_mode"
    run 1 1 0
    refute_output "an old message"
    assert_file "$CONFIG_DIR/autossh-$PORT.log" "stub: Permission denied (publickey)."
}

test_list_drops_stopped_tunnels() {
    save_profile home
    run 1 1 0
    local pid
    pid="$(sed 's/:.*//' "$PIDS")"
    kill "$pid"
    eventually is_stopped "$pid" || fail "the tunnel is still running"
    run 2 0
    assert_output "No running proxies."
}

test_close_stops_the_tunnel() {
    save_profile home
    run 1 1 0
    can_connect "$PORT" || fail "the tunnel is not listening"
    local pid
    pid="$(sed 's/:.*//' "$PIDS")"
    run 3 1 0
    assert_output "Stopping autossh (PID: $pid)..."
    assert_output "autossh stopped."
    is_stopped "$pid" || fail "the tunnel is still running"
    assert_file "$PIDS" ""
}

test_close_waits_until_the_tunnel_has_ended() {
    save_profile home
    echo slow > "$STUB_DIR/autossh_mode"
    run 1 1 0
    local pid
    pid="$(sed 's/:.*//' "$PIDS")"
    run 3 1 0
    is_stopped "$pid" || fail "the tunnel is still running"
    assert_output "autossh stopped."
}

test_close_rejects_invalid_numbers() {
    save_profile home
    run 1 1 3 abc 3 7 0
    assert_output "Invalid choice."
    assert_output "invalid proxy number"
}

test_unrelated_process_is_left_alone() {
    # A saved PID can belong to another program after a restart.
    sleep 60 &
    local other=$!
    HELPERS+=("$other")
    save_profile home
    echo "$other:home" > "$PIDS"
    run 3 1 0
    assert_output "No running proxies."
    echo "$other:home" > "$PIDS"
    run 5 1 0
    assert_output "Proxy 'home' deleted."
    is_running "$other" || fail "the other process was stopped"
}

# --- Editing and deleting --------------------------------------------------

test_edit_shows_current_settings() {
    save_profile home
    run 4 1 "" "" "" "" "" 0
    assert_output "Current settings for proxy 'home':"
    assert_output "  Port: $PORT"
    assert_output "  User: alice"
    assert_output "  Host: vps.example.com"
    assert_output "  SSH Port: 2222"
    assert_output "  Key Path: $KEY"
    assert_output "Proxy 'home' updated."
    assert_file "$CONFIG" "home:$PORT:alice:vps.example.com:2222:$KEY"
}

test_edit_rejects_invalid_numbers() {
    save_profile home
    run 4 abc 4 7 0
    assert_output "Invalid choice."
    assert_output "Invalid proxy number."
}

test_edit_saves_new_values() {
    local key="$BOX_HOME/other & key"
    echo key > "$key"
    save_profile first
    save_profile second
    save_profile third
    run 4 2 41090 bob other.example.com 22 "$key" 0
    assert_output "Proxy 'second' updated."
    assert_file "$CONFIG" "first:$PORT:alice:vps.example.com:2222:$KEY
second:41090:bob:other.example.com:22:$key
third:$PORT:alice:vps.example.com:2222:$KEY"
}

test_edit_expands_tilde() {
    echo key > "$BOX_HOME/other"
    save_profile home
    # shellcheck disable=SC2088
    run 4 1 "" "" "" "" "~/other" 0
    assert_file "$CONFIG" "home:$PORT:alice:vps.example.com:2222:$BOX_HOME/other"
}

test_edit_keeps_profiles_private() {
    can_change_modes || return 0
    save_profile home
    run 4 1 41090 "" "" "" "" 0
    [ "$(stat -c %a "$CONFIG")" = 600 ] || fail "the profile list should have mode 600"
}

test_edit_reports_a_failed_save() {
    save_profile home
    rm "$BIN/mktemp"
    run 4 1 41090 "" "" "" "" 0
    assert_output "Error: Could not save proxy 'home'"
    refute_output "updated."
    assert_file "$CONFIG" "home:$PORT:alice:vps.example.com:2222:$KEY"
}

test_delete_removes_only_that_profile() {
    save_profile first
    save_profile second
    save_profile third
    run 5 2 0
    assert_output "Proxy 'second' deleted."
    assert_file "$CONFIG" "first:$PORT:alice:vps.example.com:2222:$KEY
third:$PORT:alice:vps.example.com:2222:$KEY"
}

test_delete_rejects_invalid_numbers() {
    save_profile home
    run 5 abc 5 7 0
    assert_output "Invalid choice."
    assert_output "Invalid proxy number."
    assert_file "$CONFIG" "home:$PORT:alice:vps.example.com:2222:$KEY"
}

test_delete_stops_a_running_tunnel() {
    save_profile home
    run 1 1 0
    can_connect "$PORT" || fail "the tunnel is not listening"
    local pid
    pid="$(sed 's/:.*//' "$PIDS")"
    run 5 1 0
    assert_output "Stopping proxy 'home' (PID: $pid) before deleting..."
    assert_output "Proxy 'home' stopped."
    assert_output "Proxy 'home' deleted."
    assert_file "$CONFIG" ""
    assert_file "$PIDS" ""
    is_stopped "$pid" || fail "the tunnel is still running"
}

test_delete_compares_titles_as_text() {
    save_profile 10 41081
    save_profile 010 41082
    save_profile 'my\new' 41083
    run 1 1 1 2 1 3 5 2 5 2 0
    assert_output "Stopping proxy '010'"
    assert_output "Stopping proxy 'my\new'"
    refute_output "Stopping proxy '10'"
    can_connect 41081 || fail "the tunnel of another profile was stopped"
    if can_connect 41082 || can_connect 41083; then
        fail "a tunnel of a deleted profile still runs"
    fi
}

# --- Installing dependencies -----------------------------------------------

test_install_without_package_manager_fails() {
    run 6 0
    assert_output "Error: No supported package manager found."
    assert_output "Failed to install dependencies."
}

test_install_with_apt() {
    install_stub package-manager apt-get
    run 6 0
    assert_call sudo apt-get
    assert_call apt-get "update"
    assert_call apt-get "install -y autossh sed coreutils"
    assert_output "Dependencies installed successfully."
    refute_output "Failed to install dependencies."
}

test_install_with_yum() {
    install_stub package-manager yum
    run 6 0
    assert_call sudo yum
    assert_call yum "install -y autossh sed coreutils"
    assert_output "Dependencies installed successfully."
}

test_install_with_pacman() {
    install_stub package-manager pacman
    run 6 0
    assert_call sudo pacman
    assert_call pacman "-S --needed --noconfirm autossh sed coreutils"
    assert_output "Dependencies installed successfully."
}

test_install_reports_failure() {
    local manager
    for manager in apt-get yum pacman; do
        install_stub package-manager "$manager"
        touch "$STUB_DIR/install_fails"
        run 6 0
        assert_output "Failed to install dependencies."
        refute_output "Dependencies installed successfully."
        rm "$BIN/$manager"
    done
}

test_install_continues_when_the_update_fails() {
    install_stub package-manager apt-get
    touch "$STUB_DIR/update_fails"
    run 6 0
    assert_output "Warning: Could not refresh the package lists."
    assert_call apt-get "install -y autossh sed coreutils"
    assert_output "Dependencies installed successfully."
}

test_install_reports_missing_autossh() {
    install_stub package-manager apt-get
    rm "$BIN/autossh"
    run 6 0
    assert_output "Error: autossh is still not available after the installation."
    assert_output "Failed to install dependencies."
    refute_output "Dependencies installed successfully."
}

# --- Runner ----------------------------------------------------------------

passed=0
failed=0
for name in $(compgen -A function test_); do
    [[ "$name" == *"${1:-}"* ]] || continue
    if report="$(setup; "$name" 2>&1)"; then
        echo "ok   ${name#test_}"
        passed=$((passed + 1))
    else
        echo "FAIL ${name#test_}"
        printf '%s\n' "$report"
        failed=$((failed + 1))
    fi
done
echo "$passed passed, $failed failed"
[ "$failed" -eq 0 ] && [ "$passed" -gt 0 ]
