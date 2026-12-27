package gitops

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

func TestArchiveUnregistersAndRestoresIndexAfterGitPrune(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	arch := WorktreeArchive{Repository: repo, Directory: filepath.Join(filepath.Dir(repo.WorktreesDir), "archives")}
	path := filepath.Join(wt.Path, "hello.txt")
	if err := os.WriteFile(path, []byte("only in index\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, wt.Path, nil, nil, "add", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("only in working tree\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loc, err := arch.Prepare(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if err = arch.Archive(ctx, wt, loc, false); err != nil {
		t.Fatal(err)
	}
	if err = arch.Archive(ctx, wt, loc, true); err != nil {
		t.Fatal(err)
	}
	root := wt.Task.Repository.Root
	s, err := gitText(ctx, root, nil, "worktree", "list", "--porcelain")
	if err != nil || strings.Contains(s, wt.Path) {
		t.Fatalf("retained active registration: %q (%v)", s, err)
	}
	if _, err = git(ctx, root, nil, nil, "gc", "--prune=now"); err != nil {
		t.Fatal(err)
	}
	if err = arch.Restore(ctx, wt, loc); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(filepath.Join(loc.GitDir, archiveBlobsDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private blob directory still present: %v", err)
	}
	if err = arch.Restore(ctx, wt, loc); err != nil {
		t.Fatalf("retry after completed cleanup: %v", err)
	}
	s, err = gitText(ctx, wt.Path, nil, "show", ":hello.txt")
	if err != nil || s != "only in index" {
		t.Fatalf("restored index %q, %v", s, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "only in working tree\n" {
		t.Fatalf("restored file %q, %v", data, err)
	}
}

func TestArchiveStagedBlobsIgnoreFSMonitor(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	arch := WorktreeArchive{Repository: repo, Directory: filepath.Join(filepath.Dir(repo.WorktreesDir), "archives")}
	root := wt.Task.Repository.Root
	if err := os.WriteFile(filepath.Join(wt.Path, "hello.txt"), []byte("staged with a monitor configured\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, wt.Path, nil, nil, "add", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	monitor := filepath.Join(root, "monitor")
	if err := os.WriteFile(monitor, []byte("#!/bin/sh\nprintf ran > \"$0.ran\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, root, nil, nil, "config", "core.fsmonitor", monitor); err != nil {
		t.Fatal(err)
	}
	// Prove the fixture would invoke the monitor without the override.
	cmd := exec.CommandContext(ctx, "/usr/bin/git", "-C", wt.Path, "status", "--porcelain")
	cmd.Env = gitEnvironment
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("status: %v (%s)", err, out)
	}
	marker := monitor + ".ran"
	if err := os.Remove(marker); err != nil {
		t.Fatalf("unprotected Git did not run the monitor: %v", err)
	}
	// Some Git versions do not consult fsmonitor in blob commands. Check
	// the effective override in the streaming helper as well.
	var cfg bytes.Buffer
	if err := archiveBlobGit(ctx, root, nil, &cfg, "config", "--get", "core.fsmonitor"); err != nil || cfg.String() != "false\n" {
		t.Fatalf("blob Git helper has core.fsmonitor %q: %v", cfg.String(), err)
	}
	loc, err := arch.Prepare(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if err := arch.Archive(ctx, wt, loc, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive ran the fsmonitor: %v", err)
	}
	if err := arch.Restore(ctx, wt, loc); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore ran the fsmonitor: %v", err)
	}
}

func TestArchivePreservesPreexistingBlobTempForCleanIndex(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	arch := WorktreeArchive{Repository: repo, Directory: filepath.Join(filepath.Dir(repo.WorktreesDir), "archives")}
	loc, err := arch.Prepare(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(loc.GitDir, archiveBlobsDir)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".blob-12345")
	const contents = "pre-existing private file\n"
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	if err := arch.Archive(ctx, wt, loc, false); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		var api *ports.APIError
		if err := arch.Restore(ctx, wt, loc); !errors.As(err, &api) || api.Code != ports.ErrBindingChanged {
			t.Fatalf("restore should refuse the unrelated private file: %v", err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != contents {
			t.Fatalf("refused cleanup changed private file: %q, %v", data, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := arch.Restore(ctx, wt, loc); err != nil {
		t.Fatalf("restore after removing the unrelated file: %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private directory still present: %v", err)
	}
}

func TestArchiveRestoreSyncsExistingLooseBlobBeforeCleanup(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	arch := WorktreeArchive{Repository: repo, Directory: filepath.Join(filepath.Dir(repo.WorktreesDir), "archives")}
	root := wt.Task.Repository.Root
	content := bytes.Repeat([]byte("existing staged blob\n"), 16<<10)
	if err := os.WriteFile(filepath.Join(wt.Path, "hello.txt"), content, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, wt.Path, nil, nil, "add", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	oid, err := gitText(ctx, wt.Path, nil, "rev-parse", ":hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	loc, err := arch.Prepare(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if err := arch.Archive(ctx, wt, loc, false); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(string(wt.Task.Repository.Key), "objects", oid[:2], oid[2:])
	saved := filepath.Join(filepath.Dir(root), "loose-blob")
	if err := os.Rename(loose, saved); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(saved, loose); err != nil {
		t.Fatal(err)
	}
	// Git can read the existing object, but restore cannot safely sync it
	// through a symlink and must keep the private recovery copy.
	if out, err := git(ctx, root, nil, nil, "cat-file", "blob", oid); err != nil || !bytes.Equal(out, content) {
		t.Fatalf("existing object was unreadable: %d bytes, %v", len(out), err)
	}
	if err := arch.Restore(ctx, wt, loc); !errors.Is(err, unix.ELOOP) {
		t.Fatalf("restore should refuse to sync a symlink: %v", err)
	}
	dir := filepath.Join(loc.GitDir, archiveBlobsDir)
	if data, err := os.ReadFile(filepath.Join(dir, oid)); err != nil || !bytes.Equal(data, content) {
		t.Fatalf("private copy missing or changed after sync failure: %d bytes, %v", len(data), err)
	}
	if err := os.Remove(loose); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, loose); err != nil {
		t.Fatal(err)
	}
	if err := arch.Restore(ctx, wt, loc); err != nil {
		t.Fatalf("restore should sync and verify the existing regular loose object: %v", err)
	}
	if after, err := os.Stat(loose); err != nil || !os.SameFile(before, after) {
		t.Fatalf("existing loose object was replaced: %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private directory still present: %v", err)
	}
}

func TestArchiveRestoresAllIndexConflictStages(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	arch := WorktreeArchive{Repository: repo, Directory: filepath.Join(filepath.Dir(repo.WorktreesDir), "archives")}
	root := wt.Task.Repository.Root
	// Make every conflict stage reachable only from this index so GC tests
	// preservation of all three, including the ancestor and our side.
	var staged strings.Builder
	blobs := make(map[string]string)
	for _, stage := range []int{1, 2, 3} {
		content := fmt.Sprintf("stage %d\n", stage)
		out, err := git(ctx, root, nil, []byte(content), "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		oid := strings.TrimSpace(string(out))
		blobs[oid] = content
		fmt.Fprintf(&staged, "100644 %s %d\tconflict.txt\n", oid, stage)
	}
	// A gitlink may name a commit that is absent from this repository.
	fmt.Fprintf(&staged, "160000 %s\tsubmodule\n", strings.Repeat("1", 40))
	if _, err := git(ctx, wt.Path, nil, []byte(staged.String()), "update-index", "--index-info"); err != nil {
		t.Fatal(err)
	}
	before, err := git(ctx, wt.Path, nil, nil, "ls-files", "--unmerged", "-z")
	if err != nil || len(nul(before)) != 3 {
		t.Fatalf("expected three unmerged index stages, got %q: %v", before, err)
	}
	loc, err := arch.Prepare(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if err := arch.Archive(ctx, wt, loc, false); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, root, nil, nil, "gc", "--prune=now"); err != nil {
		t.Fatal(err)
	}
	for oid := range blobs {
		if _, _, err := gitLimit(ctx, root, nil, nil, 128, "cat-file", "-e", oid); err == nil {
			t.Fatalf("GC did not prune staged-only blob %s", oid)
		}
	}
	// Force release to stop after restoring the checkout and its blobs.
	parkedBlobs := filepath.Join(string(wt.Task.Repository.Key), "ato-worktree-archives", loc.Name, archiveBlobsDir)
	if err := os.Mkdir(filepath.Join(parkedBlobs, "unexpected"), 0700); err != nil {
		t.Fatal(err)
	}
	var api *ports.APIError
	if err := arch.Restore(ctx, wt, loc); !errors.As(err, &api) || api.Code != ports.ErrBindingChanged {
		t.Fatalf("restore should refuse an unexpected subdirectory: %v", err)
	}
	liveBlobs := filepath.Join(loc.GitDir, archiveBlobsDir)
	if err := os.Remove(filepath.Join(liveBlobs, "unexpected")); err != nil {
		t.Fatal(err)
	}
	scopedTemp := filepath.Join(liveBlobs, archiveBlobTempPrefix+loc.Name+"-"+rand.Text())
	target := filepath.Join(wt.Path, "hello.txt")
	if err := os.Symlink(target, scopedTemp); err != nil {
		t.Fatal(err)
	}
	if err := arch.Restore(ctx, wt, loc); !errors.As(err, &api) || api.Code != ports.ErrBindingChanged {
		t.Fatalf("restore should refuse a symlink with a scoped temporary filename: %v", err)
	}
	if got, err := os.Readlink(scopedTemp); err != nil || got != target {
		t.Fatalf("refused cleanup changed symlink: %q, %v", got, err)
	}
	if err := os.Remove(scopedTemp); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scopedTemp, []byte("interrupted write"), 0600); err != nil {
		t.Fatal(err)
	}
	foreignTemp := filepath.Join(liveBlobs, archiveBlobTempPrefix+rand.Text()+"-"+rand.Text())
	if err := os.WriteFile(foreignTemp, []byte("another archive"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := arch.Restore(ctx, wt, loc); !errors.As(err, &api) || api.Code != ports.ErrBindingChanged {
		t.Fatalf("restore should refuse another archive's temporary file: %v", err)
	}
	if data, err := os.ReadFile(foreignTemp); err != nil || string(data) != "another archive" {
		t.Fatalf("refused cleanup changed another archive's temporary file: %q, %v", data, err)
	}
	if err := os.Remove(foreignTemp); err != nil {
		t.Fatal(err)
	}
	// Leave a mix of present and removed private copies for the retry.
	oids := sortedKeys(blobs)
	for i, oid := range oids {
		path := filepath.Join(liveBlobs, oid)
		if data, err := os.ReadFile(path); err != nil || string(data) != blobs[oid] {
			t.Fatalf("refused cleanup changed private copy %s: %q, %v", oid, data, err)
		}
		if i > 0 {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Install another blob's bytes at the missing copy's object path. Git
	// still reports its type as blob, but the payload hashes to another OID.
	loose := func(oid string) string {
		return filepath.Join(string(wt.Task.Repository.Key), "objects", oid[:2], oid[2:])
	}
	damaged := oids[1]
	original, err := os.ReadFile(loose(damaged))
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := os.ReadFile(loose(oids[0]))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(loose(damaged)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose(damaged), wrong, 0600); err != nil {
		t.Fatal(err)
	}
	if kind, err := gitText(ctx, root, nil, "cat-file", "-t", damaged); err != nil || kind != "blob" {
		t.Fatalf("expected a readable blob header, got %q: %v", kind, err)
	}
	if out, err := git(ctx, root, nil, nil, "cat-file", "blob", damaged); err != nil || string(out) != blobs[oids[0]] {
		t.Fatalf("expected mismatched blob content, got %q: %v", out, err)
	}
	if err := arch.Restore(ctx, wt, loc); !errors.As(err, &api) || api.Code != ports.ErrBindingChanged {
		t.Fatalf("retry should reject a damaged blob with no private copy: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(liveBlobs, oids[0])); err != nil || string(data) != blobs[oids[0]] {
		t.Fatalf("failed retry changed the remaining private copy: %q, %v", data, err)
	}
	if err := os.WriteFile(loose(damaged), original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := arch.Restore(ctx, wt, loc); err != nil {
		t.Fatalf("retry after partial cleanup: %v", err)
	}
	if _, err := os.Lstat(liveBlobs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private blob directory still present after retry: %v", err)
	}
	after, err := git(ctx, wt.Path, nil, nil, "ls-files", "--unmerged", "-z")
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("restored conflict index = %q, want %q: %v", after, before, err)
	}
	for oid, want := range blobs {
		out, err := git(ctx, root, nil, nil, "cat-file", "blob", oid)
		if err != nil || string(out) != want {
			t.Fatalf("restored conflict blob %s = %q, want %q: %v", oid, out, want, err)
		}
	}
}

func TestReadArchiveIndexEntriesRejectsInvalidRows(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for name, row := range map[string]string{
		"mode":  "040000 " + oid + " 0\tfile\x00",
		"oid":   "100644 bad 0\tfile\x00",
		"stage": "100644 " + oid + " 4\tfile\x00",
		"path":  "100644 " + oid + " 1\t../file\x00",
	} {
		t.Run(name, func(t *testing.T) {
			var api *ports.APIError
			if _, err := readArchiveIndexEntries([]byte(row)); !errors.As(err, &api) || api.Code != ports.ErrHostGitFailed {
				t.Fatalf("invalid index row %q accepted: %v", row, err)
			}
		})
	}
}

func TestArchiveBlobTemporaryFileUsesOpenDirectory(t *testing.T) {
	_, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	root := wt.Task.Repository.Root
	oid, err := gitText(ctx, root, nil, "rev-parse", "HEAD:hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(root)
	path := filepath.Join(parent, "blobs")
	actual := filepath.Join(parent, "opened")
	redirect := filepath.Join(parent, "redirect")
	for _, dir := range []string{path, redirect} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	blobs, err := openArchiveDir(path)
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	if err := os.Rename(path, actual); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(redirect, path); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithDeadline(ctx, time.Time{})
	defer cancel()
	archive := rand.Text()
	if err := archiveBlob(canceled, root, blobs, archive, oid); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shorter parent deadline was not honored: %v", err)
	}
	if entries, err := os.ReadDir(actual); err != nil || len(entries) != 0 {
		t.Fatalf("canceled blob command left a temporary file: %v, %v", entries, err)
	}
	if err := archiveBlob(ctx, root, blobs, archive, oid); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(actual, oid)); err != nil || string(data) != "base\n" {
		t.Fatalf("opened directory has blob %q: %v", data, err)
	}
	if entries, err := os.ReadDir(redirect); err != nil || len(entries) != 0 {
		t.Fatalf("symlink target has entries: %v, %v", entries, err)
	}
}

func TestArchiveRestoreWithAlternatesRetainsBlobLocally(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	arch := WorktreeArchive{Repository: repo, Directory: filepath.Join(filepath.Dir(repo.WorktreesDir), "archives")}

	// Create an alternate object store holding the same staged blob payload.
	altRoot := filepath.Join(t.TempDir(), "alt")
	if err := os.MkdirAll(altRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, altRoot, nil, nil, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	const payload = "staged blob mirrored in alternate\n"
	rawOID, err := git(ctx, altRoot, nil, []byte(payload), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	blobOID := strings.TrimSpace(string(rawOID))

	common := string(wt.Task.Repository.Key)
	altObjects := filepath.Join(altRoot, ".git", "objects")
	infoDir := filepath.Join(common, "objects", "info")
	if err := os.MkdirAll(infoDir, 0700); err != nil {
		t.Fatal(err)
	}
	alternatesFile := filepath.Join(infoDir, "alternates")
	if err := os.WriteFile(alternatesFile, []byte(altObjects+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(wt.Path, "from-alt.txt")
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, wt.Path, nil, nil, "add", "from-alt.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("working tree edit\n"), 0600); err != nil {
		t.Fatal(err)
	}

	loc, err := arch.Prepare(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if err := arch.Archive(ctx, wt, loc, false); err != nil {
		t.Fatal(err)
	}
	if err := arch.Archive(ctx, wt, loc, true); err != nil {
		t.Fatal(err)
	}
	// Remove any local loose copy in the main repository so Git sees the blob only via alternates.
	_ = os.Remove(filepath.Join(common, "objects", blobOID[:2], blobOID[2:]))
	if _, err := git(ctx, wt.Task.Repository.Root, nil, nil, "gc", "--prune=now"); err != nil {
		t.Fatal(err)
	}
	// Confirm verifyStoredArchiveBlob rejects an alternate-only object before restore materializes it locally.
	if err := verifyStoredArchiveBlob(ctx, wt.Task.Repository.Root, common, blobOID); err == nil {
		t.Fatalf("expected alternate-only blob %s to be rejected as non-local", blobOID)
	}

	if err := arch.Restore(ctx, wt, loc); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(loc.GitDir, archiveBlobsDir)); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed after restore, stat err=%v", archiveBlobsDir, err)
	}
	// Detach and delete the alternate object store; restored staged blob must remain intact locally.
	if err := os.Remove(alternatesFile); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(altRoot); err != nil {
		t.Fatal(err)
	}
	got, err := gitText(ctx, wt.Path, nil, "show", ":from-alt.txt")
	if err != nil || got != strings.TrimSuffix(payload, "\n") {
		t.Fatalf("restored staged blob after detaching alternate = %q (%v)", got, err)
	}
}
