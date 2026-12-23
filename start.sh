#!/bin/bash

# Configuration file (hidden in user's home directory)
CONFIG_DIR="$HOME/.ssh_settings"
SOCKS_DEFAULT_PORT=1080
SSH_DEFAULT_PORT=22 # Define default SSH port
KEY_DEFAULT_PATH="$HOME/.ssh/id_rsa"
SOCKS_BIND_ADDRESS="127.0.0.1" # Define bind address
CONFIG_FILE="$CONFIG_DIR/proxies.conf" # Store proxy list here
AUTOSSH_PIDS_FILE="$CONFIG_DIR/autossh_pids" # Store running autossh PIDs
KNOWN_HOSTS_FILE="$HOME/.ssh/known_hosts" # Server keys are recorded here, as by plain ssh
START_TIMEOUT="${AUTOSSH_PROXY_START_TIMEOUT:-20}" # Seconds to wait for a tunnel; keep it below autossh's 30 second gate time
[[ "$START_TIMEOUT" =~ ^[0-9]+$ ]] || START_TIMEOUT=20
START_TIMEOUT=$((10#$START_TIMEOUT)) # A leading zero does not mean octal

# Create the directory for profiles and process IDs, private to the user
ensure_config_dir() {
    mkdir -p "$CONFIG_DIR" && chmod 700 "$CONFIG_DIR"
}

# Append a line to the profile list, creating it private to the user
append_profile() {
    ensure_config_dir && touch "$CONFIG_FILE" && chmod 600 "$CONFIG_FILE" || return 1
    # A file edited by hand may lack the final newline
    if [ -n "$(tail -c 1 "$CONFIG_FILE")" ]; then
        echo >> "$CONFIG_FILE" || return 1
    fi
    printf '%s\n' "$1" >> "$CONFIG_FILE"
}

# Replace line number $1 of the profile list with $2
replace_profile() {
    local new_file
    new_file=$(mktemp "$CONFIG_DIR/proxies.XXXXXX") || return 1
    if NEW_LINE="$2" awk -v number="$1" 'NR == number { print ENVIRON["NEW_LINE"]; next } { print }' \
            "$CONFIG_FILE" > "$new_file" && mv "$new_file" "$CONFIG_FILE"; then
        return 0
    fi
    rm -f "$new_file"
    return 1
}

# Print a path with a leading ~ replaced by the home directory
expand_tilde() {
    case "$1" in
        \~ | \~/*) printf '%s\n' "$HOME${1#\~}" ;;
        *) printf '%s\n' "$1" ;;
    esac
}

# Function to get user input for SSH settings
get_user_input() {
    read -r -p "Enter the port number for SOCKS proxy (default: $SOCKS_DEFAULT_PORT): " port
    port="${port:-$SOCKS_DEFAULT_PORT}"
    # Validate port number
    if [[ ! "$port" =~ ^[0-9]+$ ]] || (( port < 1 || port > 65535 )); then
        echo "Invalid port number. Using default: $SOCKS_DEFAULT_PORT"
        port="$SOCKS_DEFAULT_PORT"
    fi

    read -r -p "Enter the SSH username: " user
    while [[ -z "$user" ]]; do
        echo "Username cannot be empty."
        read -r -p "Enter the SSH username: " user
    done

    read -r -p "Enter the SSH host (IP or domain): " host
    while [[ -z "$host" ]]; do
        echo "Host cannot be empty."
        read -r -p "Enter the SSH host: " host
    done

    read -r -p "Enter the SSH port (default: $SSH_DEFAULT_PORT): " ssh_port
    ssh_port="${ssh_port:-$SSH_DEFAULT_PORT}"
    # Validate SSH port number
    if [[ ! "$ssh_port" =~ ^[0-9]+$ ]] || (( ssh_port < 1 || ssh_port > 65535 )); then
        echo "Invalid SSH port number. Using default: $SSH_DEFAULT_PORT"
        ssh_port="$SSH_DEFAULT_PORT"
    fi


    read -r -p "Enter the path to your private key (default: $KEY_DEFAULT_PATH): " key_path
    key_path="${key_path:-$KEY_DEFAULT_PATH}"
    key_path=$(expand_tilde "$key_path")

    # Ensure the private key file exists and has correct permissions
    if [ ! -f "$key_path" ]; then
        echo "Error: Private key file not found at '$key_path'."
        exit 1
    elif [[ ! -O "$key_path" ]]; then # Check if owned by the user.
        echo "Warning: Private key file '$key_path' is not owned by you. This might be a security risk."
    elif [[ $(stat -c "%a" "$key_path") != "600" && $(stat -c "%a" "$key_path") != "400" ]]; then
        echo "Warning: Private key file '$key_path' has incorrect permissions.  It should be 600 or 400."
    fi
}

# Install dependencies if not already installed
install_dependencies() {
    echo "Installing necessary dependencies..."
    local packages=("autossh" "sed" "coreutils")
    local installed=true

    # Check if the package manager is available
    if command -v apt-get &> /dev/null; then
        # An unreachable third-party repository should not stop the installation
        sudo apt-get update || echo "Warning: Could not refresh the package lists."
        sudo apt-get install -y "${packages[@]}" || installed=false
    elif command -v yum &> /dev/null; then
        if ! sudo yum install -y "${packages[@]}"; then
            installed=false
            echo "On RHEL and similar systems, autossh is in the EPEL repository. Enable it and try again."
        fi
    elif command -v pacman &> /dev/null; then
        # No -y: refreshing the lists without a full upgrade can break an Arch system
        if ! sudo pacman -S --needed --noconfirm "${packages[@]}"; then
            installed=false
            echo "If packages were not found, update your system with 'sudo pacman -Syu' and try again."
        fi
    else
        echo "Error: No supported package manager found. Please install the dependencies manually."
        return 1
    fi

    if [ "$installed" = false ]; then
        echo "Error: The package manager reported a failure."
        return 1
    fi
    if ! command -v autossh &> /dev/null; then
        echo "Error: autossh is still not available after the installation."
        return 1
    fi
}

# Function to add a proxy to the list
add_proxy() {
    read -r -p "Enter a title for this proxy: " title
    while [[ -z "$title" ]]; do
        echo "Title cannot be empty."
        read -r -p "Enter a title for this proxy: " title
    done

    get_user_input # Get the proxy details

    if ! append_profile "$title:$port:$user:$host:$ssh_port:$key_path"; then
        echo "Error: Could not save proxy '$title' to '$CONFIG_FILE'."
        return 1
    fi
    echo "Proxy '$title' added."
}

# Function to list available proxies
list_proxies() {
    if [ ! -f "$CONFIG_FILE" ] || [ ! -s "$CONFIG_FILE" ]; then
        echo "No proxies configured."
        return
    fi
    echo "Available Proxies:"
    awk -F':' '{print NR " - " $1}' "$CONFIG_FILE" # Numbered list
}

# Function to get a proxy from the list
get_proxy() {
    list_proxies
    read -r -p "Enter the number of the proxy to select (0 to add new): " choice
    if [[ "$choice" -eq 0 ]]; then
        add_proxy
        return # Pass on whether the new proxy was saved.
    fi

    if ! [[ "$choice" =~ ^[0-9]+$ ]]; then
        echo "Invalid choice."
        return 1 # Return 1 for an error.
    fi

    local proxy_data
    proxy_data=$(awk -v choice="$choice" 'NR==choice {print}' "$CONFIG_FILE")
    if [[ -z "$proxy_data" ]]; then
        echo "Invalid proxy number."
        return 1
    fi
    IFS=':' read -r title port user host ssh_port key_path <<<"$proxy_data" # Read ssh port
    echo "Selected proxy: $title"
    return 0 # Return 0 for success
}

# Succeeds if something accepts connections on port $1 of the bind address
port_is_open() {
    (exec 3<> "/dev/tcp/$SOCKS_BIND_ADDRESS/$1") 2> /dev/null
}

# Print the port of the tunnel with PID $1. Fails if that process is not one of
# our tunnels: a saved PID may since have been given to another program.
tunnel_port() {
    local arguments
    [[ "$1" =~ ^[0-9]+$ ]] || return 1
    arguments=$(tr '\0' ' ' 2> /dev/null < "/proc/$1/cmdline")
    [[ "$arguments" =~ autossh\ .*-D\ "$SOCKS_BIND_ADDRESS":([0-9]+)\  ]] || return 1
    echo "${BASH_REMATCH[1]}"
}

# Check whether port $2 belongs to the tunnel with PID $1, which means to autossh
# or its ssh. Returns 0 for yes, 1 for no, and 2 if the system does not tell.
tunnel_owns_port() {
    local address inode process file
    printf -v address '0100007F:%04X' "$2" # 127.0.0.1 as in /proc/net/tcp
    inode=$(ADDRESS="$address" awk '$2 == ENVIRON["ADDRESS"] && $4 == "0A" { print $10 }' /proc/net/tcp 2> /dev/null)
    [ -n "$inode" ] && [ -r "/proc/$1/task/$1/children" ] || return 2
    for process in "$1" $(cat "/proc/$1/task/$1/children" 2> /dev/null); do
        for file in "/proc/$process/fd/"*; do
            [ "$(readlink "$file")" = "socket:[$inode]" ] && return 0
        done
    done
    return 1
}

# Remove tunnels that are no longer running from the PID file
forget_stopped_tunnels() {
    [ -f "$AUTOSSH_PIDS_FILE" ] || return 0
    local pid title running=""
    while IFS=':' read -r pid title; do
        if tunnel_port "$pid" > /dev/null; then
            running+="$pid:$title"$'\n'
        fi
    done < "$AUTOSSH_PIDS_FILE"
    printf '%s' "$running" > "$AUTOSSH_PIDS_FILE"
}

# Wait until the tunnel with PID $1 accepts connections. ssh opens the port only
# after it has logged in, so this also shows that the server accepted the key.
# Returns 2 if the port is open, but may belong to another program.
wait_for_tunnel() {
    local deadline=$((SECONDS + START_TIMEOUT))
    while kill -0 "$1" 2> /dev/null; do
        if port_is_open "$port"; then
            tunnel_owns_port "$1" "$port"
            case $? in
                0) return 0 ;;
                2)
                    # A tunnel that lost the port to another program ends soon
                    sleep 1
                    kill -0 "$1" 2> /dev/null && return 2
                    ;;
            esac
        fi
        if (( SECONDS >= deadline )); then
            echo "Error: The tunnel was not ready after $START_TIMEOUT seconds."
            kill "$1" 2> /dev/null
            return 1
        fi
        sleep 0.2
    done
    echo "Error: autossh stopped before the tunnel was ready."
    return 1
}

# Stop the tunnel with PID $1 and wait up to 5 seconds for it to end
stop_tunnel() {
    local deadline=$((SECONDS + 5))
    tunnel_port "$1" > /dev/null || return 0 # Already stopped
    kill "$1" 2> /dev/null
    while tunnel_port "$1" > /dev/null; do
        (( SECONDS >= deadline )) && return 1
        sleep 0.2
    done
}

# Make sure server keys can be recorded. Without this, ssh would connect anyway
# and could not notice a changed key next time.
ensure_known_hosts() {
    (umask 077 && mkdir -p "${KNOWN_HOSTS_FILE%/*}" && touch "$KNOWN_HOSTS_FILE") 2> /dev/null &&
        [ -f "$KNOWN_HOSTS_FILE" ] && [ -w "$KNOWN_HOSTS_FILE" ]
}

# Print the path of the file with the messages of ssh for the tunnel on port $1
tunnel_log() {
    echo "$CONFIG_DIR/autossh-$1.log"
}

# Print the messages of ssh in the file $1 without control characters. They can
# include text from the server, which must not steer the terminal.
show_messages() {
    tr -d '\000-\010\013-\037\177' < "$1"
}

# Explain a refused server key, if the log $1 has one. The server's name comes
# from ssh, because the user's ssh configuration can give it another one. A
# server can print such a line as well, so the command is shown only for a name
# that is safe to copy into a shell.
explain_changed_key() {
    local server file LC_ALL=C
    local safe_name='^[][A-Za-z0-9._:%-]+$'
    server=$(sed -n 's/^Host key for \(.*\) has changed and you have requested strict checking.*/\1/p' "$1" 2> /dev/null | tail -n 1)
    file=$(sed -n 's/^Offending .* key in \(.*\):[0-9]*[^0-9]*$/\1/p' "$1" 2> /dev/null | tail -n 1)
    [ -n "$server" ] || return 0
    if ! [[ "$server" =~ $safe_name ]]; then
        echo "Error: The server's key is not the one that was recorded. The connection was refused."
        echo "Someone may be intercepting the connection, or the server was reinstalled."
        return 0
    fi
    file=$(printf '%q' "${file:-$KNOWN_HOSTS_FILE}")
    echo "Error: The key of server '$server' is not the one recorded in $file. The connection was refused."
    echo "Someone may be intercepting the connection, or the server was reinstalled."
    echo "If you are sure that the server's key was changed, remove the old key and start the proxy again:"
    echo "  ssh-keygen -f $file -R '$server'"
}

# Function to start the autossh tunnel
start_autossh() {
    if ! command -v autossh &> /dev/null; then
        echo "Error: autossh is not installed. Please install it first."
        exit 1
    fi

    # Check if the port is in use
    if port_is_open "$port"; then
        echo "Error: Port $port is already in use.  Please choose a different port."
        return 1 # Return 1 to indicate failure
    fi

    if ! ensure_known_hosts; then
        echo "Error: Cannot write to '$KNOWN_HOSTS_FILE', so the server's key cannot be checked."
        return 1
    fi

    # Keeps the messages of ssh since the last start
    local log
    log=$(tunnel_log "$port")
    ensure_config_dir && (umask 077 && : > "$log") || return 1

    echo "Starting autossh with SOCKS proxy on $SOCKS_BIND_ADDRESS:$port..."
    autossh -M 0 -N -D "$SOCKS_BIND_ADDRESS:$port" \
            -p "$ssh_port" \
            -o "ServerAliveInterval 60" \
            -o "ServerAliveCountMax 3" \
            -o "ExitOnForwardFailure=yes" \
            -o "ControlPath=none" \
            -o "StrictHostKeyChecking=accept-new" \
            -o "UserKnownHostsFile=\"$KNOWN_HOSTS_FILE\"" \
            -i "$key_path" "$user@$host" 2> "$log" &
    AUTOSSH_PID=$! # Capture the process ID of autossh
    local result=0
    wait_for_tunnel "$AUTOSSH_PID" || result=$?
    show_messages "$log"
    case $result in
        0) echo "SOCKS proxy running on $SOCKS_BIND_ADDRESS:$port (PID: $AUTOSSH_PID)" ;;
        2) echo "Port $port is in use, but cannot confirm that it is by this proxy (PID: $AUTOSSH_PID)." ;;
        *)
            explain_changed_key "$log"
            unset AUTOSSH_PID
            return 1
            ;;
    esac
    # Store the PID and title
    forget_stopped_tunnels
    echo "$AUTOSSH_PID:$title" >> "$AUTOSSH_PIDS_FILE" # Append PID and title
    return 0
}

