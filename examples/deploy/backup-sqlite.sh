#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $# != 2 && ( $# != 4 || ${3:-} != --webhook-state ) ]]; then
    printf 'Usage: %s SOURCE_ATO_HOME BACKUP_DEST_DIR [--webhook-state DIR]\n' "${0##*/}" >&2
    exit 2
fi
[[ -n $1 && -n $2 && ( $# == 2 || -n $4 ) ]] || { echo 'Backup paths must be nonempty.' >&2; exit 2; }
state=$(cd -- "$1/v2" && pwd -P)
sources=("$state/ato.db")
for name in ato-workflows.db ato-collaboration.db transport-requests.db; do
    if [[ -e $state/$name ]]; then sources+=("$state/$name"); fi
done
if [[ -e $state/cluster-node/node-journal.db ]]; then
    sources+=("$state/cluster-node/node-journal.db")
fi
if [[ $# == 4 ]]; then
    webhook=$(cd -- "$4" && pwd -P)
    sources+=("$webhook/webhook.sqlite3")
fi
mkdir -p -- "$2"
destination=$(cd -- "$2" && pwd -P)
work=$(mktemp -d "$destination/.ato-sqlite-XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/snapshot"
cd "$work/snapshot"
for source in "${sources[@]}"; do
    [[ -f $source ]] || { echo "Expected a regular database: $source" >&2; exit 1; }
    name=${source##*/}
    # The backup target is a fixed basename in the private staging directory.
    mode=$(sqlite3 -batch -bail -readonly "$source" 'PRAGMA journal_mode;')
    sqlite3 -batch -bail -readonly -cmd '.timeout 10000' "$source" ".backup $name"
    if [[ $mode == wal ]]; then
        [[ $(sqlite3 -batch -bail "$name" 'PRAGMA journal_mode=WAL; PRAGMA wal_checkpoint(TRUNCATE);') == $'wal\n0|0|0' ]]
        [[ $(od -An -tu1 -j18 -N2 "$name" | xargs) == '2 2' ]]
    else
        [[ $(sqlite3 -batch -bail "$name" 'PRAGMA journal_mode=DELETE;') == delete ]]
    fi
    [[ ! -s $name-wal ]]
    rm -f -- "$name-wal" "$name-shm"
    [[ $(sqlite3 -batch -bail "file:$name?mode=ro&immutable=1" 'PRAGMA quick_check;') == ok ]]
    if command -v sha256sum >/dev/null; then sha256sum "$name"; else shasum -a 256 "$name"; fi >> SHA256SUMS
done
snapshot="$destination/ato-sqlite-$(date -u +%Y%m%dT%H%M%SZ)-${work##*-}"
[[ ! -e $snapshot ]]
mv -- "$work/snapshot" "$snapshot"
printf '%s\n' "$snapshot"
