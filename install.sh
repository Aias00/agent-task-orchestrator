#!/bin/sh
set -eu

die() {
    printf 'ATO installer: %s\n' "$*" >&2
    exit 1
}

local_signing_needed() {
    [ "$(uname -s)" = Darwin ] || return 1
    record=$bin_dir/.ato-macos-local-sign
    [ -n "$local_sign" ] || [ -e "$record" ] || [ -L "$record" ] ||
        [ -e "$record.keychain-db" ] || [ -L "$record.keychain-db" ] || {
        for name in ato ato-webhook; do
            if [ -f "$bin_dir/$name" ] &&
                codesign --display --verbose=2 "$bin_dir/$name" 2>&1 |
                    grep -Fxq "Identifier=io.github.aias00.$name"; then return 0; fi
        done
        return 1
    }
}

supports_local_signing() {
    [ -f "$1" ] && bash "$1" --supports-macos-local-sign >/dev/null 2>&1
}

supports_env_wrapper() {
    [ -f "$1" ] && bash "$1" --supports-env-wrapper >/dev/null 2>&1
}

require_env_wrapper() {
    if [ -n "$env_wrapper" ] && ! supports_env_wrapper "$1"; then
        die 'selected installer predates --env-wrapper. Use a current checkout to activate the verified binaries.'
    fi
}

require_local_signing() {
    if local_signing_needed && ! supports_local_signing "$1"; then
        die 'selected installer predates macOS local signing. Use a current checkout and its offline installer or activate.sh with the verified older binaries.'
    fi
}

source_install() {
    command -v git >/dev/null 2>&1 || { echo 'ATO requires Git.' >&2; exit 1; }
    if [ -z "${ATO_INSTALL_REF:-}" ] && [ "$(basename -- "$0")" = install.sh ] && [ -f "$0" ]; then
        local_src=$(CDPATH= cd -P -- "$(dirname -- "$0")" && pwd)
        if [ -r "$local_src/packaging/go/install-source.sh" ]; then
            require_local_signing "$local_src/packaging/go/activate.sh"
            require_env_wrapper "$local_src/packaging/go/activate.sh"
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
    require_local_signing "$checkout/packaging/go/activate.sh"
    require_env_wrapper "$checkout/packaging/go/activate.sh"
    bash "$checkout/packaging/go/install-source.sh" "$@"
}

download() {
    case "$1" in
        https://*)
            if command -v curl >/dev/null 2>&1; then
                curl --disable --proto '=https' --proto-redir '=https' -fsSL "$1" -o "$2"
            elif command -v wget >/dev/null 2>&1; then
                # Follow redirects explicitly so each destination is HTTPS.
                url=$1
                redirects=0
                while [ "$redirects" -le 5 ]; do
                    if wget --https-only --max-redirect=0 --server-response -O "$2" "$url" 2>"$stage/wget-response"; then
                        return 0
                    fi
                    url=$(awk '
                        { sub(/\r$/, "") }
                        $1 ~ /^HTTP\// { status = $2; location = "" }
                        tolower($1) == "location:" && NF == 2 { location = $2 }
                        END { if (status ~ /^30[12378]$/) print location }
                    ' "$stage/wget-response")
                    case "$url" in
                        https://*) redirects=$((redirects + 1)) ;;
                        *) die 'HTTPS release download failed or returned an unsafe redirect' ;;
                    esac
                done
                die 'too many HTTPS release redirects'
            else
                die 'install curl or wget'
            fi ;;
        file:///*) cp "${1#file://}" "$2" ;;
        *) die 'expected an HTTPS release URL or a local file fixture' ;;
    esac
}

checksum() {
    if command -v sha256sum >/dev/null 2>&1; then
        result=$(sha256sum < "$1") || return
    else
        result=$(shasum -a 256 < "$1") || return
    fi
    printf '%s\n' "${result%% *}"
}