# Function to stop the autossh tunnel
stop_autossh() {
    if [ -n "$AUTOSSH_PID" ]; then # Check if variable is set
        local pid="${AUTOSSH_PID%%:*}" # Extract only the PID
        echo "Stopping autossh (PID: $pid)..."
        if stop_tunnel "$pid"; then
            echo "autossh stopped."
        else
            echo "autossh may not have stopped correctly. PID: $pid"
        fi
        forget_stopped_tunnels

        unset AUTOSSH_PID # Unset the variable
    else
        echo "No autossh process to stop."
    fi
}

# Function to list running proxies
list_running_proxies() {
    forget_stopped_tunnels
    if [ ! -f "$AUTOSSH_PIDS_FILE" ] || [ ! -s "$AUTOSSH_PIDS_FILE" ]; then
        echo "No running proxies."
        return
    fi
    echo "Running Proxies:"
    local pid title tunnel_port state number=0
    while IFS=':' read -r pid title; do
        number=$((number + 1))
        state=" - not connected, autossh is trying again"
        if tunnel_port=$(tunnel_port "$pid") && port_is_open "$tunnel_port"; then
            tunnel_owns_port "$pid" "$tunnel_port"
            case $? in
                0) state="" ;;
                1) state=" - not connected, another program uses port $tunnel_port" ;;
                2) state=" - port $tunnel_port is in use, but cannot confirm that it is by this proxy" ;;
            esac
        fi
        echo "$number - $title (PID: $pid)$state"
        if [[ "$state" == *"not connected"* ]]; then
            echo "    Messages of ssh: $(tunnel_log "$tunnel_port")"
            explain_changed_key "$(tunnel_log "$tunnel_port")"
        fi
    done < "$AUTOSSH_PIDS_FILE"
    echo ""
}

