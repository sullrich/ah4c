#!/bin/bash
# bmitune.sh for adth/livetv
# 2026.12.22

set -o pipefail

# Validate arguments
if (( $# < 2 )); then
    echo "Usage: $0 <channel> <device_ip>"
    echo "Example: $0 7.1 192.168.1.100"
    exit 1
fi

CHANNEL="$1"
DEVICE="${2}:5555"

# Delay between remote commands
DELAY=0.35

# Android remote keycodes
declare -A KEYS=(
    [up]=19
    [down]=20
    [left]=21
    [right]=22
    [ok]=23
    [back]=4
    [yellow]=185
    [enter]=66
)

# ADTH on-screen keypad positions
# Format: row,column
declare -A KEYPAD=(
    [1]="0,0"
    [2]="0,1"
    [3]="0,2"
    [4]="1,0"
    [5]="1,1"
    [6]="1,2"
    [-]="1,3"
    [7]="2,0"
    [8]="2,1"
    [9]="2,2"
    [0]="2,3"
    [e]="0,4"
)

# Current keypad position
ROW=0
COL=0

error_exit() {
    echo "ERROR: $1" >&2
    exit 1
}

# Execute ADB command
adb_command() {
    local output

    if ! output=$(adb -s "$DEVICE" "$@" 2>&1); then
        error_exit "${output:-ADB command failed}"
    fi
}

# Connect to ADTH box over Ethernet
connect_adth() {
    local output

    echo "Connecting to $DEVICE..."

    if ! output=$(timeout 15 adb connect "$DEVICE" 2>&1); then
        error_exit "${output:-ADB connection failed}"
    fi

    if ! adb devices | awk -v device="$DEVICE" \
        '$1 == device && $2 == "device" {found=1}
         END {exit !found}'; then

        error_exit "ADTH box is not connected or authorized. Check the TV for an ADB permission prompt."
    fi

    echo "Connected!"
}

# Send remote-control key event
press() {
    local key="$1"

    if [[ ! -v KEYS[$key] ]]; then
        error_exit "Unknown key: $key"
    fi

    adb_command shell input keyevent "${KEYS[$key]}"

    sleep "$DELAY"
}

# Open ADTH channel selector
open_keypad() {
    echo "Opening channel selector..."

    # Display information bar
    press down

    sleep 0.5

    # Open selector using yellow button
    press yellow

    sleep 0.7
}

# Navigate to keypad position
navigate_to() {
    local target_row="$1"
    local target_col="$2"

    while (( ROW < target_row )); do
        press down
        ((ROW++))
    done

    while (( ROW > target_row )); do
        press up
        ((ROW--))
    done

    while (( COL < target_col )); do
        press right
        ((COL++))
    done

    while (( COL > target_col )); do
        press left
        ((COL--))
    done
}

# Enter channel using on-screen keypad
tune() {
    local channel="${1//./-}"
    local digit
    local target
    local target_row
    local target_col

    # Validate channel format
    if [[ ! "$channel" =~ ^[0-9]{1,3}-[0-9]{1,2}$ ]]; then
        error_exit "Invalid channel. Use a number such as 7.1"
    fi

    open_keypad

    # Assumes button 1 is initially highlighted
    ROW=0
    COL=0

    echo "Entering channel $channel..."

    for (( i=0; i<${#channel}; i++ )); do

        digit="${channel:i:1}"

        target="${KEYPAD[$digit]}"

        IFS=',' read -r target_row target_col <<< "$target"

        navigate_to "$target_row" "$target_col"

        echo "Pressing $digit"

        press ok
    done

    echo "Channel $channel entered."
    echo "Check the TV to confirm tuning succeeded."
}

# Handle Ctrl+C
trap 'echo; echo "Cancelled."; exit 130' INT

# Main
main() {

    connect_adth

    tune "$CHANNEL"

    # Final remote-control commands
    press down
    press down
    press down
    press ok
}

main
