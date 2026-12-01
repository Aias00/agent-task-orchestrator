#!/bin/sh
# Run a foreground ATO role only after its existing state volume is available.
set -eu

usage() {
    echo 'Usage: ato_macos_volume_gate.sh VOLUME MARKER_ID STATE_DB [-- /absolute/ato-go ARG ...]' >&2
    exit 64
}

unavailable() {
    echo "ATO volume gate: $1" >&2
    exit 75
}

absolute() {
    case "$1" in /*) return 0 ;; *) return 1 ;; esac
}

canonical_directory() (
    cd -P -- "$1" && pwd -P
)

[ "$#" -ge 3 ] || usage
volume=${1%/}
marker_id=$2
state_db=$3
shift 3
absolute "$volume" && absolute "$state_db" || usage
case "$marker_id" in ''|*[!a-zA-Z0-9._-]*) usage ;; esac
if [ "$#" -ne 0 ]; then
    [ "$1" = "--" ] && [ "$#" -ge 2 ] || usage
    shift
    absolute "$1" || usage
    [ -f "$1" ] && [ -x "$1" ] || unavailable 'configured executable unavailable'
fi
absolute "${ATO_HOME:-}" && absolute "${CODEX_HOME:-}" || usage

mount=$(canonical_directory "$volume" 2>/dev/null) || unavailable 'volume path unavailable'
[ "$mount" = "$volume" ] || unavailable 'volume path resolves elsewhere'
device=$(/usr/bin/stat -f '%d' "$mount") || unavailable 'cannot inspect volume'
parent_device=$(/usr/bin/stat -f '%d' "$mount/..") || unavailable 'cannot inspect mount parent'
[ "$device" != "$parent_device" ] || unavailable 'volume is not mounted'
marker="$mount/.ato-volume-id"
[ -f "$marker" ] && [ ! -L "$marker" ] || unavailable 'volume marker unavailable'
[ "$(/bin/cat "$marker")" = "$marker_id" ] || unavailable 'volume marker differs'

state_home=$(canonical_directory "$ATO_HOME" 2>/dev/null) || unavailable 'ATO_HOME unavailable'
db_dir=$(canonical_directory "$(/usr/bin/dirname "$state_db")" 2>/dev/null) || unavailable 'state directory unavailable'
case "$state_home/" in "$mount/"*) ;; *) unavailable 'ATO_HOME is outside the mounted volume' ;; esac
case "$db_dir/" in "$state_home/"*) ;; *) unavailable 'state database is outside ATO_HOME' ;; esac
[ -f "$state_db" ] && [ ! -L "$state_db" ] || unavailable 'state database missing or redirected'
[ "$(/usr/bin/stat -f '%d' "$state_db")" = "$device" ] || unavailable 'state database is on another volume'
expected_db="$state_home/v2/ato.db"
if [ ! -e "$expected_db" ] && [ -f "$state_home/tasks.db" ]; then
    expected_db="$state_home/tasks.db"
fi
[ "$db_dir/$(/usr/bin/basename "$state_db")" = "$expected_db" ] || unavailable 'state database does not match the Go layout'
codex_home=$(canonical_directory "$CODEX_HOME" 2>/dev/null) || unavailable 'CODEX_HOME unavailable'
export ATO_HOME="$state_home" CODEX_HOME="$codex_home"

[ "$#" -eq 0 ] || exec "$@"
