#!/bin/sh
# Keep developer and provider state out of Go's synthetic test fixtures.
set -eu

cd "$(dirname "$0")/.."
gocache=$(go env GOCACHE)
gomodcache=$(go env GOMODCACHE)
gopath=$(go env GOPATH)
gotmpdir=$(go env GOTMPDIR)
# Go fixtures and the native provider tools must agree on the spelling of the
# same directory (macOS exposes /private/var through the /var symlink).
TMPDIR=$(CDPATH= cd -P -- "${TMPDIR:-/tmp}" && pwd -P)
export TMPDIR
test_root=$(mktemp -d "$TMPDIR/ato-go-tests.XXXXXXXX")
trap 'rm -rf "$test_root"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -p "$test_root/home" "$test_root/ato" "$test_root/codex"
export HOME="$test_root/home" ATO_HOME="$test_root/ato" CODEX_HOME="$test_root/codex"
export GOCACHE="$gocache" GOMODCACHE="$gomodcache" GOPATH="$gopath" GOTMPDIR="$gotmpdir"
unset CODEX_THREAD_ID ATO_SUBMISSION_KIND ANTIGRAVITY_CONVERSATION_ID ATO_ACTOR_FILE
unset ATO_REPO_ROOT ATO_REPO_ALIAS ATO_REPO_KEY ATO_QUEUE_BIN CTASK_QUEUE_BIN ATO_TRANSPORT_CREDENTIAL_NAMES
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_CONFIG GIT_CONFIG_COUNT GIT_CONFIG_PARAMETERS
unset PGSERVICE PGSERVICEFILE PGHOST PGHOSTADDR PGPORT PGUSER PGDATABASE PGOPTIONS PGPASSFILE PGPASSWORD
unset PGSSLROOTCERT PGSSLCERT PGSSLKEY PGTARGETSESSIONATTRS
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
# Race-instrumented packages run real subprocess fixtures with deadlines.
# Avoid competing package binaries by default, with an explicit -p override.
parallel=${ATO_TEST_PARALLEL:-}
for arg do
    case "$arg" in
        --) break ;;
        -race|-race=true)
            parallel=${parallel:-1}
            break
            ;;
    esac
done
# Consume the package delimiter while preserving the caller's test arguments.
run_tests() {
    remaining=$#
    while [ "$remaining" -gt 0 ]; do
        case "$1" in
            --)
                shift
                [ "$remaining" -gt 1 ] || { echo 'expected packages after --' >&2; return 2; }
                packages=$((remaining - 1))
                while [ "$packages" -gt 0 ]; do
                    arg=$1
                    shift
                    set -- "$@" "$arg"
                    packages=$((packages - 1))
                done
                go test "$@"
                return
                ;;
        esac
        arg=$1
        shift
        set -- "$@" "$arg"
        remaining=$((remaining - 1))
    done
    set -f
    # Package patterns are whitespace-delimited.
    go test "$@" ${ATO_TEST_PACKAGES:-./...}
}
has_timeout=0
for arg do
    case "$arg" in
        --) break ;;
        -timeout|-timeout=*) has_timeout=1; break ;;
    esac
done
if [ -n "$parallel" ]; then
    set -- -p="$parallel" "$@"
fi
if [ "$has_timeout" -eq 0 ]; then
    set -- -timeout=45m "$@"
fi
run_tests -count=1 "$@"
