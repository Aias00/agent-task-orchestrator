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
case "$2" in
runtime-status|upgrade-preflight)
    if [[ $2 == upgrade-preflight && ${3:-} == --closeout && ! -f ${4:-} ]]; then
        echo '{"ok":false,"error":{"code":"USAGE"}}'; exit 1
    fi
    if [[ $2 == upgrade-preflight && -e $state/schema7 ]]; then
        echo '{"ok":false,"error":{"code":"LOCAL_SCHEMA_MISMATCH"}}'
        exit 1
    fi
    if [[ $version == new && -f $state/fail ]]; then exit 1; fi
    if [[ -f $state/query-fail ]]; then exit 1; fi
    drain=false; active='[]'; pending='[]'; unresolved='[]'; process=null; fields=
    [[ ! -f $state/drain ]] || drain=true
    [[ ! -f $state/busy ]] || active='[{}]'
    [[ ! -f $state/unresolved ]] || unresolved='[{}]'
    if [[ $2 == upgrade-preflight && -f $state/reviewed ]]; then
        [[ ${3:-} == --closeout && ${4:-} == "$CASE/review.json" && ${5:-} == --sha256 && ${6:-} == "$TEST_REVIEW_SHA" ]] || exit 1
        [[ ! -f $state/changed-after-drain || ! -f $state/drain ]] || exit 1
    fi
    [[ ! -f $state/pending ]] || pending='[{}]'
    [[ ! -f $state/live ]] || process='{"PID":1234}'
    if [[ $version == old && -f $state/legacy-null ]]; then pending=null; unresolved=null; fi
    if [[ -f $state/bad-new && $version == new ]]; then pending=null; fi
    if [[ ! -f $state/missing ]]; then fields="\"Unresolved\":$unresolved,"; fi
    printf '{"ok":true,"data":{"Draining":%s,"ActiveRuns":%s,%s"PendingCommands":%s,"Observer":{"Process":%s}}}\n' "$drain" "$active" "$fields" "$pending" "$process";;
upgrade-permissions)
    if [[ -f $state/restore-mode ]]; then
        rm "$state/restore-mode"; echo '{"ok":true,"data":{"repaired_files":1}}'
    else echo '{"ok":true,"data":{"repaired_files":0}}'; fi;;
upgrade-snapshot)
    schema=8; draining=false
    [[ ! -e $state/schema7 ]] || schema=7
    [[ ! -e $state/drain ]] || draining=true
    if [[ $3 != --source-status ]]; then
        mkdir "$3"
        cp "$state/schema7" "$3/"
        [[ $draining == false ]] || touch "$3/drain"
    fi
    printf '{"ok":true,"data":{"schema":%d,"draining":%s}}\n' "$schema" "$draining";;
drain-legacy)
    touch "$state/drain"; echo '{"ok":true,"data":{}}';;
migrate)
    [[ -e $state/drain && -e $state/schema7 ]]
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == before-commit ]]; then exit 1; fi
    rm "$state/schema7"
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == after-commit ]]; then exit 1; fi
    if [[ $state == "$FIXTURE_STATE" && ${FAULT:-} == changed-after-commit ]]; then touch "$state/busy"; exit 1; fi
    echo '{"ok":true,"data":{"local":8}}';;
drain)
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
cat > "$root/shims/launchctl" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $TEST_OS == Darwin ]]
agent=$HOME/Library/LaunchAgents/test.ato.plist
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
    program=$(jq -r '.Program // .ProgramArguments[0]' "$agent")
    printf 'fixture = {\n\tpath = %s\n\tprogram = %s\n' "$agent" "$program"
    printf '\targuments = {\n'
    jq -r '.ProgramArguments[]' "$agent" | sed 's/^/        /'
    printf '\t}\n\tdefault environment = {\n\t\tHOME => %s\n\t}\n' "$HOME"
    printf '\tinherited environment = {\n'
    if [[ -f $CASE/domain-state ]]; then printf '\t\tATO_HOME => %s\n' "$(cat "$CASE/domain-state")"; fi
    printf '\t}\n\tenvironment = {\n'
    jq -r '(.EnvironmentVariables // {}) | to_entries[] | "\t\t\(.key) => \(.value)"' "$agent"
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
    touch "$CASE/agent"
    version=$("$CASE/bin/ato" --version)
    if [[ -f $CASE/continuous && ( ! -f $CASE/crash || $version != 'ato new' ) ]]; then echo 415 > "$CASE/agent-pid"; fi
    printf 'bootstrap %s\n' "$version" >> "$CASE/service-log"
    if [[ ${FAULT:-} == bootstrap && $version == 'ato new' ]]; then kill -TERM "$PPID"; fi ;;
*) exit 1 ;;
esac
SH
cat > "$root/shims/plutil" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ $1 == -replace ]]; then
    jq --arg k "$2" --arg v "$4" 'setpath(($k | split(".") | map(tonumber? // .));$v)' "$5" > "$5.tmp"
    cat "$5.tmp" > "$5"; rm "$5.tmp"
else cat "$5"; fi
SH
cat > "$root/shims/ps" <<'SH'
#!/usr/bin/env bash
set -eu
[[ -f $CASE/agent-pid && $2 == "$(cat "$CASE/agent-pid")" ]] || exit 1
echo "fixture birth $2"
SH
cat > "$root/shims/dscacheutil" <<'SH'
#!/usr/bin/env bash
printf 'dir: %s\n' "$HOME"
SH
cat > "$root/shims/lsof" <<'SH'
#!/usr/bin/env bash
[[ ! -f $CASE/no-listener || $("$CASE/bin/ato" --version) != 'ato new' ]] || exit 1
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
new_case candidate-schema-mismatch Linux
touch "$FIXTURE_STATE/fail" "$FIXTURE_STATE/live"
expect_fail activate
untouched
for fault in none before-commit after-commit; do
    new_case "schema7-$fault" Linux
    export FAULT=$fault
    touch "$FIXTURE_STATE/schema7" "$FIXTURE_STATE/live"
    if [[ $fault == none ]]; then
        touch "$FIXTURE_STATE/tasks.db" "$FIXTURE_STATE/restore-mode"
        jq -n --arg f "$CASE/missing-review" --arg s "$(printf '%064d' 1)" \
            '{file:$f,sha256:$s}' > "$FIXTURE_STATE/upgrade-closeout.json"
    fi
    if [[ $fault == before-commit ]]; then
        expect_fail activate
        pair old
        [[ -e $FIXTURE_STATE/schema7 ]]
    else
        activate
        pair new
        [[ ! -e $FIXTURE_STATE/schema7 ]]
    fi
    backups=("$FIXTURE_STATE"/upgrade-backups/schema7.*/source)
    [[ ${#backups[@]} == 1 && -f ${backups[0]}/schema7 && -f ${backups[0]}/drain ]]
    [[ -e $FIXTURE_STATE/live && ! -e $FIXTURE_STATE/drain ]]
    [[ ! -e $FIXTURE_STATE/restore-mode ]]
    clean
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
touch "$CASE/review.json" "$FIXTURE_STATE/unresolved" "$FIXTURE_STATE/reviewed"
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
touch "$CASE/unit"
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
touch "$FIXTURE_STATE/live"
export FAULT=open
expect_term activate
pair new
[[ -e $FIXTURE_STATE/drain && -e $CASE/bin/.ato-upgrade.lock/old-ato ]]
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
