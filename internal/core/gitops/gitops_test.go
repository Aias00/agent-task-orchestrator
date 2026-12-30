package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func syntheticRepository(t *testing.T, raw bool) (*Repository, ports.Worktree, ports.FrozenSpec) {
	t.Helper()
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATO_HOME", filepath.Join(temp, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(temp, "codex"))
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
	for name, data := range map[string]string{"hello.txt": "base\n", "zz_deleted": "base\n", ".gitignore": "ignored*\n", ".gitattributes": "*.txt text eol=lf\n"} {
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

func TestRetainWorkflowProductVerifiesPinnedTreeAndBase(t *testing.T) {
	r, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(wt.Path, "hello.txt"), []byte("verified content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := r.Snapshot(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	p.Run = ports.RunBinding{Task: wt.Task, RunID: "run-0123456789abcdef0123456789abcdef"}
	retained, err := r.RetainWorkflowProduct(ctx, wt, p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	pin := ports.DependencyProduct{TaskID: wt.Task.ID, RunID: p.Run.RunID, ProductID: p.ID, Commit: *retained.Commit, Tree: *retained.Tree}
	r.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) {
		return ports.FrozenSpec{}, errors.New("retention must reuse the verified snapshot")
	}
	reused, err := r.RetainWorkflowProduct(ctx, wt, p, &pin, false)
	if err != nil || reused.Commit == nil || *reused.Commit != pin.Commit || reused.Tree == nil || *reused.Tree != pin.Tree {
		t.Fatalf("reuse failed: %+v, %v", reused, err)
	}
	reject := func(pin ports.DependencyProduct) {
		t.Helper()
		_, err := r.RetainWorkflowProduct(ctx, wt, p, &pin, false)
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrInvalidEvidence {
			t.Fatalf("expected invalid pin to fail with %s, got %v", ports.ErrInvalidEvidence, err)
		}
	}
	wrongTree := pin
	baseTree, err := gitText(ctx, wt.Path, nil, "rev-parse", string(wt.Base)+"^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	wrongTree.Tree = ports.GitOID(baseTree)
	reject(wrongTree)

	env := append(append([]string{}, gitEnvironment...), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@local", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@local")
	unrelated, err := gitText(ctx, wt.Path, env, "commit-tree", string(pin.Tree), "-m", "unrelated root")
	if err != nil {
		t.Fatal(err)
	}
	ref := "refs/ato/workflow-products/" + string(wt.Task.ID) + "/" + string(p.ID)
	if _, err = git(ctx, wt.Path, nil, nil, "update-ref", ref, unrelated, string(pin.Commit)); err != nil {
		t.Fatal(err)
	}
	pin.Commit = ports.GitOID(unrelated)
	reject(pin)
}

func TestDiffKeepsTrackedAndUntrackedPathsAndLineCounts(t *testing.T) {
	r, wt, _ := syntheticRepository(t, false)
	ctx := context.Background()
	staged := "two\tlines\nhere.txt"
	for name, content := range map[string]string{"hello.txt": "changed\n", staged: "one\ntwo\n", "new.txt": "new\n"} {
		if err := os.WriteFile(filepath.Join(wt.Path, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := git(ctx, wt.Path, nil, nil, "add", "--", staged); err != nil {
		t.Fatal(err)
	}
	diff, err := r.Diff(ctx, wt, true)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]struct {
		status         string
		added, deleted int
	}{"hello.txt": {"M", 1, 1}, staged: {"A", 2, 0}, "new.txt": {"A", 1, 0}}
	if len(diff.Files) != len(expected) || !bytes.Contains(diff.Patch, []byte("+changed\n")) {
		t.Fatalf("incomplete diff: %+v", diff)
	}
	for _, file := range diff.Files {
		want, ok := expected[file.Path]
		if !ok || file.Status != want.status || file.Added == nil || *file.Added != want.added ||
			file.Deleted == nil || *file.Deleted != want.deleted {
			t.Fatalf("unexpected row: %+v", file)
		}
		delete(expected, file.Path)
	}
}

func TestWorktreeGuardrailsAndRetainedDiff(t *testing.T) {
	repo, wt, spec := syntheticRepository(t, false)
	ctx := t.Context()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(wt.Path, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before, err := repo.MutationFingerprint(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	write("hello.txt", "changed\n")
	write("new.txt", "new\n")
	write("zz_deleted", "protected edit\n")
	after, err := repo.MutationFingerprint(ctx, wt)
	if err != nil || before == after {
		t.Fatalf("checkout changes failed to affect the fingerprint: %s, %v", after, err)
	}
	diff, err := repo.Diff(ctx, wt, true)
	if err != nil {
		t.Fatal(err)
	}
	paths := func(files []ports.DiffFile) map[string]string {
		out := make(map[string]string, len(files))
		for _, file := range files {
			out[file.Path] = file.Status
		}
		return out
	}
	if got := paths(diff.Files); len(diff.Files) != 3 || got["hello.txt"] != "M" || got["new.txt"] != "A" ||
		got["zz_deleted"] != "M" || !bytes.Contains(diff.Patch, []byte("+changed\n")) {
		t.Fatalf("unexpected working diff: %+v", diff)
	}
	guardrails := ports.Guardrails{ProtectedPaths: []string{"zz_deleted"}, ForbidDeletePaths: []string{"tests"}}
	violations := task.GuardrailViolations(guardrails, diff.Files)
	if len(violations) != 1 || violations[0].Rule != "protected_paths" || violations[0].Path != "zz_deleted" {
		t.Fatalf("unexpected guardrail violations: %+v", violations)
	}
	write("zz_deleted", "base\n")
	full, err := repo.FullDiff(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if got := task.GuardrailViolations(guardrails, full.Files); len(got) != 0 {
		t.Fatalf("restored protected file still violates guardrails: %+v", got)
	}
	snapshot, err := repo.Snapshot(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := repo.RetainProduct(ctx, wt, snapshot.ID, true)
	if err != nil || retained.RetainedCommit == nil || len(*retained.RetainedCommit) != 40 {
		t.Fatalf("could not retain verified Git product: %+v, %v", retained, err)
	}
	if err = repo.Remove(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("removed checkout still exists: %v", err)
	}
	diff, err = repo.Diff(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(diff.Files); diff.Base != spec.Base || len(diff.Files) != 2 || got["hello.txt"] != "M" ||
		got["new.txt"] != "A" || len(diff.Patch) != 0 {
		t.Fatalf("retained branch lost its diff: %+v", diff)
	}
	head, err := gitText(ctx, spec.Repo.Root, nil, "rev-parse", "HEAD")
	if err != nil || head != string(spec.Base) {
		t.Fatalf("task retention moved the source checkout: HEAD=%q, %v", head, err)
	}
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
	artifact, err := r.ExportArtifactWithEvidence(ctx, wt, snapshot, ArtifactEvidence{})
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

func TestMutationFingerprintTracksIndexWithUnchangedFiles(t *testing.T) {
	repo, worktree, _ := syntheticRepository(t, false)
	ctx := t.Context()
	path := filepath.Join(worktree.Path, "hello.txt")
	data := []byte("unstaged edit\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	fingerprint := func(args ...string) ports.SHA256 {
		t.Helper()
		if len(args) != 0 {
			if _, err := git(ctx, worktree.Path, nil, nil, args...); err != nil {
				t.Fatal(err)
			}
		}
		got, err := repo.MutationFingerprint(ctx, worktree)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	unstaged := fingerprint()
	staged := fingerprint("add", "--", "hello.txt")
	deleted := fingerprint("rm", "--cached", "-f", "--", "hello.txt")
	restaged := fingerprint("add", "--", "hello.txt")
	assumed := fingerprint("update-index", "--assume-unchanged", "--", "hello.txt")
	if unstaged == staged || deleted == unstaged || deleted == staged || restaged != staged || assumed == staged {
		t.Fatalf("unexpected index fingerprints: unstaged=%s staged=%s removed=%s restaged=%s assume-unchanged=%s",
			unstaged, staged, deleted, restaged, assumed)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("worktree file changed: %q, %v", got, err)
	}
}

func TestMutationFingerprintTracksSubmoduleHeadAndGitlink(t *testing.T) {
	repo, worktree, _ := syntheticRepository(t, false)
	ctx := t.Context()
	submodule := filepath.Join(worktree.Path, "submodule")
	if err := os.Mkdir(submodule, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, argv ...string) {
		t.Helper()
		args := append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@invalid"}, argv...)
		if _, err := git(ctx, dir, nil, nil, args...); err != nil {
			t.Fatalf("git %v: %v", argv, err)
		}
	}
	fingerprint := func() ports.SHA256 {
		t.Helper()
		got, err := repo.MutationFingerprint(ctx, worktree)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	run(submodule, "init", "--object-format=sha1")
	run(submodule, "commit", "--allow-empty", "-m", "initial submodule")
	run(worktree.Path, "add", "--", "submodule")
	staged := fingerprint()
	run(submodule, "commit", "--allow-empty", "-m", "advance submodule")
	advanced := fingerprint()
	run(worktree.Path, "add", "--", "submodule")
	restaged := fingerprint()
	if staged == advanced || advanced == restaged {
		t.Fatalf("submodule HEAD or index change disappeared: %s %s %s", staged, advanced, restaged)
	}
}

func TestGuardrailsUseFullDiffPastPublicLimit(t *testing.T) {
	repo, worktree, _ := syntheticRepository(t, false)
	ctx := t.Context()
	if err := os.Remove(filepath.Join(worktree.Path, "zz_deleted")); err != nil {
		t.Fatal(err)
	}
	for i := range 205 {
		path := filepath.Join(worktree.Path, fmt.Sprintf("a%03d", i))
		if err := os.WriteFile(path, []byte("new\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(worktree.Path, "zz_protected"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	public, err := repo.Diff(ctx, worktree, false)
	if err != nil {
		t.Fatal(err)
	}
	full, err := repo.FullDiff(ctx, worktree)
	if err != nil {
		t.Fatal(err)
	}
	rules := ports.Guardrails{ProtectedPaths: []string{"zz_protected"}, ForbidDeletePaths: []string{"zz_deleted"}}
	var summary struct{ Truncated bool }
	if err := json.Unmarshal(public.Summary, &summary); err != nil {
		t.Fatal(err)
	}
	if !summary.Truncated || len(public.Files) != 200 || len(GuardrailViolations(rules, public.Files)) != 0 || len(full.Files) != 207 {
		t.Fatalf("fixture did not put both violations beyond the public diff: public=%d full=%d", len(public.Files), len(full.Files))
	}
	want := []GuardrailViolation{
		{Rule: "forbid_delete_paths", Path: "zz_deleted", Change: "deleted"},
		{Rule: "protected_paths", Path: "zz_protected", Change: "added"},
	}
	if got := GuardrailViolations(rules, full.Files); !slices.Equal(got, want) {
		t.Fatalf("guardrail violations = %+v, want %+v", got, want)
	}
}

func TestFullDiffReadsCommittedPathAndLineCounts(t *testing.T) {
	r, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	name := "committed\tfile.txt"
	if err := os.WriteFile(filepath.Join(wt.Path, name), []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := append(append([]string{}, gitEnvironment...), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@local",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@local")
	if _, err := git(ctx, wt.Path, env, nil, "add", "--", name); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, wt.Path, env, nil, "commit", "-m", "synthetic integrated change"); err != nil {
		t.Fatal(err)
	}
	diff, err := r.FullDiff(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if len(diff.Files) != 1 || diff.Files[0].Path != name || diff.Files[0].Added == nil || *diff.Files[0].Added != 2 {
		t.Fatalf("unexpected committed diff: %+v", diff.Files)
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

func TestAcceptanceVersionDiffReadsPinnedTrees(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	run := func(args ...string) string {
		t.Helper()
		out, err := gitText(ctx, wt.Path, nil, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := ports.GitOID(run("rev-parse", "HEAD^{tree}"))
	if err := os.WriteFile(filepath.Join(wt.Path, "hello.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "--", "hello.txt")
	after := ports.GitOID(run("write-tree"))
	if err := os.WriteFile(filepath.Join(wt.Path, "untracked.txt"), []byte("not in either tree\n"), 0600); err != nil {
		t.Fatal(err)
	}
	diff, err := repo.CompareTrees(ctx, wt.Task.Repository, before, after)
	if err != nil || diff.Truncated || len(diff.Files) != 1 ||
		diff.Files[0].Path != "hello.txt" || diff.Files[0].Status != "M" {
		t.Fatalf("comparison did not use the exact trees: %+v (%v)", diff, err)
	}
}

func TestGitCommandScopesSafeDirectoryToRoot(t *testing.T) {
	root := "/mnt/e/example/repo"
	cmd := gitCommand(t.Context(), root, nil, "rev-parse", "--show-toplevel")
	if !slices.Contains(cmd.Args, "safe.directory="+root) {
		t.Fatalf("expected scoped safe.directory=%s in args: %v", root, cmd.Args)
	}
	if slices.Contains(cmd.Args, "safe.directory=*") {
		t.Fatalf("wildcard safe.directory must not be used: %v", cmd.Args)
	}
	if !slices.Contains(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null") || !slices.Contains(cmd.Env, "GIT_CONFIG_NOSYSTEM=1") {
		t.Fatalf("expected isolated git environment: %v", cmd.Env)
	}
}

func TestWorktreeCreationCannotUseAncestorRepository(t *testing.T) {
	r, wt, spec := syntheticRepository(t, false)
	nested := filepath.Join(spec.Repo.Root, "offline")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	spec.Repo.Root = nested
	spec.Repo.Key = ports.RepoKey(filepath.Join(nested, ".git"))
	wt.Task.Repository = spec.Repo
	wt.Task.ID = "task-1123456789abcdef0123456789abcdef"
	if _, err := r.Create(t.Context(), wt.Task, spec); err == nil {
		t.Fatal("created a task in the parent repository")
	}
}

func TestWorktreeReadDoesNotRequireRepositoryIdentity(t *testing.T) {
	repo, wt, spec := syntheticRepository(t, false)
	wt.Task.Repository.Key = ports.RepoKey(filepath.Join(spec.Repo.Root, "old.git"))
	got, err := repo.Verify(t.Context(), wt)
	if err != nil || got.Head == nil || *got.Head != spec.Base {
		t.Fatalf("read HEAD: %+v, %v", got.Head, err)
	}
	if _, err := repo.Snapshot(t.Context(), wt); err != nil {
		t.Fatalf("read product: %v", err)
	}
	if _, err := repo.AttemptSnapshot(t.Context(), wt); err != nil {
		t.Fatalf("read attempt: %v", err)
	}
	if _, err := repo.DiffRetained(t.Context(), wt, spec.Base, false); err != nil {
		t.Fatalf("read retained diff: %v", err)
	}
	if _, err := repo.CompareTrees(t.Context(), wt.Task.Repository, spec.Base, spec.Base); err != nil {
		t.Fatalf("compare trees: %v", err)
	}
	if _, _, err := NewCheckCandidateRepository(t.Context(), t.TempDir(), wt.Task.Repository, spec); err != nil {
		t.Fatalf("prepare check repository: %v", err)
	}
	if err := repo.Remove(t.Context(), wt); !ports.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("unexpected removal result: %v", err)
	}
}

func TestVerifyRepositoryValidAndBindingMismatch(t *testing.T) {
	repo, _, spec := syntheticRepository(t, false)
	if err := repo.VerifyRepository(t.Context(), spec.Repo); err != nil {
		t.Fatalf("VerifyRepository valid repo: %v", err)
	}
	mismatch := spec.Repo
	mismatch.Key = ports.RepoKey(filepath.Join(spec.Repo.Root, "other.git"))
	err := repo.VerifyRepository(t.Context(), mismatch)
	if err == nil {
		t.Fatal("expected VerifyRepository to reject mismatched RepoKey")
	}
	apiErr, ok := err.(*ports.APIError)
	if !ok || apiErr.Code != ports.ErrBindingChanged {
		t.Fatalf("expected ErrBindingChanged, got %T %v", err, err)
	}
}

func TestGitLimitReportsExitAtExactLimit(t *testing.T) {
	// --quiet emits zero bytes for a missing ref and exits with status 1.
	_, wt, _ := syntheticRepository(t, false)
	_, code, err := gitLimit(t.Context(), wt.Path, nil, nil, 0, "rev-parse", "--quiet", "--verify", "refs/heads/absent")
	if err == nil || code != 1 {
		t.Fatalf("exit code %d, error %v", code, err)
	}
}
