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
if [[ ${FIXTURE_CASE:-} == recovered-* && $* == *"02 renamed.plist" ]]; then
    case "$1/$2" in
        -type/Label) echo string; exit 0 ;;
        -extract/Label) printf actual.ato; exit 0 ;;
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
    print/gui/*/vendor\ helper)
        echo third-party >> "$FIXTURE_ROOT/queried"
        printf 'job = {\n\tpath = %s\n\tprogram = /opt/vendor/helper\n}\n' "$HOME/Library/LaunchAgents/01 third party.plist" ;;
    print/gui/*/actual.ato)
        echo ato >> "$FIXTURE_ROOT/queried"
        launcher=$FIXTURE_ROOT/bin/ato
        case $FIXTURE_CASE in
            path-ato|recovered-ato) launcher=ato ;;
            path-webhook|recovered-webhook) launcher=ato-webhook ;;
        esac
        printf 'job = {\n\tprogram = /usr/bin/env\n\targuments = {\n\t\t/usr/bin/env\n\t\t%s\n\t\tserve\n\t}\n' "$launcher"
        if [[ $FIXTURE_CASE != unknown ]]; then printf '\tpath = %s\n' "$HOME/Library/LaunchAgents/02 renamed.plist"; fi
        printf '\tenvironment = {\n\t\tPATH => %s/bin:/usr/bin:/bin\n\t}\n\tstate = running\n\tpid = 413\n}\n' "$FIXTURE_ROOT" ;;
    print/gui/*)
        printf 'domain = {\n\tservices = {\n\t\t    0      -  vendor helper\n'
        if [[ $FIXTURE_CASE != unrelated ]]; then printf '\t\t  413      0  actual.ato\n'; fi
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
    runtime-status)
        echo '{"ok":true,"data":{"Draining":true,"ActiveRuns":[],"Unresolved":[],"PendingCommands":[],"Observer":{"Process":null}}}' ;;
    *) exit 1 ;;
esac
SH
sed 's/VERSION/old/' "$root/template" > "$root/bin/ato"
cp "$root/bin/ato" "$root/bin/ato-webhook"
sed 's/VERSION/new/' "$root/template" > "$root/new"
chmod +x "$root/shims/"* "$root/bin/"* "$root/new"

activate() { bash "$repo/packaging/go/activate.sh" "$root/new" "$root/new" "$root/bin"; }

for scenario in loaded unknown path-ato path-webhook recovered-ato recovered-webhook; do
    export FIXTURE_CASE=$scenario
    if activate > "$root/result" 2>&1; then
        printf 'Unexpected upgrade with %s launchd evidence\n' "$scenario" >&2
        exit 1
    fi
    case $scenario in
        loaded) grep -F 'loaded actual.ato uses this launcher' "$root/result" ;;
        *) grep -F 'cannot establish whether' "$root/result" ;;
    esac
    grep -qx third-party "$root/queried"
    grep -qx ato "$root/queried"
    [[ ! -e $root/runtime && ! -e $root/bin/.ato-upgrade.lock ]]
    [[ $("$root/bin/ato" --version) == 'ato old' ]]
    [[ $("$root/bin/ato-webhook" --version) == 'ato old' ]]
    rm "$root/queried"
done

export FIXTURE_CASE=unrelated
rm "$agents/02 renamed.plist"
activate
grep -qx third-party "$root/queried"
[[ $("$root/bin/ato" --version) == 'ato new' && ! -e $root/bin/.ato-upgrade.lock ]]
[[ $("$root/bin/ato-webhook" --version) == 'ato new' ]]
