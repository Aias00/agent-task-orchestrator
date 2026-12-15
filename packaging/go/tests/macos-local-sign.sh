# Loaded by upgrade.sh. Signing commands accept only files in the fixture.
export REAL_STAT=$(command -v stat) REAL_LS=$(command -v ls)
cat > "$root/shims/stat" <<'SH'
#!/usr/bin/env bash
if [[ $1 == -f && $2 == '%u %Lp' && ${OFFLINE_FIXTURE:-} == yes && ( $3 == /private/tmp || $3 == /tmp ) ]]; then
    # The offline prefix guard requires a non-shared parent hierarchy. Its
    # fixture lives below the host's shared temp directory.
    echo '0 755'
    exit 0
elif [[ $1 == -f && $("$REAL_UNAME" -s) == Linux ]]; then
    case $2 in
        '%u %Mp%Lp %l') exec "$REAL_STAT" -c '%u %a %h' "$3" ;;
        '%u %Lp') exec "$REAL_STAT" -c '%u %a' "$3" ;;
    esac
    exit 99
fi
exec "$REAL_STAT" "$@"
SH
cat > "$root/shims/ls" <<'SH'
#!/usr/bin/env bash
if [[ $1 == -lde && $2 == "$CASE/bin/.ato-macos-local-sign" && ${FAULT:-} == acl ]]; then
    echo ' 0: group:everyone allow write'
elif [[ $1 == -lde && $("$REAL_UNAME" -s) == Linux ]]; then
    exec "$REAL_LS" -ld "$2"
else
    exec "$REAL_LS" "$@"
fi
SH
cat > "$root/shims/openssl" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $TEST_OS == Darwin ]] || exit 99
lock=$CASE/bin/.ato-upgrade.lock
case $1 in
    rand) printf '%064d\n' 1 ;;
    req)
        [[ "${*: -4}" == "-keyout $lock/identity.pem -out $lock/cert.pem" ]] || exit 99
        grep -Fxq 'extendedKeyUsage = critical,codeSigning' "$lock/signing.cnf"
        printf '%s\n' 'synthetic private key' > "$lock/identity.pem"
        printf 'synthetic ATO certificate for %s\n' "$CASE" > "$lock/cert.pem" ;;
    x509)
        [[ $# == 7 && $2 == -in && $3 == "$lock/cert.pem" &&
           $4 == -outform && $5 == DER && $6 == -out && $7 == "$lock/cert.der" ]] || exit 99
        cp "$3" "$7" ;;
    *) exit 99 ;;
esac
SH
cat > "$root/shims/security" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $TEST_OS == Darwin ]] || exit 99
wallet="$HOME/Library/Keychains/fixture.keychain-db"
keychain="$CASE/bin/.ato-macos-local-sign.keychain-db"
lock=$CASE/bin/.ato-upgrade.lock
printf -v secret '%064d' 1
[[ $* != *"$secret"* ]] || exit 99
case $1 in
    default-keychain)
        [[ $# == 3 && $2 == -d && $3 == user ]] || exit 99
        printf '    "%s"\n' "$wallet" ;;
    -i)
        IFS= read -r command
        case $command in
            "create-keychain -p $secret \"$keychain\"")
                [[ ! -e $keychain ]] || exit 99
                touch "$keychain" "$CASE/unlocked" ;;
            "set-key-partition-list -S apple-tool:,apple: -t private -s -k $secret \"$keychain\"")
                [[ -s $keychain && ${FAULT:-} != partition ]] || exit 1
                touch "$CASE/prepared" ;;
            "add-generic-password -s io.github.aias00.ato.signing -a "*" -T /usr/bin/security -w $secret \"$wallet\"")
                [[ -f $CASE/prepared && ${FAULT:-} != save ]] || exit 1
                shasum -a 256 < "$keychain" | cut -d ' ' -f 1 > "$wallet" ;;
            "unlock-keychain -p $secret \"$keychain\"")
                [[ ${FAULT:-} != unlock ]] || exit 1
                touch "$CASE/unlocked" ;;
            *) exit 99 ;;
        esac ;;
    find-generic-password)
        [[ $# == 7 && $2 == -s && $3 == io.github.aias00.ato.signing && $4 == -a &&
           $6 == -w && $7 == "$wallet" && $5 == "$(cat "$wallet")" && ${FAULT:-} != password ]] || exit 1
        echo "$secret" ;;
    lock-keychain|delete-keychain)
        [[ $# == 2 && $2 == "$keychain" ]] || exit 99
        rm -f "$CASE/unlocked"
        if [[ $1 == delete-keychain ]]; then rm "$keychain"; fi ;;
    import)
        [[ $# == 11 && $2 == "$lock/identity.pem" && $3 == -k && $4 == "$keychain" &&
           $5 == -t && $6 == agg && $7 == -f && $8 == pemseq && $9 == -x &&
           ${10} == -T && ${11} == /usr/bin/codesign ]] || exit 99
        [[ $(stat -f '%u %Mp%Lp %l' "$2" | cut -d ' ' -f 2) =~ ^0?600$ ]] || exit 99
        grep -Fxq 'synthetic private key' "$2"
        cp "$lock/cert.der" "$keychain"
        echo import >> "$CASE/imports" ;;
    *) exit 99 ;;
