package gitops

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func syntheticRepository(t *testing.T, raw bool) (*Repository, ports.Worktree, ports.FrozenSpec) {
	t.Helper()
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(temp, "repo")
	if err = os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	env := append(append([]string{}, gitEnvironment...), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@local", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@local")
	run := func(args ...string) []byte {
		t.Helper()
		out, err := git(ctx, root, env, nil, args...)
		if err != nil {
			t.Fatalf("Git %v: %v", args, err)
		}
		return out
	}
	run("init", "--object-format=sha1")
	for name, data := range map[string]string{"hello.txt": "base\n", ".gitignore": "ignored*\n", ".gitattributes": "*.txt text eol=lf\n"} {
		if err = os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "--", ".")
	run("commit", "-m", "synthetic base")
	base := ports.GitOID(strings.TrimSpace(string(run("rev-parse", "HEAD"))))
	id := ports.TaskID("task-0123456789abcdef0123456789abcdef")
	repository := ports.Repository{Root: root, Key: ports.RepoKey(filepath.Join(root, ".git")), Alias: "fixture"}
	task := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: repository}
	spec := ports.FrozenSpec{Repo: repository, Base: base, Contract: ports.WorkerContract{CommitOnCompletion: raw}}
	adapter := &Repository{WorktreesDir: filepath.Join(temp, "worktrees"), ArtifactsDir: filepath.Join(temp, "artifacts"),
		FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	wt, err := adapter.Create(ctx, task, spec)
	if err != nil {
		t.Fatal(err)
	}
	return adapter, wt, spec
}

func TestCollaborationDeliverySnapshotReplacesTrackedDirectory(t *testing.T) {
	r, wt, spec := syntheticRepository(t, false)
	ctx := t.Context()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := spec.Repo.Root
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "docs", "section", "nested", "old.txt"), "old")
	write(filepath.Join(root, "docs", "also-old.txt"), "old")
	write(filepath.Join(root, "retain.txt"), "untouched")
	for _, args := range [][]string{{"add", "--", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@local", "commit", "-m", "track a directory"}} {
		if _, err := git(ctx, root, nil, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "docs"), "replacement file\n")
	snap, err := CaptureProjectSnapshot(ctx, spec.Repo, []string{"docs"})
	if err != nil || len(snap.Entries) != 3 || snap.Entries[0].Path != "docs" || snap.Entries[0].Deleted ||
		!snap.Entries[1].Deleted || !snap.Entries[2].Deleted {
		t.Fatalf("directory replacement was not frozen: %+v %v", snap, err)
	}
	spec.Base = snap.Base
	task := wt.Task
	task.ID = "task-1123456789abcdef0123456789abcdef"
	checkout, err := r.Create(ctx, task, spec)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]ports.SnapshotFile, len(snap.Entries))
	for i, entry := range snap.Entries {
		files[i] = entry.SnapshotFile
	}
	entry := snap.Entries[0]
	snap.Entries[0].Data = []byte("corrupt")
	if err := ApplyProjectSnapshot(checkout.Path, snap.Entries, files); err == nil {
		t.Fatal("accepted altered payload")
	}
	snap.Entries[0] = entry
	if err := ApplyProjectSnapshot(checkout.Path, snap.Entries, files); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"docs": "replacement file\n", "retain.txt": "untouched"} {
		got, err := os.ReadFile(filepath.Join(checkout.Path, path))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", path, got, err)
		}
	}
	if _, err := CaptureProjectSnapshot(ctx, spec.Repo, []string{"../docs"}); err == nil {
		t.Fatal("accepted path outside the repository")
	}
}

