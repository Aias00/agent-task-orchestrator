# Shared by the two release scripts. Source from a trusted packaging checkout.
export LC_ALL=C
umask 077
readonly RELEASE_GO_VERSION=1.27.4

die() {
    printf 'ato-go: %s\n' "$*" >&2
    exit 1
}

valid_version() {
    [[ $1 =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.[1-9][0-9]*)?$ && ${#1} -le 64 ]]
}

valid_commit() {
    [[ $1 =~ ^[0-9a-f]{40}$ ]]
}

valid_sha256() {
    [[ $1 =~ ^[0-9a-f]{64}$ ]]
}

detect_host() {
    case "$(uname -s):$(uname -m)" in
        Darwin:arm64) HOST_OS=darwin; HOST_ARCH=arm64 ;;
        Linux:x86_64) HOST_OS=linux; HOST_ARCH=amd64 ;;
        Linux:aarch64) HOST_OS=linux; HOST_ARCH=arm64 ;;
        *) die 'unsupported host OS or architecture' ;;
    esac
}

# Reject relative paths, aliases and components another account could replace.
check_path() {
    local path=$1 component current= info owner mode
    local -a components
    [[ $path =~ ^/[-a-zA-Z0-9_./\ ]+$ && $path != */ && $path != *//* ]] ||
        die "expected a canonical absolute path: $path"
    IFS=/ read -r -a components <<< "${path#/}"
    for component in "${components[@]}"; do
        [[ $component != . && $component != .. ]] || die "unsafe path: $path"
        current=$current/$component
        [[ -d $current && ! -L $current ]] || die "expected a real directory: $current"
        if [[ $HOST_OS == darwin ]]; then
            info=$(stat -f '%u %Lp' "$current")
        else
            info=$(stat -c '%u %a' "$current")
        fi
        read -r owner mode <<< "$info"
        [[ $owner == 0 || $owner == "$EUID" ]] || die "untrusted directory owner: $current"
        [[ $mode =~ ^[0-7]{3,4}$ ]] || die "unrecognized directory permissions: $current"
        (( (8#$mode & 022) == 0 )) || die "group/other writable directory: $current"
    done
}

prepare_destination() {
    destination=$1
    local parent=${destination%/*} leaf=${destination##*/}
    [[ $leaf =~ ^[a-zA-Z0-9_][-a-zA-Z0-9_.]*$ ]] || die 'invalid destination name'
    check_path "$parent"
    [[ -O $parent && -w $parent ]] || die 'destination parent must be owned and writable by the caller'
    [[ ! -e $destination && ! -L $destination ]] || die "destination exists: $destination"
    stage=$(mktemp -d "$parent/.ato-go-stage.XXXXXXXX")
    trap cleanup EXIT
    trap 'exit 129' HUP
    trap 'exit 130' INT
    trap 'exit 143' TERM
}

sha256() {
    local digest
    if [[ $HOST_OS == darwin ]]; then
        digest=$(shasum -a 256 < "$1") || return
    else
        digest=$(sha256sum < "$1") || return
    fi
    digest=${digest%% *}
    valid_sha256 "$digest" || return 1
    printf '%s\n' "$digest"
}

select_payload() {
    payload=(ato-go ato-webhook activate.sh LICENSE THIRD-PARTY-NOTICES.txt)
    if [[ $target_os == linux ]]; then
        payload+=(ato-agent-v1 ato-bwrap-v1)
    fi
    payload+=(skills.tar)
}

write_manifest() {
    local directory=$1 name digest
    printf 'ato-go-release 1\nversion %s\nsource %s\ngoos %s\ngoarch %s\ncgo %s\ngo %s\n' \
        "$version" "$commit" "$target_os" "$target_arch" "$cgo" "$toolchain"
    for name in "${payload[@]}"; do
        digest=$(sha256 "$directory/$name") || return 1
        printf 'sha256 %s %s\n' "$digest" "$name"
    done
}

cleanup() {
    if [[ ${publication_locked:-} == yes ]]; then
        rmdir "$publication_lock"
    fi
    rm -rf "$stage"
}

publish() {
    publication_lock="${destination%/*}/.ato-go-publish.lock"
    mkdir "$publication_lock" || die "another publication is active in ${destination%/*} (lock: $publication_lock)"
    publication_locked=yes
    [[ ! -e $destination && ! -L $destination ]] || die "destination exists: $destination"
    # The parent-wide lock serializes cooperating publishers even across
    # case-folded destination names on case-insensitive filesystems (e.g. APFS).
    # A same-filesystem rename makes both binaries and their verified manifest
    # visible together.
    mv "$stage/payload" "$destination"
    [[ -f $destination/MANIFEST && ! -e $destination/payload ]] ||
        die "destination publication failed: $destination"
}
