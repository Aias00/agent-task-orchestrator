#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

[[ $# == 5 ]] || die 'usage: release.sh VERSION SOURCE_REPO FULL_COMMIT TARGET_OS/ARCH NEW_BUNDLE_DIR'
version=$1
repo=$2
commit=$3
target=$4
valid_version "$version" || die 'expected a release version X.Y.Z or X.Y.Z-rc.N'
valid_commit "$commit" || die 'expected a full lowercase Git commit SHA'
detect_host

case "$HOST_OS/$HOST_ARCH:$target" in
    darwin/arm64:darwin/arm64) cgo=1 ;;
    linux/amd64:linux/amd64|linux/amd64:linux/arm64|linux/arm64:linux/amd64|linux/arm64:linux/arm64) cgo=0 ;;
    *) die "unsupported build host/target combination: $HOST_OS/$HOST_ARCH -> $target" ;;
esac
target_os=${target%/*}
target_arch=${target#*/}
select_payload
check_path "$repo"
[[ $(git -C "$repo" rev-parse --show-toplevel) == "$repo" ]] ||
    die 'source path must be the Git worktree root'
[[ $(git --no-replace-objects -C "$repo" cat-file -t "$commit") == commit ]] ||
    die 'source SHA must identify a locally available commit'

prepare_destination "$5"
mkdir "$stage/source" "$stage/payload"
git --no-replace-objects -C "$repo" archive --format=tar "$commit" -- go.mod go.sum LICENSE cmd/ato cmd/ato-webhook internal packaging/go/activate.sh web/workbench/release.go web/workbench/release > "$stage/source.tar"
tar -xf "$stage/source.tar" -C "$stage/source"
cd "$stage/source"

toolchain=$(awk '$1 == "go" { print $2 }' go.mod)
[[ $toolchain == "$RELEASE_GO_VERSION" ]] || die 'source Go directive differs from the frozen release toolchain'
export GOENV=off GOTOOLCHAIN=local GOWORK=off GOFLAGS= GOEXPERIMENT=
[[ $(go env GOVERSION) == "go$toolchain" ]] || die "install/select Go $toolchain before building"
export GOOS=$target_os GOARCH=$target_arch CGO_ENABLED=$cgo GOAMD64=v1 GOARM64=v8.0
if [[ $cgo == 1 ]]; then
    [[ $(sysctl -n hw.optional.arm64) == 1 ]] || die 'Darwin requires a native Apple Silicon host'
    CC=$(xcrun --find clang)
    SDKROOT=$(xcrun --show-sdk-path) || die 'cannot locate the macOS SDK'
    [[ -n $SDKROOT ]] || die 'cannot locate the macOS SDK'
    export CC SDKROOT
fi
go build -mod=readonly -trimpath -buildvcs=false \
    -ldflags "-X github.com/Aias00/agent-task-orchestrator/internal/transport/host.Version=$version" \
    -o "$stage/payload/ato-go" ./cmd/ato
go build -mod=readonly -trimpath -buildvcs=false \
    -o "$stage/payload/ato-webhook" ./cmd/ato-webhook

# Include the union of modules imported by both binaries for this target.
go list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}{{.Dir}}{{end}}{{end}}' ./cmd/ato ./cmd/ato-webhook |
    awk 'NF' | sort -u > "$stage/modules"
goroot=$(go env GOROOT)
notices="$stage/payload/THIRD-PARTY-NOTICES.txt"
printf '%s\n' "--- Go $toolchain / LICENSE ---" > "$notices"
cat "$goroot/LICENSE" >> "$notices"
if [[ -f $goroot/PATENTS ]]; then
    printf '\n--- Go %s / PATENTS ---\n' "$toolchain" >> "$notices"
    cat "$goroot/PATENTS" >> "$notices"
fi
[[ -s $stage/modules ]] || die 'empty module inventory'
while IFS=$'\t' read -r module revision dir; do
    [[ -n $module ]] || continue
    [[ -n $revision && -d $dir ]] || die "missing module metadata: $module"
    found_license=no
    for notice in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
        [[ -f $notice ]] || continue
        case "${notice##*/}" in
            LICENSE*|LICENCE*|COPYING*) found_license=yes ;;
        esac
        printf '\n--- %s %s / %s ---\n' "$module" "$revision" "${notice##*/}"
        cat "$notice"
        printf '\n'
    done
    [[ $found_license == yes ]] || die "module license needs explicit packaging: $module"
done < "$stage/modules" >> "$notices"
for notice in web/workbench/release/LICENSE-* web/workbench/release/NOTICE.md web/workbench/release/THIRD-PARTY.md; do
    printf '\n--- Circle execution workbench / %s ---\n' "${notice##*/}"
    cat "$notice"
done >> "$notices"
cp LICENSE "$stage/payload/LICENSE"
cp packaging/go/activate.sh "$stage/payload/activate.sh"
if [[ $target_os == linux ]]; then
    for name in ato-agent-v1 ato-bwrap-v1; do
        cp "internal/infra/platform/apparmor/$name" "$stage/payload/$name"
    done
fi
git -C "$repo" --no-replace-objects archive --format=tar "$commit" -- skills/ato > "$stage/payload/skills.tar"
write_manifest "$stage/payload" > "$stage/payload/MANIFEST"
manifest_sha=$(sha256 "$stage/payload/MANIFEST")
cd "${destination%/*}"
publish
printf 'Bundle: %s\nManifest SHA256: %s\n' "$destination" "$manifest_sha"
