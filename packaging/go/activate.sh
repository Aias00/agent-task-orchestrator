#!/usr/bin/env bash
# Activate a staged pair of verified/built binaries for one local ATO instance.
set -eo pipefail
umask 077
die() { printf 'ATO upgrade: %s\n' "$*" >&2; exit 1; }
[[ $# -ge 3 ]] || die 'usage: activate.sh NEW_ATO NEW_WEBHOOK BIN_DIR [--launch-agent PLIST | --user-unit UNIT] ...'
candidate=$1
webhook=$2
bindir=$3
shift 3
[[ -n $bindir && -x "$candidate" && -x "$webhook" ]] || die 'candidate executables are missing'
version=$("$candidate" --version)
[[ $version == 'ato '* ]] || die 'candidate version could not be verified'
mkdir -p "$bindir"
bindir=$(cd -P "$bindir" && pwd)
cli=$bindir/ato
lock=$bindir/.ato-upgrade.lock
mkdir "$lock" || die "another upgrade is active or requires reconciliation: $lock"
old_observer=0
restore_admission=0
changed=()
stopped=()
started=()
service_ids=()
service_files=()
os=$(uname -s)
domain=gui/$(id -u)
run_json() { "$@" | jq -e 'select(.ok == true) | .data'; }
unit_action() {
    local action=$1 i=$2
    if [[ $os == Darwin ]]; then
        local target="$domain/${service_ids[i]}" record pid birth now pass
        if [[ $action == stop ]]; then
            if ! record=$(launchctl print "$target" 2>/dev/null); then return 0; fi
            pid=$(awk '$1 == "pid" && $2 == "=" && $3 ~ /^[0-9]+$/ {print $3;exit}' <<< "$record")
            birth=
            if [[ -n $pid ]]; then birth=$(ps -p "$pid" -o lstart=) || birth=; fi
            launchctl bootout "$target" || return 1
            for ((pass=0;pass<100;pass++)); do
                now=
                if [[ -n $birth ]]; then now=$(ps -p "$pid" -o lstart=) || now=; fi
                if [[ -z $now || $now != "$birth" ]] && ! launchctl print "$target" >/dev/null 2>&1; then return 0; fi
                sleep 0.1
            done
            return 1
        else
            if launchctl print "$target" >/dev/null 2>&1; then return 0; fi
            launchctl bootstrap "$domain" "${service_files[i]}" &&
                launchctl print "$target" >/dev/null
        fi
    else
        if [[ $action == stop ]]; then
            systemctl --user stop "${service_ids[i]}" &&
                [[ $(systemctl --user show --property=ActiveState --value "${service_ids[i]}") == inactive ]]
        else
            systemctl --user start "${service_ids[i]}" && systemctl --user is-active --quiet "${service_ids[i]}"
        fi
    fi
}
finish() {
    local rc=$? i n name failed=0
    trap - EXIT INT TERM HUP
    set +e
    if ((rc != 0)); then
        # Quiesce anything started on the candidate before restoring its predecessor.
        for ((n=${#started[@]}-1;n>=0;n--)); do unit_action stop "${started[n]}" || failed=1; done
        if (( observer_started )); then run_json "$cli" system observer-stop >/dev/null || failed=1; fi
        if (( ! failed )); then
            for ((n=${#changed[@]}-1;n>=0;n--)); do
                name=${changed[n]}
                if [[ -e $lock/old-$name || -L $lock/old-$name ]]; then
                    mv -f "$lock/old-$name" "$bindir/$name" || failed=1
                else rm -f "$bindir/$name" || failed=1; fi
            done
        fi
        if (( ! failed )); then
            for ((n=${#stopped[@]}-1;n>=0;n--)); do unit_action start "${stopped[n]}" || failed=1; done
            if (( old_observer )); then run_json "$cli" system observer-start >/dev/null || failed=1; fi
        fi
        if (( restore_admission && ! failed )); then run_json "$cli" system drain --mode open >/dev/null || failed=1; fi
    fi
    if ((failed)); then
        printf 'Automatic recovery incomplete. Inspect services and saved launchers in %s before reopening admission.\n' "$lock" >&2
    else rm -rf -- "$lock"; fi
    exit "$rc"
}
observer_started=0
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

for name in ato ato-webhook; do
    path=$bindir/$name
    [[ ! -e $path || -f $path ]] || die "unexpected destination: $path"
    [[ ! -L $path || -f $path ]] || die "dangling launcher: $path"
    if [[ -f $path ]]; then cp -pP "$path" "$lock/old-$name"; fi
done
install -m 0755 "$candidate" "$lock/new-ato"
install -m 0755 "$webhook" "$lock/new-ato-webhook"
add_service() {
    local id=$1 file=$2 existing
    for existing in "${service_ids[@]}"; do [[ $id != "$existing" ]] || return 0; done
    service_ids+=("$id")
    service_files+=("$file")
}
pinned_launcher() {
    local stable=$1
    if [[ -L $stable && -x $stable ]]; then
        realpath "$stable"
    else printf '%s\n' "$stable"; fi
}
add_agent() {
    local file=$1 label
    [[ $os == Darwin && $file == /* && -f $file ]] || die "expected an absolute LaunchAgent plist: $file"
    label=$(/usr/libexec/PlistBuddy -c 'Print :Label' "$file") || die "cannot read label from $file"
    [[ $label =~ ^[a-zA-Z0-9._-]+$ ]] || die "invalid LaunchAgent label"
    if launchctl print "$domain/$label" >/dev/null 2>&1; then add_service "$label" "$file"; fi
}
add_unit() {
    local unit=$1 state
    [[ $os == Linux && $unit =~ ^[a-zA-Z0-9_@.-]+\.service$ && $unit != -* ]] || die "expected a systemd user service: $unit"
    state=$(systemctl --user show --property=ActiveState --value "$unit") || die "cannot query $unit"
    case $state in active) add_service "$unit" "" ;; inactive|failed) ;; *) die "$unit is $state; retry after it settles" ;; esac
}
while (($#)); do
    (($# >= 2)) || die "missing argument to $1"
    case $1 in --launch-agent) add_agent "$2" ;; --user-unit) add_unit "$2" ;; *) die "unknown service option: $1" ;; esac
    shift 2
done

# Discover jobs using this stable launcher, including launchd's exec-env wrapper.
# Explicit options cover site-specific wrapper scripts not visible to the manager.
if [[ -x $cli || -x $bindir/ato-webhook ]]; then
    command -v jq >/dev/null || die 'upgrading an installed instance requires jq'
    state_home=${ATO_HOME:-$HOME/.local/share/ato}
    pinned_cli=$(pinned_launcher "$cli")
    pinned_hook=$(pinned_launcher "$bindir/ato-webhook")
    if [[ $os == Darwin ]]; then
        for file in "$HOME"/Library/LaunchAgents/*.plist; do
            [[ -f $file ]] || continue
            config=$(plutil -convert json -o - "$file") || die "cannot inspect $file"
            args='([.Program] + (.ProgramArguments // [])) | any(. == $c or . == $w)'
            if jq -e --arg c "$cli" --arg w "$bindir/ato-webhook" "$args" <<< "$config" >/dev/null; then
                other=$(jq -r '.EnvironmentVariables.ATO_HOME // empty' <<< "$config")
                if [[ -n $other && $other != "$state_home" ]]; then
                    label=$(jq -er '.Label' <<< "$config")
                    if launchctl print "$domain/$label" >/dev/null 2>&1; then die "$label shares this launcher with a different ATO_HOME; coordinate both instances before upgrading"; fi
                else add_agent "$file"; fi
            elif jq -e --arg c "$pinned_cli" --arg w "$pinned_hook" "$args" <<< "$config" >/dev/null; then
                label=$(jq -er '.Label' <<< "$config")
                if launchctl print "$domain/$label" >/dev/null 2>&1; then die "$label uses a pinned release path; unload it and update its definition before activating"; fi
            fi
        done
    elif [[ $os == Linux && -n ${XDG_RUNTIME_DIR:-} && -S $XDG_RUNTIME_DIR/bus ]]; then
        units=$(systemctl --user list-units --type=service --state=active --plain --no-legend --no-pager) || die 'cannot inventory systemd user services'
        while read -r unit _; do
            [[ -n $unit ]] || continue
            command_line=$(systemctl --user show -p ExecStart --value "$unit") || die "cannot inspect $unit"
            case "$command_line" in
                *"path=$cli ;"*|*"path=$bindir/ato-webhook ;"*)
                    environment=$(systemctl --user show -p Environment --value "$unit") || die "cannot inspect state home for $unit"
                    if [[ " $environment " == *" ATO_HOME="* && " $environment " != *" ATO_HOME=$state_home "* ]]; then
                        die "$unit shares this launcher with a different ATO_HOME; coordinate both instances before upgrading"
                    fi
                    add_unit "$unit" ;;
                *"path=$pinned_cli ;"*|*"path=$pinned_hook ;"*) die "$unit uses a pinned release path; stop it and update its definition before activating" ;;
            esac
        done <<< "$units"
    fi
fi
state_root=${ATO_HOME:-$HOME/.local/share/ato}/v2
[[ -x $cli || ( ! -e $state_root/ato.db && ! -e $state_root/tasks.db && ${#service_ids[@]} == 0 ) ]] ||
    die "existing instance needs its previous CLI at $cli for handover"

runtime() { run_json "$cli" system runtime-status; }
idle() {
    jq -e 'if has("Draining") then
        (has("ActiveRuns") and has("Unresolved") and has("PendingCommands") and
         (.ActiveRuns|length)==0 and (.Unresolved|length)==0 and (.PendingCommands|length)==0)
        else .quiescent == true end' >/dev/null
}
draining() { jq -e 'if has("Draining") then .Draining else .maintenance.draining end' >/dev/null; }
observer_state() {
    runtime | jq -er '(.Observer // .observer) |
        if has("Process") then (if .Process == null then "stopped" elif (.Process.PID | type) == "number" then "live" else error("unknown observer") end)
        elif .state == "stopped" then "stopped" elif (.pid|type) == "number" then "live" else error("unknown observer") end'
}
if [[ -x $cli ]]; then
    before=$(runtime) || die 'cannot inspect old runtime'
    idle <<< "$before" || die 'active or unresolved work; finish or reconcile it, then retry'
    if ! draining <<< "$before"; then
        restore_admission=1
        run_json "$cli" system drain --mode drain >/dev/null || die 'failed to drain old runtime'
    fi
    after=$(runtime)
    draining <<< "$after" && idle <<< "$after" || die 'old runtime did not drain cleanly'
    for ((i=0;i<${#service_ids[@]};i++)); do
        stopped+=("$i")
        unit_action stop "$i" || die "failed to unload ${service_ids[i]}"
    done
    observed=$(observer_state) || die 'cannot inspect old Observer'
    if [[ $observed == live ]]; then
        old_observer=1
        run_json "$cli" system observer-stop >/dev/null || die 'failed to stop old Observer'
    fi
    observed=$(observer_state) || die 'cannot verify old Observer'
    [[ $observed == stopped ]] || die 'old Observer still live'
    after=$(runtime)
    draining <<< "$after" && idle <<< "$after" || die 'old runtime no longer quiescent'
fi

for name in ato ato-webhook; do
    mv -f "$lock/new-$name" "$bindir/$name"
    changed+=("$name")
done
[[ $("$cli" --version) == "$version" ]] || die 'installed CLI reports a different version'
if [[ -e $lock/old-ato || -L $lock/old-ato ]]; then
    after=$(runtime)
    draining <<< "$after" && idle <<< "$after" || die 'new runtime cannot verify drained state'
fi
for ((n=${#stopped[@]}-1;n>=0;n--)); do
    i=${stopped[n]}
    started+=("$i")
    unit_action start "$i" || die "failed to restart ${service_ids[i]}"
done
if ((old_observer)); then
    observer_started=1
    run_json "$cli" system observer-start >/dev/null
    [[ $(observer_state) == live ]] || die 'new Observer not ready'
fi
if ((restore_admission)); then run_json "$cli" system drain --mode open >/dev/null; fi
printf 'Activated %s in %s\n' "$version" "$bindir"
