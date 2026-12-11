#!/usr/bin/env bash
# Activate a staged pair of verified/built binaries for one local ATO instance.
set -eo pipefail
export LC_ALL=C
umask 077
die() { printf 'ATO upgrade: %s\n' "$*" >&2; exit 1; }
[[ $# -ge 3 ]] || die 'usage: activate.sh NEW_ATO NEW_WEBHOOK BIN_DIR [--launch-agent PLIST | --user-unit UNIT | --no-services] [--closeout FILE --closeout-sha256 SHA256] ...'
candidate=$1
webhook=$2
bindir=$3
shift 3
[[ -n $bindir && -x $candidate && -x $webhook ]] || die 'candidate executables are missing'
version=$("$candidate" --version)
[[ $version == 'ato '* ]] || die 'candidate version could not be verified'
mkdir -p "$bindir"
bindir=$(cd -P "$bindir" && pwd)
cli=$bindir/ato
hook=$bindir/ato-webhook
lock=$bindir/.ato-upgrade.lock
old_observer=0
restore_admission=0
observer_started=0
opening=0
committed=0
locked=0
skill_locked=0
skill_touched=0
skill_had_old=0
changed=()
stopped=()
started=()
service_ids=()
service_files=()
service_running=()
service_pids=()
service_births=()
requested_agents=()
requested_units=()
skill_source=
skills_dir=
no_services=0
closeout=
closeout_sha=
os=$(uname -s)
domain=gui/$(id -u)
run_json() { "$@" | jq -es 'select(length == 1 and .[0].ok == true) | .[0].data'; }
runtime() { run_json "$1" system runtime-status; }
admission() {
    jq -er '(if has("Draining") then .Draining else .maintenance.draining end) |
        if . == true then "draining" elif . == false then "open" else error("unknown admission") end'
}
observer_state() {
    jq -er '(.Observer // .observer) | objects |
        if has("Process") then
            (if .Process == null then "stopped" elif (.Process.PID | numbers) > 1 then "live" else error("unknown observer") end)
        elif .state == "stopped" then "stopped"
        elif (.pid | numbers) > 1 then "live" else error("unknown observer") end'
}
check_idle() {
    local snapshot=$1 proof response
    local -a review_args=()
    if [[ -n $closeout ]]; then review_args=(--closeout "$closeout" --sha256 "$closeout_sha"); fi
    # This entry point opens the candidate's stores read-only. Keep old and new
    # evidence independent, even when the old CLI returned null inventories.
    if ! response=$("$candidate" system upgrade-preflight "${review_args[@]}"); then
        jq -r 'select(.ok == false) | "ATO upgrade preflight: " + .error.code + " " + .error.message' <<< "$response" >&2
        return 1
    fi
    proof=$(jq -es 'select(length == 1 and .[0].ok == true) | .[0].data' <<< "$response") || return 1
    [[ $(admission <<< "$proof") == "$(admission <<< "$snapshot")" ]] || return 1
    # Pipe both reports to jq. Large inventories can exceed the OS limit on
    # individual argv strings.
    printf '%s\n' "$proof" "$snapshot" | jq -es --arg reviewed "$closeout_sha" '
        def empty_list: type == "array" and length == 0;
        .[0] as $new | .[1] as $old |
        ($new.ActiveRuns | empty_list) and ($new.PendingCommands | empty_list) and
        ($new.Unresolved | type == "array" and (length == 0 or $reviewed != "")) and
        (if $old | has("Draining") then
            ($old | has("ActiveRuns") and has("PendingCommands") and has("Unresolved")) and
            ($old.ActiveRuns == null or ($old.ActiveRuns | empty_list)) and
            ($old.PendingCommands == null or ($old.PendingCommands | empty_list)) and
            ($old.Unresolved == null or ($old.Unresolved | sort) == ($new.Unresolved | sort))
         else $old.quiescent == true and ($new.Unresolved | empty_list) end)' >/dev/null
}
verified_drained() {
    local snapshot
    snapshot=$(runtime "$1") &&
        [[ $(admission <<< "$snapshot") == draining ]] && check_idle "$snapshot"
}

# Parse only service-manager evidence for the selected account and state home.
state_path() {
    local home=$1 path=$2 component normalized=
    [[ -n $path ]] || path=$home/.local/share/ato
    case $path in '~') path=$home ;; '~/'*) path=$home/${path:2} ;; esac
    [[ $path == /* && $path != *$'\n'* && $path != *$'\r'* ]] || return 1
    # Match the spelling the CLI uses in stored Observer identities.
    while [[ -n $path ]]; do
        component=${path%%/*}
        case $component in
            ''|.) ;;
            ..) normalized=${normalized%/*} ;;
            *) normalized=$normalized/$component ;;
        esac
        if [[ $path != */* ]]; then break; fi
        path=${path#*/}
    done
    printf '%s\n' "${normalized:-/}"
}
require_home() {
    local id=$1 home=$2 path=$3 resolved
    resolved=$(state_path "$home" "$path") ||
        die "cannot establish ATO_HOME for $id; unload it and verify its configuration before upgrading"
    [[ $resolved == "$state_home" ]] ||
        die "$id uses ATO_HOME=$resolved; installer uses $state_home. Select the matching instance or coordinate all launcher users"
}
add_service() {
    local id=$1 file=$2 running=$3 pid=${4:-} birth=${5:-} existing
    for existing in "${service_ids[@]}"; do [[ $id != "$existing" ]] || return 0; done
    service_ids+=("$id")
    service_files+=("$file")
    service_running+=("$running")
    service_pids+=("$pid")
    service_births+=("$birth")
}
same_launcher() {
    [[ $1 == "$cli" || $1 == "$hook" ]] && return 0
    [[ $1 == /* && ( ${1##*/} == ato || ${1##*/} == ato-webhook ) ]] &&
        [[ $(cd -P "${1%/*}" 2>/dev/null && pwd) == "$bindir" ]]
}
pinned_launcher() {
    if [[ -L $1 && -x $1 ]]; then realpath "$1"; else printf '%s\n' "$1"; fi
}
pinned_only() {
    local real
    ! same_launcher "$1" && [[ $1 == /* && -f $1 ]] || return 1
    real=$(realpath "$1") || return 1
    [[ $real == "$pinned_cli" || $real == "$pinned_hook" ]]
}
remember() { printf '%s\n' "$*" >> "$lock/actions"; }

# launchctl distinguishes an absent job from an unsuccessful query in general.
agent_record() {
    local target=$1 output
    if output=$(launchctl print "$target" 2>&1); then
        printf '%s\n' "$output"
    elif [[ $output == *"Could not find service "* || $output == *"Could not find specified service"* ]]; then
        return 3
    else return 1; fi
}
agent_pid() { awk '$1=="pid" && $2=="=" && $3~/^[0-9]+$/ {print $3; exit}' <<< "$1"; }
agent_field() {
    awk -v key="$2" '
        {sub(/^[[:space:]]+/, "")}
        index($0,key)==1 {
            value=substr($0,length(key)+1)
            if (sub(/^[[:space:]]+=[[:space:]]/, "", value)) {print value; exit}
        }' <<< "$1"
}
process_birth() {
    local output rc
    if output=$(ps -p "$1" -o lstart= 2>&1); then
        [[ -n $output ]] || return 1
        printf '%s\n' "$output"
    else
        rc=$?
        if [[ $rc == 1 && -z $output ]]; then return 3; fi
        return 1
    fi
}
agent_env() {
    # Explicit job entries override inherited entries, then defaults.
    awk -v key="$2" '
        /^[[:space:]]*inherited environment = \{/ {rank=2; next}
        /^[[:space:]]*default environment = \{/ {rank=1; next}
        /^[[:space:]]*environment = \{/ {rank=3; next}
        /^[[:space:]]*}/ {rank=0}
        rank>=best && rank>0 && $1==key && $2=="=>" {
            sub(/^[^>]*=> /,""); value=$0; best=rank
        }
        END {if (best) print value; else exit 3}' <<< "$1"
}
agent_arguments() {
    awk '/^[[:space:]]*arguments = \{/ {args=1; next}
        /^[[:space:]]*}/ {args=0}
        args {sub(/^[[:space:]]+/, ""); print}' <<< "$1"
}
uses_launcher() {
    local arg
    while IFS= read -r arg; do
        if same_launcher "$arg" || pinned_only "$arg"; then return 0; fi
    done <<< "$1"
    return 1
}
# A single absolute script operand can be reviewed without parsing shell
# semantics. Require the same idle job record and script bytes at discovery.
reviewed_shell_job() {
    local record=$1 target=$2 program=$3 args=$4 script origin script_hash fingerprint
    [[ $program == /bin/sh && ${args%%$'\n'*} == "$program" && $args == *$'\n'* ]] || return 1
    script=${args#*$'\n'}
    origin=$(agent_field "$record" path)
    [[ $origin == /* && $script == /* && ! $script =~ [[:cntrl:]] &&
        -f $script && ! -L $script && $(agent_field "$record" state) == 'not running' &&
        -z $(agent_field "$record" pid) ]] || return 1
    script_hash=$(/usr/bin/shasum -a 256 < "$script") || return 1
    fingerprint=$(printf '%s\n%s\n%s\n' "$target" "$script_hash" "$record" | /usr/bin/shasum -a 256) || return 1
    fingerprint=${fingerprint%% *}
    if [[ ${ATO_UPGRADE_REVIEWED_SHELL_SHA256:-} == "$fingerprint" ]]; then return 0; fi
    printf 'ATO upgrade: review launchctl print %s and script %s before retrying with ATO_UPGRADE_REVIEWED_SHELL_SHA256=%s\n' \
        "$target" "$script" "$fingerprint" >&2
    return 1
}
# 0: a known launcher, 1: unrelated, 2: executable location unresolved.
loaded_launcher() {
    local program args arg workdir
    local agent_command_path agent_wrapper_home agent_wrapper_state
    local -a argv=()
    program=$(agent_field "$1" program)
    args=$(agent_arguments "$1")
    while IFS= read -r arg; do argv+=("$arg"); done <<< "$args"
    if [[ -z $program || $program == '(null)' ]]; then program=${argv[0]}; fi
    if [[ $program == /usr/bin/env ]]; then
        # Discovery needs only the executable. An env reset changes its
        # environment but has no effect on an absolute utility path.
        while [[ ${argv[1]:-} == -i || ${argv[1]:-} == --ignore-environment || ${argv[1]:-} == -- ]]; do
            argv=("$program" "${argv[@]:2}")
        done
    fi
    if ! agent_command "$program" "${argv[@]:1}"; then
        uses_launcher "$args" && return 0
        return 2
    fi
    case $agent_command_path in
        */ato_macos_volume_gate.sh|*/env|*/sh|*/bash|*/zsh)
            # Positive launcher evidence takes precedence over operator review.
            if same_launcher "$agent_command_path" || pinned_only "$agent_command_path"; then return 0; fi
            uses_launcher "$args" && return 0
            if [[ $program == "$agent_command_path" ]] && reviewed_shell_job "$1" "$2" "$program" "$args"; then return 1; fi
            return 2 ;;
    esac
    case $agent_command_path in
        /*) ;;
        */*)
            workdir=$(agent_field "$1" 'working directory')
            [[ $workdir == /* ]] && workdir=$(cd -P "$workdir/${agent_command_path%/*}" 2>/dev/null && pwd) || return 2
            agent_command_path=$workdir/${agent_command_path##*/} ;;
        *)
            # A bare alias depends on the job's historical PATH, which env
            # may also override. The loaded record does not pin its target.
            return 2 ;;
    esac
    if same_launcher "$agent_command_path" || pinned_only "$agent_command_path"; then return 0; fi
    return 1
}
inspect_agent_origin() {
    local file=$1 declared_label=$2 checked_label=${3:-} labels label record rc origin args executable unknown=0
    # Labels need not match filenames. Use the domain inventory and each
    # loaded job's original plist path, even if the file was edited later.
    # macOS also reports (pe) and (jt) in the service status column.
    labels=$(awk '
        /^[[:space:]]*services = \{[[:space:]]*$/ {if (seen++) exit 1; scanning=1; next}
        scanning && /^[[:space:]]*}[[:space:]]*$/ {scanning=0; next}
        scanning && NF {
            if (!sub(/^[[:space:]]+[-0-9]+[[:space:]]+([-0-9]+|\(pe\)|\(jt\))[[:space:]]+/, "") ||
                $0 == "" || $0 ~ /[\/[:cntrl:]]/) exit 1
            print
        }
        END {if (seen != 1 || scanning) exit 1}' <<< "$domain_record") ||
        die "cannot inventory loaded LaunchAgents to establish relevance of $file"
    while IFS= read -r label; do
        [[ -n $label && $label != "$checked_label" ]] || continue
        if record=$(agent_record "$domain/$label"); then :
        else
            rc=$?
            if (( rc != 3 )); then unknown=1; fi
            continue
        fi
        origin=$(agent_field "$record" path)
        if [[ $origin == /* && $origin != "$file" && ! $origin -ef $file ]]; then continue; fi
        # Service Management login items can have no executable or a bundle-relative one.
        if [[ $origin =~ ^\(submitted\ by\ smd\.[0-9]+\)$ && $(agent_field "$record" type) == Submitted &&
            -n $(agent_field "$record" 'parent bundle identifier') &&
            -z $(agent_field "$record" program) ]]; then
            args=$(agent_arguments "$record")
            executable=${args%%$'\n'*}
            if [[ -z $args ]]; then continue; fi
            if [[ $executable == Contents/* && /$executable/ != */../* ]] && ! uses_launcher "$args"; then
                continue
            fi
        fi
        if loaded_launcher "$record" "$domain/$label"; then
            if [[ $origin == /* && ( $origin == "$file" || $origin -ef $file ) ]]; then
                if [[ -z $declared_label ]]; then
                    die "loaded $label uses this launcher but $file has no usable label; restore its plist before upgrading"
                fi
                die "loaded $label uses this launcher but $file now declares $declared_label; reconcile it before upgrading"
            fi
            unknown=1
        elif [[ $? == 2 ]]; then
            unknown=1
        fi
    done <<< "$labels"
    (( ! unknown )) || die "cannot establish whether $file belongs to a loaded ATO LaunchAgent; reconcile loaded jobs before upgrading"
}
agent_command() {
    local program=$1 arg
    shift
    agent_command_path=$program
    agent_wrapper_home=
    agent_wrapper_state=
    if [[ $program == /usr/bin/env ]]; then
        agent_command_path=
        for arg; do
            case $arg in
                HOME=*) agent_wrapper_home=$arg ;;
                ATO_HOME=*) agent_wrapper_state=$arg ;;
                [a-zA-Z_]*=*) [[ ${arg%%=*} =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || return 1 ;;
                ''|-*|*=*) return 1 ;;
                *) agent_command_path=$arg; break ;;
            esac
        done
    fi
    [[ -n $agent_command_path ]]
}
agent_plist_fields() {
    local file=$1 key type value config='{}'
    # Other keys may hold plist dates or data that cannot be converted to JSON.
    for key in Label Program ProgramArguments UserName RootDirectory EnvironmentVariables.HOME EnvironmentVariables.ATO_HOME \
        KeepAlive RunAtLoad StartInterval StartCalendarInterval WatchPaths QueueDirectories Sockets MachServices; do
        type=$(plutil -type "$key" "$file" 2>/dev/null) || continue
        case $key:$type in
            ProgramArguments:array)
                value=$(plutil -extract "$key" json -expect array -o - "$file" 2>/dev/null) || value='{}' ;;
            KeepAlive:bool|RunAtLoad:bool)
                value=$(plutil -extract "$key" raw -expect bool -o - "$file" 2>/dev/null) || return 1 ;;
            StartInterval:*|StartCalendarInterval:*|WatchPaths:*|QueueDirectories:*|Sockets:*|MachServices:*)
                value=true ;;
            Label:string|Program:string|UserName:string|RootDirectory:string|EnvironmentVariables.*:string)
                value=$(plutil -extract "$key" raw -expect string -n -o - "$file" 2>/dev/null | jq -Rs .) || return 1 ;;
            *) value='{}' ;;
        esac
        config=$(jq -c --arg key "$key" --argjson value "$value" 'setpath($key | split("."); $value)' <<< "$config") || return 1
    done
    printf '%s\n' "$config"
}

add_agent() {
    local file=$1 explicit=$2 config label record rc program declared loaded home path cfg_home cfg_path pid birth running args arg relevant=0
    local -a argv loaded_argv
    [[ $os == Darwin && $file == /* && -f $file ]] || die "expected an absolute LaunchAgent plist: $file"
    if ! config=$(plutil -convert json -o - "$file" 2>/dev/null); then
        (( ! explicit )) || die "cannot inspect $file"
        config=$(agent_plist_fields "$file") || config='{}'
    fi
    args=$(jq -r 'objects | ([.Program] + (.ProgramArguments | arrays // []))[] | strings' <<< "$config")
    if uses_launcher "$args"; then relevant=1; fi
    if ! label=$(jq -er 'objects | .Label | strings | select(length > 0 and (test("[/[:cntrl:]]") | not))' <<< "$config"); then
        (( ! explicit )) || die "cannot read a usable LaunchAgent label from $file"
        inspect_agent_origin "$file" ""
        (( ! relevant )) || die "cannot read a usable LaunchAgent label from $file"
        return
    fi
    if (( explicit )) && [[ ! $label =~ ^[a-zA-Z0-9._-]+$ ]]; then
        die "invalid LaunchAgent label in $file"
    fi
    if (( headless )); then return 0; fi
    if record=$(agent_record "$domain/$label"); then :
    else
        rc=$?
        if (( rc == 3 )); then
            inspect_agent_origin "$file" "$label"
            return 0
        fi
        # The loaded program may still use ATO after its plist was edited.
        die "cannot query $domain/$label; verify the login domain and loaded jobs"
    fi
    if (( ! explicit && ! relevant )); then
        if loaded_launcher "$record" "$domain/$label"; then
            die "loaded $label uses this launcher but $file has changed; reconcile it before upgrading"
        elif [[ $? == 2 ]]; then
            die "cannot establish whether loaded $label uses this launcher; reconcile it before upgrading"
        fi
        inspect_agent_origin "$file" "$label"
        return 0
    fi
    (( ! no_services )) || die "$label is loaded; remove --no-services and select the correct instance"
    jq -e '(.UserName // "") == "" and (.RootDirectory // "") == "" and
        ((.ProgramArguments // []) | type == "array" and all(type == "string" and (test("[\\n\\r]") | not)))' <<< "$config" >/dev/null ||
        die "cannot establish execution environment for $label"
    program=$(jq -er '.Program // .ProgramArguments[0] | strings' <<< "$config") || die "missing program for $label"
    args=$(jq -r '(.ProgramArguments // [])[1:][]' <<< "$config")
    argv=()
    while IFS= read -r arg; do argv+=("$arg"); done <<< "$args"
    agent_command "$program" "${argv[@]}" || die "cannot resolve launcher for $label"
    declared=$agent_command_path
    pinned_only "$declared" && die "$label uses a pinned release path; unload it and update its definition before upgrading"
    same_launcher "$declared" ||
        die "cannot verify the launcher and ATO_HOME for $label; unload it and reconcile its wrapper before upgrading"
    cfg_home=$agent_wrapper_home
    cfg_path=$agent_wrapper_state

    loaded=$(agent_field "$record" program)
    args=$(agent_arguments "$record")
    loaded_argv=()
    while IFS= read -r arg; do loaded_argv+=("$arg"); done <<< "$args"
    [[ $loaded == "$program" && $(agent_field "$record" path) == "$file" ]] &&
        agent_command "$loaded" "${loaded_argv[@]:1}" &&
        [[ $agent_command_path == "$declared" && $cfg_home == "$agent_wrapper_home" && $cfg_path == "$agent_wrapper_state" ]] ||
        die "loaded definition for $label differs from $file; reconcile it before upgrading"
    inspect_agent_origin "$file" "$label" "$label"

    if ! home=$(agent_env "$record" HOME); then home=$login_home; fi
    if ! path=$(agent_env "$record" ATO_HOME); then path=; fi
    [[ $home == "$(jq -r '.EnvironmentVariables.HOME // empty' <<< "$config")" ||
        $(jq -r '.EnvironmentVariables.HOME // empty' <<< "$config") == "" ]] ||
        die "loaded HOME for $label differs from $file"
    [[ $path == "$(jq -r '.EnvironmentVariables.ATO_HOME // empty' <<< "$config")" ||
        $(jq -r '.EnvironmentVariables.ATO_HOME // empty' <<< "$config") == "" ]] ||
        die "loaded ATO_HOME for $label differs from $file"
    if [[ -n $cfg_home ]]; then home=${cfg_home#*=}; fi
    if [[ -n $cfg_path ]]; then path=${cfg_path#*=}; fi
    require_home "$label" "$home" "$path"
    # Reloading also uses the configuration on disk and the current domain defaults.
    path=$(jq -r '.EnvironmentVariables.ATO_HOME // empty' <<< "$config")
    if [[ -n $cfg_path ]]; then path=${cfg_path#*=}
    elif ! jq -e '.EnvironmentVariables | objects | has("ATO_HOME")' <<< "$config" >/dev/null; then path=$domain_state; fi
    home=$(jq -r '.EnvironmentVariables.HOME // empty' <<< "$config")
    if [[ -n $cfg_home ]]; then home=${cfg_home#*=}
    elif ! jq -e '.EnvironmentVariables | objects | has("HOME")' <<< "$config" >/dev/null; then home=$domain_home; fi
    require_home "$label after reload" "$home" "$path"

    pid=$(agent_pid "$record")
    birth=
    running=no
    if [[ -n $pid ]]; then
        birth=$(process_birth "$pid") || die "cannot witness running process for $label; retry once it settles"
        # Scheduled and event-triggered jobs may legitimately exit after reload.
        if jq -e '(.KeepAlive != null and .KeepAlive != false) or (.RunAtLoad == true) or
            (has("StartInterval") or has("StartCalendarInterval") or has("WatchPaths") or
             has("QueueDirectories") or has("Sockets") or has("MachServices") | not)' <<< "$config" >/dev/null; then running=yes; fi
    elif jq -e '.KeepAlive == true' <<< "$config" >/dev/null; then
        die "$label is configured to stay running but has no process; restore service health before upgrading"
    fi
    add_service "$label" "$file" "$running" "$pid" "$birth"
}
account_home() {
    local name line
    name=$(id -un) || return 1
    if [[ $os == Darwin ]]; then
        line=$(dscacheutil -q user -a name "$name") || return 1
        awk '/^dir: \// {sub(/^dir: /,""); print; found=1; exit} END {if (!found) exit 1}' <<< "$line"
    else
        line=$(getent passwd "$name") || return 1
        cut -d: -f6 <<< "$line"
    fi
}

# systemctl quotes whole assignments in its property view. Parse only literal
# values and reject unsupported forms for identity-affecting properties.
unit_environment() {
    jq -ner --arg vars "$1" '
        ("[^[:space:]\"\\\\]+|\"(?:[^\"\\\\]|\\\\.)*\"") as $word |
        ($vars | select(test("^[[:space:]]*(?:(?:" + $word + ")(?:[[:space:]]+(?:" + $word + "))*)?[[:space:]]*$"))) as $valid |
        [$valid | scan($word)] |
        map(select(test("^\"?(ATO_HOME|HOME)="))) |
        map(if startswith("\"") then fromjson else . end) |
        map(capture("^(?<key>[^=]+)=(?<value>.*)$")) | from_entries'
}
unit_home() {
    local id=$1 load=$2 parsed home path
    parsed=$(unit_environment "$load") || die "cannot parse the environment for $id; verify its ATO_HOME before upgrading"
    home=$(jq -r --arg home "$manager_home" 'if has("HOME") then .HOME else $home end' <<< "$parsed")
    path=$(jq -r --arg path "$manager_state" 'if has("ATO_HOME") then .ATO_HOME else $path end' <<< "$parsed")
    require_home "$id" "$home" "$path"
}
unit_main_home() {
    local unit=$1 pid exe item home= path= current
    pid=$(systemctl --user show -p MainPID --value "$unit") || return 1
    [[ $pid =~ ^[0-9]+$ ]] || return 1
    [[ $pid != 0 ]] || return 0
    exe=$(readlink "/proc/$pid/exe") || return 1
    [[ $exe == "$(pinned_launcher "$cli")" || $exe == "$(pinned_launcher "$hook")" ]] || return 1
    [[ -r /proc/$pid/environ ]] || return 1
    while IFS= read -r -d '' item; do
        case $item in HOME=*) home=${item#*=} ;; ATO_HOME=*) path=${item#*=} ;; esac
    done < "/proc/$pid/environ" || return 1
    current=$(systemctl --user show -p MainPID --value "$unit") || return 1
    [[ $current == "$pid" && $(readlink "/proc/$pid/exe") == "$exe" ]] || return 1
    [[ $(state_path "$home" "$path") == "$state_home" ]]
}
add_unit() {
    local unit=$1 explicit=$2 command_line launch_path state environment overrides pid exe
    local unit_pattern='^([a-zA-Z0-9_@.:-]|\\x[0-9a-fA-F]{2})+\.service$'
    [[ $os == Linux && $unit =~ $unit_pattern && $unit != -* ]] || die "expected a systemd user service: $unit"
    state=$(systemctl --user show -p ActiveState --value "$unit") || die "cannot query $unit"
    [[ $state != inactive && $state != failed ]] || return 0
    command_line=$(systemctl --user show -p ExecStart --value "$unit") || die "cannot inspect $unit"
    launch_path=${command_line#\{ path=}
    launch_path=${launch_path%% ;*}
    if ! same_launcher "$launch_path"; then
        pid=$(systemctl --user show -p MainPID --value "$unit") || die "cannot inspect main process for $unit"
        exe=
        if [[ $pid =~ ^[1-9][0-9]*$ ]]; then exe=$(readlink "/proc/$pid/exe") || exe=; fi
        if (( explicit )) || pinned_only "$launch_path" || same_launcher "$exe" || pinned_only "$exe" ||
            [[ $command_line == *"$cli"* || $command_line == *"$hook"* ||
               $command_line == *"$pinned_cli"* || $command_line == *"$pinned_hook"* ]]; then
            die "$unit uses an unverified wrapper or pinned path; unload it and reconcile its launcher and ATO_HOME before upgrading"
        fi
        return 0
    fi
    [[ $command_line != *'} ; { path='* ]] || die "cannot establish a single launcher for $unit"
    [[ $state == active ]] || die "$unit is $state; retry after it settles"
    (( ! no_services )) || die "$unit is active; remove --no-services and select the correct instance"
    # These settings can change the state directory at next start. The current
    # PID's environment alone cannot establish what a restart would inherit.
    overrides=$(systemctl --user show -p EnvironmentFiles -p UnsetEnvironment -p PAMName -p RootDirectory -p RootImage -p ExecStartPre -p User --value "$unit") ||
        die "cannot inspect execution environment for $unit"
    [[ -z ${overrides//$'\n'/} ]] ||
        die "cannot verify restart ATO_HOME for $unit (environment file or execution override); coordinate it manually"
    environment=$(systemctl --user show -p Environment --value "$unit") || die "cannot inspect state home for $unit"
    unit_home "$unit" "$environment"
    unit_main_home "$unit" || die "cannot verify live executable and ATO_HOME for $unit; inspect the process and unit before upgrading"
    add_service "$unit" "" yes
}

# A serve process can spend its entire PID stability interval validating Git
# repositories before it opens a listener. Inspect the owning process.
agent_listening() {
    local record=$1 pid=$2 arg launcher=0 server=0 next_uds=0 uds=
    while IFS= read -r arg; do
        if (( server )); then
            if (( next_uds )); then uds=$arg; next_uds=0; continue; fi
            case $arg in --uds|-uds) next_uds=1 ;; --uds=*|-uds=*) uds=${arg#*=} ;; esac
        elif (( launcher )); then
            [[ $arg == serve ]] || return 0
            server=1
        elif same_launcher "$arg"; then launcher=1; fi
    done <<< "$(agent_arguments "$record")"
    (( server )) || return 0
    if [[ -n $uds ]]; then
        lsof -nP -a -p "$pid" -U -Fn | grep -Fx "n$uds" >/dev/null
    else
        lsof -nP -a -p "$pid" -iTCP -sTCP:LISTEN -Fp >/dev/null
    fi
}

unit_action() {
    local action=$1 i=$2 target record rc pid birth now pass stable=0 previous= stop_passes=350 exit_timeout
    if [[ $os == Darwin ]]; then
        target=$domain/${service_ids[i]}
        if [[ $action == stop ]]; then
            pid=${service_pids[i]}
            birth=${service_births[i]}
            if record=$(agent_record "$target"); then
                pid=$(agent_pid "$record")
                birth=
                if [[ -n $pid ]]; then birth=$(process_birth "$pid") || return 1; fi
                service_pids[i]=$pid
                service_births[i]=$birth
                exit_timeout=$(agent_field "$record" 'exit timeout')
                if [[ $exit_timeout =~ ^[1-9][0-9]{0,3}$ ]]; then stop_passes=$(( (exit_timeout+5)*10 )); fi
                launchctl bootout "$target" || return 1
            else
                rc=$?
                [[ $rc == 3 ]] || return 1
            fi
            for ((pass=0;pass<stop_passes;pass++)); do
                now=
                if [[ -n $birth ]]; then
                    if now=$(process_birth "$pid"); then :; else
                        rc=$?
                        [[ $rc == 3 ]] || return 1
                    fi
                fi
                if agent_record "$target" >/dev/null; then :; else
                    rc=$?
                    if [[ $rc == 3 && ( -z $now || $now != "$birth" ) ]]; then return 0; fi
                fi
                sleep 0.1
            done
            return 1
        fi
        if record=$(agent_record "$target"); then :; else
            rc=$?
            [[ $rc == 3 ]] || return 1
            # A signal can arrive after bootout and before the exit witness.
            # Wait for the recorded predecessor before starting a replacement.
            unit_action stop "$i" || return 1
            service_pids[i]=
            service_births[i]=
            launchctl bootstrap "$domain" "${service_files[i]}" || return 1
        fi
        for ((pass=0;pass<50;pass++)); do
            if record=$(agent_record "$target"); then
                if [[ ${service_running[i]} == no ]]; then
                    case $(agent_field "$record" state) in
                        'not running'|waiting|running)
                            service_pids[i]=$(agent_pid "$record")
                            if [[ -n ${service_pids[i]} ]]; then
                                service_births[i]=$(process_birth "${service_pids[i]}") || return 1
                            fi
                            return 0 ;;
                    esac
                fi
                pid=$(agent_pid "$record")
                if [[ -n $pid && $(agent_field "$record" state) == running ]] && birth=$(process_birth "$pid"); then
                    service_pids[i]=$pid
                    service_births[i]=$birth
                    if [[ $pid/$birth != "$previous" ]]; then stable=0; fi
                    previous=$pid/$birth
                    if (( ++stable >= 10 )) && agent_listening "$record" "$pid"; then return 0; fi
                else
                    stable=0
                fi
            fi
            sleep 0.2
        done
        printf 'ATO upgrade: %s did not become ready. Check its launchd logs and repository volume access for the service executable.\n' "$target" >&2
        return 1
    fi
    if [[ $action == stop ]]; then
        systemctl --user stop "${service_ids[i]}" &&
            [[ $(systemctl --user show -p ActiveState --value "${service_ids[i]}") == inactive &&
               $(systemctl --user show -p MainPID --value "${service_ids[i]}") == 0 ]]
    else
        systemctl --user start "${service_ids[i]}" &&
            systemctl --user is-active --quiet "${service_ids[i]}" &&
            unit_main_home "${service_ids[i]}"
    fi
}

restore_launchers() {
    local n name saved
    for ((n=${#changed[@]}-1;n>=0;n--)); do
        name=${changed[n]}
        saved=$lock/old-$name
        if [[ -L $saved || -f $saved ]]; then
            cp -pP "$saved" "$lock/restore-$name" &&
                mv -f "$lock/restore-$name" "$bindir/$name" || return 1
            if [[ -L $saved ]]; then
                [[ -L $bindir/$name && $(readlink "$saved") == "$(readlink "$bindir/$name")" ]] || return 1
            else
                cmp -s "$saved" "$bindir/$name" || return 1
            fi
        else
            [[ -f $lock/absent-$name ]] && rm -f "$bindir/$name" || return 1
        fi
    done
}
restore_skill() {
    (( skill_touched )) || return 0
    if [[ -d $skill_lock/old ]]; then
        if [[ -e $skill_target ]]; then mv "$skill_target" "$skill_lock/discard" || return 1; fi
        mv "$skill_lock/old" "$skill_target"
    elif (( skill_had_old )); then
        [[ -d $skill_target && -d $skill_lock/new ]]
    elif [[ -d $skill_target ]]; then
        mv "$skill_target" "$skill_lock/discard"
    fi
}
finish() {
    local rc=$? n failed=0 snapshot
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    if (( locked && !committed && rc != 0 )); then
        if (( opening )); then
            run_json "$cli" system drain --mode drain >/dev/null && verified_drained "$cli" || failed=1
        fi
        # Stop anything started on the candidate before restoring the launchers.
        for ((n=${#started[@]}-1;n>=0;n--)); do unit_action stop "${started[n]}" || failed=1; done
        if (( observer_started )); then
            run_json "$cli" system observer-stop >/dev/null &&
                snapshot=$(runtime "$cli") && [[ $(observer_state <<< "$snapshot") == stopped ]] || failed=1
        fi
        if (( ! failed )); then
            restore_skill || failed=1
            restore_launchers || failed=1
        fi
        if (( ! failed )); then
            for ((n=${#stopped[@]}-1;n>=0;n--)); do unit_action start "${stopped[n]}" || failed=1; done
            if (( old_observer )); then
                run_json "$cli" system observer-start >/dev/null &&
                    snapshot=$(runtime "$cli") && [[ $(observer_state <<< "$snapshot") == live ]] || failed=1
            fi
        fi
        if (( restore_admission && ! failed )); then
            run_json "$cli" system drain --mode open >/dev/null &&
                snapshot=$(runtime "$cli") && [[ $(admission <<< "$snapshot") == open ]] || failed=1
        fi
    fi
    if (( failed )); then
        printf 'ATO upgrade: recovery incomplete. Reconcile admission, services and backups in %s before retrying.\n' "$lock" >&2
        if (( skill_locked )); then printf 'Skill recovery files: %s\n' "$skill_lock" >&2; fi
    else
        if (( skill_locked )); then rm -rf -- "$skill_lock" || failed=1; fi
        if (( locked && !failed )); then rm -rf -- "$lock" || failed=1; fi
        if (( failed )); then
            printf 'ATO upgrade: could not clean up upgrade locks; inspect %s.\n' "$lock" >&2
            if (( rc == 0 )); then rc=1; fi
        elif (( committed )); then
            printf 'Activated %s in %s\n' "$version" "$bindir"
        fi
    fi
    exit "$rc"
}
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
if ! mkdir "$lock"; then
    die "existing upgrade lock $lock; inspect its actions file, launchers, service PIDs and 'ato system runtime-status' to determine whether handover is running or interrupted"
fi
locked=1

while (($#)); do
    if [[ $1 == --no-services ]]; then no_services=1; shift; continue; fi
    (($# >= 2)) && [[ -n $2 ]] || die "missing argument to $1"
    case $1 in
        --closeout) closeout=$2 ;;
        --closeout-sha256) closeout_sha=$2 ;;
        --launch-agent) requested_agents+=("$2") ;;
        --user-unit) requested_units+=("$2") ;;
        --skills-source) skill_source=$2 ;;
        --skills-dir) skills_dir=$2 ;;
        *) die "unknown service option: $1" ;;
    esac
    shift 2
done
[[ $os == Darwin || $os == Linux ]] || die "unsupported service host: $os"
[[ $os == Darwin || ${#requested_agents[@]} == 0 ]] || die '--launch-agent requires macOS'
[[ $os == Linux || ${#requested_units[@]} == 0 ]] || die '--user-unit requires Linux'
(( ! no_services || (${#requested_agents[@]} == 0 && ${#requested_units[@]} == 0) )) ||
    die '--no-services cannot be combined with explicit services'
[[ ( -z $skill_source && -z $skills_dir ) || ( -n $skill_source && -n $skills_dir ) ]] ||
    die 'skill source and destination must be specified together'
[[ ( -z $closeout && -z $closeout_sha ) || ( -n $closeout && $closeout_sha =~ ^[0-9a-f]{64}$ ) ]] ||
    die 'supply both --closeout FILE and --closeout-sha256 SHA256'
state_home=$(state_path "$HOME" "${ATO_HOME:-}") || die 'set ATO_HOME to the absolute instance directory'
remember "state home: $state_home"
pinned_cli=$(pinned_launcher "$cli")
pinned_hook=$(pinned_launcher "$hook")
existing=0
if [[ -e $cli || -L $cli || -e $hook || -L $hook || -e $state_home/v2/ato.db ||
      -e $state_home/tasks.db || -e $state_home/v2/tasks.db ]]; then existing=1; fi
if (( existing || ${#requested_agents[@]} || ${#requested_units[@]} )); then
    command -v jq >/dev/null || die 'upgrading an installed instance or selecting services requires jq'
fi
if [[ $os == Darwin ]]; then
    if (( existing || ${#requested_agents[@]} )); then
        headless=0
        if domain_record=$(launchctl print "$domain" 2>&1); then :
        elif [[ $domain_record == *"Could not find domain"* ]] || (( no_services )); then headless=1
        else die 'cannot inventory launchd login domain; verify its jobs or use --no-services for a verified standalone instance'; fi
        if (( ! headless )); then
            login_home=$(account_home) || login_home=
            domain_home=$(launchctl getenv HOME 2>/dev/null) || domain_home=
            domain_state=$(launchctl getenv ATO_HOME 2>/dev/null) || domain_state=
            if [[ -z $domain_home ]]; then domain_home=$login_home; fi
        fi
        for file in "${requested_agents[@]}"; do add_agent "$file" 1; done
        if (( ! headless )); then
            for file in "$HOME"/Library/LaunchAgents/*.plist; do
                [[ -f $file ]] || continue
                add_agent "$file" 0
            done
            if [[ -n $login_home && $login_home != "$HOME" ]]; then
                for file in "$login_home"/Library/LaunchAgents/*.plist; do
                    [[ -f $file ]] || continue
                    add_agent "$file" 0
                done
            fi
        fi
    fi
elif (( existing || ${#requested_units[@]} )); then
    if units=$(systemctl --user list-units --type=service --all --full --plain --no-legend --no-pager); then
        manager_home=
        manager_state=
        if [[ -n $units || ${#requested_units[@]} != 0 ]]; then
            manager_environment=$(systemctl --user show-environment) || die 'cannot query systemd manager environment'
            while IFS= read -r line; do
                case $line in
                    HOME=*|ATO_HOME=*)
                        value=${line#*=}
                        if [[ $value == "'"*"'" ]]; then value=${value:1:${#value}-2}; fi
                        [[ $value != *"'"* && $value != *'"'* && $value != *'\'* ]] ||
                            die 'cannot parse systemd manager HOME or ATO_HOME'
                        case $line in HOME=*) manager_home=$value ;; ATO_HOME=*) manager_state=$value ;; esac ;;
                esac
            done <<< "$manager_environment"
            if [[ -z $manager_home ]]; then manager_home=$(account_home) || manager_home=; fi
        fi
        for unit in "${requested_units[@]}"; do add_unit "$unit" 1; done
        while read -r unit _; do
            [[ -n $unit ]] || continue
            add_unit "$unit" 0
        done <<< "$units"
    elif (( ! no_services )); then
        die 'cannot inventory systemd user services; restore the user bus or use --no-services after verifying no services use the launchers'
    fi
fi

[[ -x $cli || ( $existing == 0 && ${#service_ids[@]} == 0 ) ]] ||
    die "existing launchers or state need the previous CLI at $cli for handover"

for name in ato ato-webhook; do
    path=$bindir/$name
    [[ ! -e $path || -f $path ]] || die "unexpected destination: $path"
    [[ ! -L $path || -f $path ]] || die "dangling launcher: $path"
    if [[ -f $path ]]; then cp -pP "$path" "$lock/old-$name"; else touch "$lock/absent-$name"; fi
done
install -m 0755 "$candidate" "$lock/new-ato"
install -m 0755 "$webhook" "$lock/new-ato-webhook"

if [[ -n $skills_dir ]]; then
    skill_source=$(cd -P "$skill_source" && pwd) || die 'cannot resolve skill source'
    mkdir -p "$skills_dir"
    skills_dir=$(cd -P "$skills_dir" && pwd)
    skill_target=$skills_dir/ato
    if [[ -d $skill_target && $(cd -P "$skill_target" && pwd) == "$skill_source" ]]; then
        skills_dir=
    else
        case $skill_target/ in "$bindir/"*) die 'skill destination must be outside the launcher directory' ;; esac
        case $bindir/ in "$skill_target/"*) die 'launcher directory must be outside the skill destination' ;; esac
        [[ ! -L $skill_target && ( ! -e $skill_target || -d $skill_target ) ]] || die "unsafe skill destination: $skill_target"
        skill_items=(templates scripts)
        if [[ -e $skill_source/SKILL.md || -L $skill_source/SKILL.md || -e $skill_source/references || -L $skill_source/references ]]; then
            [[ -f $skill_source/SKILL.md && ! -L $skill_source/SKILL.md ]] || die 'invalid skill manifest'
            [[ -d $skill_source/references && ! -L $skill_source/references ]] || die 'invalid skill references'
            skill_items+=(SKILL.md references)
        fi
        for item in templates scripts; do
            [[ -d $skill_source/$item && ! -L $skill_source/$item ]] || die "skill source is missing $item"
        done
        skill_lock=$skills_dir/.ato-skill-upgrade.lock
        mkdir "$skill_lock" || die "skill upgrade is active or requires reconciliation: $skill_lock"
        skill_locked=1
        if [[ -d $skill_target ]]; then
            skill_had_old=1
            cp -pR "$skill_target" "$skill_lock/new"
        else mkdir "$skill_lock/new"; fi
        rm -rf -- "$skill_lock/new/SKILL.md" "$skill_lock/new/references" "$skill_lock/new/templates" "$skill_lock/new/scripts"
        for item in "${skill_items[@]}"; do
            cp -pR "$skill_source/$item" "$skill_lock/new/$item"
            find "$skill_lock/new/$item" -type f -exec chmod 0644 {} +
        done
        remember "skill backup: $skill_lock"
    fi
fi

if [[ -x $cli ]]; then
    before=$(runtime "$cli") || die 'cannot inspect old runtime'
    original=$(admission <<< "$before") || die 'cannot establish old admission state'
    observer_state <<< "$before" >/dev/null || die 'cannot establish old Observer state'
    check_idle "$before" || die 'active or unresolved work, or incomplete runtime evidence; reconcile it before retrying'
    remember "original admission: $original"
    if [[ $original == open ]]; then
        restore_admission=1
        remember 'draining'
        run_json "$cli" system drain --mode drain >/dev/null || die 'failed to drain old runtime'
    fi
    verified_drained "$cli" || die 'old runtime did not drain cleanly'
    for ((i=0;i<${#service_ids[@]};i++)); do
        stopped+=("$i")
        remember "stopping ${service_ids[i]}"
        unit_action stop "$i" || die "failed to unload ${service_ids[i]}"
    done
    after=$(runtime "$cli") || die 'cannot inspect old Observer'
    observed=$(observer_state <<< "$after") || die 'cannot inspect old Observer'
    if [[ $observed == live ]]; then
        old_observer=1
        remember 'stopping Observer'
        run_json "$cli" system observer-stop >/dev/null || die 'failed to stop old Observer'
    fi
    after=$(runtime "$cli") || die 'cannot verify old Observer'
    [[ $(observer_state <<< "$after") == stopped ]] || die 'old Observer still live'
    verified_drained "$cli" || die 'old runtime no longer quiescent'
fi

for name in ato ato-webhook; do
    changed+=("$name")
    remember "replacing $name"
    mv -f "$lock/new-$name" "$bindir/$name"
done
[[ $("$cli" --version) == "$version" ]] && cmp -s "$candidate" "$cli" && cmp -s "$webhook" "$hook" ||
    die 'installed launchers differ from the candidates'
if [[ -e $lock/old-ato || -L $lock/old-ato ]]; then
    verified_drained "$cli" || die 'new runtime cannot verify drained state'
fi
if (( skill_locked )); then
    skill_touched=1
    remember 'replacing skill'
    if (( skill_had_old )); then mv "$skill_target" "$skill_lock/old"; fi
    mv "$skill_lock/new" "$skill_target"
fi
for ((n=${#stopped[@]}-1;n>=0;n--)); do
    i=${stopped[n]}
    started+=("$i")
    remember "starting ${service_ids[i]}"
    unit_action start "$i" || die "failed to restart ${service_ids[i]}"
done
if ((old_observer)); then
    observer_started=1
    remember 'starting Observer'
    run_json "$cli" system observer-start >/dev/null
    after=$(runtime "$cli")
    [[ $(observer_state <<< "$after") == live ]] || die 'new Observer not ready'
fi
if ((restore_admission)); then
    verified_drained "$cli" || die 'new runtime changed before reopening admission'
    opening=1
    remember 'opening admission'
    run_json "$cli" system drain --mode open >/dev/null
    after=$(runtime "$cli")
    [[ $(admission <<< "$after") == open ]] || die 'new runtime did not reopen admission'
fi
committed=1
