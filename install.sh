#!/bin/sh
set -eu

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

usage() {
    cat <<'EOF'
Build and install the Go ATO CLI and webhook listener. Requires Go and Git.

Usage: sh ./install.sh [options]
Options:
  --bin-dir PATH       Binary directory (default: ~/.local/bin)
  --skills-dir PATH    Optional skill bundle destination (e.g. ~/.codex/skills)

Environment:
  ATO_INSTALL_REF      Git branch, tag, or commit when installing via curl | sh
EOF
}

main() {
    BIN_DIR="$HOME/.local/bin"
    SKILLS_DIR=""

    while [ "$#" -gt 0 ]; do
        case "$1" in
            -h|--help) usage; return 0 ;;
            --bin-dir) [ "$#" -ge 2 ] && [ -n "$2" ] || fail '--bin-dir requires a non-empty path'; BIN_DIR="$2"; shift 2 ;;
            --skills-dir) [ "$#" -ge 2 ] && [ -n "$2" ] || fail '--skills-dir requires a non-empty path'; SKILLS_DIR="$2"; shift 2 ;;
            *) fail "Unknown option: $1" ;;
        esac
    done

    [ "$BIN_DIR" != "$SKILLS_DIR" ] || fail '--bin-dir and --skills-dir must be distinct'
    command -v git >/dev/null 2>&1 || fail 'ATO requires Git.'

    command -v go >/dev/null 2>&1 || fail 'ATO requires the Go toolchain specified in go.mod.'
    SRC=""
    TMP_CHECKOUT=""
    stage=""
    cleanup() {
        if [ -n "$stage" ]; then rm -rf -- "$stage"; fi
        if [ -n "$TMP_CHECKOUT" ]; then rm -rf -- "$TMP_CHECKOUT"; fi
    }
    trap cleanup 0
    trap 'exit 1' HUP INT TERM
    if [ -z "${ATO_INSTALL_REF:-}" ]; then
        case "$(basename -- "$0")" in
            install.sh)
                if [ -f "$0" ]; then
                    CANDIDATE=$(CDPATH= cd -P -- "$(dirname -- "$0")" && pwd)
                    if [ -f "$CANDIDATE/go.mod" ] && [ -d "$CANDIDATE/cmd/ato" ]; then
                        SRC="$CANDIDATE"
                    fi
                fi
                ;;
        esac
    fi

    if [ -z "$SRC" ]; then
        TMP_CHECKOUT=$(mktemp -d "${TMPDIR:-/tmp}/ato-install.XXXXXXXX")
        git init --quiet "$TMP_CHECKOUT"
        git -C "$TMP_CHECKOUT" fetch --quiet --depth=1 -- \
            https://github.com/Aias00/agent-task-orchestrator.git "${ATO_INSTALL_REF:-main}"
        git -C "$TMP_CHECKOUT" checkout --quiet --detach FETCH_HEAD
        SRC="$TMP_CHECKOUT"
    fi

    if [ -n "$SKILLS_DIR" ]; then
        mkdir -p "$SKILLS_DIR/ato"
        dest_skill=$(CDPATH= cd -P -- "$SKILLS_DIR/ato" && pwd)
        src_skill=$(CDPATH= cd -P -- "$SRC/skills/ato" && pwd)
        if [ "$dest_skill" = "$src_skill" ]; then SKILLS_DIR=""; fi
    fi

    mkdir -p "$BIN_DIR"
    BIN_DIR=$(CDPATH= cd -P -- "$BIN_DIR" && pwd)
    stage=$(mktemp -d "$BIN_DIR/.ato-install.XXXXXXXX")
    (cd "$SRC" && go build -trimpath -o "$stage/" ./cmd/ato ./cmd/ato-webhook)
    for name in ato ato-webhook; do
        [ ! -d "$BIN_DIR/$name" ] || fail "Destination is a directory: $BIN_DIR/$name"
    done
    for name in ato ato-webhook; do
        mv -f "$stage/$name" "$BIN_DIR/$name"
    done

    if [ -n "$SKILLS_DIR" ]; then
        rm -rf -- "$SKILLS_DIR/ato/references" "$SKILLS_DIR/ato/templates" "$SKILLS_DIR/ato/scripts"
        cp "$SRC/skills/ato/SKILL.md" "$SKILLS_DIR/ato/SKILL.md"
        cp -R "$SRC/skills/ato/references" "$SKILLS_DIR/ato/"
        cp -R "$SRC/skills/ato/templates" "$SKILLS_DIR/ato/"
        cp -R "$SRC/skills/ato/scripts" "$SKILLS_DIR/ato/"
        find "$SKILLS_DIR/ato/SKILL.md" "$SKILLS_DIR/ato/references" "$SKILLS_DIR/ato/templates" "$SKILLS_DIR/ato/scripts" \
            -type f -exec chmod 0644 {} +
    fi

    printf 'Installed %s and %s\n' "$BIN_DIR/ato" "$BIN_DIR/ato-webhook"
}

main "$@"