esac
SH
cat > "$root/shims/codesign" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $TEST_OS == Darwin ]] || exit 99
image=${@: -1}
[[ $image == "$CASE/bin/"* && -f $image ]] || exit 99
signature() { sed -n 's/^# fixture-signature //p' "$image"; }
case $1 in
    --force)
        shift
        [[ $# == 10 && $1 == --sign && $3 == --keychain && $5 == --identifier &&
            $7 == --requirements && $9 == --timestamp=none ]] || exit 99
        [[ -f $CASE/unlocked && $4 == "$CASE/bin/.ato-macos-local-sign.keychain-db" &&
            $image == "$CASE/bin/.ato-upgrade.lock/new-"* && ! -L $image &&
            ! -e $CASE/bin/.ato-upgrade.lock/identity.pem ]] || exit 99
        [[ $2 == "$(shasum -a 1 < "$4" | cut -d ' ' -f 1)" ]] || exit 1
        [[ $6 == "io.github.aias00.${image##*/new-}" &&
            $8 == "=designated => identifier \"$6\" and certificate leaf = H\"$2\"" ]] || exit 99
        [[ ${FAULT:-} != sign-error || $image != *webhook ]] || exit 1
        identifier=$6
        if [[ ${FAULT:-} == wrong-id ]]; then identifier=different.id; fi
        printf '# fixture-signature %s %s\n' "$identifier" "$2" >> "$image" ;;
    --verify)
        [[ $# == 5 && $2 == --strict && $3 == --test-requirement ]] || exit 99
        read -r identifier sha1 <<< "$(signature)"
        [[ $4 == "=identifier \"$identifier\" and certificate leaf = H\"$sha1\"" &&
            ${FAULT:-} != invalid-signature ]] ;;
    --display)
        read -r identifier sha1 <<< "$(signature)"
        [[ -n $identifier && -n $sha1 ]] || exit 1
        case $2 in
            --verbose=2) printf 'Identifier=%s\n' "$identifier" >&2 ;;
            --extract-certificates=*)
                prefix=${2#*=}
                [[ $# == 3 && $prefix == "$CASE/bin/.ato-upgrade.lock/"* ]] || exit 99
                if [[ ${FAULT:-} == wrong-cert ]]; then echo 'different certificate' > "${prefix}0"
                else cp "$CASE/bin/.ato-macos-local-sign.keychain-db" "${prefix}0"; fi ;;
            *) exit 99 ;;
        esac ;;
    *) exit 99 ;;
esac
SH
export REAL_INSTALL=$(command -v install)
cat > "$root/shims/install" <<'SH'
#!/usr/bin/env bash
set -eu
"$REAL_INSTALL" "$@"
if [[ ${FAULT:-} == copy-tamper && ${@: -1} == "$CASE/bin/.ato-upgrade.lock/new-ato" ]]; then
    echo '# unexpected bytes' >> "${@: -1}"
fi
SH
chmod +x "$root/shims/"{ls,stat,openssl,security,codesign,install}

keychain_fixture() {
    wallet=$HOME/Library/Keychains/fixture.keychain-db
    mkdir -p "${wallet%/*}"
    touch "$wallet"
    chmod 0644 "$wallet"
    record=$CASE/bin/.ato-macos-local-sign
    keychain=$record.keychain-db
}

signed_pair() {
    local name fingerprint
    fingerprint=$(sed -n '2p' "$record")
    [[ ! -e $CASE/unlocked && $(cat "$CASE/imports") == import ]] || return 1
    for name in ato ato-webhook; do
        [[ ! -L $CASE/bin/$name ]] || return 1
        grep -Fxq "# fixture-signature io.github.aias00.$name $fingerprint" "$CASE/bin/$name"
    done
    clean
}

release_fixture() (
    source "$base/common.sh"
    detect_host
    version=2.9.0
    target_os=darwin
    target_arch=arm64
    cgo=1
    commit=0123456789012345678901234567890123456789
    toolchain=$RELEASE_GO_VERSION
    bundle=$CASE/bundle
    mkdir "$bundle" "$CASE/mirror" "$CASE/mirror/v$version"
    cp "$root/new/ato" "$bundle/ato-go"
    cp "$root/new/ato-webhook" "$bundle/ato-webhook"
    cp "$1" "$bundle/activate.sh"
    touch "$bundle/LICENSE" "$bundle/THIRD-PARTY-NOTICES.txt"
    payload=(ato-go ato-webhook activate.sh LICENSE THIRD-PARTY-NOTICES.txt)
    write_manifest "$bundle" > "$bundle/MANIFEST"
    shasum -a 256 < "$bundle/MANIFEST" | cut -d ' ' -f 1 > "$CASE/manifest-sha"
    cd "$CASE/mirror/v$version"
    asset=ato-go-$version-darwin-arm64.tar.gz
    tar -czf "$asset" -C "$bundle" MANIFEST "${payload[@]}"
    printf '%s  %s\n' "$(shasum -a 256 < "$asset" | cut -d ' ' -f 1)" "$asset" > SHA256SUMS
)

download_fixture() {
    ATO_RELEASE_BASE_URL="file://$CASE/mirror" sh "$repo/install.sh" --version 2.9.0 --bin-dir "$CASE/bin" "$@"
}

test_local_signing() {
    local entry fault legacy manifest_sha
    new_case local-sign-linux Linux
    for entry in activate source_install download_fixture; do
        expect_fail "$entry" --macos-local-sign
        untouched
    done
    expect_fail bash "$base/install.sh" 2.9.0 "$(printf '%064d' 1)" "$CASE" "$CASE/prefix" \
        --activate "$CASE/bin" --macos-local-sign
    [[ ! -e $CASE/prefix ]] || return 1

    for fault in partition save; do
        new_case "local-sign-$fault" Darwin
        keychain_fixture
        export FAULT=$fault
        expect_fail activate --macos-local-sign
        [[ ! -e $keychain && ! -e $record && ! -e $CASE/unlocked ]] || return 1
        untouched
        unset FAULT
    done
    new_case local-sign-first Darwin
    keychain_fixture
    rm "$CASE/bin/ato" "$CASE/bin/ato-webhook"
    export FAULT=sign-error
    expect_fail activate --macos-local-sign
    [[ ! -e $CASE/bin/ato && ! -e $CASE/bin/ato-webhook && -f $record ]] || return 1
    clean
    unset FAULT
    activate
    pair new
    signed_pair

    new_case local-sign-round-trip Darwin
    keychain_fixture
    agent true "$ATO_HOME"
    bash "$base/activate.sh" "$root/old/ato" "$root/old/ato-webhook" "$CASE/bin" --macos-local-sign
    pair old
    signed_pair
    cp "$record" "$CASE/pinned"
    cp "$CASE/bin/ato" "$CASE/signed-old"
    cp "$CASE/bin/ato-webhook" "$CASE/signed-old-hook"
    source_install
    pair new
    signed_pair
    cmp -s "$CASE/pinned" "$record"
    bash "$base/activate.sh" "$root/old/ato" "$root/old/ato-webhook" "$CASE/bin"
    pair old
    cmp -s "$CASE/signed-old" "$CASE/bin/ato"
    cmp -s "$CASE/signed-old-hook" "$CASE/bin/ato-webhook"
    signed_pair
    cmp -s "$CASE/pinned" "$record"
    touch "$CASE/crash"
    expect_fail activate
    clean
    pair old
    cmp -s "$CASE/signed-old" "$CASE/bin/ato"
    cmp -s "$CASE/signed-old-hook" "$CASE/bin/ato-webhook"
    rm "$CASE/crash"
    rm "$CASE/service-log" "$FIXTURE_STATE/log"

    for fault in unlock password sign-error wrong-id invalid-signature wrong-cert copy-tamper acl; do
        export FAULT=$fault
        expect_fail activate --macos-local-sign
        untouched
        cmp -s "$CASE/signed-old" "$CASE/bin/ato"
        cmp -s "$CASE/signed-old-hook" "$CASE/bin/ato-webhook"
        cmp -s "$CASE/pinned" "$record"
        [[ ! -e $CASE/unlocked && $(cat "$CASE/imports") == import ]]
    done
    unset FAULT
    mv "$record" "$CASE/record-backup"
    for fault in missing linked dangling hardlink permissions damaged; do
        case $fault in
            linked) ln -s "$CASE/record-backup" "$record" ;;
            dangling) ln -s "$CASE/no-record" "$record" ;;
            hardlink) ln "$CASE/record-backup" "$record" ;;
            permissions) cp "$CASE/record-backup" "$record"; chmod 0644 "$record" ;;
            damaged) (umask 077; printf 'bad\n' > "$record") ;;
        esac
        expect_fail activate
        expect_fail activate --macos-local-sign
        untouched
        rm -f "$record"
    done
    mv "$CASE/record-backup" "$record"
    chmod 0666 "$wallet"
    expect_fail activate
    untouched
    chmod 0644 "$wallet"
    mv "$keychain" "$CASE/keychain-backup"
    for fault in missing linked permissions wrong-key; do
        case $fault in
            linked) ln -s "$CASE/keychain-backup" "$keychain" ;;
            permissions) cp "$CASE/keychain-backup" "$keychain"; chmod 0644 "$keychain" ;;
            wrong-key) (umask 077; printf 'other identity\n' > "$keychain") ;;
        esac
        expect_fail activate
        untouched
        rm -f "$keychain"
    done
    mv "$CASE/keychain-backup" "$keychain"
    export FAULT=signed-bytes
    expect_fail activate
    pair old
    cmp -s "$CASE/signed-old" "$CASE/bin/ato"
    cmp -s "$CASE/signed-old-hook" "$CASE/bin/ato-webhook"
    [[ -f $CASE/agent-pid && ! -f $FIXTURE_STATE/drain ]] || return 1
    unset FAULT
    activate --macos-local-sign
    pair new
    signed_pair

    new_case local-sign-migration Darwin
    keychain_fixture
    agent true "$ATO_HOME"
    touch "$FIXTURE_STATE/schema7" "$FIXTURE_STATE/live"
    export FAULT=after-commit
    activate --macos-local-sign
    pair new
    signed_pair
    [[ -f $CASE/agent-pid && -f $FIXTURE_STATE/live && ! -f $FIXTURE_STATE/schema7 && ! -f $FIXTURE_STATE/drain ]] || return 1

    new_case local-sign-download Darwin
    keychain_fixture
    release_fixture "$base/activate.sh"
    download_fixture --macos-local-sign
    pair new
    signed_pair
    download_fixture
    pair new
    signed_pair

    # Use a standalone older activator in a verified release. With no checkout,
    # the root installer must stop an opted-in activation at the legacy boundary.
    new_case local-sign-legacy Darwin
    keychain_fixture
    legacy=$CASE/legacy-activate.sh
    cat > "$legacy" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $# == 3 ]] || exit 1
