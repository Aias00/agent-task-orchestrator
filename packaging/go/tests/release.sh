#!/usr/bin/env bash
# Use the release workflow's actual ref, collection, validation and publication code.
set -euo pipefail
base=$(cd "$(dirname "$0")/.." && pwd)
source "$base/common.sh"
root=$(mktemp -d "${TMPDIR:-/tmp}/ato-release-test.XXXXXXXX")
root=$(cd "$root" && pwd -P)
trap 'rm -rf -- "$root"' EXIT
unset GH_TOKEN GITHUB_TOKEN GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN
export HOME=$root/home ATO_HOME=$root/ato CODEX_HOME=$root/codex
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
mkdir -p "$HOME" "$ATO_HOME" "$CODEX_HOME" "$root/shims" "$root/bundles"
git init -q --template= --object-format=sha1 "$root/source"
git -C "$root/source" -c user.name=Fixture -c user.email=fixture@invalid commit -q --allow-empty -m synthetic
commit=$(git -C "$root/source" rev-parse HEAD)
other=0000000000000000000000000000000000000000
version=9.0.1-rc.2
tag=v$version
git -C "$root/source" -c user.name=Fixture -c user.email=fixture@invalid tag -a "$tag" -m synthetic
export FIXTURE_COMMIT=$commit FIXTURE_TAG=$tag

release() { bash "$base/release-assets.sh" "$@"; }
expect_fail() {
    if "$@"; then printf 'Unexpected success: %s\n' "$*" >&2; exit 1; fi
}
(
    cd "$root/source"
    release ref "$tag" "$commit" "refs/tags/$tag" "$commit"
    expect_fail release ref "$tag" "$commit" refs/heads/main "$commit"
    expect_fail release ref "$tag" "$other" "refs/tags/$tag" "$other"
    expect_fail release ref v2.5 "$commit" refs/tags/v2.5 "$commit"
)
detect_host
toolchain=$RELEASE_GO_VERSION
for target in darwin-arm64 linux-amd64 linux-arm64; do
    target_os=${target%-*}
    target_arch=${target#*-}
    cgo=0
    [[ $target_os != darwin ]] || cgo=1
    select_payload
    bundle=$root/bundles/go-bundle-$target
    mkdir "$bundle"
    for name in "${payload[@]}"; do printf 'synthetic %s/%s\n' "$target" "$name" > "$bundle/$name"; done
    write_manifest "$bundle" > "$bundle/MANIFEST"
done
mv "$root/bundles/go-bundle-linux-arm64" "$root/held"
expect_fail release collect "$tag" "$commit" "$root/bundles" "$root/incomplete"
[[ ! -e $root/incomplete ]]
mv "$root/held" "$root/bundles/go-bundle-linux-arm64"
expect_fail release collect "$tag" "$other" "$root/bundles" "$root/wrong-commit"
bundle=$root/bundles/go-bundle-linux-arm64
cp "$bundle/ato-webhook" "$root/pristine"
printf 'changed bytes\n' > "$bundle/ato-webhook"
expect_fail release collect "$tag" "$commit" "$root/bundles" "$root/tampered"
mv "$root/pristine" "$bundle/ato-webhook"
release collect "$tag" "$commit" "$root/bundles" "$root/assets"
release plan "$tag" "$commit" "$root/assets"
release collect "$tag" "$commit" "$root/bundles" "$root/repeat"
diff -r "$root/assets" "$root/repeat"
printf 'tampered\n' >> "$root/repeat/SHA256SUMS"
expect_fail release plan "$tag" "$commit" "$root/repeat"

cat > "$root/shims/gh" <<'GH'
#!/usr/bin/env bash
set -euo pipefail
[[ -z ${GH_TOKEN:-}${GITHUB_TOKEN:-} ]] || exit 9
printf '%s\n' "$*" >> "$REMOTE/log"
marker="<!-- ato-go-release v1 tag=$FIXTURE_TAG source=$FIXTURE_COMMIT -->"
case "$*" in
    "api repos/synthetic/repo/git/ref/tags/$FIXTURE_TAG")
        printf '{"object":{"type":"tag","sha":"0000000000000000000000000000000000000000"}}\n' ;;
    'api repos/synthetic/repo/git/tags/0000000000000000000000000000000000000000')
        ref=$FIXTURE_COMMIT
        if [[ -e $REMOTE/moved ]]; then ref=1111111111111111111111111111111111111111; fi
        printf '{"object":{"type":"commit","sha":"%s"}}\n' "$ref" ;;
    'api --paginate --slurp repos/synthetic/repo/releases?per_page=100')
        if [[ -f $REMOTE/release ]]; then jq -c '[[.]]' "$REMOTE/release"; else echo '[[]]'; fi ;;
    'api repos/synthetic/repo/releases/5') cat "$REMOTE/release" ;;
    'api --paginate --slurp repos/synthetic/repo/releases/5/assets?per_page=100')
        jq -sc '[.]' "$REMOTE"/asset-*.json 2>/dev/null || { if [[ ! -e $REMOTE/asset-1.json ]]; then echo '[[]]'; else exit 1; fi; } ;;
    "release create $FIXTURE_TAG "*)
        [[ ! -e $REMOTE/release && " $* " == *' --verify-tag '* && " $* " == *" --target $FIXTURE_COMMIT "* &&
           " $* " == *' --draft '* && " $* " == *' --prerelease '* && $* == *"$marker"* ]]
        jq -n --arg tag "$FIXTURE_TAG" --arg marker "$marker" \
            '{id:5,tag_name:$tag,draft:true,prerelease:true,body:$marker}' > "$REMOTE/release" ;;
    "release upload $FIXTURE_TAG "*)
        shift 3
        [[ $(jq -r '.draft' "$REMOTE/release") == true ]]
        for file; do
            if [[ $file == --repo ]]; then break; fi
            name=${file##*/}
            count=1
            while [[ -f $REMOTE/asset-$count.json ]]; do
                [[ $(jq -r '.name' "$REMOTE/asset-$count.json") != "$name" ]]
                count=$((count+1))
            done
            if [[ -e $REMOTE/fail-upload && $count == 2 ]]; then exit 7; fi
            digest=$(openssl dgst -sha256 < "$file")
            digest=${digest##* }
            jq -n --arg name "$name" --arg digest "sha256:$digest" --argjson id "$count" \
                '{name:$name,digest:$digest,id:$id,state:"uploaded"}' > "$REMOTE/asset-$count.json"
        done ;;
    'api --method PATCH repos/synthetic/repo/releases/5 -F draft=false')
        jq '.draft=false' "$REMOTE/release" > "$REMOTE/published"
        mv "$REMOTE/published" "$REMOTE/release"
        cat "$REMOTE/release" ;;
    *) printf 'Unexpected fixture request: %s\n' "$*" >&2; exit 2 ;;
