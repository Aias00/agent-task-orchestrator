#!/usr/bin/env bash
# Install from a real host release bundle using an isolated local mirror.
set -euo pipefail
repo=$(cd "$(dirname "$0")/../../.." && pwd -P)
source "$repo/packaging/go/common.sh"
detect_host
root=$(mktemp -d "${TMPDIR:-/tmp}/ato-release-install-test.XXXXXXXX")
root=$(cd "$root" && pwd -P)
trap 'rm -rf -- "$root"' EXIT

target_os=$HOST_OS
target_arch=$HOST_ARCH
select_payload
mkdir "$root/home" "$root/mirror" "$root/no-go"
for tool in go git; do
    printf '#!/bin/sh\ntouch "%s/unexpected-tool"\nexit 99\n' "$root" > "$root/no-go/$tool"
    chmod +x "$root/no-go/$tool"
done
cat > "$root/no-go/launchctl" <<'SH'
#!/bin/sh
[ "$1" = print ] || exit 99
case "$2" in
    gui/*/*) echo 'Could not find specified service' >&2 ;;
    gui/*) echo 'Could not find domain' >&2 ;;
esac
exit 1
SH
cat > "$root/no-go/systemctl" <<'SH'
#!/bin/sh
[ "$1" = --user ] && [ "$2" = list-units ]
SH
cat > "$root/no-go/curl" <<'SH'
#!/bin/sh
set -eu
while [ "$#" -gt 0 ] && [ "$1" != 'https://api.github.com/repos/Aias00/agent-task-orchestrator/releases/latest' ]; do
    shift
done
[ "$#" -eq 3 ] && [ "$2" = -o ]
cp "$ATO_FIXTURE_LATEST" "$3"
SH
chmod +x "$root/no-go/launchctl" "$root/no-go/systemctl" "$root/no-go/curl"

# Resolve the checkout's toolchain before the release builder pins local mode.
toolchain_bin=$(cd "$repo" && go env GOROOT)/bin
[[ $(GOTOOLCHAIN=local "$toolchain_bin/go" env GOVERSION) == "go$RELEASE_GO_VERSION" ]] ||
    die "install/select Go $RELEASE_GO_VERSION before running the download test"
build_path=$toolchain_bin:$PATH
if [[ $HOST_OS == darwin ]] && ! /usr/sbin/sysctl -n hw.optional.arm64 >/dev/null 2>&1; then
    # Some sandboxes deny sysctl. The fixture still builds and runs real arm64
    # binaries on the host architecture already established by detect_host.
    mkdir "$root/build-tools"
    cat > "$root/build-tools/sysctl" <<'SH'
#!/bin/sh
if [ "$#" -eq 2 ] && [ "$1" = -n ] && [ "$2" = hw.optional.arm64 ]; then
    [ "$(/usr/bin/uname -m)" = arm64 ] || exit 1
    printf '1\n'
else
    exec /usr/sbin/sysctl "$@"
fi
SH
    chmod +x "$root/build-tools/sysctl"
    build_path=$root/build-tools:$build_path
fi

make_release() {
    local version=$1 archive=ato-go-$1-$HOST_OS-$HOST_ARCH.tar.gz
    mkdir "$root/mirror/v$version"
    PATH="$build_path" GOCACHE="$root/go-cache" \
        bash "$repo/packaging/go/release.sh" "$version" "$repo" "$(git -C "$repo" rev-parse HEAD)" \
        "$HOST_OS/$HOST_ARCH" "$root/bundle-$version"
    tar -czf "$root/mirror/v$version/$archive" -C "$root/bundle-$version" MANIFEST "${payload[@]}"
    printf '%s  %s\n' "$(sha256 "$root/mirror/v$version/$archive")" "$archive" > "$root/mirror/v$version/SHA256SUMS"
}

install_release() {
    env -u ATO_INSTALL_REF HOME="$root/home" ATO_HOME="$root/home/state" \
        PATH="$root/no-go:$PATH" ATO_RELEASE_BASE_URL="file://$root/mirror" ATO_FIXTURE_LATEST="$root/latest" \
        sh "$repo/install.sh" --no-services --skills-dir "$root/skills" "$@" || return
    [[ ! -e $root/unexpected-tool ]]
}

expect_failure() {
    local diagnostic=$1
    shift
    if install_release "$@" > "$root/error" 2>&1; then
        die 'expected installer rejection'
    fi
    cat "$root/error"
    grep -Fq "$diagnostic" "$root/error"
    [[ ! -e $root/unexpected-tool ]]
}

make_release 0.0.1
printf '{\n  "tag_name": "v0.0.1-rc.1"\n}\n' > "$root/latest"
expect_failure 'latest release did not provide a stable version'
printf '{"tag_name":"v0.0.1","prerelease":false}\n' > "$root/latest"
install_release
"$root/home/.local/bin/ato" --version | grep -F 0.0.1
webhook="$root/home/.local/bin/ato-webhook"
help_status=0
"$webhook" serve --help > "$root/webhook-help" 2>&1 || help_status=$?
[[ $help_status == 1 ]]
grep -F 'webhook configuration JSON' "$root/webhook-help"
env HOME="$root/home" ATO_HOME="$root/home/state" \
    "$root/home/.local/bin/ato" system initialize --target local --confirm
diff -r "$repo/skills/ato" "$root/skills/ato"

old=ato-go-0.0.1-$HOST_OS-$HOST_ARCH.tar.gz
wrong=ato-go-0.0.2-$HOST_OS-$HOST_ARCH.tar.gz
printf 'tampered' >> "$root/mirror/v0.0.1/$old"
expect_failure 'release archive SHA256 mismatch' --version 0.0.1

mkdir "$root/mirror/v0.0.2"
tar -czf "$root/mirror/v0.0.2/$wrong" -C "$root/bundle-0.0.1" MANIFEST "${payload[@]}"
printf '%s  %s\n' "$(sha256 "$root/mirror/v0.0.2/$wrong")" "$wrong" > "$root/mirror/v0.0.2/SHA256SUMS"
expect_failure 'release manifest metadata mismatch' --version 0.0.2
"$root/home/.local/bin/ato" --version | grep -F 0.0.1

rm -r "$root/mirror/v0.0.2"
make_release 0.0.2
install_release --version 0.0.2

if [[ $HOST_OS == darwin ]]; then
    # The current checkout must handle the declaration even if the verified
    # release came with an older activator.
    if env -u ATO_INSTALL_REF HOME="$root/home" ATO_HOME="$root/home/state" \
        PATH="$root/no-go:$PATH" ATO_RELEASE_BASE_URL="file://$root/mirror" \
        sh "$repo/install.sh" --version 0.0.2 --launch-agent "$root/missing.plist" \
        --env-wrapper "$root/missing-wrapper" --confirm-wrapper-homes > "$root/error" 2>&1; then
        die 'expected installer to reject a missing wrapper'
    fi
    grep -Fq -- '--env-wrapper requires an absolute executable path' "$root/error"
    [[ ! -e $root/unexpected-tool ]]
fi
"$root/home/.local/bin/ato" --version | grep -F 0.0.2
install_release --version 0.0.2
