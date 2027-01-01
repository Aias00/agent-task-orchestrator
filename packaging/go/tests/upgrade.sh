#!/usr/bin/env bash
# Exercise activation and source install with isolated state and service-manager fixtures.
set -euo pipefail
base=$(cd "$(dirname "$0")/.." && pwd)
repo=$(cd "$base/../.." && pwd)
root=$(mktemp -d "${TMPDIR:-/tmp}/ato-upgrade-test.XXXXXXXX")
root=$(cd "$root" && pwd -P)
trap 'rm -rf -- "$root"' EXIT
export REAL_MV=$(command -v mv) REAL_CP=$(command -v cp) REAL_UNAME=$(command -v uname)
export PATH="$root/shims:$PATH" UPGRADE_ROOT=$root
unset ATO_INSTALL_REF
mkdir -p "$root/shims" "$root/old" "$root/new"
cat > "$root/template" <<'CLI'
#!/usr/bin/env bash
set -eu
version=VERSION
if [[ $1 == --version ]]; then echo "ato $version"; exit; fi
state=${ATO_HOME:-$HOME/.local/share/ato}
echo "$version $*" >> "$state/log"
schema=9
for v in 7 8; do
    if [[ -e $state/schema$v ]]; then schema=$v; fi
done
workflows=$state/v2/ato-workflows.db
case "$2" in
runtime-status|upgrade-preflight)
    if [[ $2 == upgrade-preflight && ${3:-} == --closeout && ! -f ${4:-} ]]; then
        echo '{"ok":false,"error":{"code":"USAGE"}}'; exit 1
    fi
    if [[ $2 == upgrade-preflight && $schema != 9 ]]; then
        echo '{"ok":false,"error":{"code":"LOCAL_SCHEMA_MISMATCH"}}'
        exit 1
    fi
    if [[ $version == new && $2 == runtime-status && -f $workflows ]]; then
        [[ $(cat "$workflows") == 4 ]] || exit 1
    fi
    if [[ $version == new && -f $state/fail ]]; then exit 1; fi
    if [[ -f $state/query-fail ]]; then exit 1; fi
    drain=false; active='[]'; owners='[]'; pending='[]'; unresolved='[]'; historical='[]'; process=null; fields=
    [[ ! -f $state/drain ]] || drain=true
    [[ ! -f $state/busy ]] || active='[{}]'
    if [[ -f $state/executor && ! ( $drain == true && -f $state/settled ) ]]; then
        birth=original
        if [[ $drain == true && -f $state/replaced ]]; then birth=replaced; fi
        executor="{\"PID\":52401,\"Birth\":\"$birth\"}"
        active="[{\"Binding\":{\"Task\":{\"ID\":\"task-one\"},\"RunID\":\"run-one\"},\"Executor\":$executor}]"
        owners="[{\"task_id\":\"task-one\",\"run_id\":\"run-one\",\"runtime\":{\"Current\":true,\"State\":\"witnessed\",\"Process\":$executor}}]"
    fi
    [[ ! -f $state/unresolved ]] || unresolved='[{}]'
    if [[ $version == new && -f $state/terminal-history ]]; then unresolved='[]'; historical='[{}]'; fi
    if [[ $2 == upgrade-preflight && -f $state/reviewed ]]; then
        [[ ${3:-} == --closeout && ${4:-} == "$CASE/review.json" && ${5:-} == --sha256 && ${6:-} == "$TEST_REVIEW_SHA" ]] || exit 1
        [[ ! -f $state/changed-after-drain || ! -f $state/drain ]] || exit 1
    fi
    [[ ! -f $state/pending ]] || pending='[{}]'
    [[ ! -f $state/live ]] || process='{"PID":1234}'
    if [[ $version == old && -f $state/legacy-null ]]; then pending=null; unresolved=null; fi
    if [[ -f $state/embedded ]]; then
        if [[ $version == old && $2 == runtime-status ]]; then
            printf '{"ok":true,"data":{"Draining":%s,"ActiveRuns":null,"Unresolved":null,"PendingCommands":null,"Observer":null,"Document":{"node_protocol":2,"maintenance":{"draining":%s}}}}\n' "$drain" "$drain"
            exit
        fi
        if [[ ! -f $state/unbound ]]; then fields='"Document":{"node_protocol":2},'; fi
    fi
    if [[ -f $state/bad-new && $version == new ]]; then pending=null; fi
    if [[ ! -f $state/missing ]]; then fields="${fields}\"Unresolved\":$unresolved,"; fi
    printf '{"ok":true,"data":{"Draining":%s,"ActiveRuns":%s,"run_owners":%s,%s"historical_unresolved":%s,"PendingCommands":%s,"Observer":{"Process":%s}}}\n' "$drain" "$active" "$owners" "$fields" "$historical" "$pending" "$process";;
upgrade-permissions)
    if [[ -f $state/restore-mode ]]; then
        rm "$state/restore-mode"; echo '{"ok":true,"data":{"repaired_files":1}}'
    else echo '{"ok":true,"data":{"repaired_files":0}}'; fi;;
upgrade-snapshot)
    draining=false
    [[ ! -e $state/drain ]] || draining=true
    if [[ $3 != --source-status ]]; then
        mkdir -p "$3/v2"
        cp "$state/schema$schema" "$3/"
        if [[ -f $workflows ]]; then cp "$workflows" "$3/v2/"; fi
        [[ $draining == false ]] || touch "$3/drain"
        if [[ ${FAULT:-} == source-changed && $draining == true ]]; then schema=8; fi
    elif [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == status-failed ]]; then
        exit 1
    fi
    printf '{"ok":true,"data":{"schema":%d,"draining":%s}}\n' "$schema" "$draining";;
drain-legacy)
    touch "$state/drain"; echo '{"ok":true,"data":{}}';;
migrate)
    [[ -e $state/drain && $3 == --target && $5 == --confirm ]]
    if [[ $4 == parent ]]; then
        [[ $schema == 9 && -f $workflows ]]
        if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == parent-failed ]]; then exit 1; fi
        if [[ $(cat "$workflows") == 3 ]]; then
            echo 4 > "$workflows"
            if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == parent-receipt ]]; then exit 1; fi
        fi
        echo '{"ok":true,"data":{"parent":4}}'; exit 0
    fi
    [[ $4 == local && $schema != 9 ]]
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == before-commit ]]; then exit 1; fi
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == false-receipt ]]; then
        echo '{"ok":true,"data":{"local":9}}'; exit 0
    fi
    rm "$state/schema$schema"
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == unexpected-version ]]; then touch "$state/schema8"; exit 1; fi
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == after-commit ]]; then exit 1; fi
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == changed-after-commit ]]; then touch "$state/busy"; exit 1; fi
    if [[ $state != "$FIXTURE_STATE" && ${FAULT:-} == wrong-trial ]]; then
        echo '{"ok":true,"data":{"local":8}}'; exit 0
    fi
    echo '{"ok":true,"data":{"local":9}}';;