func TestRawProductBinaryModePathAndCAS(t *testing.T) {
	r, wt, _ := syntheticRepository(t, true)
	ctx := context.Background()
	values := map[string][]byte{"hello.txt": []byte("raw\r\n"), "binary": {0, 255, 3}, "ignored-new": []byte("excluded")}
	if runtime.GOOS == "linux" {
		values["non-utf8-\xff"] = nil
	}
	for name, data := range values {
		mode := os.FileMode(0600)
		if name == "binary" {
			mode = 0700
		}
		if err := os.WriteFile(filepath.Join(wt.Path, name), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("hello.txt", filepath.Join(wt.Path, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, wt.Path, nil, nil, "update-index", "--add", "--cacheinfo", "160000,"+string(wt.Base)+",submodule"); err != nil {
		t.Fatal(err)
	}
	raw, err := rawSnapshot(ctx, wt, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	rawHash, err := rawOID("sha1", values["hello.txt"])
	if err != nil || raw.entries["hello.txt"].oid != rawHash || raw.entries["binary"].mode != "100755" ||
		raw.entries["link"].mode != "120000" || raw.entries["submodule"].mode != "160000" || raw.entries["ignored-new"].oid != "" ||
		(runtime.GOOS == "linux" && raw.entries["non-utf8-\xff"].mode != "100644") {
		t.Fatalf("unexpected product entries %+v, %v", raw.entries, err)
	}
	snapshot, err := r.Snapshot(ctx, wt)
	if err != nil || snapshot.ID != raw.id {
		t.Fatalf("wrong product snapshot %+v, %v", snapshot, err)
	}
	run := ports.RunBinding{Task: wt.Task, RunID: "run-0123456789abcdef0123456789abcdef"}
	snapshot.Run = run
	candidate, err := r.PrepareCommit(ctx, wt, ports.GitCandidate{Run: run, Product: snapshot})
	if err != nil {
		t.Fatal(err)
	}
	next, err := r.PrepareCommit(ctx, wt, ports.GitCandidate{Run: run, Product: snapshot})
	if err != nil || next.Commit != candidate.Commit || next.Tree != candidate.Tree {
		t.Fatalf("candidate is not deterministic %+v %v", next, err)
	}
	before, err := r.ReconcileRef(ctx, candidate)
	if err != nil || before.State != ports.EffectPrepared || *before.RefHead != wt.Base {
		t.Fatalf("prepare moved the ref %+v %v", before, err)
	}
	pub, err := r.PublishRefCAS(ctx, candidate)
	if err != nil || pub.State != ports.EffectApplied || *pub.RefHead != candidate.Commit {
		t.Fatalf("CAS publication %+v %v", pub, err)
	}
	got, err := r.ReconcileRef(ctx, candidate)
	if err != nil || got.State != ports.EffectApplied {
		t.Fatalf("reconcile %+v %v", got, err)
	}
	artifact, err := r.ExportArtifact(ctx, wt, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := r.ReadArtifact(ctx, ports.ArtifactReadRequest{TaskID: wt.Task.ID, ArtifactID: artifact.ID})
	if err != nil || !bytes.Contains(chunk.Data, []byte("GIT binary patch")) || chunk.Manifest.PatchSHA != artifact.PatchSHA {
		t.Fatalf("invalid artifact %+v %v", chunk, err)
	}
}

func TestMutationWitnessIncludesIndexFlagsAndRawChanges(t *testing.T) {
	r, wt, _ := syntheticRepository(t, false)
	ctx := context.Background()
	before, err := r.MutationFingerprint(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = git(ctx, wt.Path, nil, nil, "update-index", "--assume-unchanged", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(wt.Path, "hello.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	witness, err := r.VerifyMutationFingerprint(ctx, wt, before)
	if err == nil || witness.After == nil || witness.Before == *witness.After {
		t.Fatalf("review mutation disappeared %+v %v", witness, err)
	}
	diff, err := r.CollectReviewDiff(ctx, wt)
	if err != nil || len(diff.Diff.Files) != 1 || diff.Diff.Files[0].Path != "hello.txt" {
		t.Fatalf("hidden diff %+v %v", diff, err)
	}
}

func TestCanonicalProductJSONPreservesPythonCharacters(t *testing.T) {
	raw, err := canonical(map[string]any{"index": "a", "head": "b", "entries": [][]any{{"文件<&\u2028.go", "link", `x\u2028`}}})
	want := "{\"entries\":[[\"文件<&\u2028.go\",\"link\",\"x\\\\u2028\"]],\"head\":\"b\",\"index\":\"a\"}"
	if err != nil || string(raw) != want {
		t.Fatalf("canonical %q want %q, error %v", raw, want, err)
	}
}

func TestIssueWorkbenchGitAttachmentReadsFrozenCommit(t *testing.T) {
	t.Setenv("ATO_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	_, _, spec := syntheticRepository(t, false)
	if err := os.WriteFile(filepath.Join(spec.Repo.Root, "hello.txt"), []byte("private checkout modification"), 0600); err != nil {
		t.Fatal(err)
	}
	ref := ports.GitAttachment{Repository: spec.Repo.Alias, Commit: spec.Base, Path: "hello.txt"}
	got, err := ReadGitAttachment(t.Context(), spec.Repo, ref)
	if err != nil || got != "base\n" {
		t.Fatalf("commit attachment = %q, %v", got, err)
	}
	ref.Path = "../hello.txt"
	if _, err := ReadGitAttachment(t.Context(), spec.Repo, ref); err == nil {
		t.Fatal("accepted a path outside the commit")
	}
}
