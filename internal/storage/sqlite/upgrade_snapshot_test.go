package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUpgradeBackupIncludesCommittedWAL(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "ato.db"), filepath.Join(dir, "backup.db")
	db, err := connect(src, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; PRAGMA user_version=7; CREATE TABLE runtime_maintenance(id,draining); INSERT INTO runtime_maintenance VALUES(1,1)"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(src + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("expected committed WAL pages: %v", err)
	}
	if err := BackupLedger(t.Context(), src, dst); err != nil {
		t.Fatal(err)
	}
	v, draining, err := UpgradeSourceSchema(t.Context(), dst)
	if err != nil || v != 7 || !draining {
		t.Fatalf("backup schema=%d draining=%v err=%v", v, draining, err)
	}
	if err := BackupLedger(t.Context(), src, dst); err == nil {
		t.Fatal("accepted an existing destination")
	}
	if _, err := db.Exec("PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := UpgradeSourceSchema(t.Context(), src); err == nil {
		t.Fatal("accepted an unknown schema")
	}
}

func TestUpgradeLedgerPermissions(t *testing.T) {
	for _, kind := range []string{"owned", "symlink", "hardlink", "invalid-header"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ato.db")
			target := path
			if kind == "symlink" || kind == "hardlink" {
				target = filepath.Join(t.TempDir(), "outside")
			}
			data := []byte("SQLite format 3\x00")
			if kind == "invalid-header" {
				data = []byte("ordinary file")
			}
			if err := os.WriteFile(target, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, 0644); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(target, path); err != nil {
					t.Fatal(err)
				}
			}
			count, err := TightenLedgerModes(path)
			want := os.FileMode(0644)
			if kind == "owned" {
				want = 0600
				if err != nil || count != 1 {
					t.Fatalf("repaired=%d err=%v", count, err)
				}
				if count, err := TightenLedgerModes(path); err != nil || count != 0 {
					t.Fatalf("repeated repair=%d err=%v", count, err)
				}
			} else if err == nil || count != 0 {
				t.Fatalf("unexpected repair count=%d err=%v", count, err)
			}
			info, err := os.Stat(target)
			if err != nil || info.Mode().Perm() != want {
				t.Fatalf("expected mode %v on %s, got %v, %v", want, target, info, err)
			}
		})
	}
}