drain)
    if [[ -f $state/v2/cluster-node/service.lock || -f $state/cluster-node/service.lock ]]; then
        echo '{"ok":false,"error":{"code":"CLUSTER_TASK_CONFIG_REQUIRED"}}'; exit 1
    fi
    if [[ $4 == open ]]; then
        rm -f "$state/drain"
        if [[ $version == new && ${FAULT:-} == open ]]; then touch "$state/busy"; kill -TERM "$PPID"; fi
    else touch "$state/drain"; fi
    echo '{"ok":true,"data":{}}';;
observer-stop)
    rm -f "$state/live"
    if [[ $version == old && ${FAULT:-} == observer-stop ]]; then kill -TERM "$PPID"; fi
    echo '{"ok":true,"data":{}}';;
observer-start)
    touch "$state/live"
    if [[ $version == new && ${FAULT:-} == observer-start ]]; then kill -TERM "$PPID"; fi
    echo '{"ok":true,"data":{}}';;
*) exit 1 ;;
esac
CLI
for v in old new; do
    sed "s/version=VERSION/version=$v/" "$root/template" > "$root/$v/ato"
    chmod +x "$root/$v/ato"
    cp "$root/$v/ato" "$root/$v/ato-webhook"
done

cat > "$root/shims/uname" <<'SH'
#!/usr/bin/env bash
case $1 in
    -s) echo "$TEST_OS" ;;
    -m) if [[ $TEST_OS == Darwin ]]; then echo arm64; else echo x86_64; fi ;;
    *) exec "$REAL_UNAME" "$@" ;;
esac
SH
cat > "$root/shims/systemctl" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $1 == --user && $TEST_OS == Linux ]]
shift
case $1 in
list-units)
    [[ -f $CASE/bus ]] || { echo 'Failed to connect to bus: fixture' >&2; exit 1; }
    if [[ -f $CASE/unit ]]; then echo 'ato.service loaded active exited ATO fixture'; fi ;;
show-environment)
    [[ ! -f $CASE/manager-env-fail ]] || exit 1
    printf 'HOME=%s\n' "$HOME"
    if [[ -f $CASE/manager-state ]]; then cat "$CASE/manager-state"; fi ;;
show)
    prop=$3
    case $prop in
        ExecStart) printf '{ path=%s ; argv[]=%s serve ; }\n' "$CASE/bin/ato" "$CASE/bin/ato" ;;
        ActiveState) if [[ -f $CASE/unit ]]; then echo active; else echo inactive; fi ;;
        MainPID) echo 0 ;;
        KillMode) echo process ;;
        Environment) if [[ -f $CASE/unit-env ]]; then cat "$CASE/unit-env"; fi ;;
        EnvironmentFiles) if [[ -f $CASE/env-file ]]; then echo '/opaque.env (ignore_errors=no)'; fi ;;
        *) exit 1 ;;
    esac ;;
stop) rm -f "$CASE/unit"; echo stop >> "$CASE/service-log" ;;
start) touch "$CASE/unit"; echo start >> "$CASE/service-log" ;;
is-active) [[ -f $CASE/unit ]] ;;
*) exit 1 ;;
esac
SH
cat > "$root/shims/agent-json" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
# The manager fixtures use JSON. Strip the date from their read-only view.
if [[ -f $CASE/plist-with-date ]]; then
    /usr/bin/plutil -remove FixtureDate -o - "$1" | /usr/bin/plutil -convert json -o - -
else
    cat "$1"
fi
SH
cat > "$root/shims/launchctl" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $TEST_OS == Darwin ]]
agent=$HOME/Library/LaunchAgents/test.ato.plist
service_version() {
    if [[ -f $CASE/wrapped ]]; then
        local -a command=()
        local value
        while IFS= read -r value; do command+=("$value"); done < <(agent-json "$agent" | jq -r '.ProgramArguments[:3][]')
        "${command[@]}" --version
    else
        "$CASE/bin/ato" --version
    fi
}
case $1 in
getenv)
    case $2 in HOME) echo "$HOME";; ATO_HOME) [[ ! -f $CASE/domain-state ]] || cat "$CASE/domain-state";; esac ;;
print)
    if [[ $2 == */org.aias.mac-dev-data ]]; then
        if [[ -f $CASE/volume-record ]]; then cat "$CASE/volume-record"; exit 0; fi
        echo 'Could not find service "org.aias.mac-dev-data" in domain' >&2
        exit 113
    fi
    if [[ $2 == gui/*/* && $2 != */test.ato ]]; then
        echo 'Could not find specified service' >&2
        exit 113
    fi
    if [[ $2 != */test.ato ]]; then
        printf 'gui = {\n\tservices = {\n'
        if [[ -f $CASE/volume-record ]]; then printf '\t\t- 0 org.aias.mac-dev-data\n'; fi
        if [[ -f $CASE/agent ]]; then
            pid=-
            if [[ -f $CASE/agent-pid ]]; then pid=$(cat "$CASE/agent-pid"); fi
            printf '\t\t%s 0 test.ato\n' "$pid"
        fi
        printf '\t}\n}\n'
        exit 0
    fi
    [[ ! -f $CASE/agent-query-fail ]] || { echo 'Permission denied' >&2; exit 1; }
    [[ -f $CASE/agent ]] || { echo 'Could not find service "test.ato" in domain' >&2; exit 113; }
    definition=$(agent-json "$agent")
    program=$(jq -r '.Program // .ProgramArguments[0]' <<< "$definition")
    printf 'fixture = {\n\tpath = %s\n\tprogram = %s\n' "$agent" "$program"
    printf '\targuments = {\n'
    loaded=$definition
    if [[ -f $CASE/loaded-plist ]]; then loaded=$(cat "$CASE/loaded-plist"); fi
    jq -r '.ProgramArguments[]' <<< "$loaded" | sed 's/^/        /'
    printf '\t}\n'
    jq -r '.WorkingDirectory | strings | "\tworking directory = \(.)"' <<< "$loaded"
    printf '\tdefault environment = {\n\t\tHOME => %s\n\t}\n' "$HOME"
    printf '\tinherited environment = {\n'
    if [[ -f $CASE/domain-state ]]; then printf '\t\tATO_HOME => %s\n' "$(cat "$CASE/domain-state")"; fi
    printf '\t}\n\tenvironment = {\n'
    jq -r '(.EnvironmentVariables // {}) | to_entries[] | "\t\t\(.key) => \(.value)"' <<< "$definition"
    printf '\t}\n'
    if [[ -f $CASE/agent-pid ]]; then
        if [[ -f $CASE/flap && $("$CASE/bin/ato" --version) == 'ato new' ]]; then
            echo "$(( $(cat "$CASE/agent-pid") + 1 ))" > "$CASE/agent-pid"
        fi
        printf '\tstate = running\n\tpid = %s\n' "$(cat "$CASE/agent-pid")"
    else printf '\tstate = not running\n'; fi
    echo '}' ;;
bootout)
    [[ ! -f $CASE/deny-candidate-stop || $("$CASE/bin/ato" --version) != 'ato new' ]] || exit 1
    rm -f "$CASE/agent" "$CASE/agent-pid"
    echo bootout >> "$CASE/service-log"
    if [[ ${FAULT:-} == bootout && ! -f $CASE/fault-hit ]]; then
        touch "$CASE/fault-hit"
        kill -TERM "$PPID"
    fi ;;
