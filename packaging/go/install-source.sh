#!/usr/bin/env bash
# Build from the selected checkout, then activate using the bundle upgrade path.
set -euo pipefail
src=$(cd "$(dirname "$0")/../.." && pwd -P)
bin_dir=$HOME/.local/bin
skills_dir=
services=()
while (($#)); do
    case $1 in
        --help|-h)
            echo 'Usage: install.sh [--bin-dir DIR] [--skills-dir DIR] [--launch-agent PLIST | --user-unit UNIT] ...'
            exit 0 ;;
        --bin-dir|--skills-dir|--launch-agent|--user-unit)
            [[ $# -ge 2 && -n $2 ]] || { echo "Missing value for $1" >&2; exit 2; }
            case $1 in
                --bin-dir) bin_dir=$2 ;;
                --skills-dir) skills_dir=$2 ;;
                *) services+=("$1" "$2") ;;
            esac
            shift 2 ;;
        *) echo "Unknown argument: $1" >&2; exit 2 ;;
    esac
done
mkdir -p "$bin_dir"
stage=$(mktemp -d "$bin_dir/.ato-build.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
stage=$(cd "$stage" && pwd -P)
(cd "$src" && go build -mod=readonly -trimpath -o "$stage/" ./cmd/ato ./cmd/ato-webhook)
if [[ -n $skills_dir ]]; then
    mkdir -p "$skills_dir/ato"
    if [[ $(cd "$skills_dir/ato" && pwd -P) == "$(cd "$src/skills/ato" && pwd -P)" ]]; then skills_dir=; fi
    [[ -z $skills_dir || $(cd "$skills_dir" && pwd -P) != "$(cd "$bin_dir" && pwd -P)" ]] || { echo 'Skills and bin directories must differ' >&2; exit 2; }
fi
bash "$src/packaging/go/activate.sh" "$stage/ato" "$stage/ato-webhook" "$bin_dir" ${services[@]+"${services[@]}"}
if [[ -n $skills_dir ]]; then
    rm -rf -- "$skills_dir/ato/references" "$skills_dir/ato/templates" "$skills_dir/ato/scripts"
    cp "$src/skills/ato/SKILL.md" "$skills_dir/ato/"
    cp -R "$src/skills/ato/references" "$src/skills/ato/templates" "$src/skills/ato/scripts" "$skills_dir/ato/"
    find "$skills_dir/ato/SKILL.md" "$skills_dir/ato/references" "$skills_dir/ato/templates" "$skills_dir/ato/scripts" -type f -exec chmod 0644 {} +
fi
