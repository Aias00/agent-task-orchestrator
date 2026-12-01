#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $# != 2 && ( $# != 4 || ${3:-} != --webhook-state ) ]]; then
    printf 'Usage: %s SOURCE_ATO_HOME BACKUP_DEST_DIR [--webhook-state DIR]\n' "${0##*/}" >&2
    exit 2
fi
if [[ -z $1 || -z $2 || ( $# == 4 && -z $4 ) ]]; then
    printf 'Backup paths must be nonempty.\n' >&2
    exit 2
fi

exec python3 - "$@" <<'PY'
from contextlib import closing
from datetime import datetime, timezone
import hashlib
from pathlib import Path
import sqlite3
import stat
import sys
import tempfile
from uuid import uuid4


def backup(source, target):
    with closing(sqlite3.connect(source.as_uri() + "?mode=ro", uri=True)) as src:
        row = src.execute("PRAGMA journal_mode").fetchone()
        src_mode = (row[0] if row else "").lower()
        with closing(sqlite3.connect(target)) as dst:
            src.backup(dst, pages=256, sleep=0.1)
            if src_mode == "wal":
                # Preserve WAL mode required by ATO writes while flushing all
                # frames into the single database file before closing.
                if dst.execute("PRAGMA journal_mode=WAL").fetchone() != ("wal",):
                    raise sqlite3.DatabaseError(f"cannot preserve WAL mode for {target.name}")
                chk = dst.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone()
                if chk is None or chk[0] != 0 or chk[2] != chk[1]:
                    raise sqlite3.DatabaseError(f"cannot checkpoint WAL for {target.name}: {chk}")
            else:
                if dst.execute("PRAGMA journal_mode=DELETE").fetchone() != ("delete",):
                    raise sqlite3.DatabaseError(f"cannot finalize {target.name}")
            if dst.execute("PRAGMA quick_check").fetchall() != [("ok",)]:
                raise sqlite3.DatabaseError(f"integrity check failed for {target.name}")

    # On platforms with persistent WAL enabled, SQLite may leave a 0-byte -wal
    # and an empty -shm after a clean TRUNCATE checkpoint and close. Verify no
    # uncheckpointed WAL data remains and remove empty sidecars so the snapshot
    # directory holds self-contained database files with intact WAL headers.
    wal = Path(str(target) + "-wal")
    shm = Path(str(target) + "-shm")
    if wal.exists():
        if wal.stat().st_size != 0:
            raise sqlite3.DatabaseError(f"uncheckpointed WAL remains for {target.name}")
        wal.unlink()
    if shm.exists():
        shm.unlink()
    if src_mode == "wal":
        with target.open("rb") as fh:
            header = fh.read(20)
        if len(header) < 20 or header[18:20] != b"\x02\x02":
            raise sqlite3.DatabaseError(f"WAL header missing in {target.name}")
    with closing(sqlite3.connect(target.as_uri() + "?mode=ro&immutable=1", uri=True)) as ro:
        if ro.execute("PRAGMA quick_check").fetchall() != [("ok",)]:
            raise sqlite3.DatabaseError(f"post-close integrity check failed for {target.name}")


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as data:
        for block in iter(lambda: data.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def main():
    state = Path(sys.argv[1]).resolve() / "v2"
    destination = Path(sys.argv[2]).resolve()
    sources = [(state / "ato.db", True)]
    sources.extend((state / name, False) for name in (
        "ato-collaboration.db", "ato-requests.db", "transport-requests.db"
    ))
    if len(sys.argv) == 5:
        sources.append((Path(sys.argv[4]).resolve() / "webhook.sqlite3", True))

    files = []
    for source, required in sources:
        try:
            mode = source.stat().st_mode
        except FileNotFoundError:
            if required:
                raise
            continue
        if not stat.S_ISREG(mode):
            raise ValueError(f"expected a regular database file: {source}")
        files.append(source)

    destination.mkdir(parents=True, exist_ok=True)
    timestamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    snapshot = destination / f"ato-sqlite-{timestamp}-{uuid4().hex}"
    with tempfile.TemporaryDirectory(prefix=".ato-sqlite-", dir=destination) as work:
        # Keep the temporary root available for cleanup after publishing.
        staging = Path(work) / "snapshot"
        staging.mkdir(mode=0o700)
        manifest = []
        for source in files:
            target = staging / source.name
            backup(source, target)
            manifest.append(f"{sha256(target)}  {target.name}\n")
        (staging / "SHA256SUMS").write_text("".join(manifest), encoding="ascii")
        staging.rename(snapshot)

    print(snapshot)


try:
    main()
except (OSError, ValueError, sqlite3.Error) as error:
    sys.exit(f"backup-sqlite: {error}")
PY