bootstrap)
    if [[ -f $CASE/transient && ! -f $CASE/retried && $("$CASE/bin/ato" --version) == 'ato new' ]]; then touch "$CASE/retried"; exit 1; fi
    version=$(service_version)
    if [[ $version == 'ato old' && -f $CASE/old-bootstrap-fails-once && ! -f $CASE/retried ]]; then
        touch "$CASE/retried"
        echo 'bootstrap failed ato old' >> "$CASE/service-log"
        exit 1
    fi
    touch "$CASE/agent"
    if [[ -f $CASE/wrapped && $version == 'ato new' ]]; then touch "$FIXTURE_STATE/live"; fi
    if [[ $version == 'ato old' && -f $CASE/old-start-on-kickstart ]]; then
        rm -f "$CASE/agent-pid"
    elif [[ -f $CASE/continuous && ( ! -f $CASE/crash || $version != 'ato new' ) ]]; then
        echo 415 > "$CASE/agent-pid"
    fi
    printf 'bootstrap %s\n' "$version" >> "$CASE/service-log"
    if [[ ${FAULT:-} == bootstrap && $version == 'ato new' ]]; then kill -TERM "$PPID"; fi ;;
kickstart)
    [[ -f $CASE/old-start-on-kickstart && -f $CASE/agent && $(service_version) == 'ato old' ]] || exit 1
    echo 417 > "$CASE/agent-pid"
    echo 'kickstart ato old' >> "$CASE/service-log" ;;
*) exit 1 ;;
esac
SH
cat > "$root/shims/plutil" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ -f $CASE/wrapped && $("$REAL_UNAME" -s) == Darwin ]]; then exec /usr/bin/plutil "$@"; fi
if [[ $1 == -replace ]]; then
    if [[ $3 == -json ]]; then
        jq --arg k "$2" --argjson v "$4" '.[$k] = $v' "$5" > "$5.tmp"
    else
        jq --arg k "$2" --arg v "$4" '.[$k] = $v' "$5" > "$5.tmp"
    fi
    cat "$5.tmp" > "$5"; rm "$5.tmp"
else cat "$5"; fi
SH
cat > "$root/shims/ps" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ $2 == 52401 && $4 == pgid= ]]; then
    if [[ -f $CASE/shared-group ]]; then cat "$CASE/agent-pid"; else echo "$2"; fi
    exit
fi
[[ -f $CASE/agent-pid && $2 == "$(cat "$CASE/agent-pid")" ]] || exit 1
echo "fixture birth $2"
SH
cat > "$root/shims/dscacheutil" <<'SH'
#!/usr/bin/env bash
printf 'dir: %s\n' "$HOME"
SH
cat > "$root/shims/lsof" <<'SH'
#!/usr/bin/env bash
target=$CASE/bin/ato
if [[ -f $CASE/wrapped ]]; then
    target=$(agent-json "$HOME/Library/LaunchAgents/test.ato.plist" | jq -r '.ProgramArguments[2]')
    if [[ " $* " == *" -Ff "* ]]; then
        [[ $4 == "$(cat "$CASE/agent-pid")" && $6 -ef $(cat "$CASE/open-node-lease") ]] || exit 1
        printf 'p%s\nf9\n' "$4"
        exit 0
    fi
    if [[ " $* " == *" -d txt "* ]]; then
        if [[ -f $CASE/wrong-exe || ( -f $CASE/wrong-new-exe && $("$target" --version) == 'ato new' ) ]]; then
            target=$CASE/wrapper-process
        fi
        printf 'n%s\n' "$(realpath "$target")"
        exit 0
    fi
    if [[ -f $CASE/old-start-on-kickstart && $("$target" --version) == 'ato old' ]]; then
        [[ $4 == 417 && $(cat "$CASE/agent-pid") == 417 ]] || exit 1
        touch "$CASE/old-listener-verified"
    fi
fi
[[ ! -f $CASE/no-listener || $("$target" --version) != 'ato new' ]] || exit 1
echo "p415"
SH
cat > "$root/shims/sleep" <<'SH'
#!/bin/sh
# Service readiness here is a deterministic series of manager observations.
exit 0
SH
cat > "$root/shims/mv" <<'SH'
#!/usr/bin/env bash
set -eu
case "$*" in
    *"/.ato-upgrade.lock/new-ato-webhook "*) boundary=webhook ;;
    *"/.ato-upgrade.lock/new-ato "*) boundary=cli ;;
    *"/.ato-skill-upgrade.lock/new "*) boundary=skill-new ;;
    *"/.ato-skill-upgrade.lock/old") boundary=skill-old ;;
    *) boundary=other ;;
esac
if [[ ${FAULT:-} == "$boundary-before" ]]; then
    touch "$CASE/fault-hit"; kill -TERM "$PPID"; exit 1
fi
if [[ ${FAULT:-} == skill-fail && $boundary == skill-new ]]; then exit 1; fi
"$REAL_MV" "$@"
if [[ ${FAULT:-} == signed-bytes && $boundary == webhook ]]; then echo '# damaged' >> "${@: -1}"; fi
if [[ ${FAULT:-} == "$boundary-after" ]]; then touch "$CASE/fault-hit"; kill -TERM "$PPID"; fi
SH
cat > "$root/shims/cp" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ ${FAULT:-} == skill-stage && "$*" == *'/new/templates' ]]; then exit 1; fi
exec "$REAL_CP" "$@"
SH
cat > "$root/shims/go" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $1 == build && $4 == -o ]]
cp "$UPGRADE_ROOT/new/ato" "$5/ato"
cp "$UPGRADE_ROOT/new/ato-webhook" "$5/ato-webhook"
SH
chmod +x "$root/shims/"*
source "$base/tests/macos-local-sign.sh"

