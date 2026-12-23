#!/bin/bash

# Configuration file (hidden in user's home directory)
CONFIG_DIR="$HOME/.ssh_settings"
SOCKS_DEFAULT_PORT=1080
SSH_DEFAULT_PORT=22 # Define default SSH port
KEY_DEFAULT_PATH="$HOME/.ssh/id_rsa"
SOCKS_BIND_ADDRESS="127.0.0.1" # Define bind address
CONFIG_FILE="$CONFIG_DIR/proxies.conf" # Store proxy list here
AUTOSSH_PIDS_FILE="$CONFIG_DIR/autossh_pids" # Store running autossh PIDs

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
    # Package names, not command names: ps and pkill are in procps, stat is in coreutils
    local packages=("autossh" "net-tools" "sed" "coreutils" "grep")
    local installed=true

    # Check if the package manager is available
    if command -v apt-get &> /dev/null; then
        # An unreachable third-party repository should not stop the installation
        sudo apt-get update || echo "Warning: Could not refresh the package lists."
        sudo apt-get install -y "${packages[@]}" procps || installed=false
    elif command -v yum &> /dev/null; then
        if ! sudo yum install -y "${packages[@]}" procps-ng; then
            installed=false
            echo "On RHEL and similar systems, autossh is in the EPEL repository. Enable it and try again."
        fi
    elif command -v pacman &> /dev/null; then
        # No -y: refreshing the lists without a full upgrade can break an Arch system
        if ! sudo pacman -S --needed --noconfirm "${packages[@]}" procps-ng; then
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

# Function to start the autossh tunnel
start_autossh() {
    if ! command -v autossh &> /dev/null; then
        echo "Error: autossh is not installed. Please install it first."
        exit 1
    fi

    # Check if the port is in use
    if netstat -an | grep -q "$SOCKS_BIND_ADDRESS:$port"; then
        echo "Error: Port $port is already in use.  Please choose a different port."
        return 1 # Return 1 to indicate failure
    fi

    echo "Starting autossh with SOCKS proxy on $SOCKS_BIND_ADDRESS:$port..."
    autossh -M 0 -N -D "$SOCKS_BIND_ADDRESS:$port" \
            -p "$ssh_port" \
            -o "ServerAliveInterval 60" \
            -o "ServerAliveCountMax 3" \
            -o "StrictHostKeyChecking=no" \
            -o "UserKnownHostsFile=/dev/null" \
            -i "$key_path" "$user@$host" &
    AUTOSSH_PID=$! # Capture the process ID of autossh
    if [ -z "$AUTOSSH_PID" ]; then
      echo "Error: autossh failed to start."
      return 1
    fi
    echo "SOCKS proxy running on $SOCKS_BIND_ADDRESS:$port (PID: $AUTOSSH_PID)"
    # Store the PID and title
    ensure_config_dir
    echo "$AUTOSSH_PID:$title" >> "$AUTOSSH_PIDS_FILE" # Append PID and title
    return 0
}

# Function to stop the autossh tunnel
stop_autossh() {
    if [ -n "$AUTOSSH_PID" ]; then # Check if variable is set
        local pid="${AUTOSSH_PID%%:*}" # Extract only the PID
        local title="${AUTOSSH_PID#*:}" # Extract the title
        echo "Stopping autossh (PID: $pid)..."
        if kill "$pid" &> /dev/null; then
            echo "autossh stopped."
        else
            echo "autossh may not have stopped correctly. PID: $pid"
            if pkill -f "autossh -M 0 -N -D $SOCKS_BIND_ADDRESS:$port -p $ssh_port -i $key_path $user@$host" > /dev/null 2>&1; then
                echo "Stopped lingering autossh process."
            else
                echo "Failed to stop lingering autossh process."
            fi
        fi

        # Check if the process is still running
        if ! ps -p "$pid" &> /dev/null; then
            echo "Removing stale PID $pid from the running proxies file."
            sed -i "/^$pid:/d" "$AUTOSSH_PIDS_FILE"
        fi

        unset AUTOSSH_PID # Unset the variable
    else
        echo "No autossh process to stop."
    fi
}

# Function to list running proxies
list_running_proxies() {
    if [ ! -f "$AUTOSSH_PIDS_FILE" ] || [ ! -s "$AUTOSSH_PIDS_FILE" ]; then
        echo "No running proxies."
        return
    fi
    echo "Running Proxies:"
    awk -F':' '{print NR " - " $2 " (PID: " $1 ")"} END{ print "" }' "$AUTOSSH_PIDS_FILE"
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
    local running_pid
    running_pid=$(awk -F':' -v title="$title" '$2==title {print $1}' "$AUTOSSH_PIDS_FILE")
    if [ -n "$running_pid" ]; then
        echo "Stopping proxy '$title' (PID: $running_pid) before deleting..."
        kill "$running_pid"
        if wait "$running_pid"; then
            echo "Proxy '$title' stopped."
            sed -i "/^$running_pid:/d" "$AUTOSSH_PIDS_FILE" # Remove from running list
        else
            echo "Proxy '$title' may not have stopped.  Removing from list anyway."
            # Try to kill any autossh process for this host and port.
            if pkill -f "autossh -M 0 -N -D $SOCKS_BIND_ADDRESS:$port -p $ssh_port -i $key_path $user@$host"; then
               echo "Stopped lingering autossh process."
               sed -i "/^$running_pid:/d" "$AUTOSSH_PIDS_FILE"
            else
               echo "Failed to stop lingering autossh process."
            fi
        fi
    fi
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
