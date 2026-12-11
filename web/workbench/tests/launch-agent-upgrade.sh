#!/usr/bin/env bash
# Exercise discovery with loaded definitions independent of damaged plists.
set -euo pipefail
repo=$(cd "$(dirname "$0")/../../.." && pwd -P)
root=$(mktemp -d "${TMPDIR:-/tmp}/ato-launch-agent.XXXXXXXX")
trap 'rm -rf -- "$root"' EXIT
root=$(cd "$root" && pwd -P)
export HOME=$root/home ATO_HOME=$root/state
export FIXTURE_ROOT=$root PATH="$root/shims:$PATH"
agents=$HOME/Library/LaunchAgents
mkdir -p "$agents" "$ATO_HOME" "$root/shims" "$root/bin"
printf '<plist><dict>\n' > "$agents/01 third party.plist"
printf '<plist><dict><key>Label</key>\n' > "$agents/02 renamed.plist"
ln "$agents/02 renamed.plist" "$root/vendor.plist"

cat > "$root/shims/uname" <<'SH'
#!/usr/bin/env bash
echo Darwin
SH
cat > "$root/shims/dscacheutil" <<'SH'
#!/usr/bin/env bash
printf 'dir: %s\n' "$HOME"
SH
cat > "$root/shims/plutil" <<'SH'
#!/usr/bin/env bash
if [[ $* == *"02 renamed.plist" ]]; then
    case ${FIXTURE_CASE:-} in
        edited-label|edited-label-*) label=edited.ato ;;
        recovered-vendor-*) label=vendor.collision ;;
        recovered-two-ato) label=current.ato ;;
        recovered-*) label=actual.ato ;;
        *) exit 1 ;;
    esac
    case "$1/$2" in
        -type/Label) echo string; exit 0 ;;
        -extract/Label) printf '%s' "$label"; exit 0 ;;
        -type/Program)
            if [[ $label == current.ato ]]; then echo string; exit 0; fi ;;
        -extract/Program)
            if [[ $label == current.ato ]]; then printf '%s' "$FIXTURE_ROOT/bin/ato"; exit 0; fi ;;
    esac