from_source=${ATO_INSTALL_REF:+yes}
version=
bin_dir=$HOME/.local/bin
skills_dir=
local_sign=
env_wrapper=
remaining=$#
while [ "$remaining" -gt 0 ]; do
    option=$1
    shift
    remaining=$((remaining - 1))
    case "$option" in
        --help|-h)
            echo 'Usage: sh install.sh [--version X.Y.Z | --from-source] [--bin-dir DIR] [--skills-dir DIR] [--macos-local-sign] [--launch-agent PLIST [--env-wrapper EXEC --confirm-wrapper-homes] | --user-unit UNIT | --no-services] [--closeout FILE --closeout-sha256 SHA256]'
            exit 0 ;;
        --from-source) from_source=yes ;;
        --version|--bin-dir|--skills-dir|--launch-agent|--env-wrapper|--user-unit|--closeout|--closeout-sha256)
            [ "$remaining" -gt 0 ] && [ -n "$1" ] || die "missing value for $option"
            value=$1
            shift
            remaining=$((remaining - 1))
            case "$option" in
                --version) version=$value ;;
                --bin-dir) bin_dir=$value ;;
                --skills-dir) skills_dir=$value ;;
                --env-wrapper) env_wrapper=yes; set -- "$@" "$option" "$value" ;;
                *) set -- "$@" "$option" "$value" ;;
            esac ;;
        --no-services|--confirm-wrapper-homes) set -- "$@" "$option" ;;
        --macos-local-sign) local_sign=yes; set -- "$@" "$option" ;;
        --editable|--venv-dir|--server|--venv-dir=*)
            die 'Python install mode is unavailable. See packaging/go/README.md for v2.5.0 migration.' ;;
        *) die "unknown argument: $option" ;;
    esac
done

[ -z "$local_sign" ] || [ "$(uname -s)" = Darwin ] || die '--macos-local-sign requires macOS'
[ -z "$env_wrapper" ] || [ "$(uname -s)" = Darwin ] || die '--env-wrapper requires macOS'

if [ "$from_source" = yes ]; then
    [ -z "$version" ] || die 'use ATO_INSTALL_REF to select a source ref'
    set -- --bin-dir "$bin_dir" "$@"
    if [ -n "$skills_dir" ]; then set -- --skills-dir "$skills_dir" "$@"; fi
    source_install "$@"
    exit
fi

export LC_ALL=C
umask 077
case "$(uname -s):$(uname -m)" in
    Darwin:arm64) os=darwin; arch=arm64 ;;
    Linux:x86_64) os=linux; arch=amd64 ;;
    Linux:aarch64) os=linux; arch=arm64 ;;
    *) die 'unsupported release platform. Use --from-source to build locally.' ;;
esac

stage=$(mktemp -d "${TMPDIR:-/tmp}/ato-release-install.XXXXXXXX")
trap 'rm -rf -- "$stage"' 0
trap 'exit 1' HUP INT TERM
if [ -z "$version" ]; then
    download https://api.github.com/repos/Aias00/agent-task-orchestrator/releases/latest "$stage/latest"
    version=$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"v\([0-9.]*\)".*/\1/p' "$stage/latest")
    [ -n "$version" ] || die 'latest release did not provide a stable version'
fi
[ "${#version}" -le 64 ] &&
    printf '%s\n' "$version" | awk 'NR != 1 || $0 !~ /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.[1-9][0-9]*)?$/ {exit 1}' ||
    die 'expected version X.Y.Z or X.Y.Z-rc.N'