# Function to edit a proxy
edit_proxy() {
    list_proxies
    read -r -p "Enter the number of the proxy to edit: " choice
    if ! [[ "$choice" =~ ^[0-9]+$ ]]; then
        echo "Invalid choice."
        return
    fi

    local proxy_data
    proxy_data=$(awk -v choice="$choice" 'NR==choice {print}' "$CONFIG_FILE")
    if [[ -z "$proxy_data" ]]; then
        echo "Invalid proxy number."
        return
    fi

    IFS=':' read -r title port user host ssh_port key_path <<<"$proxy_data" # Read ssh port

    echo "Current settings for proxy '$title':"
    echo "  Port: $port"
    echo "  User: $user"
    echo "  Host: $host"
    echo "  SSH Port: $ssh_port"
    echo "  Key Path: $key_path"

    # Get new values, defaulting to the old ones
    read -r -p "Enter new port number (default: $port): " new_port
    port="${new_port:-$port}"
     if [[ ! "$port" =~ ^[0-9]+$ ]] || (( port < 1 || port > 65535 )); then
        echo "Invalid port number. Using default: $SOCKS_DEFAULT_PORT"
        port="$SOCKS_DEFAULT_PORT"
    fi


    read -r -p "Enter new username (default: $user): " new_user
    user="${new_user:-$user}"
    while [[ -z "$user" ]]; do
        echo "Username cannot be empty."
        read -r -p "Enter new username: " user
    done

    read -r -p "Enter new host (default: $host): " new_host
    host="${new_host:-$host}"
     while [[ -z "$host" ]]; do
        echo "Host cannot be empty."
        read -r -p "Enter new host: " host
    done

    read -r -p "Enter new SSH port (default: $ssh_port): " new_ssh_port
    ssh_port="${new_ssh_port:-$ssh_port}"
    if [[ ! "$ssh_port" =~ ^[0-9]+$ ]] || (( ssh_port < 1 || ssh_port > 65535 )); then
        echo "Invalid SSH port number. Using default: $SSH_DEFAULT_PORT"
        ssh_port="$SSH_DEFAULT_PORT"
    fi

    read -r -p "Enter new key path (default: $key_path): " new_key_path
    key_path="${new_key_path:-$key_path}"
    key_path=$(expand_tilde "$key_path")
     if [ ! -f "$key_path" ]; then
        echo "Error: Private key file not found at '$key_path'."
        exit 1
    elif [[ ! -O "$key_path" ]]; then # Check if owned by the user.
        echo "Warning: Private key file '$key_path' is not owned by you. This might be a security risk."
    elif [[ $(stat -c "%a" "$key_path") != "600" && $(stat -c "%a" "$key_path") != "400" ]]; then
        echo "Warning: Private key file '$key_path' has incorrect permissions.  It should be 600 or 400."
    fi

    # Update the line in the config file
    if ! replace_profile "$choice" "$title:$port:$user:$host:$ssh_port:$key_path"; then
        echo "Error: Could not save proxy '$title' to '$CONFIG_FILE'."
        return 1
    fi
    echo "Proxy '$title' updated."
}