fi
exit 1
SH
cat > "$root/shims/launchctl" <<'SH'
#!/usr/bin/env bash
set -eu
case "$1/$2" in
    getenv/HOME) echo "$HOME" ;;
    getenv/ATO_HOME) echo "$ATO_HOME" ;;
    print/gui/*/edited.ato)
        printf 'Could not find service edited.ato\n' >&2
        exit 1 ;;
    print/gui/*/vendor\ helper)
        echo third-party >> "$FIXTURE_ROOT/queried"
        printf 'job = {\n\tpath = %s\n' "$HOME/Library/LaunchAgents/01 third party.plist"
        case $FIXTURE_CASE in
            unrelated-direct) printf '\tprogram = /bin/echo\n\targuments = {\n\t\t/bin/echo\n\t\tato\n\t}\n' ;;
            unrelated-env-reset) printf '\tprogram = /usr/bin/env\n\targuments = {\n\t\t/usr/bin/env\n\t\t-i\n\t\t/bin/echo\n\t\tato\n\t}\n' ;;
            unrelated-env) printf '\tprogram = /usr/bin/env\n\targuments = {\n\t\t/usr/bin/env\n\t\t/bin/echo\n\t\tato\n\t}\n' ;;
            *) printf '\tprogram = /opt/vendor/helper\n' ;;
        esac
        printf '}\n' ;;
    print/gui/*/vendor.collision)
        echo collision >> "$FIXTURE_ROOT/queried"
        printf 'job = {\n\tprogram = /opt/vendor/helper\n'
        case $FIXTURE_CASE in
            recovered-vendor-relative) printf '\tpath = relative.plist\n' ;;
            recovered-vendor-same-origin) printf '\tpath = %s\n' "$HOME/Library/LaunchAgents/02 renamed.plist" ;;
            recovered-vendor-hardlink) printf '\tpath = %s\n' "$FIXTURE_ROOT/vendor.plist" ;;
        esac
        printf '}\n' ;;
    print/gui/*/current.ato)
        echo current >> "$FIXTURE_ROOT/queried"
        printf 'job = {\n\tpath = %s\n\tprogram = %s\n}\n' "$HOME/Library/LaunchAgents/02 renamed.plist" "$FIXTURE_ROOT/bin/ato" ;;
    print/gui/*/actual.ato)
        echo ato >> "$FIXTURE_ROOT/queried"
        launcher=$FIXTURE_ROOT/bin/ato
        case $FIXTURE_CASE in
            path-ato|recovered-ato) launcher=ato ;;
            path-webhook|recovered-webhook) launcher=ato-webhook ;;
            edited-label-relative|edited-label-no-workdir) launcher=./ato ;;
            edited-label-relative-alias) launcher=./runner ;;
            edited-label-bare-alias|edited-label-env-path) launcher=runner ;;
        esac
        if [[ $FIXTURE_CASE == volume-gate-env ]]; then
            printf 'job = {\n\tprogram = /opt/ato_macos_volume_gate.sh\n\targuments = {\n\t\t/opt/ato_macos_volume_gate.sh\n\t\t--\n\t\t/usr/bin/env\n\t\t%s\n\t\tserve\n\t}\n' "$launcher"
        elif [[ $FIXTURE_CASE == edited-label-shell || $FIXTURE_CASE == edited-label-shell-command ]]; then
            if [[ $FIXTURE_CASE == edited-label-shell-command ]]; then launcher="exec '$launcher' serve"; fi
            printf 'job = {\n\tprogram = /bin/sh\n\targuments = {\n\t\t/bin/sh\n\t\t-c\n\t\t%s\n\t}\n' "$launcher"
        elif [[ $FIXTURE_CASE == edited-label-env-path ]]; then
            printf 'job = {\n\tprogram = /usr/bin/env\n\targuments = {\n\t\t/usr/bin/env\n\t\tPATH=%s/bin\n\t\t%s\n\t}\n' "$FIXTURE_ROOT" "$launcher"
        else
            printf 'job = {\n\tprogram = /usr/bin/env\n\targuments = {\n\t\t/usr/bin/env\n\t\t%s\n\t\tserve\n\t}\n' "$launcher"
        fi
        case $FIXTURE_CASE in
            edited-label-relative|edited-label-relative-alias) printf '\tworking directory = %s/bin\n' "$FIXTURE_ROOT" ;;
        esac
        if [[ $FIXTURE_CASE != unknown ]]; then printf '\tpath = %s\n' "$HOME/Library/LaunchAgents/02 renamed.plist"; fi
        printf '\tenvironment = {\n\t\tPATH => %s/bin:/usr/bin:/bin\n\t}\n\tstate = running\n\tpid = 413\n}\n' "$FIXTURE_ROOT" ;;
    print/gui/*)
        printf 'domain = {\n\tservices = {\n\t\t    0      -  vendor helper\n'
        if [[ $FIXTURE_CASE == recovered-vendor-* ]]; then printf '\t\t    0      -  vendor.collision\n'; fi
        if [[ $FIXTURE_CASE == recovered-two-ato ]]; then printf '\t\t    0      -  current.ato\n'; fi
        if [[ $FIXTURE_CASE != unrelated-* ]]; then printf '\t\t  413      0  actual.ato\n'; fi
        printf '\t}\n}\n' ;;
    *) exit 1 ;;
esac
SH
cat > "$root/template" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ $1 == --version ]]; then echo 'ato VERSION'; exit; fi
echo "$*" >> "$FIXTURE_ROOT/runtime"
case $2 in
    runtime-status|upgrade-preflight)
        echo '{"ok":true,"data":{"Draining":true,"ActiveRuns":[],"Unresolved":[],"PendingCommands":[],"Observer":{"Process":null}}}' ;;
    *) exit 1 ;;
esac
SH
sed 's/VERSION/old/' "$root/template" > "$root/bin/ato"
cp "$root/bin/ato" "$root/bin/ato-webhook"
sed 's/VERSION/new/' "$root/template" > "$root/new"
chmod +x "$root/shims/"* "$root/bin/"* "$root/new"
ln -s ato "$root/bin/runner"

activate() { bash "$repo/packaging/go/activate.sh" "$root/new" "$root/new" "$root/bin"; }

for scenario in loaded volume-gate-env unknown path-ato path-webhook recovered-ato recovered-webhook edited-label \
    edited-label-relative edited-label-relative-alias edited-label-no-workdir \
    edited-label-bare-alias edited-label-env-path edited-label-shell edited-label-shell-command \
    recovered-vendor-missing recovered-vendor-relative recovered-vendor-same-origin recovered-vendor-hardlink \
    recovered-two-ato; do
    export FIXTURE_CASE=$scenario
    if activate > "$root/result" 2>&1; then
        printf 'Unexpected upgrade with %s launchd evidence\n' "$scenario" >&2
        exit 1
    fi
    case $scenario in
        loaded|volume-gate-env) grep -F 'loaded actual.ato uses this launcher' "$root/result" ;;
        unknown) grep -F 'loaded actual.ato references an ATO launcher but has no restartable service definition' "$root/result" ;;
        edited-label|edited-label-relative|edited-label-relative-alias|edited-label-shell) grep -F 'now declares edited.ato' "$root/result" ;;
        recovered-vendor-*)
            grep -F 'loaded actual.ato uses this launcher' "$root/result" | grep -F 'now declares vendor.collision'
            grep -qx collision "$root/queried" ;;
        recovered-two-ato)
            grep -F 'loaded actual.ato uses this launcher' "$root/result" | grep -F 'now declares current.ato'
            grep -qx current "$root/queried" ;;
        *) grep -F 'cannot establish whether' "$root/result" ;;
    esac
    grep -qx third-party "$root/queried"
    grep -qx ato "$root/queried"
    [[ ! -e $root/runtime && ! -e $root/bin/.ato-upgrade.lock ]]
    [[ $("$root/bin/ato" --version) == 'ato old' ]]
    [[ $("$root/bin/ato-webhook" --version) == 'ato old' ]]
    rm "$root/queried"
done

rm "$agents/02 renamed.plist"
for scenario in unrelated-direct unrelated-env unrelated-env-reset; do
    export FIXTURE_CASE=$scenario
    sed 's/VERSION/old/' "$root/template" > "$root/bin/ato"
    cp "$root/bin/ato" "$root/bin/ato-webhook"
    if ! activate; then
        printf 'Unexpected refusal with %s launchd evidence\n' "$scenario" >&2
        exit 1
    fi
    grep -qx third-party "$root/queried"
    [[ $("$root/bin/ato" --version) == 'ato new' && ! -e $root/bin/.ato-upgrade.lock ]]
    [[ $("$root/bin/ato-webhook" --version) == 'ato new' ]]
    rm "$root/queried"
done