base=${ATO_RELEASE_BASE_URL:-https://github.com/Aias00/agent-task-orchestrator/releases/download}
asset=ato-go-$version-$os-$arch.tar.gz
download "${base%/}/v$version/SHA256SUMS" "$stage/SHA256SUMS"
download "${base%/}/v$version/$asset" "$stage/$asset"
expected=$(awk -v asset="$asset" '$2 == asset { if (NF != 2 || seen++) exit 1; print $1 } END {if (!seen) exit 1}' "$stage/SHA256SUMS") ||
    die 'expected one checksum for the release archive'
actual=$(checksum "$stage/$asset")
[ "$actual" = "$expected" ] || die 'release archive SHA256 mismatch'

payload='ato-go ato-webhook activate.sh LICENSE THIRD-PARTY-NOTICES.txt'
if [ "$os" = linux ]; then payload="$payload ato-agent-v1 ato-bwrap-v1"; fi
tar -tzf "$stage/$asset" > "$stage/members"
if [ "$(tail -n 1 "$stage/members")" = skills.tar ]; then payload="$payload skills.tar"; fi
# The release packages fixed regular files, allowing extraction without links
# or paths that could escape the private staging directory.
[ "$(cat "$stage/members")" = "$(printf '%s\n' MANIFEST $payload)" ] || die 'unexpected archive members'
tar -tvzf "$stage/$asset" > "$stage/types"
awk 'substr($0,1,1) != "-" {exit 1}' "$stage/types" || die 'archive includes non-regular files'
tar -xzf "$stage/$asset" -C "$stage"
cgo=0
if [ "$os" = darwin ]; then cgo=1; fi
awk -v version="$version" -v os="$os" -v arch="$arch" -v cgo="$cgo" '
    NR == 1 && $0 != "ato-go-release 1" {exit 1}
    NR == 2 && $0 != "version " version {exit 1}
    NR == 3 && ($0 !~ /^source [0-9a-f]+$/ || length($2) != 40) {exit 1}
    NR == 4 && $0 != "goos " os {exit 1}
    NR == 5 && $0 != "goarch " arch {exit 1}
    NR == 6 && $0 != "cgo " cgo {exit 1}
    NR == 7 && $0 !~ /^go [0-9]+\.[0-9]+\.[0-9]+$/ {exit 1}
    END {if (NR < 7) exit 1}
' "$stage/MANIFEST" || die 'release manifest metadata mismatch'
for name in $payload; do
    digest=$(checksum "$stage/$name")
    printf 'sha256 %s %s\n' "$digest" "$name"
done > "$stage/expected-payload"
sed '1,7d' "$stage/MANIFEST" > "$stage/manifest-payload"
cmp -s "$stage/expected-payload" "$stage/manifest-payload" || die 'release manifest payload mismatch'

if [ -n "$skills_dir" ]; then
    [ -f "$stage/skills.tar" ] || die 'selected release lacks bundled skills. Use --from-source with the matching ref.'
    tar -tf "$stage/skills.tar" > "$stage/skill-members"
    awk '/^\// || /(^|\/)\.\.(\/|$)/ {exit 1}' "$stage/skill-members" || die 'unsafe path in skills archive'
    tar -tvf "$stage/skills.tar" > "$stage/skill-types"
    awk 'substr($0,1,1) !~ /^[-d]$/ {exit 1}' "$stage/skill-types" || die 'skills archive includes non-regular files'
    mkdir "$stage/skills"
    tar -xf "$stage/skills.tar" -C "$stage/skills"
    set -- --skills-source "$stage/skills/skills/ato" --skills-dir "$skills_dir" "$@"
fi
mkdir -p "$bin_dir"
activator=$stage/activate.sh
if { local_signing_needed && ! supports_local_signing "$activator"; } ||
   { [ -n "$env_wrapper" ] && ! supports_env_wrapper "$activator"; }; then
    if [ "$(basename -- "$0")" = install.sh ] && [ -f "$0" ]; then
        local_src=$(CDPATH= cd -P -- "$(dirname -- "$0")" && pwd)
        activator=$local_src/packaging/go/activate.sh
    fi
    require_local_signing "$activator"
    require_env_wrapper "$activator"
fi
bash "$activator" "$stage/ato-go" "$stage/ato-webhook" "$bin_dir" "$@"
