#!/usr/bin/env bash
# Activate a staged pair of verified/built binaries for one local ATO instance.
set -eo pipefail
export LC_ALL=C
umask 077
die() { printf 'ATO upgrade: %s\n' "$*" >&2; exit 1; }
signed_launcher_present() {
    local dir=$1 name report
    if [[ -e $dir/.ato-macos-local-sign.keychain-db || -L $dir/.ato-macos-local-sign.keychain-db ]]; then return 0; fi
    for name in ato ato-webhook; do
        [[ -f $dir/$name ]] || continue
        report=$(codesign --display --verbose=2 "$dir/$name" 2>&1) || continue
        if grep -Fxq "Identifier=io.github.aias00.$name" <<< "$report"; then return 0; fi
    done
    return 1
}
if [[ $# == 1 && $1 == --supports-macos-local-sign ]]; then exit 0; fi
if [[ $# == 1 && $1 == --supports-env-wrapper ]]; then exit 0; fi
if [[ $# == 2 && $1 == --has-macos-local-sign ]]; then
    [[ -e $2/.ato-macos-local-sign || -L $2/.ato-macos-local-sign ]] || signed_launcher_present "$2"
    exit "$?"
fi
[[ $# -ge 3 ]] || die 'usage: activate.sh NEW_ATO NEW_WEBHOOK BIN_DIR [--macos-local-sign] [--launch-agent PLIST [--env-wrapper EXEC --confirm-wrapper-homes] | --user-unit UNIT | --no-services] [--closeout FILE --closeout-sha256 SHA256] ...'
candidate=$1
webhook=$2
bindir=$3
shift 3
[[ -n $bindir && -x $candidate && -x $webhook ]] || die 'candidate executables are missing'
mkdir -p "$bindir"
requested_bindir=$bindir
bindir=$(cd -P "$bindir" && pwd)
cli=$bindir/ato
previous_cli=$cli
hook=$bindir/ato-webhook
lock=$bindir/.ato-upgrade.lock
migration_from=0
migration_attempted=0
workflow_migration_pending=0
upgrade_backup=
old_observer=0
restore_admission=0
observer_started=0
opening=0
committed=0
locked=0
skill_locked=0
skill_touched=0
skill_had_old=0
wrapper_dir=
definition_paths=()
applied_definitions=()
changed=()
stopped=()
started=()
service_ids=()
service_files=()
service_running=()
service_pids=()
service_births=()
requested_agents=()
env_wrapper=
confirm_wrapper_homes=0
wrapped_agent=
requested_units=()
skill_source=
skills_dir=
no_services=0
local_sign=0
sign_unlocked=0
closeout=
closeout_sha=
saved_review=0
os=$(uname -s)
domain=gui/$(id -u)
run_json() { "$@" | jq -es 'select(length == 1 and .[0].ok == true) | .[0].data'; }
# Early embedded CLIs only reported controller inventory. Recover the local
# observer from a read-only candidate preflight bound to the same admission.
runtime_evidence() {
    local snapshot=$1 proof
    if jq -e 'has("Observer") and .Observer == null and (.Document.node_protocol == 2) and
        (.Draining | type == "boolean") and .Document.maintenance.draining == .Draining' <<< "$snapshot" >/dev/null; then
        proof=$(run_json "$candidate" system upgrade-preflight) || return 1
        printf '%s\n' "$snapshot" "$proof" | jq -es '
            select(length == 2 and .[1].Document.node_protocol == 2 and
                .[1].Draining == .[0].Draining and (.[1].Observer | type == "object")) |
            .[0] + {Observer: .[1].Observer}'
    else
        printf '%s\n' "$snapshot"
    fi
}
runtime() {
    local snapshot
    snapshot=$(run_json "$1" system runtime-status) && runtime_evidence "$snapshot"
}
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
local_schema() {
    run_json "$1" system upgrade-snapshot --source-status |
        jq -er --argjson opening "$opening" '
            select(.draining == true or ($opening == 1 and .draining == false)) |
            .schema | numbers | select(. == 7 or . == 8 or . == 9)'
}
migrate_local() {
    local actual
    run_json "$1" system migrate --target local --confirm | jq -e '.local == 9' >/dev/null &&
        actual=$(local_schema "$1") && [[ $actual == 9 ]]
}
# The snapshot normalizes both supported layouts to v2. A read-only preflight
# can open an older workflow ledger, but the new scheduler needs version 4.
migrate_workflows() {
    run_json "$1" system migrate --target parent --confirm | jq -e '.parent == 4' >/dev/null
}
rehearse_migration() (
    local directory=$1 original=$2 proof
    shift 2
    cp -R "$directory/source" "$directory/trial" || return 1
    export ATO_HOME="$directory/trial"
    run_json "$candidate" system drain-legacy --target local --confirm >/dev/null || return 1
    migrate_local "$candidate" || return 1
    if [[ -f $ATO_HOME/v2/ato-workflows.db ]]; then
        migrate_workflows "$candidate" || return 1
    fi
    if (( saved_review )) && proof=$(run_json "$candidate" system upgrade-preflight); then :
    else proof=$(run_json "$candidate" system upgrade-preflight "$@") || return 1; fi
    # The trial is drained to migrate it; report admission from its source.
    jq --argjson original "$original" '.Draining = $original' <<< "$proof"
)

# A run may finish at any point. Across the admission fence the set can
# shrink, but a new run or a different executor cannot inherit an earlier check.
handover_runs=null
check_handover() {
    local snapshot=$1 proof= response directory ready=0 next info schema source_draining
    local -a review_args=()
    if [[ -n $closeout ]]; then review_args=(--closeout "$closeout" --sha256 "$closeout_sha"); fi
    # Prefer the ordinary gate when a previous review is on file. Reuse its
    # independently pinned digest only if current history actually needs it.
    if (( saved_review )); then
        if response=$("$candidate" system upgrade-preflight); then ready=1
        elif ! jq -e '.error.code == "LOCAL_SCHEMA_MISMATCH"' <<< "$response" >/dev/null &&
            response=$("$candidate" system upgrade-preflight "${review_args[@]}"); then ready=1; fi
    elif response=$("$candidate" system upgrade-preflight "${review_args[@]}"); then ready=1; fi
    if (( !ready )); then
        if ! jq -e '.ok == false and .error.code == "LOCAL_SCHEMA_MISMATCH"' <<< "$response" >/dev/null; then
            jq -r 'select(.ok == false) | "ATO upgrade preflight: " + .error.code + " " + .error.message' <<< "$response" >&2
            return 1
        fi
        if (( migration_attempted )); then return 1; fi
        if [[ -n $wrapped_agent ]]; then
            printf 'ATO upgrade: the selected node needs compatible local state. Follow the node maintenance procedure before retrying.\n' >&2
            return 1
        fi
        directory=${upgrade_backup:-}
        if [[ -z $directory ]]; then directory=$(mktemp -d "$lock/rehearsal.XXXXXXXX") || return 1; fi
        info=$(run_json "$candidate" system upgrade-snapshot "$directory/source") || return 1
        schema=$(jq -er '.schema | numbers | select(. == 7 or . == 8)' <<< "$info") || return 1
        source_draining=$(jq -er '.draining | booleans | tostring' <<< "$info") || return 1
        # Pin the source across online rehearsal, drain and the final backup.
        [[ $migration_from == 0 || $migration_from == "$schema" ]] || return 1
        migration_from=$schema
        proof=$(rehearse_migration "$directory" "$source_draining" "${review_args[@]}") || return 1
        rm -rf -- "$directory/trial" || return 1
        if [[ -z $upgrade_backup ]]; then rm -rf -- "$directory" || return 1; fi
    elif (( migration_from && !migration_attempted )); then
        return 1
    fi
    if [[ -z $proof ]]; then
        proof=$(jq -es 'select(length == 1 and .[0].ok == true) | .[0].data' <<< "$response") || return 1
    fi
    [[ $(admission <<< "$proof") == "$(admission <<< "$snapshot")" ]] || return 1
    # Pipe both reports to jq. Large inventories can exceed the OS limit on
    # individual argv strings.
    next=$(printf '%s\n' "$proof" "$snapshot" "$handover_runs" | jq -ces --arg reviewed "$closeout_sha" --argjson migrate "$migration_from" '
        def empty_list: type == "array" and length == 0;
        def incidents: (.Unresolved + (.historical_unresolved // .HistoricalUnresolved // [])) | sort;
        def executors:
            [.ActiveRuns[]? | [.Binding.Task.ID, .Binding.RunID, .Executor.PID, .Executor.Birth]] | sort;
        .[0] as $new | .[1] as $old | .[2] as $previous |
        ($new | executors) as $current |
        select(
        ($new.ActiveRuns | type == "array") and ($new.PendingCommands | empty_list) and
        ($current | all(.[0] and .[1] and (.[2] | type == "number" and . > 1) and (.[3] | type == "string" and length > 0))) and
        ($current == ([$new.run_owners[]? | select(.runtime.Current == true and .runtime.State == "witnessed") |
            [.task_id,.run_id,.runtime.Process.PID,.runtime.Process.Birth]] | sort)) and
        ($migrate == 0 or (($old.ActiveRuns // []) + $current | empty_list)) and
        ($previous == null or ($current - $previous | empty_list)) and
        ($new.Unresolved | type == "array" and (length == 0 or $reviewed != "")) and
        (if $old | has("Draining") then
            ($old | has("ActiveRuns") and has("PendingCommands") and has("Unresolved")) and
            ($old.ActiveRuns == null or ($old.ActiveRuns | type == "array")) and
            ($current - ($old | executors) | empty_list) and
            ($old.PendingCommands == null or ($old.PendingCommands | empty_list)) and
            ($old.Unresolved == null or ($old | incidents) == ($new | incidents))
         else $old.quiescent == true and ($current | empty_list) and ($new.Unresolved | empty_list) end))
        | $current') || return 1
    handover_runs=$next
}
verified_handover() {
    local snapshot
    snapshot=$(runtime "$1") &&
        [[ $(admission <<< "$snapshot") == "$2" ]] && check_handover "$snapshot"
}

# ATO starts executors in their own sessions. launchd stops the service
# process group, whereas systemd can terminate an entire cgroup across sessions.
check_service_isolation() {
    local i=$1 id=${service_ids[$1]} pid pids main mode group membership pgid path
    [[ $handover_runs != '[]' ]] || return 0
    pids=$(jq -er '.[][2]' <<< "$handover_runs") || return 1
    if [[ $os == Linux ]]; then
        main=$(systemctl --user show -p MainPID --value "$id") || return 1
        mode=$(systemctl --user show -p KillMode --value "$id") || return 1
        if [[ $mode != process ]]; then
            group=$(systemctl --user show -p ControlGroup --value "$id") || return 1
            [[ $group == /* && $group != / ]] || return 1
        fi
    else
        main=${service_pids[i]}
    fi
    while read -r pid; do
        [[ $pid != "$main" ]] || return 1
        if [[ $os == Darwin ]]; then
            pgid=$(ps -p "$pid" -o pgid=) || return 1
            [[ ${pgid// /} == "$pid" ]] || return 1
        elif [[ $mode != process ]]; then
            membership=$(sed -nE 's/^[0-9]+:(name=systemd)?:([/].*)$/\2/p' "/proc/$pid/cgroup") || return 1
            [[ -n $membership ]] || return 1
            while IFS= read -r path; do
                [[ $path != "$group" && $path != "$group/"* ]] || return 1
            done <<< "$membership"
        fi
    done <<< "$pids"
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

# Pin both fingerprints of the same certificate DER to the launcher directory.
# Keep the private key separate from the user's existing signing identities.
sign_record=$bindir/.ato-macos-local-sign
keychain=$sign_record.keychain-db
sha256_bytes() {
    local digest
    digest=$(shasum -a 256 < "$1") || return 1
    printf '%s\n' "${digest%% *}"
}
sha1_bytes() {
    local digest
    digest=$(shasum -a 1 < "$1") || return 1
    printf '%s\n' "${digest%% *}"
}
signing_path() {
    local path=$1 kind=$2 info owner mode links acl
    [[ ! -L $path ]] || return 1
    if [[ $kind == directory ]]; then [[ -d $path ]] || return 1
    else [[ -f $path && -O $path ]] || return 1; fi
    info=$(stat -f '%u %Mp%Lp %l' "$path") || return 1
    read -r owner mode links <<< "$info"
    [[ $mode =~ ^[0-7]{3,4}$ ]] || return 1
    if [[ $kind == directory ]]; then
        [[ $owner == 0 || $owner == "$EUID" ]] || return 1
        # A root-owned sticky temporary directory protects its owned children.
        (( (8#$mode & 022) == 0 || (owner == 0 && (8#$mode & 01000)) )) || return 1
    else
        [[ $links == 1 ]] && (( (8#$mode & 022) == 0 )) || return 1
        # macOS can store the encrypted login keychain as 0644.
        [[ $kind == login ]] || (( (8#$mode & 077) == 0 )) || return 1
    fi
    acl=$(ls -lde "$path") || return 1
    ! grep -Eq '^[[:space:]]*[0-9]+: .* allow([[:space:]]|$)' <<< "$acl"
}
signing_directory() {
    local path=$1
    while [[ -n $path ]]; do
        signing_path "$path" directory || return 1
        path=${path%/*}
    done
}
# security -i reads a command from stdin. Reject quotes, escapes and control
# characters instead of interpolating arbitrary paths into its command syntax.
check_wallet() {
    local path
    for path in "$wallet" "$keychain"; do
        [[ ${#path} -le 768 && $path != *'"'* && $path != *"'"* && $path != *'\'* && ! $path =~ [[:cntrl:]] ]] ||
            die 'unsupported character in local signing path'
    done
    [[ $wallet == "$sign_home/"* ]] &&
        [[ $(cd -P "${wallet%/*}" && pwd) == "${wallet%/*}" ]] &&
        signing_directory "${wallet%/*}" && signing_path "$wallet" login ||
        die 'the original user keychain is missing or unsafe'
}
read_signing_identity() {
    local format extra
    signing_path "$sign_record" file || die 'unsafe local signing record; restore the original private record'
    {
        IFS= read -r format && IFS= read -r sign_sha1 && IFS= read -r sign_sha256 &&
            IFS= read -r wallet && ! IFS= read -r extra && [[ -z $extra ]]
    } < "$sign_record" || die 'damaged local signing record; restore it from backup'
    [[ $format == ato-macos-local-sign-1 && $sign_sha1 =~ ^[0-9a-f]{40}$ && $sign_sha256 =~ ^[0-9a-f]{64}$ ]] ||
        die 'invalid local signing record; restore it from backup'
    # Bash read skips NUL bytes. Require the exact record format on disk.
    cmp -s "$sign_record" <(printf '%s\n' "$format" "$sign_sha1" "$sign_sha256" "$wallet") ||
        die 'invalid local signing record; restore it from backup'
    check_wallet
    signing_path "$keychain" file || die 'missing or unsafe ATO keychain; restore the original file'
    unlock_signing_keychain
    sign_unlocked=1
}
create_signing_identity() {
    wallet=$(security default-keychain -d user) || die 'cannot find the user default keychain'
    wallet=$(sed -n 's/^[[:space:]]*"\([^"]*\)"[[:space:]]*$/\1/p' <<< "$wallet")
    check_wallet
    cat > "$lock/signing.cnf" <<'OPENSSL'
[req]
distinguished_name = dn
x509_extensions = code_signing
prompt = no
[dn]
CN = ATO Local Code Signing
[code_signing]
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature
extendedKeyUsage = critical,codeSigning
subjectKeyIdentifier = hash
OPENSSL
    # The key is transient inside the 0700 upgrade lock. Import it with
    # an app-specific ACL, then remove the PEM before handover.
    openssl req -new -x509 -newkey rsa:3072 -nodes -sha256 -days 3650 -config "$lock/signing.cnf" \
        -keyout "$lock/identity.pem" -out "$lock/cert.pem" || die 'cannot generate local signing identity'
    openssl x509 -in "$lock/cert.pem" -outform DER -out "$lock/cert.der" || die 'cannot encode local signing certificate'
    sign_sha1=$(sha1_bytes "$lock/cert.der")
    sign_sha256=$(sha256_bytes "$lock/cert.der")
    [[ $sign_sha1 =~ ^[0-9a-f]{40}$ && $sign_sha256 =~ ^[0-9a-f]{64}$ ]] ||
        die 'cannot fingerprint local signing certificate'
    cat "$lock/cert.pem" >> "$lock/identity.pem"
    initialize_signing_keychain
    sign_unlocked=1
    printf '%s\n' ato-macos-local-sign-1 "$sign_sha1" "$sign_sha256" "$wallet" > "$lock/sign-record"
    mv -f "$lock/sign-record" "$sign_record"
}

# Pass a random per-installation password only over stdin. Never ask for the
# user's login password or apply a partition list to an existing keychain.
initialize_signing_keychain() (
    set +x
    set +a
    unset pass
    pass=$(openssl rand -hex 32)
    [[ $pass =~ ^[0-9a-f]{64}$ && ! -e $keychain && ! -L $keychain ]] ||
        die 'cannot create a new ATO keychain; check for an incomplete enrollment'
    printf 'create-keychain -p %s "%s"\n' "$pass" "$keychain" | security -i >/dev/null 2>&1 ||
        die 'cannot create the dedicated ATO keychain'
    trap 'security delete-keychain "$keychain" >/dev/null 2>&1 || :' EXIT
    signing_path "$keychain" file || die 'unsafe ATO keychain'
    security import "$lock/identity.pem" -k "$keychain" -t agg -f pemseq -x -T /usr/bin/codesign >/dev/null ||
        die 'cannot import the local signing identity'
    rm -f "$lock/identity.pem"
    printf 'set-key-partition-list -S apple-tool:,apple: -t private -s -k %s "%s"\n' "$pass" "$keychain" |
        security -i >/dev/null 2>&1 || die 'cannot enable codesign for the dedicated ATO key'
    printf 'add-generic-password -s io.github.aias00.ato.signing -a %s -T /usr/bin/security -w %s "%s"\n' \
        "$sign_sha256" "$pass" "$wallet" | security -i >/dev/null 2>&1 ||
        die 'cannot save the ATO keychain password in the user keychain'
    trap - EXIT
)
unlock_signing_keychain() (
    set +x
    set +a
    unset pass
    pass=$(security find-generic-password -s io.github.aias00.ato.signing -a "$sign_sha256" -w "$wallet") &&
        [[ $pass =~ ^[0-9a-f]{64}$ ]] &&
        printf 'unlock-keychain -p %s "%s"\n' "$pass" "$keychain" | security -i >/dev/null 2>&1 ||
        die 'cannot unlock the original ATO keychain; check access to the user keychain'
)
sign_launcher() {
    local name=$1 path=$lock/new-$1 identifier="io.github.aias00.$1" requirement
    requirement="identifier \"$identifier\" and certificate leaf = H\"$sign_sha1\""
    codesign --force --sign "$sign_sha1" --keychain "$keychain" --identifier "$identifier" \
        --requirements "=designated => $requirement" --timestamp=none "$path" ||
        die "cannot sign $name with the pinned local identity; check the original keychain and codesign access"
    codesign --verify --strict --test-requirement "=$requirement" "$path" &&
        codesign --display --extract-certificates="$lock/$name-cert-" "$path" &&
        [[ $(sha256_bytes "$lock/$name-cert-0") == "$sign_sha256" ]] ||
        die "strict local signature verification failed for $name"
}
prepare_local_signing() {
    if [[ -e $sign_record || -L $sign_record ]]; then
        local_sign=1
    elif signed_launcher_present "$bindir"; then
        # An installed signature can still identify an enrolled directory
        # after the record has been lost. Do not enroll a replacement key.
        die 'local signing record is missing; restore it from backup'
    fi
    (( local_sign )) || return 0
    (( EUID != 0 )) || die 'use local signing as the owning user without sudo'
    [[ -O $bindir && ! -L ${requested_bindir%/} ]] && signing_directory "$bindir" ||
        die 'local signing requires a secure, user-owned launcher directory'
    sign_home=$(cd -P "$HOME" && pwd) || die 'cannot resolve the user home for local signing'
    [[ -f $candidate && ! -L $candidate && -f $webhook && ! -L $webhook ]] &&
        cmp -s "$candidate" "$lock/new-ato" && cmp -s "$webhook" "$lock/new-ato-webhook" ||
        die 'staged launchers must match regular, non-symlink candidates before signing'
    if [[ -e $sign_record || -L $sign_record ]]; then read_signing_identity
    else create_signing_identity; fi
    sign_launcher ato
    sign_launcher ato-webhook
    security lock-keychain "$keychain" || die "cannot lock the ATO keychain"
    sign_unlocked=0
    signed_cli=$(sha256_bytes "$lock/new-ato")
    signed_hook=$(sha256_bytes "$lock/new-ato-webhook")
    candidate=$lock/new-ato
}
installed_pair_matches() {
    if (( local_sign )); then
        [[ -f $cli && ! -L $cli && -f $hook && ! -L $hook &&
            $(sha256_bytes "$cli") == "$signed_cli" && $(sha256_bytes "$hook") == "$signed_hook" ]]
    else
        cmp -s "$candidate" "$cli" && cmp -s "$webhook" "$hook"
    fi
}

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
    awk -v key="$2" -v fallback="${3:-}" '
        NR>1 && NF && !seen {match($0, /^[[:blank:]]*/); indent=substr($0,1,RLENGTH); seen=1}
        seen && index($0,indent key)==1 {
            value=substr($0,length(indent key)+1)
            if (sub(/^[[:blank:]]+=[[:blank:]]?/, "", value)) {print value; found=1; exit}
        }
        END {if (!found && fallback != "") print fallback}' <<< "$1"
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
# Idle login jobs that do not mention ATO are outside this upgrade. Inspect
# literal commands and readable wrappers as text; never source or run them.
mentions_ato_command() {
    awk '!/^[[:space:]]*#/ && /(^|[^[:alnum:]_.-])ato(-go|-webhook)?([[:space:]"\047;&|<>()]|$)/ {found=1} END {exit !found}'
}
shell_uses_ato() {
    local args=$1 arg pid
    if mentions_ato_command <<< "$args"; then return 0; fi
    arg=$(sed -n '2p' <<< "$args")
    if [[ $arg == /* && -f $arg && -r $arg ]] && mentions_ato_command < "$arg"; then return 0; fi
    pid=$(agent_pid "$2")
    if [[ -n $pid ]]; then
        lsof -nP -a -p "$pid" -d txt -Fn 2>/dev/null | grep -Fx -e "n$pinned_cli" -e "n$pinned_hook" >/dev/null
        return $?
    fi
    return 1
}
# 0: a known launcher, 1: unrelated, 2: executable location unresolved.
loaded_launcher() {
    local program args arg workdir
    local agent_command_path agent_wrapper_home agent_wrapper_state agent_script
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
            if shell_uses_ato "$args" "$1"; then return 2; fi
            return 1 ;;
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
    if same_launcher "$agent_command_path" || pinned_only "$agent_command_path" || uses_launcher "$args"; then return 0; fi
    if [[ -f $agent_command_path && -r $agent_command_path ]] &&
        head -c 2 "$agent_command_path" | grep -Fx '#!' >/dev/null &&
        mentions_ato_command < "$agent_command_path"; then return 2; fi
    return 1
}
# Index service origins once. launchctl records may include credentials; only
# write label and original plist path to the private activation directory.
index_agent_origins() {
    local labels label record origin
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
    : > "$lock/agent-origins"
    while IFS= read -r label; do
        [[ -n $label ]] || continue
        if ! record=$(agent_record "$domain/$label"); then continue; fi
        origin=$(agent_field "$record" path)
        if [[ $origin == /* && ! $origin =~ [[:cntrl:]] ]]; then
            printf '%s\t%s\n' "$label" "$origin" >> "$lock/agent-origins"
        elif uses_launcher "$(agent_arguments "$record")"; then
            die "loaded $label references an ATO launcher but has no restartable service definition"
        fi
    done <<< "$labels"
}
inspect_agent_origin() {
    local file=$1 declared_label=$2 checked_label=${3:-} label origin record rc
    [[ -f $lock/agent-origins ]] || index_agent_origins
    while IFS=$'\t' read -r label origin; do
        [[ $label != "$checked_label" && ( $origin == "$file" || $origin -ef $file ) ]] || continue
        if record=$(agent_record "$domain/$label"); then :
        else rc=$?; [[ $rc == 3 ]] && continue; die "cannot query loaded job $label for $file"; fi
        if loaded_launcher "$record" "$domain/$label"; then
            if [[ -z $declared_label ]]; then die "loaded $label uses this launcher but $file has no usable label"; fi
            die "loaded $label uses this launcher but $file now declares $declared_label"
        elif [[ $? == 2 ]]; then die "cannot establish whether $file belongs to a loaded ATO LaunchAgent"; fi
    done < "$lock/agent-origins"
}
# Recognize the literal exec wrappers installed for local ATO services. Keep
# their environment and arguments intact; inspect assignments without sourcing them.
wrapper_launcher() {
    local script=$1 line source target= pattern
    [[ -f $script && ! -L $script && -O $script && $(head -c 9 "$script") == '#!/bin/sh' ]] || return 1
    while IFS= read -r line || [[ -n $line ]]; do
        case $line in ''|'#'*) continue ;; esac
        [[ -z $target ]] || return 1
        case $line in
            'set -eu'|'set -e'|'set -u'|'set -a'|'set +a'|'umask 077') ;;
            '. '*)
                source=${line#'. '}; source=${source#\"}; source=${source%\"}
                [[ $source == /* && -f $source && ! -L $source && -r $source ]] || return 1
                # Only data assignments; reject shell code and home overrides.
                LC_ALL=C awk '/^[[:space:]]*(#|$)/ {next}
                    /^(export )?(HOME|ATO_HOME)=/ {exit 1}
                    !/^(export )?[A-Za-z_][A-Za-z_0-9]*=[A-Za-z0-9._:\/@%+=,-]*$/ &&
                    !/^(export )?[A-Za-z_][A-Za-z_0-9]*="[^"$`\\]*"$/ &&
                    !/^(export )?[A-Za-z_][A-Za-z_0-9]*=\047[^\047]*\047$/ {exit 1}' "$source" || return 1 ;;
            'exec '*)
                pattern='^exec ("(/[^"$`\\]+)"|(/[-a-zA-Z0-9_./]+))([[:space:]]|$)'
                [[ $line =~ $pattern ]] || return 1
                target=${BASH_REMATCH[2]:-${BASH_REMATCH[3]}}
                local literal_exec='^exec [-A-Za-z0-9_./:=" ,]+$'
                [[ $line =~ $literal_exec ]] || return 1 ;;
            *) return 1 ;;
        esac
    done < "$script"
    [[ -n $target ]] && { same_launcher "$target" || pinned_only "$target"; } || return 1
    printf '%s\n' "$target"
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
    agent_script=
    local wrapped
    if [[ $agent_command_path == /* ]] && ! same_launcher "$agent_command_path" && ! pinned_only "$agent_command_path" &&
        wrapped=$(wrapper_launcher "$agent_command_path"); then
        agent_script=$agent_command_path
        agent_command_path=$wrapped
    fi
    [[ -n $agent_command_path ]]
}
agent_plist_fields() {
    local file=$1 key type value config='{}'
    # Other keys may hold plist dates or data that cannot be converted to JSON.
    for key in Label Program ProgramArguments UserName RootDirectory WorkingDirectory EnvironmentVariables.HOME EnvironmentVariables.ATO_HOME EnvironmentVariables.CODEX_HOME \
        KeepAlive RunAtLoad StartInterval StartCalendarInterval WatchPaths QueueDirectories Sockets MachServices; do
        type=$(plutil -type "$key" "$file" 2>/dev/null) || continue
        case $key:$type in
            ProgramArguments:array)
                value=$(plutil -extract "$key" json -expect array -o - "$file" 2>/dev/null) || value='{}' ;;
            KeepAlive:dictionary)
                value=$(plutil -extract "$key" json -expect dictionary -o - "$file" 2>/dev/null) || return 1 ;;
            KeepAlive:bool|RunAtLoad:bool)
                value=$(plutil -extract "$key" raw -expect bool -o - "$file" 2>/dev/null) || return 1 ;;
            StartInterval:*|StartCalendarInterval:*|WatchPaths:*|QueueDirectories:*|Sockets:*|MachServices:*)
                value=true ;;
            Label:string|Program:string|UserName:string|RootDirectory:string|WorkingDirectory:string|EnvironmentVariables.*:string)
                value=$(plutil -extract "$key" raw -expect string -n -o - "$file" 2>/dev/null | jq -Rs .) || return 1 ;;
            *) value='{}' ;;
        esac
        config=$(jq -c --arg key "$key" --argjson value "$value" 'setpath($key | split("."); $value)' <<< "$config") || return 1
    done
    printf '%s\n' "$config"
}

stage_definition() {
    local file=$1 config=$2 declared=$3 script=$4 stable=$cli path index slot=${5:-} old new entry args
    if [[ -z $slot && $(realpath "$declared") == "$pinned_hook" ]]; then stable=$hook; fi
    path=$file
    for entry in "${definition_paths[@]}"; do [[ $entry != "$path" ]] || return 0; done
    [[ -f $path && ! -L $path && -O $path && -w $path ]] || die "cannot update owned ATO service definition $path"
    index=${#definition_paths[@]}; old=$lock/definition-$index.old; new=$lock/definition-$index.new
    cp -p "$path" "$old" && cp -p "$old" "$new" || die "cannot back up $path"
    if [[ -n $script ]]; then
        # A wrapper can be shared by another instance. Bind just this plist
        # to a private copy with the same environment and fixed arguments.
        local literal_path='^/[-a-zA-Z0-9_./ ]+$'
        [[ $stable =~ $literal_path ]] || die "unsupported launcher path in shell wrapper"
        if [[ -z $wrapper_dir ]]; then
            mkdir -p "$state_home/service-launchers"
            wrapper_dir=$(mktemp -d "$state_home/service-launchers/upgrade.XXXXXXXX")
        fi
        awk -v old="$declared" -v new="$stable" '
            /^exec / {tail=substr($0,6); n=length(old)
                if (substr(tail,1,n+2)=="\"" old "\"") n+=2
                else if(substr(tail,1,n)!=old) exit 1
                print "exec \"" new "\"" substr(tail,n+1); replaced++; next}
            {print} END {if(replaced!=1) exit 1}' "$script" > "$wrapper_dir/start-$index" || die "cannot update $script"
        chmod 0700 "$wrapper_dir/start-$index"
        stable=$wrapper_dir/start-$index
        declared=$script
    fi
    if [[ -z $slot ]]; then
        if [[ $(jq -r '.Program // empty' <<< "$config") == "$declared" ]]; then
            plutil -replace Program -string "$stable" "$new"
        fi
        slot=$(jq -r --arg old "$declared" '(.ProgramArguments // []) | index($old) // empty' <<< "$config")
    fi
    if [[ -n $slot ]]; then
        # Replacing a numeric key path can insert an array element on macOS.
        args=$(jq -ce --argjson slot "$slot" --arg stable "$stable" '.ProgramArguments | .[$slot] = $stable' <<< "$config") ||
            die "cannot stage launcher arguments for $path"
        plutil -replace ProgramArguments -json "$args" "$new" || die "cannot update launcher arguments in $path"
    fi
    cmp -s "$new" "$old" && die "unchanged pinned launcher in $path"
    definition_paths+=("$path")
}
swap_definition() {
    local i=$1 from=$2 to=$3 path=${definition_paths[$1]} tmp
    cmp -s "$path" "$lock/definition-$i.$to" && return 0
    cmp -s "$path" "$lock/definition-$i.$from" || return 1
    tmp=$(mktemp "${path%/*}/.ato-launch.XXXXXXXX") || return 1
    cp -p "$lock/definition-$i.$to" "$tmp" && mv -f "$tmp" "$path" || { rm -f "$tmp"; return 1; }
}
# Probe only the three path variables through the explicitly trusted wrapper.
# Its private config stays with the wrapper. A NUL separator preserves empty
# values and prevents multiline values from being mistaken for other keys.
probe_wrapper_homes() {
    local config=$1 workdir=$2 home=$3 state=$4 codex=$5
    local -a names=(HOME="$home")
    if [[ -n $state ]]; then names+=(ATO_HOME="$state"); fi
    if [[ -n $codex ]]; then names+=(CODEX_HOME="$codex"); fi
    (cd -P "$workdir" && env -i "${names[@]}" \
        "$env_wrapper" "$config" /bin/sh -c 'printf "%s\0" "$HOME" "$ATO_HOME" "$CODEX_HOME"') 2>/dev/null |
        jq -Rse --arg home "$HOME" --arg state "${ATO_HOME:-}" --arg codex "${CODEX_HOME:-}" '
            split("\u0000") |
            . == [$home, $state, $codex, ""] and
            (.[0:3] | all(startswith("/") and (test("[[:cntrl:]]") | not)))' >/dev/null
}

agent_uses_executable() {
    local real
    real=$(realpath "$2") || return 1
    lsof -nP -a -p "$1" -d txt -Fn 2>/dev/null | grep -Fx "n$real" >/dev/null
}

# node serve keeps this lease open while bound. Match its file descriptor
# by inode so the check works through aliases such as /var and /private/var.
agent_uses_node_state() {
    local state=$state_home/v2 witness
    if [[ ! -e $state/ato.db && -e $state_home/tasks.db ]]; then state=$state_home; fi
    witness=$state/cluster-node/service.lock
    [[ -f $witness && ! -L $witness ]] &&
        lsof -nP -a -p "$1" -Ff "$witness" 2>/dev/null |
        awk '/^f[0-9]+$/ {found=1} END {exit !found}'
}

verify_wrapped_agent() {
    local file=$1 label=$2 config=$3 record=$4 wrapper_config target pid birth real workdir
    jq -e --arg wrapper "$env_wrapper" '
        (.Program // $wrapper) == $wrapper and
        (.ProgramArguments | type == "array" and .[0] == $wrapper and .[3:5] == ["node","serve"] and
            all(type == "string" and length > 0 and (test("^[[:space:]]|[[:cntrl:]]") | not)))' <<< "$config" >/dev/null ||
        die "expected $label to run the declared wrapper as EXEC CONFIG ATO node serve ..."
    wrapper_config=$(jq -r '.ProgramArguments[1]' <<< "$config")
    target=$(jq -r '.ProgramArguments[2]' <<< "$config")
    [[ $wrapper_config == /* && -f $wrapper_config && -r $wrapper_config && $target == /* && -f $target && -x $target ]] ||
        die "expected a readable absolute wrapper config and an executable absolute ATO path for $label"
    [[ $(agent_field "$record" program) == "$env_wrapper" && $(agent_field "$record" path) == "$file" &&
        $(agent_arguments "$record") == "$(jq -r '.ProgramArguments[]' <<< "$config")" ]] ||
        die "loaded definition for $label differs from $file; reload the intended definition before upgrading"
    # launchctl omits the working directory when the job uses the default (/).
    # Relative role arguments must resolve from the same directory after reload.
    workdir=$(jq -er 'if has("WorkingDirectory") then .WorkingDirectory else "/" end |
        strings | select(startswith("/") and (test("[[:cntrl:]]") | not))' <<< "$config") &&
        [[ $workdir == "$(agent_field "$record" 'working directory' /)" && -d $workdir && -x $workdir ]] ||
        die "cannot verify WorkingDirectory for $label; reload the intended definition and verify node readiness before upgrading"
    real=$(realpath "$target") || die "cannot resolve the old ATO path for $label"
    if [[ -e $cli || -L $cli ]]; then
        [[ $cli -ef $target ]] || die "$label uses a different ATO binary from $cli; select the matching launcher directory or a dedicated empty one"
    fi
    [[ $("$target" --version) == 'ato '* ]] || die "cannot verify the old ATO version for $label"
    jq -e '.RunAtLoad == true or .KeepAlive == true or (.KeepAlive | type == "object" and length > 0)' <<< "$config" >/dev/null ||
        die "$label needs RunAtLoad or KeepAlive for automatic activation; follow the node maintenance procedure for this job"
    pid=$(agent_pid "$record")
    [[ $pid =~ ^[1-9][0-9]*$ && $(agent_field "$record" state) == running ]] &&
        birth=$(process_birth "$pid") ||
        die "$label has no running node PID; start it with the intended configuration and verify it is ready before upgrading"
    agent_uses_executable "$pid" "$real" ||
        die "cannot verify the running executable for $label; reconcile the loaded process before upgrading"
    probe_wrapper_homes "$wrapper_config" "$workdir" "$(agent_env "$record" HOME || printf '%s' "$login_home")" \
        "$(agent_env "$record" ATO_HOME)" "$(agent_env "$record" CODEX_HOME)" &&
    probe_wrapper_homes "$wrapper_config" "$workdir" \
        "$(jq -r --arg default "$domain_home" '.EnvironmentVariables.HOME // $default' <<< "$config")" \
        "$(jq -r --arg default "$domain_state" '.EnvironmentVariables.ATO_HOME // $default' <<< "$config")" \
        "$(jq -r --arg default "$domain_codex" '.EnvironmentVariables.CODEX_HOME // $default' <<< "$config")" ||
        die "cannot verify HOME, ATO_HOME and CODEX_HOME for $label; match the install environment to the wrapper and confirm it can exec the HOME probe"
    agent_uses_node_state "$pid" && [[ $(process_birth "$pid") == "$birth" ]] ||
        die "cannot verify the live ATO_HOME for $label from its node service lock; verify lsof access and reload the node with the intended configuration before retrying"
    # Both probes run the current wrapper config. The service lock witnesses
    # ATO_HOME, but launchd cannot report the HOME or CODEX_HOME set by exec.
    (( confirm_wrapper_homes )) ||
        die "confirm the running $label uses the current wrapper configuration's HOME and CODEX_HOME, or reload it with that configuration and verify readiness. Then rerun with --confirm-wrapper-homes"
    previous_cli=$target
    pinned_cli=$real
    wrapped_agent=$file
    inspect_agent_origin "$file" "$label" "$label"
    if [[ $target != "$cli" ]]; then
        cp -p "$real" "$lock/old-wrapped-ato" || die "cannot back up the old ATO for $label"
        stage_definition "$file" "$config" "$target" "" 2
    fi
    add_service "$label" "$file" yes "$pid" "$birth"
}

add_loaded_agent() {
    local file=$1 label=$2 config=$3 record=$4 pid birth running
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
        # The candidate can repair a service that was already crash-looping.
        # Require the same PID and listener readiness as a healthy KeepAlive job.
        running=yes
    fi
    add_service "$label" "$file" "$running" "$pid" "$birth"
}

add_agent() {
    local file=$1 explicit=$2 config label record rc program declared loaded home path cfg_home cfg_path args arg relevant=0 script= was_pinned=0
    local agent_command_path agent_wrapper_home agent_wrapper_state agent_script
    local -a argv loaded_argv
    [[ $os == Darwin && $file == /* && -f $file ]] || die "expected an absolute LaunchAgent plist: $file"
    if (( ! explicit )) && [[ -n $wrapped_agent && $file -ef $wrapped_agent ]]; then return 0; fi
    if ! config=$(plutil -convert json -o - "$file" 2>/dev/null); then
        (( ! explicit )) || [[ -n $env_wrapper ]] || die "cannot inspect $file"
        config=$(agent_plist_fields "$file") || config='{}'
    fi
    args=$(jq -r 'objects | ([.Program] + (.ProgramArguments | arrays // []))[] | strings' <<< "$config")
    if uses_launcher "$args"; then relevant=1
    elif wrapper_launcher "$(jq -r '.Program // .ProgramArguments[0] // empty' <<< "$config")" >/dev/null; then relevant=1; fi
    if ! label=$(jq -er 'objects | .Label | strings | select(length > 0 and (test("[/[:cntrl:]]") | not))' <<< "$config"); then
        (( ! explicit )) || die "cannot read a usable LaunchAgent label from $file"
        inspect_agent_origin "$file" ""
        (( ! relevant )) || die "cannot read a usable LaunchAgent label from $file"
        return
    fi
    if (( explicit )) && [[ ! $label =~ ^[a-zA-Z0-9._-]+$ ]]; then
        die "invalid LaunchAgent label in $file"
    fi
    if (( headless )); then
        [[ -z $env_wrapper ]] || die 'load the selected LaunchAgent in the current GUI domain before using --env-wrapper'
        return 0
    fi
    if record=$(agent_record "$domain/$label"); then :
    else
        rc=$?
        if (( rc == 3 )); then
            if (( explicit )) && [[ -n $env_wrapper ]]; then die "load $label in $domain before using --env-wrapper"; fi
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
    if (( explicit )) && [[ -n $env_wrapper ]]; then
        verify_wrapped_agent "$file" "$label" "$config" "$record"
        return
    fi
    program=$(jq -er '.Program // .ProgramArguments[0] | strings' <<< "$config") || die "missing program for $label"
    args=$(jq -r '(.ProgramArguments // [])[1:][]' <<< "$config")
    argv=()
    while IFS= read -r arg; do argv+=("$arg"); done <<< "$args"
    agent_command "$program" "${argv[@]}" || die "cannot resolve launcher for $label"
    declared=$agent_command_path
    script=$agent_script
    if pinned_only "$declared"; then was_pinned=1; fi
    (( was_pinned )) || same_launcher "$declared" ||
        die "cannot verify the launcher and ATO_HOME for $label; select a compatible wrapper with --launch-agent and --env-wrapper or reconcile the startup definition"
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
    # An immutable release used only by a separate instance is unaffected.
    if (( was_pinned && !explicit )) && [[ $(state_path "$home" "$path") != "$state_home" ]]; then return 0; fi
    require_home "$label" "$home" "$path"
    # Reloading also uses the configuration on disk and the current domain defaults.
    path=$(jq -r '.EnvironmentVariables.ATO_HOME // empty' <<< "$config")
    if [[ -n $cfg_path ]]; then path=${cfg_path#*=}
    elif ! jq -e '.EnvironmentVariables | objects | has("ATO_HOME")' <<< "$config" >/dev/null; then path=$domain_state; fi
    home=$(jq -r '.EnvironmentVariables.HOME // empty' <<< "$config")
    if [[ -n $cfg_home ]]; then home=${cfg_home#*=}
    elif ! jq -e '.EnvironmentVariables | objects | has("HOME")' <<< "$config" >/dev/null; then home=$domain_home; fi
    require_home "$label after reload" "$home" "$path"
    if (( was_pinned )); then stage_definition "$file" "$config" "$declared" "$script"; fi
    add_loaded_agent "$file" "$label" "$config" "$record"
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
    local record=$1 pid=$2 wrapped_target=$3 arg launcher=0 server=0 next_uds=0 uds=
    local script command_line pattern args
    script=$(agent_field "$record" program)
    args=$(agent_arguments "$record")
    if [[ -n $wrapped_target ]]; then
        [[ $script == "$env_wrapper" && $(sed -n '3p' <<< "$args") == "$wrapped_target" ]] &&
            agent_uses_executable "$pid" "$wrapped_target" && agent_uses_node_state "$pid" || return 1
        server=1
        args=$(sed '1,5d' <<< "$args")
    elif [[ $script == /* ]] && wrapper_launcher "$script" >/dev/null; then
        command_line=$(awk '/^exec / {print}' "$script")
        pattern='^exec ("[^"]+"|[^ ]+) serve( |$)'
        [[ $command_line =~ $pattern ]] || return 0
        server=1
        pattern='[[:space:]]--?uds(=|[[:space:]]+)("([^"]+)"|([^[:space:]]+))'
        if [[ $command_line =~ $pattern ]]; then uds=${BASH_REMATCH[3]:-${BASH_REMATCH[4]}}; fi
    fi
    while IFS= read -r arg; do
        if (( server )); then
            if (( next_uds )); then uds=$arg; next_uds=0; continue; fi
            case $arg in --uds|-uds) next_uds=1 ;; --uds=*|-uds=*) uds=${arg#*=} ;; esac
        elif (( launcher )); then
            [[ $arg == serve ]] || return 0
            server=1
        elif same_launcher "$arg"; then launcher=1; fi
    done <<< "$args"
    (( server )) || return 0
    if [[ -n $uds ]]; then
        lsof -nP -a -p "$pid" -U -Fn | grep -Fx "n$uds" >/dev/null
    else
        lsof -nP -a -p "$pid" -iTCP -sTCP:LISTEN -Fp >/dev/null
    fi
}

wait_for_agent() {
    local target=$1 i=$2 wrapped_target=$3 record pid birth pass stable=0 previous=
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
                if (( ++stable >= 10 )) && agent_listening "$record" "$pid" "$wrapped_target"; then return 0; fi
            else
                stable=0
            fi
        fi
        sleep 0.2
    done
    printf 'ATO upgrade: %s did not become ready. Check its launchd logs and repository volume access for the service executable.\n' "$target" >&2
    return 1
}

unit_action() {
    local action=$1 i=$2 target record rc pid birth now pass stop_passes=350 exit_timeout
    local wrapped_target= bootstrapped=0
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
        if [[ ${service_files[i]} == "$wrapped_agent" ]]; then wrapped_target=${3:-$cli}; fi
        if agent_record "$target" >/dev/null; then :; else
            rc=$?
            [[ $rc == 3 ]] || return 1
            # A signal can arrive after bootout and before the exit witness.
            # Wait for the recorded predecessor before starting a replacement.
            unit_action stop "$i" || return 1
            service_pids[i]=
            service_births[i]=
            launchctl bootstrap "$domain" "${service_files[i]}" || return 1
            bootstrapped=1
        fi
        if [[ $action == retry && ${service_running[i]} == yes ]]; then
            # A failed bootstrap can leave the job unloaded. Once a retry
            # loads it, give its automatic start time to become ready.
            if (( bootstrapped )) && wait_for_agent "$target" "$i" "$wrapped_target"; then return 0; fi
            launchctl kickstart "$target" >/dev/null 2>&1 || :
        fi
        # During rollback a bare return can inherit the EXIT trap's original
        # failure even when the restored service is ready (Bash 5).
        wait_for_agent "$target" "$i" "$wrapped_target"
        return "$?"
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

start_service() {
    local i=$1 expected_cli=${2:-$cli}
    if unit_action start "$i" "$expected_cli"; then return 0; fi
    printf 'ATO upgrade: retrying service %s.\n' "${service_ids[i]}" >&2
    unit_action retry "$i" "$expected_cli"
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
# Once a schema change commits, the new runtime owns the live ledgers.
# Service setup and admission changes can be retried without replaying work.
finish_migrated_runtime() {
    local n id state snapshot unavailable=0
    installed_pair_matches || return 1
    # The two ledgers commit separately. Retry only the idempotent second
    # migration if its receipt was lost or the first commit was interrupted.
    if (( workflow_migration_pending )); then
        migrate_workflows "$cli" || return 1
    fi
    snapshot=$(runtime "$cli") && state=$(admission <<< "$snapshot") || return 1
    if [[ $state == draining ]]; then check_handover "$snapshot" || return 1
    elif (( !restore_admission || !opening )); then return 1; fi
    for ((n=${#stopped[@]}-1;n>=0;n--)); do
        id=${stopped[n]}
        start_service "$id" || unavailable=1
    done
    if (( old_observer )); then
        snapshot=$(runtime "$cli") || return 1
        if [[ $(observer_state <<< "$snapshot") != live ]]; then
            run_json "$cli" system observer-start >/dev/null || return 1
            snapshot=$(runtime "$cli") && [[ $(observer_state <<< "$snapshot") == live ]] || return 1
        fi
    fi
    snapshot=$(runtime "$cli") && state=$(admission <<< "$snapshot") || return 1
    if [[ $state == draining ]]; then
        check_handover "$snapshot" || return 1
        if (( restore_admission )); then
            run_json "$cli" system drain --mode open >/dev/null &&
                snapshot=$(runtime "$cli") && [[ $(admission <<< "$snapshot") == open ]] || return 1
        fi
    elif (( !restore_admission )); then return 1; fi
    if (( unavailable )); then
        printf 'ATO upgrade: local CLI admission is %s; a service manager has not confirmed readiness.\n' "$(admission <<< "$snapshot")" >&2
        return 1
    fi
}

finish() {
    local rc=$? n i failed=0 snapshot source_schema
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    if (( sign_unlocked )); then
        security lock-keychain "$keychain" || printf 'ATO upgrade: lock the dedicated ATO keychain before retrying.\n' >&2
    fi
    if (( migration_attempted && !committed && rc != 0 )); then
        if ! source_schema=$(local_schema "$cli"); then
            failed=1
        elif [[ $source_schema == 9 ]]; then
            printf 'ATO upgrade: migration committed; completing service recovery with the new version.\n' >&2
            if finish_migrated_runtime; then committed=1; rc=0; else failed=1; fi
        elif [[ $source_schema != "$migration_from" ]]; then
            # Only the exact original version permits restoring the old owner.
            failed=1
        fi
    fi
    if (( locked && !failed && !committed && rc != 0 )); then
        if (( opening )); then
            run_json "$cli" system drain --mode drain >/dev/null && verified_handover "$cli" draining || failed=1
        fi
        # Newly admitted work may belong to a candidate service. Leave that
        # service in place if we could not re-establish the handover fence.
        if (( !failed )); then
            for ((n=${#started[@]}-1;n>=0;n--)); do unit_action stop "${started[n]}" || failed=1; done
        fi
        if (( observer_started && !failed )); then
            run_json "$cli" system observer-stop >/dev/null &&
                snapshot=$(runtime "$cli") && [[ $(observer_state <<< "$snapshot") == stopped ]] || failed=1
        fi
        if (( ! failed )); then
            for ((n=${#applied_definitions[@]}-1;n>=0;n--)); do swap_definition "${applied_definitions[n]}" new old || failed=1; done
            restore_skill || failed=1
            restore_launchers || failed=1
        fi
        if (( ! failed )); then
            for ((n=${#stopped[@]}-1;n>=0;n--)); do
                i=${stopped[n]}
                if [[ -n $wrapped_agent && ${service_files[i]} == "$wrapped_agent" ]]; then
                    start_service "$i" "$previous_cli" || failed=1
                else
                    unit_action start "$i" || failed=1
                fi
            done
            if (( old_observer )); then
                run_json "$previous_cli" system observer-start >/dev/null &&
                    snapshot=$(runtime "$previous_cli") && [[ $(observer_state <<< "$snapshot") == live ]] || failed=1
            fi
        fi
        if (( restore_admission && ! failed )); then
            run_json "$previous_cli" system drain --mode open >/dev/null &&
                snapshot=$(runtime "$previous_cli") && [[ $(admission <<< "$snapshot") == open ]] || failed=1
        fi
    fi
    if (( failed )); then
        printf 'ATO upgrade: recovery incomplete. Reconcile admission, services and backups in %s before retrying.\n' "$lock" >&2
        if (( skill_locked )); then printf 'Skill recovery files: %s\n' "$skill_lock" >&2; fi
    else
        if [[ -n $wrapper_dir ]] && (( !committed )); then rm -rf -- "$wrapper_dir" || failed=1; fi
        if (( skill_locked )); then rm -rf -- "$skill_lock" || failed=1; fi
        if (( locked && !failed )); then rm -rf -- "$lock" || failed=1; fi
        if (( failed )); then
            printf 'ATO upgrade: could not clean up upgrade locks; inspect %s.\n' "$lock" >&2
            if (( rc == 0 )); then rc=1; fi
        elif (( committed )); then
            if [[ -n $closeout && $saved_review == 0 && -d $state_home && -f $closeout ]]; then
                local review_tmp absolute_review
                if absolute_review=$(realpath "$closeout") && review_tmp=$(mktemp "$state_home/.upgrade-review.XXXXXXXX") &&
                    jq -n --arg file "$absolute_review" --arg sha "$closeout_sha" '{file:$file,sha256:$sha}' > "$review_tmp" &&
                    mv -f "$review_tmp" "$review_record"; then :
                else printf 'ATO upgrade: could not retain the reviewed closeout for the next upgrade.\n' >&2; fi
            fi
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
    if [[ $1 == --macos-local-sign ]]; then local_sign=1; shift; continue; fi
    if [[ $1 == --confirm-wrapper-homes ]]; then confirm_wrapper_homes=1; shift; continue; fi
    (($# >= 2)) && [[ -n $2 ]] || die "missing argument to $1"
    case $1 in
        --closeout) closeout=$2 ;;
        --closeout-sha256) closeout_sha=$2 ;;
        --launch-agent) requested_agents+=("$2") ;;
        --env-wrapper)
            [[ -z $env_wrapper ]] || die 'supply --env-wrapper once'
            env_wrapper=$2 ;;
        --user-unit) requested_units+=("$2") ;;
        --skills-source) skill_source=$2 ;;
        --skills-dir) skills_dir=$2 ;;
        *) die "unknown service option: $1" ;;
    esac
    shift 2
done
[[ $os == Darwin || $os == Linux ]] || die "unsupported service host: $os"
[[ $os == Darwin || $local_sign == 0 ]] || die '--macos-local-sign requires macOS'
[[ $os == Darwin || ${#requested_agents[@]} == 0 ]] || die '--launch-agent requires macOS'
[[ $os == Linux || ${#requested_units[@]} == 0 ]] || die '--user-unit requires Linux'
(( ! no_services || (${#requested_agents[@]} == 0 && ${#requested_units[@]} == 0) )) ||
    die '--no-services cannot be combined with explicit services'
(( ! confirm_wrapper_homes )) || [[ -n $env_wrapper ]] || die '--confirm-wrapper-homes requires --env-wrapper'
if [[ -n $env_wrapper ]]; then
    [[ $os == Darwin && ${#requested_agents[@]} == 1 ]] || die '--env-wrapper requires one explicit --launch-agent on macOS'
    [[ $env_wrapper == /* && -f $env_wrapper && -x $env_wrapper ]] || die '--env-wrapper requires an absolute executable path'
fi
[[ ( -z $skill_source && -z $skills_dir ) || ( -n $skill_source && -n $skills_dir ) ]] ||
    die 'skill source and destination must be specified together'
[[ ( -z $closeout && -z $closeout_sha ) || ( -n $closeout && $closeout_sha =~ ^[0-9a-f]{64}$ ) ]] ||
    die 'supply both --closeout FILE and --closeout-sha256 SHA256'
version=$("$candidate" --version) || die 'candidate version could not be verified'
[[ $version == 'ato '* ]] || die 'candidate version could not be verified'
state_home=$(state_path "$HOME" "${ATO_HOME:-}") || die 'set ATO_HOME to the absolute instance directory'
review_record=$state_home/upgrade-closeout.json
if [[ -z $closeout && -f $review_record && ! -L $review_record && -O $review_record ]]; then
    if closeout=$(jq -er '.file | strings | select(startswith("/"))' "$review_record") &&
        closeout_sha=$(jq -er '.sha256 | strings | select(test("^[0-9a-f]{64}$"))' "$review_record"); then
        saved_review=1
    else closeout=; closeout_sha=; fi
fi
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
            domain_codex=
            if [[ -n $env_wrapper ]]; then domain_codex=$(launchctl getenv CODEX_HOME 2>/dev/null) || domain_codex=; fi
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

[[ -x $previous_cli || ( $existing == 0 && ${#service_ids[@]} == 0 ) ]] ||
    die "existing launchers or state need the previous CLI at $cli for handover"
had_predecessor=0
if [[ -x $previous_cli ]]; then had_predecessor=1; fi

for name in ato ato-webhook; do
    path=$bindir/$name
    [[ ! -e $path || -f $path ]] || die "unexpected destination: $path"
    [[ ! -L $path || -f $path ]] || die "dangling launcher: $path"
    if [[ -f $path ]]; then cp -pP "$path" "$lock/old-$name"; else touch "$lock/absent-$name"; fi
done
install -m 0755 "$candidate" "$lock/new-ato"
install -m 0755 "$webhook" "$lock/new-ato-webhook"
if [[ $os == Darwin ]]; then prepare_local_signing; fi
if (( local_sign )); then
    [[ $("$candidate" --version) == "$version" ]] || die 'signed candidate version could not be verified'
fi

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

if (( had_predecessor )); then
    # A restored database may still open on the old CLI but be refused by
    # the candidate. Repair eligible files before testing either runtime.
    if [[ -f $state_home/v2/ato.db || -f $state_home/tasks.db ]] &&
        run_json "$candidate" system upgrade-permissions --confirm | jq -e '.repaired_files > 0' >/dev/null; then
        remember 'repaired private ledger modes'
    fi
    if response=$("$previous_cli" system runtime-status); then
        before=$(jq -es 'select(length == 1 and .[0].ok == true) | .[0].data' <<< "$response") || die 'invalid old runtime report'
    elif jq -e '.error.code == "FORBIDDEN"' <<< "$response" >/dev/null; then
        die 'old runtime still reports FORBIDDEN after checking private database file permissions; check ownership and OS access for this instance'
    else die 'cannot inspect old runtime'; fi
    before=$(runtime_evidence "$before") || die 'cannot establish old Observer evidence'
    original=$(admission <<< "$before") || die 'cannot establish old admission state'
    observer_state <<< "$before" >/dev/null || die 'cannot establish old Observer state'
    check_handover "$before" || die 'incompatible execution, unresolved work or incomplete runtime evidence; reconcile it before retrying'
    remember "original admission: $original"
    handover_admission=draining
    if [[ -n $wrapped_agent ]]; then
        # The controller has already paused dispatch. The node has no local drain operation.
        handover_admission=$original
    elif [[ $original == open ]]; then
        restore_admission=1
        remember 'draining'
        run_json "$previous_cli" system drain --mode drain >/dev/null || die 'failed to drain old runtime'
    fi
    verified_handover "$previous_cli" "$handover_admission" || die 'old runtime ownership or admission changed'
    for ((i=0;i<${#service_ids[@]};i++)); do
        if ! check_service_isolation "$i"; then
            # The executor may have finished between the inventory and ps.
            verified_handover "$previous_cli" "$handover_admission" && check_service_isolation "$i" ||
                die "cannot verify that stopping ${service_ids[i]} preserves active executors"
        fi
    done
    for ((i=0;i<${#service_ids[@]};i++)); do
        stopped+=("$i")
        remember "stopping ${service_ids[i]}"
        unit_action stop "$i" || die "failed to unload ${service_ids[i]}"
    done
    after=$(runtime "$previous_cli") || die 'cannot inspect old Observer'
    observed=$(observer_state <<< "$after") || die 'cannot inspect old Observer'
    if [[ $observed == live ]]; then
        old_observer=1
        remember 'stopping Observer'
        run_json "$previous_cli" system observer-stop >/dev/null || die 'failed to stop old Observer'
    fi
    after=$(runtime "$previous_cli") || die 'cannot verify old Observer'
    [[ $(observer_state <<< "$after") == stopped ]] || die 'old Observer still live'
    if (( migration_from )); then
        mkdir -p "$state_home/upgrade-backups"
        upgrade_backup=$(mktemp -d "$state_home/upgrade-backups/schema$migration_from.XXXXXXXX")
        remember "standalone schema $migration_from backup: $upgrade_backup/source"
    fi
    verified_handover "$previous_cli" "$handover_admission" || die 'old runtime ownership or admission changed'
    if (( migration_from )); then
        [[ -n $upgrade_backup && -d $upgrade_backup/source ]] || die 'missing stopped-owner backup'
    fi
fi

for ((i=0;i<${#definition_paths[@]};i++)); do
    applied_definitions+=("$i")
    remember "binding stable launcher in ${definition_paths[i]}"
    swap_definition "$i" old new || die "service definition changed: ${definition_paths[i]}"
done
for name in ato ato-webhook; do
    changed+=("$name")
    remember "replacing $name"
    mv -f "$lock/new-$name" "$bindir/$name"
done
installed_pair_matches && [[ $("$cli" --version) == "$version" ]] ||
    die 'installed launchers differ from the candidates'
if (( local_sign )); then candidate=$cli; fi
if (( skill_locked )); then
    skill_touched=1
    remember 'replacing skill'
    if (( skill_had_old )); then mv "$skill_target" "$skill_lock/old"; fi
    mv "$skill_lock/new" "$skill_target"
fi
if (( migration_from )); then
    remember "migrating drained standalone from schema $migration_from to 9"
    if [[ -f $upgrade_backup/source/v2/ato-workflows.db ]]; then workflow_migration_pending=1; fi
    migration_attempted=1
    migrate_local "$cli" || die 'standalone migration did not confirm schema 9'
    if (( workflow_migration_pending )); then
        migrate_workflows "$cli" || die 'workflow migration did not confirm schema 4'
        workflow_migration_pending=0
    fi
fi
if (( had_predecessor )); then
    verified_handover "$cli" "$handover_admission" || die 'new runtime cannot verify active owners and expected admission'
fi
for ((n=${#stopped[@]}-1;n>=0;n--)); do
    i=${stopped[n]}
    started+=("$i")
    remember "starting ${service_ids[i]}"
    # A wrapped node can start a detached Observer before opening its listener.
    if [[ ${service_files[i]} == "$wrapped_agent" && -n $wrapped_agent ]]; then observer_started=1; fi
    start_service "$i" || die "failed to restart ${service_ids[i]}"
done
if ((old_observer)); then
    observer_started=1
    remember 'starting Observer'
    run_json "$cli" system observer-start >/dev/null
    after=$(runtime "$cli")
    [[ $(observer_state <<< "$after") == live ]] || die 'new Observer not ready'
fi
if ((had_predecessor)); then
    verified_handover "$cli" "$handover_admission" || die 'new runtime changed after service startup'
fi
if ((restore_admission)); then
    opening=1
    remember 'opening admission'
    run_json "$cli" system drain --mode open >/dev/null
    after=$(runtime "$cli")
    [[ $(admission <<< "$after") == open ]] || die 'new runtime did not reopen admission'
fi
committed=1
