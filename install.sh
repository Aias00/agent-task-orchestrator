#!/bin/sh
set -eu
case "${1:-}" in
    --help|-h) echo 'Usage: sh install.sh [--bin-dir PATH] [--skills-dir PATH] [--launch-agent PLIST | --user-unit UNIT | --no-services] [--closeout FILE --closeout-sha256 SHA256] ...'; exit 0 ;;
esac
skip_value=0
for arg in "$@"; do
    if [ "$skip_value" = 1 ]; then skip_value=0; continue; fi
    case "$arg" in
        --bin-dir|--skills-dir|--launch-agent|--user-unit|--closeout|--closeout-sha256) skip_value=1 ;;
        --editable|--venv-dir|--server|--venv-dir=*)
            echo 'This Go installer has no Python install mode. See packaging/go/README.md for the v2.5.0 migration procedure.' >&2
            exit 2 ;;
    esac
done
command -v git >/dev/null 2>&1 || { echo 'ATO requires Git.' >&2; exit 1; }
if [ -z "${ATO_INSTALL_REF:-}" ] && [ "$(basename -- "$0")" = install.sh ] && [ -f "$0" ]; then
    local_src=$(CDPATH= cd -P -- "$(dirname -- "$0")" && pwd)
    if [ -r "$local_src/packaging/go/install-source.sh" ]; then
        exec bash "$local_src/packaging/go/install-source.sh" "$@"
    fi
fi
checkout=$(mktemp -d "${TMPDIR:-/tmp}/ato-install.XXXXXXXX")
trap 'rm -rf -- "$checkout"' 0
trap 'exit 1' HUP INT TERM
git init --quiet "$checkout"
git -C "$checkout" fetch --quiet --depth=1 -- https://github.com/Aias00/agent-task-orchestrator.git "${ATO_INSTALL_REF:-main}"
git -C "$checkout" checkout --quiet --detach FETCH_HEAD
[ -f "$checkout/packaging/go/install-source.sh" ] || {
    echo 'Selected ref has no Go installer. See packaging/go/README.md for migration from the historical Python installer.' >&2
    exit 2
}
bash "$checkout/packaging/go/install-source.sh" "$@"