touch "$CASE/legacy-activated"
SH
    release_fixture "$legacy"
    manifest_sha=$(cat "$CASE/manifest-sha")
    download_fixture
    [[ -f $CASE/legacy-activated && ! -e $record ]] || return 1
    rm "$CASE/legacy-activated"
    ATO_RELEASE_BASE_URL="file://$CASE/mirror" sh -s -- --version 2.9.0 --bin-dir "$CASE/bin" < "$repo/install.sh" --macos-local-sign &&
        { echo 'legacy download unexpectedly accepted local signing'; return 1; }
    [[ ! -e $CASE/legacy-activated && ! -e $record ]] || return 1
    OFFLINE_FIXTURE=yes bash "$base/install.sh" 2.9.0 "$manifest_sha" "$CASE/bundle" "$CASE/prefix" \
        --activate "$CASE/bin" --macos-local-sign
    pair new
    signed_pair
    cmp -s "$CASE/bundle/MANIFEST" "$CASE/prefix/MANIFEST"
    cmp -s "$root/new/ato" "$CASE/prefix/ato-go"
    cmp -s "$root/new/ato-webhook" "$CASE/prefix/ato-webhook"
    cmp -s "$legacy" "$CASE/prefix/activate.sh"
    ATO_RELEASE_BASE_URL="file://$CASE/mirror" sh -s -- --version 2.9.0 --bin-dir "$CASE/bin" < "$repo/install.sh" &&
        { echo 'legacy download bypassed the signing record'; return 1; }
    [[ ! -e $CASE/legacy-activated ]] || return 1
    download_fixture
    signed_pair
}
