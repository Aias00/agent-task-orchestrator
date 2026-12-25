#!/usr/bin/env bash
set -euo pipefail
packaging=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
source "$packaging/common.sh"

[[ $# -ge 4 ]] || die 'usage: install.sh VERSION MANIFEST_SHA256 BUNDLE_DIR NEW_PREFIX [--activate BIN_DIR [--macos-local-sign] [--launch-agent PLIST [--env-wrapper EXEC --confirm-wrapper-homes] | --user-unit UNIT | --no-services] [--closeout FILE --closeout-sha256 SHA256] ...]'
prefix=$4
activate_dir=
if (( $# > 4 )); then
    [[ ${5:-} == --activate && -n ${6:-} ]] || die 'expected --activate BIN_DIR'
    activate_dir=$6
    shift_count=6
else
    shift_count=4
fi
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
# Earlier release bundles did not carry a skills archive.
if [[ ! -e $bundle/skills.tar && ! -L $bundle/skills.tar ]]; then
    unset 'payload[${#payload[@]}-1]'
fi
shift "$shift_count"
local_sign=0
env_wrapper=0
for option in "$@"; do
    case $option in
        --macos-local-sign)
            [[ $target_os == darwin ]] || die '--macos-local-sign requires macOS'
            local_sign=1 ;;
        --env-wrapper)
            [[ $target_os == darwin ]] || die '--env-wrapper requires macOS'
            env_wrapper=1 ;;
    esac
done
check_path "$bundle"
prepare_destination "$prefix"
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
chmod 755 "$stage/payload/activate.sh" "$stage/payload/ato-go" "$stage/payload/ato-webhook"
chmod 644 "$stage/payload/MANIFEST" "$stage/payload/LICENSE" "$stage/payload/THIRD-PARTY-NOTICES.txt"
[[ -e $stage/payload/skills.tar ]] && chmod 644 "$stage/payload/skills.tar"
if [[ $target_os == linux ]]; then
    chmod 644 "$stage/payload/ato-agent-v1" "$stage/payload/ato-bwrap-v1"
fi
publish
printf 'Installed: %s/ato-go\nInstalled: %s/ato-webhook\n' "$destination" "$destination"
if [[ -n $activate_dir ]]; then
    activator=$destination/activate.sh
    # The current trusted offline installer can activate binaries from older
    # verified bundles while keeping their manifest and payload intact.
    if [[ $target_os == darwin ]] &&
        { (( local_sign )) || bash "$packaging/activate.sh" --has-macos-local-sign "$activate_dir"; }; then
        if ! bash "$activator" --supports-macos-local-sign >/dev/null 2>&1; then
            activator=$packaging/activate.sh
        fi
    fi
    if (( env_wrapper )) && ! bash "$activator" --supports-env-wrapper >/dev/null 2>&1; then
        activator=$packaging/activate.sh
    fi
    skill_destination=
    previous=
    for option in "$@"; do
        if [[ $previous == --skills-dir ]]; then
            skill_destination=$option
        fi
        previous=$option
    done
    if [[ -n $skill_destination && -f $destination/skills.tar ]]; then
        skill_tmp=$(mktemp -d "$stage/skills.XXXXXXXX")
        tar -xf "$destination/skills.tar" -C "$skill_tmp"
        set -- "$@" --skills-source "$skill_tmp/skills/ato"
    fi
    bash "$activator" "$destination/ato-go" "$destination/ato-webhook" "$activate_dir" "$@"
fi