esac
GH
chmod +x "$root/shims/gh"
export PATH="$root/shims:$PATH"
export REMOTE=$root/remote
mkdir "$REMOTE"
publish() { release publish "$tag" "$commit" "$1" synthetic/repo; }
expect_fail publish "$root/repeat"
[[ ! -e $REMOTE/log ]]
touch "$REMOTE/fail-upload"
expect_fail publish "$root/assets"
[[ $(jq -r '.draft' "$REMOTE/release") == true && -f $REMOTE/asset-1.json && ! -f $REMOTE/asset-2.json ]]
! grep -q PATCH "$REMOTE/log"
rm "$REMOTE/fail-upload"
cp "$REMOTE/asset-1.json" "$root/asset"
jq '.digest="sha256:wrong"' "$root/asset" > "$REMOTE/asset-1.json"
expect_fail publish "$root/assets"
! grep -q PATCH "$REMOTE/log"
mv "$root/asset" "$REMOTE/asset-1.json"
publish "$root/assets"
[[ $(jq -r '.draft' "$REMOTE/release") == false && -f $REMOTE/asset-5.json ]]
publish "$root/assets"
[[ $(grep -c '^release create ' "$REMOTE/log") == 1 && $(grep -c PATCH "$REMOTE/log") == 1 &&
   $(grep -c '^release upload ' "$REMOTE/log") == 2 ]]
touch "$REMOTE/moved"
expect_fail publish "$root/assets"
[[ $(grep -c PATCH "$REMOTE/log") == 1 ]]

export REMOTE=$root/historical
mkdir "$REMOTE"
jq -n --arg tag "$tag" '{id:5,tag_name:$tag,draft:false,prerelease:true,body:"historical"}' > "$REMOTE/release"
expect_fail publish "$root/assets"
! grep -Eq '^release (create|upload)|PATCH' "$REMOTE/log"
printf 'Synthetic release cases passed.\n'