# Function to delete a proxy
delete_proxy() {
    list_proxies
    read -r -p "Enter the number of the proxy to delete: " choice
    if ! [[ "$choice" =~ ^[0-9]+$ ]]; then
        echo "Invalid choice."
        return
    fi

    local proxy_data
    proxy_data=$(awk -v choice="$choice" 'NR==choice {print}' "$CONFIG_FILE")
     if [[ -z "$proxy_data" ]]; then
        echo "Invalid proxy number."
        return
    fi
    IFS=':' read -r title port user host ssh_port key_path <<<"$proxy_data" #get title and ssh port

    # Stop the proxy if it's running
    forget_stopped_tunnels
    local running_pid
    while read -r running_pid; do
        echo "Stopping proxy '$title' (PID: $running_pid) before deleting..."
        if stop_tunnel "$running_pid"; then
            echo "Proxy '$title' stopped."
        else
            echo "Proxy '$title' may not have stopped. It stays in the list of running proxies."
        fi
    done < <(TITLE="$title" awk -F':' '$2 "" == ENVIRON["TITLE"] "" {print $1}' "$AUTOSSH_PIDS_FILE" 2> /dev/null)
    forget_stopped_tunnels
    # Delete the line from the config file
    sed -i "$choice d" "$CONFIG_FILE"
    echo "Proxy '$title' deleted."
}



