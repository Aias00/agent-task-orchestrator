#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

[[ $# == 4 ]] || die 'usage: install.sh VERSION MANIFEST_SHA256 BUNDLE_DIR NEW_INSTALL_PREFIX'
version=$1
expected_sha=$2
bundle=$3
valid_version "$version" || die 'expected a release version X.Y.Z or X.Y.Z-rc.N'
valid_sha256 "$expected_sha" || die 'expected an independently obtained lowercase manifest SHA256'
(( EUID != 0 )) || die 'install as the owning user without sudo'
detect_host
target_os=$HOST_OS
target_arch=$HOST_ARCH
cgo=0
[[ $target_os != darwin ]] || cgo=1
toolchain=$RELEASE_GO_VERSION
select_payload
check_path "$bundle"
prepare_destination "$4"
mkdir "$stage/payload"

# Read fixed regular files only. Verify the staged bytes that will be installed.
for name in MANIFEST "${payload[@]}"; do
    [[ -f $bundle/$name && ! -L $bundle/$name ]] || die "missing or unsafe bundle file: $name"
    cat "$bundle/$name" > "$stage/payload/$name"
    if [[ $name == MANIFEST ]]; then
        [[ $(sha256 "$stage/payload/MANIFEST") == "$expected_sha" ]] ||
            die 'manifest SHA256 mismatch'
    fi
done
commit=$(sed -n '3s/^source //p' "$stage/payload/MANIFEST")
valid_commit "$commit" || die 'invalid manifest source commit'
write_manifest "$stage/payload" > "$stage/expected-manifest"
cmp -s "$stage/expected-manifest" "$stage/payload/MANIFEST" ||
    die 'release version, host target, build metadata, or artifact checksum mismatch'
chmod 755 "$stage/payload/ato-go" "$stage/payload/ato-webhook"
chmod 644 "$stage/payload/MANIFEST" "$stage/payload/LICENSE" "$stage/payload/THIRD-PARTY-NOTICES.txt"
if [[ $target_os == linux ]]; then
    chmod 644 "$stage/payload/ato-agent-v1" "$stage/payload/ato-bwrap-v1"
fi
publish
printf 'Installed: %s/ato-go\nInstalled: %s/ato-webhook\n' "$destination" "$destination"
