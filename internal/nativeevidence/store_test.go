package nativeevidence

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const taskSchema = `CREATE TABLE tasks (
	id TEXT NOT NULL PRIMARY KEY, repo_root TEXT NOT NULL, repo_key TEXT NOT NULL, spec_json TEXT NOT NULL,
	spec_sha256 TEXT NOT NULL, origin_kind TEXT NOT NULL, origin_session_id TEXT, status TEXT NOT NULL,
	updated_at REAL NOT NULL
);`

func TestNativeEvidenceStoreCannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot #?.db")
	file := openFixtureDB(t, path)
	if _, err := file.Exec(taskSchema); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := fileDigest(path)
	if err != nil {
		t.Fatal(err)
	}

	reader, err := openEvidenceDB(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tasks, err := listEvidenceTasks(t.Context(), reader)
	if err != nil || len(tasks) != 0 {
		t.Fatalf("listing empty task store = %+v, %v", tasks, err)
	}
	if hash, err := fileDigest(path); err != nil || hash != before {
		t.Fatalf("listing modified database: %s, %v", hash, err)
	}
	_, err = reader.ExecContext(t.Context(), "DELETE FROM tasks")
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != sqlite3.SQLITE_READONLY {
		t.Fatalf("DELETE error = %v, want SQLITE_READONLY", err)
	}
	if hash, err := fileDigest(path); err != nil || hash != before {
		t.Fatalf("database contents changed: %s, %v", hash, err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected sidecar %s: %v", suffix, err)
		}
	}
}

func openFixtureDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	loc := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", loc.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