# Trap Ctrl+C for graceful shutdown
trap stop_autossh SIGINT SIGTERM

# Main script logic
while true; do
    echo "SSH SOCKS Proxy Manager"
    echo "1 - Start a autossh proxy"
    echo "2 - List opened proxies"
    echo "3 - Close a proxy"
    echo "4 - Edit a proxy" # Added edit
    echo "5 - Delete a proxy" # added delete
    echo "6 - Install dependencies"
    echo "0 - Exit"
    read -r -p "Enter your choice: " choice

    case "$choice" in
        1)
            if get_proxy; then #returns 0 on success
              if start_autossh; then
                 : # No further action needed on success
              else
                echo "Failed to start proxy."
              fi
            fi
            ;;
        2)
            list_running_proxies
            ;;
        3)
            list_running_proxies
            read -r -p "Enter the number of the proxy to close: " proxy_to_close
            if ! [[ "$proxy_to_close" =~ ^[0-9]+$ ]]; then
                echo "Invalid choice."
            else
                pid_to_close=$(awk -v choice="$proxy_to_close" 'NR==choice {print $1}' "$AUTOSSH_PIDS_FILE")
                if [ -n "$pid_to_close" ]; then
                    AUTOSSH_PID=$pid_to_close #set the global variable
                    stop_autossh
                else
                    echo "invalid proxy number"
                fi
            fi
            ;;
        4)
            edit_proxy
            ;;
        5)
            delete_proxy
            ;;
        6)
            if install_dependencies; then
                echo "Dependencies installed successfully."
            else
                echo "Failed to install dependencies."
            fi
            ;;
        0)
            echo "Exiting..."
            break
            ;;
        *)
            echo "Invalid choice."
            ;;
    esac
done
