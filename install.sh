#!/bin/sh
set -eu
case "${1:-}" in
    --help|-h) echo 'Usage: sh install.sh [--bin-dir PATH] [--skills-dir PATH] [--launch-agent PLIST | --user-unit UNIT] ...'; exit 0 ;;
esac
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
bash "$checkout/packaging/go/install-source.sh" "$@"