new_case() {
    export CASE=$root/$1 TEST_OS=$2
    export HOME=$CASE/home CODEX_HOME=$CASE/codex FIXTURE_STATE=$CASE/state
    export ATO_HOME=$FIXTURE_STATE XDG_RUNTIME_DIR=$CASE/no-user-bus
    unset FAULT
    mkdir -p "$HOME/Library/LaunchAgents" "$CODEX_HOME" "$FIXTURE_STATE" "$CASE/bin"
    ln -s "$root/old/ato" "$CASE/bin/ato"
    ln -s "$root/old/ato-webhook" "$CASE/bin/ato-webhook"
    touch "$CASE/bus"
}
activate() { bash "$base/activate.sh" "$root/new/ato" "$root/new/ato-webhook" "$CASE/bin" "$@"; }
source_install() { sh "$repo/install.sh" --from-source --bin-dir "$CASE/bin" "$@"; }
expect_fail() {
    if "$@"; then printf 'Unexpected success in %s\n' "$CASE" >&2; exit 1; fi
}
expect_term() {
    local rc
    if "$@"; then rc=0; else rc=$?; fi
    [[ $rc == 143 ]] || { printf 'Expected TERM in %s, received %s\n' "$CASE" "$rc" >&2; exit 1; }
}
pair() {
    [[ $("$CASE/bin/ato" --version) == "ato $1" && $("$CASE/bin/ato-webhook" --version) == "ato $1" ]]
}
clean() { [[ ! -e $CASE/bin/.ato-upgrade.lock && ! -e $CASE/skills/.ato-skill-upgrade.lock ]]; }
untouched() {
    pair old || return 1
    [[ ! -e $FIXTURE_STATE/drain && ! -e $CASE/service-log ]] || return 1
    if [[ -f $FIXTURE_STATE/log ]]; then
        ! grep -Eq 'system (drain|observer-stop)' "$FIXTURE_STATE/log" || exit 1
    fi
    clean
}
agent() {
    local keep=$1 home=${2:-} wrapper=${3:-}
    plist=$HOME/Library/LaunchAgents/test.ato.plist
    jq -n --arg cli "$CASE/bin/ato" --arg home "$home" --arg wrapper "$wrapper" --argjson keep "$keep" '
        {Label:"test.ato",KeepAlive:$keep,
        ProgramArguments:(if $wrapper=="" then [$cli,"serve"] else ["/usr/bin/env","ATO_HOME="+$wrapper,$cli,"serve"] end)} +
        (if $home=="" then {} else {EnvironmentVariables:{ATO_HOME:$home}} end)' > "$plist"
    touch "$CASE/agent"
    if [[ $keep == true ]]; then touch "$CASE/continuous"; echo 413 > "$CASE/agent-pid"; fi
}
wrapped_agent() {
    agent true
    wrapper="$CASE/exec-env"
    private="$CASE/private config.json"
    node_config="$CASE/node config.json"
    old_target="$CASE/immutable/ato-go"
    mkdir "$CASE/immutable"
    mkdir -p "$FIXTURE_STATE/v2/cluster-node"
    touch "$FIXTURE_STATE/v2/cluster-node/service.lock"
    printf '%s\n' "$FIXTURE_STATE/v2/cluster-node/service.lock" > "$CASE/open-node-lease"
    cp "$root/old/ato" "$old_target"
    ln -sf "$old_target" "$CASE/bin/ato"
    printf '{}\n' > "$node_config"
    jq -n --arg home "$HOME" --arg state "$ATO_HOME" --arg codex "$CODEX_HOME" \
        '{HOME:$home, ATO_HOME:$state, CODEX_HOME:$codex, FIXTURE_TOKEN:"private-fixture-value"}' > "$private"
    chmod 0600 "$private"
    cat > "$wrapper" <<SH
#!/bin/sh
set -eu
config=\$1
shift
for key in HOME ATO_HOME CODEX_HOME FIXTURE_TOKEN; do
    value=\$("$(command -v jq)" -er --arg key "\$key" '.[\$key]' "\$config")
    export "\$key=\$value"
done
exec "\$@"
SH
    chmod 0700 "$wrapper"
    jq --arg wrapper "$wrapper" --arg private "$private" --arg target "$old_target" --arg config "$node_config" '
        .Program = $wrapper | .ProgramArguments =
        [$wrapper,$private,$target,"node","serve","--config",$config,"--host","127.0.0.1","--port","8775"]' \
        "$plist" > "$CASE/wrapped-plist"
    mv "$CASE/wrapped-plist" "$plist"
    cp "$plist" "$CASE/original.plist"
    cp "$private" "$CASE/original-config"
    touch "$CASE/wrapped"
}
node_admission_untouched() {
    ! grep -Eq 'system drain( |$)' "$FIXTURE_STATE/log"
}
skill_destination() {
    mkdir -p "$CASE/skills/ato/scripts"
    printf 'old skill\n' > "$CASE/skills/ato/SKILL.md"
    mkdir -p "$CASE/skills/ato/references"
    touch "$CASE/skills/ato/references/old.md"
    printf 'operator file\n' > "$CASE/skills/ato/custom"
    printf 'old script\n' > "$CASE/skills/ato/scripts/old"
}
old_skill() {
    [[ $(cat "$CASE/skills/ato/SKILL.md") == 'old skill' && -f $CASE/skills/ato/references/old.md &&
       $(cat "$CASE/skills/ato/custom") == 'operator file' && -f $CASE/skills/ato/scripts/old ]]
}

for state in busy unresolved pending query-fail missing; do
    new_case "$state" Linux
    touch "$FIXTURE_STATE/$state" "$FIXTURE_STATE/live"
    expect_fail activate
    untouched
done
for state in running settled replaced shared-group; do
    new_case "executor-$state" Darwin
    agent true "$ATO_HOME"
    touch "$FIXTURE_STATE/live" "$FIXTURE_STATE/executor"
    case $state in
        settled|replaced) touch "$FIXTURE_STATE/$state" ;;
        shared-group) touch "$CASE/shared-group" ;;
    esac
    if [[ $state == replaced || $state == shared-group ]]; then
        expect_fail activate
        pair old
        [[ ! -e $CASE/service-log ]]
    else
        activate
        pair new
        [[ -e $CASE/agent && -e $CASE/service-log ]]
    fi
    [[ ! -e $FIXTURE_STATE/drain && -e $FIXTURE_STATE/live ]]
    clean
done
for source_schema in 7 8; do
    new_case "executor-migration-$source_schema" Linux
    touch "$FIXTURE_STATE/schema$source_schema" "$FIXTURE_STATE/executor"
    expect_fail activate
    untouched
