#!/usr/bin/env bash
# Assemble, verify and publish the three target bundles for one immutable tag.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

[[ $# -ge 3 ]] || die 'usage: release-assets.sh {ref|collect|plan|publish} TAG FULL_COMMIT ...'
mode=$1
tag=$2
commit=$3
shift 3
version=${tag#v}
[[ $tag == "v$version" ]] && valid_version "$version" || die 'expected tag vX.Y.Z or vX.Y.Z-rc.N'
valid_commit "$commit" || die 'expected a full lowercase source commit'
targets=(darwin-arm64 linux-amd64 linux-arm64)
archives=()
for target in "${targets[@]}"; do archives+=("ato-go-$version-$target.tar.gz"); done
assets=("${archives[@]}" SHA256SUMS MANIFEST-SHA256SUMS)

if [[ $mode == ref ]]; then
    [[ $# == 2 && $1 == "refs/tags/$tag" && $2 == "$commit" ]] || die 'dispatch the workflow on the selected tag and supply its full commit SHA'
    [[ $(git --no-replace-objects rev-parse --verify "$1^{commit}") == "$commit" &&
       $(git rev-parse HEAD) == "$commit" ]] || die 'checked-out tag and HEAD must both resolve to the supplied commit'
    exit 0
fi

detect_host
tmp=
trap 'if [[ -n $tmp ]]; then rm -rf -- "$tmp"; fi' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
set_target() {
    target_os=${1%-*}
    target_arch=${1#*-}
    cgo=0
    [[ $target_os != darwin ]] || cgo=1
    toolchain=$RELEASE_GO_VERSION
    select_payload
}
check_bundle() {
    local dir=$1 file actual expected
    expected=$(printf '%s\n' MANIFEST "${payload[@]}" | sort)
    actual=$(cd "$dir" && ls -1A) || die "target bundle is missing: $dir"
    [[ $actual == "$expected" ]] || die "unexpected bundle contents: $dir"
    for file in MANIFEST "${payload[@]}"; do
        [[ -f $dir/$file && ! -L $dir/$file && -s $dir/$file ]] || die "missing or unsafe bundle file: $dir/$file"
    done
    write_manifest "$dir" > "$tmp/expected-manifest"
    cmp -s "$tmp/expected-manifest" "$dir/MANIFEST" ||
        die "manifest version, commit, platform, build metadata or payload mismatch: $dir"
}
archive_bundle() {
    local source=$1 archive=$2 file
    local -a owners
    if tar --version | awk 'NR==1 && /GNU tar/ {found=1} END {exit !found}'; then
        owners=(--owner=0 --group=0 --numeric-owner)
    else
        owners=(--uid 0 --gid 0 --uname root --gname root)
    fi
    mkdir "$tmp/pack"
    for file in MANIFEST "${payload[@]}"; do
        install -m 0644 "$source/$file" "$tmp/pack/$file"
    done
    chmod 0755 "$tmp/pack/"{ato-go,ato-webhook,activate.sh}
    TZ=UTC touch -t 200001010000 "$tmp/pack/"*
    tar --format ustar "${owners[@]}" -cf - -C "$tmp/pack" MANIFEST "${payload[@]}" | gzip -n > "$archive"
    rm -rf "$tmp/pack"
}
inventory_assets() {
    local dir=$1 checksum manifest_sum archive name file i actual expected
    expected=$(printf '%s\n' "${assets[@]}" | sort)
    actual=$(cd "$dir" && ls -1A) || die "cannot read release assets: $dir"
    [[ $actual == "$expected" ]] || die 'expected exactly three target archives and the two checksum lists'
    : > "$tmp/SHA256SUMS"
    : > "$tmp/MANIFEST-SHA256SUMS"
    for name in "${assets[@]}"; do
        [[ -f $dir/$name && ! -L $dir/$name && -s $dir/$name ]] || die "missing or unsafe release asset: $name"
    done
    for ((i=0;i<${#targets[@]};i++)); do
        set_target "${targets[i]}"
        name=${archives[i]}
        archive=$dir/$name
        checksum=$(sha256 "$archive")
        expected=$(printf '%s\n' MANIFEST "${payload[@]}")
        [[ $(tar -tzf "$archive") == "$expected" ]] || die "archive member list differs: $name"
        tar -tvzf "$archive" | awk 'substr($0,1,1)!="-" {bad=1} END {exit bad}' ||
            die "archive contains non-regular files: $name"
        mkdir "$tmp/unpack"
        tar -xzf "$archive" -C "$tmp/unpack"
        check_bundle "$tmp/unpack"
        for file in ato-go ato-webhook activate.sh; do
            [[ -x $tmp/unpack/$file ]] || die "archive executable mode is missing: $name/$file"
        done
        manifest_sum=$(sha256 "$tmp/unpack/MANIFEST")
        printf '%s  %s\n' "$checksum" "$name" >> "$tmp/SHA256SUMS"
        printf '%s  %s/MANIFEST\n' "$manifest_sum" "${name%.tar.gz}" >> "$tmp/MANIFEST-SHA256SUMS"
        rm -rf "$tmp/unpack"
    done
    cmp -s "$dir/SHA256SUMS" "$tmp/SHA256SUMS" && cmp -s "$dir/MANIFEST-SHA256SUMS" "$tmp/MANIFEST-SHA256SUMS" ||
        die 'release checksum lists differ from the verified archives'
}

if [[ $mode == collect ]]; then
    [[ $# == 2 ]] || die 'usage: release-assets.sh collect TAG COMMIT BUNDLE_ARTIFACT_ROOT NEW_ASSET_DIR'
    bundles=$1
    out=$2
    [[ ! -e $out && ! -L $out ]] || die "asset directory already exists: $out"
    tmp=$(mktemp -d "$(dirname "$out")/.ato-release.XXXXXXXX")
    mkdir "$tmp/assets"
    for ((i=0;i<${#targets[@]};i++)); do
        set_target "${targets[i]}"
        bundle=$bundles/go-bundle-${targets[i]}
        name=${archives[i]}
        check_bundle "$bundle"
        archive_bundle "$bundle" "$tmp/assets/$name"
        printf '%s  %s\n' "$(sha256 "$tmp/assets/$name")" "$name" >> "$tmp/assets/SHA256SUMS"
        printf '%s  %s/MANIFEST\n' "$(sha256 "$bundle/MANIFEST")" "${name%.tar.gz}" >> "$tmp/assets/MANIFEST-SHA256SUMS"
    done
    inventory_assets "$tmp/assets"
    mv "$tmp/assets" "$out"
    exit 0
fi

[[ $# -ge 1 ]] || die 'expected release asset directory'
dir=$(cd "$1" && pwd -P)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/ato-release.XXXXXXXX")
inventory_assets "$dir"
if [[ $mode == plan ]]; then
    [[ $# == 1 ]] || die 'usage: release-assets.sh plan TAG COMMIT ASSET_DIR'
    printf 'Verified tag %s at %s. Upload plan:\n' "$tag" "$commit"
    for name in "${assets[@]}"; do printf '%s  %s\n' "$(sha256 "$dir/$name")" "$name"; done
    exit 0
fi

[[ $mode == publish && $# == 2 && $2 =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] ||
    die 'usage: release-assets.sh publish TAG COMMIT ASSET_DIR OWNER/REPO'
repo=$2
marker="<!-- ato-go-release v1 tag=$tag source=$commit -->"
release_id=
draft=
uploads=()
verify_remote_tag() {
    local ref kind sha i
    ref=$(gh api "repos/$repo/git/ref/tags/$tag")
    for ((i=0;i<5;i++)); do
        kind=$(jq -er '.object.type' <<< "$ref")
        sha=$(jq -er '.object.sha' <<< "$ref")
        valid_commit "$sha" || die 'remote tag returned an invalid object ID'
        case $kind in
            commit) [[ $sha == "$commit" ]] || die 'remote tag no longer resolves to the selected commit'; return ;;
            tag) ref=$(gh api "repos/$repo/git/tags/$sha") ;;
            *) die 'remote tag does not point to a commit' ;;
        esac
    done
    die 'remote tag has too many annotated indirections'
}
find_release() {
    local matches
    # Authenticated release listings include drafts. Refuse ambiguous results.
    gh api --paginate --slurp "repos/$repo/releases?per_page=100" > "$tmp/releases"
    matches=$(jq -ce --arg tag "$tag" '[.[][] | select(.tag_name == $tag)]' "$tmp/releases")
    jq -e 'length <= 1' <<< "$matches" >/dev/null || die "multiple releases use $tag"
    release_id=$(jq -r '.[0].id // empty' <<< "$matches")
}
inspect_release() {
    local release records name item asset_id actual expected current draft_mode
    release=$(gh api "repos/$repo/releases/$release_id")
    draft=$(jq -r '.draft' <<< "$release")
    draft_mode=false
    [[ $version != *-rc.* ]] || draft_mode=true
    jq -e --arg tag "$tag" --arg marker "$marker" --argjson rc "$draft_mode" '
        .tag_name == $tag and .prerelease == $rc and (.draft | type == "boolean") and
        ((.body // "") | split("\n") | index($marker) != null)' <<< "$release" >/dev/null ||
        die "release $tag was not created for this distribution and commit"
    records=$(gh api --paginate --slurp "repos/$repo/releases/$release_id/assets?per_page=100")
    current=$(jq -ce '[.[][]]' <<< "$records")
    jq -e 'map(.name) | length == (unique | length)' <<< "$current" >/dev/null ||
        die "release $tag has duplicate asset names"
    uploads=()
    for name in "${assets[@]}"; do
        item=$(jq -c --arg name "$name" '.[] | select(.name == $name)' <<< "$current")
        if [[ -z $item ]]; then
            uploads+=("$dir/$name")
            continue
        fi
        asset_id=$(jq -er 'select(.state == "uploaded") | .id | numbers' <<< "$item") ||
            die "asset $name is incomplete; inspect draft release $tag before retrying"
        expected=$(sha256 "$dir/$name")
        actual=$(jq -r '.digest // empty' <<< "$item")
        if [[ -z $actual ]]; then
            gh api -H 'Accept: application/octet-stream' "repos/$repo/releases/assets/$asset_id" > "$tmp/remote-asset"
            actual=sha256:$(sha256 "$tmp/remote-asset")
            rm -f "$tmp/remote-asset"
        fi
        [[ $actual == "sha256:$expected" ]] || die "asset $name differs; no existing asset will be overwritten"
    done
    jq -e --argjson total "$((${#assets[@]} - ${#uploads[@]}))" 'length == $total' <<< "$current" >/dev/null ||
        die "release $tag contains unexpected assets"
}

verify_remote_tag
find_release
if [[ -z $release_id ]]; then
    release_args=(--repo "$repo" --verify-tag --target "$commit" --draft --title "$tag" --notes "$marker")
    if [[ $version == *-rc.* ]]; then release_args+=(--prerelease); fi
    gh release create "$tag" "${release_args[@]}"
    find_release
    [[ -n $release_id ]] || die 'created draft could not be confirmed'
fi
inspect_release
if [[ $draft == false ]]; then
    (( ${#uploads[@]} == 0 )) || die "published release $tag is incomplete; leave it unchanged"
    printf 'Release %s already has the five verified assets.\n' "$tag"
    exit 0
fi
if (( ${#uploads[@]} )); then
    gh release upload "$tag" "${uploads[@]}" --repo "$repo"
fi
inspect_release
(( ${#uploads[@]} == 0 )) || die 'upload verification did not find every asset; release remains a draft'
[[ $draft == true ]] || die 'release draft changed during upload'
verify_remote_tag
published=$(gh api --method PATCH "repos/$repo/releases/$release_id" -F draft=false)
jq -e --arg tag "$tag" '.tag_name == $tag and .draft == false' <<< "$published" >/dev/null ||
    die "cannot confirm publication of $tag"
printf 'Published %s from %s.\n' "$tag" "$commit"
