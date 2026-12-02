#!/usr/bin/env bash
# Exercise an actual activation with synthetic CLI state. Never operate on a host instance.
set -euo pipefail
base=$(cd "$(dirname "$0")/.." && pwd)
root=$(mktemp -d)
trap 'rm -rf -- "$root"' EXIT
export HOME="$root/home" ATO_HOME="$root/state" XDG_RUNTIME_DIR="$root/no-user-bus"
mkdir -p "$HOME" "$ATO_HOME" "$root/old" "$root/new" "$root/bin"
cat > "$root/template" <<'CLI'
#!/usr/bin/env bash
set -eu
version=VERSION
if [[ $1 == --version ]]; then echo "ato $version"; exit; fi
echo "$version $*" >> "$ATO_HOME/log"
case "$2" in
runtime-status)
    if [[ $version == new && -f $ATO_HOME/fail ]]; then exit 1; fi
    drain=false; active=null; process=null
    [[ ! -f $ATO_HOME/drain ]] || drain=true
    [[ ! -f $ATO_HOME/busy ]] || active='[{}]'
    [[ ! -f $ATO_HOME/live ]] || process='{"PID":1234}'
    printf '{"ok":true,"data":{"Draining":%s,"ActiveRuns":%s,"PendingCommands":null,"Unresolved":null,"Observer":{"Process":%s}}}\n' "$drain" "$active" "$process";;
drain) if [[ $4 == open ]]; then rm -f "$ATO_HOME/drain"; else touch "$ATO_HOME/drain"; fi; echo '{"ok":true,"data":{}}';;
observer-stop) rm -f "$ATO_HOME/live"; echo '{"ok":true,"data":{}}';;
observer-start) touch "$ATO_HOME/live"; echo '{"ok":true,"data":{}}';;
*) exit 1 ;;
esac
CLI
for v in old new; do
    sed "s/version=VERSION/version=$v/" "$root/template" > "$root/$v/ato"
    chmod +x "$root/$v/ato"
    cp "$root/$v/ato" "$root/$v/ato-webhook"
done
activate() { bash "$base/activate.sh" "$root/new/ato" "$root/new/ato-webhook" "$root/bin"; }
ln -s ../old/ato "$root/bin/ato"
ln -s ../old/ato-webhook "$root/bin/ato-webhook"
touch "$ATO_HOME/busy" "$ATO_HOME/live"
if activate; then exit 1; fi
[[ ! -e $ATO_HOME/drain && -e $ATO_HOME/live && -L $root/bin/ato ]]
! grep -q 'observer-stop' "$ATO_HOME/log" || exit 1
rm "$ATO_HOME/busy"
touch "$ATO_HOME/fail"
if activate; then exit 1; fi
[[ ! -e $ATO_HOME/drain && -e $ATO_HOME/live && -L $root/bin/ato && -L $root/bin/ato-webhook ]]
[[ $("$root/bin/ato" --version) == 'ato old' ]]
rm "$ATO_HOME/fail"
: > "$ATO_HOME/log"
activate
[[ $("$root/bin/ato" --version) == 'ato new' && ! -e $ATO_HOME/drain && -e $ATO_HOME/live ]]
awk '/old system observer-stop/{stop=NR} /new system runtime-status/{if(!stop)exit 1} /new system observer-start/{start=NR} END{if(!stop || start<=stop)exit 1}' "$ATO_HOME/log"
rm "$ATO_HOME/live"
touch "$ATO_HOME/drain"
activate
[[ -e $ATO_HOME/drain && ! -e $ATO_HOME/live && ! -e $root/bin/.ato-upgrade.lock ]]