done
new_case terminal-history Linux
touch "$FIXTURE_STATE/unresolved" "$FIXTURE_STATE/terminal-history"
activate
pair new
clean
new_case candidate-schema-mismatch Linux
touch "$FIXTURE_STATE/fail" "$FIXTURE_STATE/live"
expect_fail activate
untouched
exercise_migration() {
    local source=$1 fault=$2
    new_case "schema$source-$fault" Linux
    export FAULT=$fault
    touch "$FIXTURE_STATE/schema$source" "$FIXTURE_STATE/live"
    mkdir -p "$FIXTURE_STATE/v2"
    echo 3 > "$FIXTURE_STATE/v2/ato-workflows.db"
    if [[ $fault == none ]]; then
        touch "$FIXTURE_STATE/tasks.db" "$FIXTURE_STATE/restore-mode"
        jq -n --arg f "$CASE/missing-review" --arg s "$(printf '%064d' 1)" \
            '{file:$f,sha256:$s}' > "$FIXTURE_STATE/upgrade-closeout.json"
    fi
    if [[ $fault == before-commit || $fault == false-receipt ]]; then
        expect_fail activate
        pair old
        [[ -e $FIXTURE_STATE/schema$source && $(cat "$FIXTURE_STATE/v2/ato-workflows.db") == 3 ]]
    else
        activate
        pair new
        [[ ! -e $FIXTURE_STATE/schema$source && $(cat "$FIXTURE_STATE/v2/ato-workflows.db") == 4 ]]
    fi
    backups=("$FIXTURE_STATE"/upgrade-backups/schema"$source".*/source)
    [[ ${#backups[@]} == 1 && -f ${backups[0]}/schema$source && -f ${backups[0]}/drain ]]
    [[ $(cat "${backups[0]}/v2/ato-workflows.db") == 3 ]]
    [[ $(grep -c 'system migrate --target local' "$FIXTURE_STATE/log") == 1 ]]
    [[ -e $FIXTURE_STATE/live && ! -e $FIXTURE_STATE/drain ]]
    [[ ! -e $FIXTURE_STATE/restore-mode ]]
    clean
}
for source_schema in 7 8; do
    for fault in none before-commit false-receipt after-commit parent-receipt; do
        exercise_migration "$source_schema" "$fault"
    done
done
new_case no-workflows Linux
touch "$FIXTURE_STATE/schema8" "$FIXTURE_STATE/drain"
activate
pair new
[[ -f $FIXTURE_STATE/drain && ! -e $FIXTURE_STATE/v2/ato-workflows.db ]]
clean
for fault in wrong-trial source-changed; do
    new_case "$fault" Linux
    export FAULT=$fault
    touch "$FIXTURE_STATE/schema7"
    expect_fail activate
    pair old
    [[ -f $FIXTURE_STATE/schema7 && ! -e $FIXTURE_STATE/drain ]]
    if grep -q 'system migrate' "$FIXTURE_STATE/log"; then exit 1; fi
    clean
done
for fault in unexpected-version status-failed parent-failed; do
    new_case "$fault" Linux
    export FAULT=$fault
    touch "$FIXTURE_STATE/schema7" "$FIXTURE_STATE/live"
    mkdir -p "$FIXTURE_STATE/v2"
    echo 3 > "$FIXTURE_STATE/v2/ato-workflows.db"
    expect_fail activate
    pair new
    [[ -f $FIXTURE_STATE/drain && ! -e $FIXTURE_STATE/live && -d $CASE/bin/.ato-upgrade.lock ]]
    [[ $(cat "$FIXTURE_STATE/v2/ato-workflows.db") == 3 ]]
done
new_case changed-after-commit Linux
export FAULT=changed-after-commit
touch "$FIXTURE_STATE/schema7" "$FIXTURE_STATE/live"
expect_fail activate
pair new
[[ -f $FIXTURE_STATE/drain && ! -e $FIXTURE_STATE/live && ! -e $FIXTURE_STATE/schema7 ]]
[[ -d $CASE/bin/.ato-upgrade.lock ]]
new_case reviewed-history Linux
export TEST_REVIEW_SHA=$(printf '%064d' 1)
touch "$CASE/review.json" "$FIXTURE_STATE/unresolved" "$FIXTURE_STATE/reviewed" "$FIXTURE_STATE/executor"
source_install --closeout "$CASE/review.json" --closeout-sha256 "$TEST_REVIEW_SHA"
pair new
[[ $(jq -r .sha256 "$FIXTURE_STATE/upgrade-closeout.json") == "$TEST_REVIEW_SHA" ]]
activate
pair new
clean
new_case changed-closeout Linux
touch "$CASE/review.json" "$FIXTURE_STATE/unresolved" "$FIXTURE_STATE/reviewed" "$FIXTURE_STATE/changed-after-drain"
expect_fail activate --closeout "$CASE/review.json" --closeout-sha256 "$TEST_REVIEW_SHA"
pair old
[[ ! -e $FIXTURE_STATE/drain && ! -e $CASE/service-log ]]
clean
new_case embedded-legacy-observer Linux
touch "$FIXTURE_STATE/embedded" "$FIXTURE_STATE/live"
activate
pair new
[[ ! -e $FIXTURE_STATE/drain && -e $FIXTURE_STATE/live ]]
grep -Fxq 'old system observer-stop' "$FIXTURE_STATE/log"
grep -Fxq 'new system observer-start' "$FIXTURE_STATE/log"
clean
new_case embedded-unbound Linux
touch "$FIXTURE_STATE/embedded" "$FIXTURE_STATE/unbound"
expect_fail activate
untouched
new_case legacy-pending Linux
touch "$FIXTURE_STATE/legacy-null" "$FIXTURE_STATE/unresolved"
expect_fail activate
untouched
new_case legacy-invalid Linux
touch "$FIXTURE_STATE/legacy-null" "$FIXTURE_STATE/bad-new"
expect_fail activate
untouched
new_case legacy-clear Linux
touch "$FIXTURE_STATE/legacy-null" "$FIXTURE_STATE/live"
activate
pair new
[[ ! -e $FIXTURE_STATE/drain && -e $FIXTURE_STATE/live ]]
clean
new_case rollback Linux
touch "$FIXTURE_STATE/fail" "$FIXTURE_STATE/live"
expect_fail activate
pair old
[[ ! -e $FIXTURE_STATE/drain && -e $FIXTURE_STATE/live && -L $CASE/bin/ato && -L $CASE/bin/ato-webhook ]]
clean
new_case predrained Linux
touch "$FIXTURE_STATE/drain"
activate
pair new
[[ -e $FIXTURE_STATE/drain && ! -e $FIXTURE_STATE/live ]]
clean

new_case no-bus Linux
rm "$CASE/bus"
expect_fail activate
untouched
activate --no-services
pair new
clean
new_case no-units Linux
touch "$CASE/manager-env-fail"
activate
pair new
clean
new_case first-install Linux
rm "$CASE/bus" "$CASE/bin/ato" "$CASE/bin/ato-webhook"
activate
pair new
clean
new_case old-db-no-launcher Linux
rm "$CASE/bin/ato" "$CASE/bin/ato-webhook"
touch "$FIXTURE_STATE/tasks.db"
expect_fail activate
[[ ! -e $CASE/bin/ato && ! -e $FIXTURE_STATE/drain ]]
new_case implicit-default-mismatch Linux
touch "$CASE/unit"
expect_fail activate
untouched
new_case explicit-unit Linux
touch "$CASE/unit" "$FIXTURE_STATE/executor"
printf '"ATO_HOME=%s"\n' "$ATO_HOME" > "$CASE/unit-env"
activate --user-unit ato.service
pair new
[[ -f $CASE/unit && $(cat "$CASE/service-log") == $'stop\nstart' ]]
clean
new_case systemd-env-file Linux
touch "$CASE/unit" "$CASE/env-file"
expect_fail activate --user-unit ato.service
untouched
new_case linux-explicit-mismatch Linux
touch "$CASE/unit"
printf '"ATO_HOME=%s"\n' "$CASE/other home" > "$CASE/unit-env"
expect_fail activate --user-unit ato.service
untouched
new_case systemd-inherited Linux
unset ATO_HOME
export FIXTURE_STATE=$HOME/.local/share/ato
mkdir -p "$FIXTURE_STATE"
printf 'ATO_HOME=%s\n' "$CASE/other" > "$CASE/manager-state"
touch "$CASE/unit"
expect_fail activate
untouched

for boundary in cli-before cli-after webhook-before webhook-after observer-stop observer-start; do
    new_case "$boundary" Linux
    touch "$FIXTURE_STATE/live"
    export FAULT=$boundary
    expect_term activate
    pair old
    [[ -L $CASE/bin/ato && -L $CASE/bin/ato-webhook && -e $FIXTURE_STATE/live && ! -e $FIXTURE_STATE/drain ]]
    case $boundary in *-before|*-after) [[ -f $CASE/fault-hit ]] ;; esac
    clean
done
new_case reopened-with-work Linux
touch "$FIXTURE_STATE/live" "$CASE/unit"
printf '"ATO_HOME=%s"\n' "$ATO_HOME" > "$CASE/unit-env"
export FAULT=open
expect_term activate
pair new
[[ -e $FIXTURE_STATE/drain && -e $CASE/bin/.ato-upgrade.lock/old-ato && -e $CASE/unit && -e $FIXTURE_STATE/live ]]
new_case launchd-recover-unhealthy Darwin
agent true "$ATO_HOME"
rm "$CASE/agent-pid"
activate
pair new
[[ -f $CASE/agent-pid ]]
clean
new_case launchd-default-mismatch Darwin
agent true
expect_fail activate
untouched
for discovery in label origin; do
    new_case "launchd-volume-$discovery" Darwin
    volume_plist=$HOME/Library/LaunchAgents/volume.plist
    volume_script="$CASE/MacDevData scripts/MacDevData/mount.sh"
    mkdir -p "${volume_script%/*}" "$CASE/volume-tools"
    for utility in mount grep diskutil plutil hdiutil; do
        printf '#!/bin/sh\ntouch "$CASE/volume-executed"\nexit 1\n' > "$CASE/volume-tools/$utility"
        chmod +x "$CASE/volume-tools/$utility"
    done
    cat > "$volume_script" <<SH
#!/bin/sh
if ! "$CASE/volume-tools/mount" | "$CASE/volume-tools/grep" -q '/Volumes/MacDevData'; then
    "$CASE/volume-tools/diskutil" list
    "$CASE/volume-tools/plutil" -lint "$CASE/volume.plist"
    "$CASE/volume-tools/hdiutil" attach "$CASE/Mac Dev Data.dmg"
fi
SH
    label=org.aias.mac-dev-data
    if [[ $discovery == origin ]]; then label=org.aias.renamed; fi
    jq -n --arg label "$label" --arg script "$volume_script" \
        '{Label:$label,ProgramArguments:["/bin/sh",$script]}' > "$volume_plist"
    printf 'gui/org.aias.mac-dev-data = {\n\tpath = %s\n\tprogram = /bin/sh\n\targuments = {\n\t\t/bin/sh\n\t\t%s\n\t}\n\tstate = not running\n}\n' \
        "$volume_plist" "$volume_script" > "$CASE/volume-record"
    activate
    pair new
    [[ ! -e $CASE/service-log && ! -e $CASE/volume-executed ]]
    ln -sf "$root/old/ato" "$CASE/bin/ato"
    ln -sf "$root/old/ato-webhook" "$CASE/bin/ato-webhook"
    rm -f "$FIXTURE_STATE/log"
    cp "$volume_script" "$CASE/script-original"
    printf '\nexec "%s" serve\n' "$CASE/bin/ato" >> "$volume_script"
    expect_fail activate
    untouched
    cp "$CASE/script-original" "$volume_script"
    cp "$CASE/volume-record" "$CASE/record-original"
    sed 's/state = not running/state = running/' "$CASE/record-original" > "$CASE/volume-record"
    activate
    pair new
    ln -sf "$root/old/ato" "$CASE/bin/ato"
    ln -sf "$root/old/ato-webhook" "$CASE/bin/ato-webhook"
    rm -f "$FIXTURE_STATE/log"
    cp "$CASE/record-original" "$CASE/volume-record"
    for launcher in "$CASE/bin/ato" "$root/old/ato" "$CASE/release-alias"; do
        ln -sf "$root/old/ato" "$CASE/release-alias"
        printf 'gui/org.aias.mac-dev-data = {\n\tpath = %s\n\tprogram = /bin/sh\n\targuments = {\n\t\t/bin/sh\n\t\t%s\n\t}\n\tstate = not running\n}\n' \
            "$volume_plist" "$launcher" > "$CASE/volume-record"
        expect_fail activate 2>"$CASE/error"
        grep -Fq 'uses this launcher but' "$CASE/error"
        untouched
    done
    printf 'gui/org.aias.mac-dev-data = {\n\tpath = %s\n\tprogram = /bin/sh\n\targuments = {\n\t\t/bin/sh\n\t\t-c\n\t\texec ato serve\n\t}\n\tstate = not running\n}\n' \
        "$volume_plist" > "$CASE/volume-record"
    expect_fail activate 2>"$CASE/error"
    if grep -Fq 'ATO_UPGRADE_REVIEWED_SHELL_SHA256=' "$CASE/error"; then exit 1; fi
    untouched
    cp "$CASE/record-original" "$CASE/volume-record"
    touch "$FIXTURE_STATE/unresolved"
    expect_fail activate
    untouched
    rm "$FIXTURE_STATE/unresolved"
    activate
    pair new
    [[ ! -e $CASE/service-log && ! -e $CASE/volume-executed ]]
    clean
done
new_case launchd-transient Darwin
agent true "$ATO_HOME"
touch "$CASE/transient"
activate
pair new
[[ -f $CASE/retried && -f $CASE/agent-pid ]]
clean
for style in direct script rollback; do
    new_case "pinned-$style" Darwin
    agent true "$ATO_HOME"
    program=$root/old/ato
    if [[ $style == script ]]; then
        program="$CASE/old-service"
        printf '#!/bin/sh\nset -eu\nexec "%s" serve\n' "$root/old/ato" > "$program"
        chmod 0700 "$program"
    fi
    jq --arg p "$program" '.ProgramArguments[0]=$p' "$plist" > "$plist.tmp"
    mv "$plist.tmp" "$plist"
    if [[ $style == rollback ]]; then
        cp "$plist" "$CASE/original.plist"
        touch "$CASE/no-listener"; expect_fail activate
        pair old; cmp "$CASE/original.plist" "$plist"
        [[ -f $CASE/agent-pid && ! -e $FIXTURE_STATE/drain &&
           $(cat "$CASE/service-log") == $'bootout\nbootstrap ato new\nbootout\nbootstrap ato old' ]]
    else
        activate
        pair new
        target=$(jq -r '.ProgramArguments[0]' "$plist")
        if [[ $style == direct ]]; then [[ $target == "$CASE/bin/ato" ]]
        else
            grep -Fq "exec \"$CASE/bin/ato\" serve" "$target"
            grep -Fq "exec \"$root/old/ato\" serve" "$program"
        fi
    fi
    clean
done
new_case launchd-wrapper-mismatch Darwin
agent true "$ATO_HOME" "$CASE/other"
expect_fail activate --launch-agent "$plist"
untouched
new_case launchd-query-fail Darwin
agent true "$ATO_HOME"
touch "$CASE/agent-query-fail"
expect_fail activate
untouched
new_case launchd-wrapper-match Darwin
agent true '' "$ATO_HOME"
activate --launch-agent "$plist"
pair new
[[ -f $CASE/agent-pid && $(cat "$CASE/service-log") == $'bootout\nbootstrap ato new' ]]
clean
new_case launchd-env-wrapper-source Darwin
wrapped_agent
expect_fail activate --launch-agent "$plist"
untouched
touch "$FIXTURE_STATE/drain"
source_install --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes
pair new
jq -S --arg cli "$CASE/bin/ato" '.ProgramArguments[2] = $cli' "$CASE/original.plist" > "$CASE/expected.plist"
jq -S . "$plist" > "$CASE/actual.plist"
cmp "$CASE/expected.plist" "$CASE/actual.plist"
cmp "$private" "$CASE/original-config"
cmp "$old_target" "$root/old/ato"
[[ -f $FIXTURE_STATE/drain && $(cat "$CASE/service-log") == $'bootout\nbootstrap ato new' ]]
node_admission_untouched
clean

new_case launchd-env-wrapper-release Darwin
wrapped_agent
keychain_fixture
printf '#!/bin/sh\nexit 1\n' > "$CASE/legacy-activator"
release_fixture "$CASE/legacy-activator"
download_fixture --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes --macos-local-sign
pair new
signed_pair
OFFLINE_FIXTURE=yes bash "$base/install.sh" 2.9.0 "$(cat "$CASE/manifest-sha")" "$CASE/bundle" "$CASE/prefix" \
    --activate "$CASE/bin" --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes
pair new
signed_pair
[[ ! -e $FIXTURE_STATE/drain ]]
node_admission_untouched

new_case launchd-env-wrapper-first-pair Darwin
wrapped_agent
jq 'del(.Program)' "$plist" > "$CASE/without-program.plist"
mv "$CASE/without-program.plist" "$plist"
mv "$FIXTURE_STATE/v2/cluster-node" "$FIXTURE_STATE/cluster-node"
touch "$FIXTURE_STATE/tasks.db"
printf '%s\n' "$FIXTURE_STATE/cluster-node/service.lock" > "$CASE/open-node-lease"
rm "$CASE/bin/ato" "$CASE/bin/ato-webhook"
activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes
pair new
cp "$plist" "$CASE/activated.plist"
activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes
pair new
cmp "$CASE/activated.plist" "$plist"
[[ ! -e $FIXTURE_STATE/drain && -e $CASE/agent-pid ]]
node_admission_untouched
clean

if [[ $("$REAL_UNAME" -s) == Darwin ]]; then
    new_case launchd-env-wrapper-keepalive-plist-fallback Darwin
    wrapped_agent
    touch "$CASE/plist-with-date"
    plutil -convert xml1 "$plist"
    plutil -replace KeepAlive -json '{"SuccessfulExit":false}' "$plist"
    plutil -insert WorkingDirectory -string "$CASE" "$plist"
    plutil -insert FixtureDate -date 2025-01-01T00:00:00Z "$plist"
    expect_fail plutil -convert json -o - "$plist" >/dev/null 2>&1
    agent-json "$plist" | jq -S --arg cli "$CASE/bin/ato" '.ProgramArguments[2] = $cli' > "$CASE/expected.plist"
    activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes
    pair new
    agent-json "$plist" | jq -S . > "$CASE/actual.plist"
    cmp "$CASE/expected.plist" "$CASE/actual.plist"
    [[ $(plutil -extract FixtureDate raw -expect date -o - "$plist") == 2025-01-01T00:00:00Z ]]
    clean
fi

new_case launchd-env-wrapper-stale-workdir Darwin
wrapped_agent
mkdir "$CASE/loaded dir" "$CASE/disk dir"
printf '{"fixture":"loaded"}\n' > "$CASE/loaded dir/node.json"
printf '{"fixture":"disk"}\n' > "$CASE/disk dir/node.json"
jq --arg dir "$CASE/disk dir" '.WorkingDirectory = $dir | .ProgramArguments[6] = "node.json"' \
    "$CASE/original.plist" > "$plist"
cp "$plist" "$CASE/expected.plist"
for loaded_dir in "$CASE/loaded dir" ''; do
    jq --arg dir "$loaded_dir" 'if $dir == "" then del(.WorkingDirectory) else .WorkingDirectory = $dir end' \
        "$plist" > "$CASE/loaded-plist"
    expect_fail activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes 2>"$CASE/error"
    grep -Fq 'cannot verify WorkingDirectory' "$CASE/error"
    grep -Fq 'reload the intended definition and verify node readiness' "$CASE/error"
    cmp "$CASE/expected.plist" "$plist"
    cmp "$old_target" "$root/old/ato"
    [[ $CASE/bin/ato -ef $old_target && $(cat "$CASE/agent-pid") == 413 ]]
    untouched
done
rm "$CASE/loaded-plist"
activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes
pair new
jq -S --arg cli "$CASE/bin/ato" '.ProgramArguments[2] = $cli' "$CASE/expected.plist" > "$CASE/updated.plist"
jq -S . "$plist" > "$CASE/actual.plist"
cmp "$CASE/updated.plist" "$CASE/actual.plist"
[[ $(cat "$CASE/service-log") == $'bootout\nbootstrap ato new' ]]
clean

for fault in no-listener wrong-new-exe; do
    new_case "launchd-env-wrapper-rollback-$fault" Darwin
    wrapped_agent
    if [[ $fault == no-listener ]]; then
        jq 'del(.KeepAlive) | .RunAtLoad = true' "$plist" > "$CASE/run-at-load"
        mv "$CASE/run-at-load" "$plist"
        cp "$plist" "$CASE/original.plist"
        touch "$CASE/old-bootstrap-fails-once" "$CASE/old-start-on-kickstart"
        expected_recovery=$'bootstrap failed ato old\nbootstrap ato old\nkickstart ato old'
    else
        touch "$CASE/old-bootstrap-fails-once"
        expected_recovery=$'bootstrap failed ato old\nbootstrap ato old'
    fi
    rm "$CASE/bin/ato" "$CASE/bin/ato-webhook"
    touch "$CASE/$fault" "$FIXTURE_STATE/live"
    expect_fail activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes
    cmp "$CASE/original.plist" "$plist"
    cmp "$private" "$CASE/original-config"
    cmp "$old_target" "$root/old/ato"
    grep -Fxq 'new system observer-stop' "$FIXTURE_STATE/log"
    grep -Fxq 'old system observer-start' "$FIXTURE_STATE/log"
    [[ ! -e $CASE/bin/ato && ! -e $CASE/bin/ato-webhook && -e $CASE/agent-pid &&
       ! -e $FIXTURE_STATE/drain && -e $FIXTURE_STATE/live &&
       $(cat "$CASE/service-log") == $'bootout\nbootstrap ato new\nbootout\n'"$expected_recovery" ]]
    if [[ $fault == no-listener ]]; then [[ -f $CASE/old-listener-verified ]]; fi
    node_admission_untouched
    clean
done

new_case launchd-env-wrapper-stale-live-codex-home Darwin
wrapped_agent
# Model a node started before CODEX_HOME changed. Its ATO_HOME lease and the
# current wrapper probes still match the installer.
jq --arg codex "$CASE/previous-codex" '.CODEX_HOME = $codex' "$private" > "$CASE/previous-config"
"$wrapper" "$CASE/previous-config" /bin/sh -c 'printf "%s\n" "$HOME" "$ATO_HOME" "$CODEX_HOME"' > "$CASE/live-homes"
[[ $(cat "$CASE/live-homes") == "$HOME"$'\n'"$ATO_HOME"$'\n'"$CASE/previous-codex" ]]
expect_fail activate --launch-agent "$plist" --env-wrapper "$wrapper" 2>"$CASE/error"
grep -Fq 'uses the current wrapper configuration' "$CASE/error"
grep -Fq -- '--confirm-wrapper-homes' "$CASE/error"
[[ ! -e $FIXTURE_STATE/log && $(cat "$CASE/agent-pid") == 413 ]]
cmp "$CASE/original.plist" "$plist"
untouched

for fault in HOME ATO_HOME CODEX_HOME stale-args stale-live-state wrong-exe unloaded wrong-target; do
    new_case "launchd-env-wrapper-$fault" Darwin
    wrapped_agent
    case $fault in
        HOME|ATO_HOME|CODEX_HOME)
            jq --arg key "$fault" --arg value "$CASE/other" '.[$key] = $value' "$private" > "$CASE/mismatch-config"
            mv "$CASE/mismatch-config" "$private" ;;
        stale-args) jq '.ProgramArguments[-1] = "9999"' "$plist" > "$CASE/loaded-plist" ;;
        stale-live-state)
            # Both current wrapper probes agree with the installer, but the PID still holds the previous state's lease.
            mkdir -p "$CASE/previous-state/v2/cluster-node"
            touch "$CASE/previous-state/v2/cluster-node/service.lock"
            printf '%s\n' "$CASE/previous-state/v2/cluster-node/service.lock" > "$CASE/open-node-lease" ;;
        wrong-exe) touch "$CASE/wrong-exe" ;;
        unloaded) rm "$CASE/agent" "$CASE/agent-pid" ;;
        wrong-target)
            ln -sf "$root/old/ato" "$CASE/bin/ato" ;;
    esac
    expect_fail activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes 2>"$CASE/error"
    case $fault in
        HOME|ATO_HOME|CODEX_HOME) grep -Fq 'cannot verify HOME, ATO_HOME and CODEX_HOME' "$CASE/error" ;;
        stale-args) grep -Fq 'loaded definition' "$CASE/error" ;;
        stale-live-state)
            grep -Fq 'cannot verify the live ATO_HOME' "$CASE/error"
            [[ ! -e $FIXTURE_STATE/log ]] ;;
        wrong-exe) grep -Fq 'cannot verify the running executable' "$CASE/error" ;;
        unloaded) grep -Fq 'before using --env-wrapper' "$CASE/error" ;;
        wrong-target) grep -Fq 'uses a different ATO binary' "$CASE/error" ;;
    esac
    if grep -Fq 'private-fixture-value' "$CASE/error"; then exit 1; fi
    cmp "$CASE/original.plist" "$plist"
    untouched
