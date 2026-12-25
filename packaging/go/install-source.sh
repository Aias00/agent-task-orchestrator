#!/usr/bin/env bash
# Build from the selected checkout, then activate using the bundle upgrade path.
set -euo pipefail
src=$(cd "$(dirname "$0")/../.." && pwd -P)
bin_dir=$HOME/.local/bin
skills_dir=
services=()
local_sign=0
env_wrapper=0
while (($#)); do
    case $1 in
        --help|-h)
            echo 'Usage: install-source.sh [--bin-dir DIR] [--skills-dir DIR] [--macos-local-sign] [--launch-agent PLIST [--env-wrapper EXEC --confirm-wrapper-homes] | --user-unit UNIT | --no-services] [--closeout FILE --closeout-sha256 SHA256] ...'
            exit 0 ;;
        --editable|--venv-dir|--server|--venv-dir=*)
            echo 'This Go installer has no Python install mode. See packaging/go/README.md for the v2.5.0 migration procedure.' >&2
            exit 2 ;;
        --no-services|--confirm-wrapper-homes) services+=("$1"); shift ;;
        --macos-local-sign) local_sign=1; services+=("$1"); shift ;;
        --bin-dir|--skills-dir|--launch-agent|--env-wrapper|--user-unit|--closeout|--closeout-sha256)
            [[ $# -ge 2 && -n $2 ]] || { echo "Missing value for $1" >&2; exit 2; }
            case $1 in
                --bin-dir) bin_dir=$2 ;;
                --skills-dir) skills_dir=$2 ;;
                --env-wrapper) env_wrapper=1; services+=("$1" "$2") ;;
                *) services+=("$1" "$2") ;;
            esac
            shift 2 ;;
        *) echo "Unknown argument: $1" >&2; exit 2 ;;
    esac
done
if (( local_sign )) && [[ $(uname -s) != Darwin ]]; then
    echo 'ATO installer: --macos-local-sign requires macOS' >&2
    exit 2
fi
if (( env_wrapper )) && [[ $(uname -s) != Darwin ]]; then
    echo 'ATO installer: --env-wrapper requires macOS' >&2
    exit 2
fi
mkdir -p "$bin_dir"
stage=$(mktemp -d "$bin_dir/.ato-build.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
stage=$(cd "$stage" && pwd -P)
(cd "$src" && go build -mod=readonly -trimpath -o "$stage/" ./cmd/ato ./cmd/ato-webhook)
if [[ -n $skills_dir ]]; then
    services+=(--skills-source "$src/skills/ato" --skills-dir "$skills_dir")
fi
bash "$src/packaging/go/activate.sh" "$stage/ato" "$stage/ato-webhook" "$bin_dir" ${services[@]+"${services[@]}"}