done
for startup in RunAtLoad KeepAlive; do
    new_case "launchd-env-wrapper-no-pid-$startup" Darwin
    wrapped_agent
    jq --arg startup "$startup" '
        del(.KeepAlive) | if $startup == "RunAtLoad" then .RunAtLoad = true
        else .KeepAlive = {SuccessfulExit:false} end' "$plist" > "$CASE/startup-plist"
    mv "$CASE/startup-plist" "$plist"
    cp "$plist" "$CASE/original.plist"
    rm "$CASE/agent-pid"
    touch "$CASE/no-listener"
    expect_fail activate --launch-agent "$plist" --env-wrapper "$wrapper" --confirm-wrapper-homes 2>"$CASE/error"
    grep -Fq 'has no running node PID' "$CASE/error"
    cmp "$CASE/original.plist" "$plist"
    untouched
done
new_case launchd-on-demand Darwin
unset ATO_HOME
export FIXTURE_STATE=$HOME/.local/share/ato
mkdir -p "$FIXTURE_STATE"
agent false
activate
pair new
[[ -e $CASE/agent && ! -e $CASE/agent-pid ]]
clean
for fault in crash flap no-listener bootout bootstrap; do
    new_case "launchd-$fault" Darwin
    agent true "$ATO_HOME"
    case $fault in
        crash|flap|no-listener) touch "$CASE/$fault"; expect_fail activate ;;
        *) export FAULT=$fault; expect_term activate ;;
    esac
    pair old
    [[ -e $CASE/agent-pid && ! -e $FIXTURE_STATE/drain ]]
    clean
done
new_case launchd-uncertain-stop Darwin
agent true "$ATO_HOME"
touch "$CASE/crash" "$CASE/deny-candidate-stop"
expect_fail activate
pair new
[[ -e $FIXTURE_STATE/drain && -L $CASE/bin/.ato-upgrade.lock/old-ato && -L $CASE/bin/.ato-upgrade.lock/old-ato-webhook ]]

new_case legacy-flags Linux
for option in --editable --venv-dir --server; do
    expect_fail source_install "$option"
    expect_fail bash "$base/install-source.sh" "$option"
done
untouched
for fault in skill-stage skill-fail skill-old-after skill-new-after; do
    new_case "$fault" Linux
    skill_destination
    touch "$FIXTURE_STATE/live"
    export FAULT=$fault
    case $fault in
        *-after) expect_term source_install --skills-dir "$CASE/skills" ;;
        *) expect_fail source_install --skills-dir "$CASE/skills" ;;
    esac
    pair old
    old_skill
    [[ -e $FIXTURE_STATE/live && ! -e $FIXTURE_STATE/drain ]]
    if [[ $fault == skill-stage ]]; then untouched; fi
    clean
done
new_case skill-install Linux
skill_destination
source_install --skills-dir "$CASE/skills"
pair new
diff -r "$repo/skills/ato/templates" "$CASE/skills/ato/templates"
diff -r "$repo/skills/ato/scripts" "$CASE/skills/ato/scripts"
[[ ! -e $CASE/skills/ato/references/old.md ]]
[[ $(cat "$CASE/skills/ato/custom") == 'operator file' && ! -e $CASE/skills/ato/scripts/old ]]
clean
new_case asset-only-upgrade Linux
skill_destination
assets=$CASE/assets
mkdir -p "$assets/templates" "$assets/scripts"
echo example > "$assets/templates/config"
activate --skills-source "$assets" --skills-dir "$CASE/skills"
cmp "$assets/templates/config" "$CASE/skills/ato/templates/config"
[[ ! -e $CASE/skills/ato/SKILL.md && ! -e $CASE/skills/ato/references && -f $CASE/skills/ato/custom ]]
clean
new_case full-skill-install Linux
mkdir -p "$assets/references"
echo manifest > "$assets/SKILL.md"
echo guide > "$assets/references/guide.md"
activate --skills-source "$assets" --skills-dir "$CASE/skills"
cmp "$assets/SKILL.md" "$CASE/skills/ato/SKILL.md"
cmp "$assets/references/guide.md" "$CASE/skills/ato/references/guide.md"
clean
new_case skill-same-source Linux
# A symlink to the source is a no-op for skill installation.
mkdir "$CASE/skills"
ln -s "$repo/skills/ato" "$CASE/skills/ato"
source_install --skills-dir "$CASE/skills"
pair new
[[ -L $CASE/skills/ato ]]
clean
test_local_signing
printf 'Synthetic upgrade cases passed.\n'
