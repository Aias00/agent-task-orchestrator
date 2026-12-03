package gitops

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestAttemptSnapshotsRetainMiddleDiffAndPreserveIndex(t *testing.T) {
	r, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	gitAt := func(args ...string) string {
		t.Helper()
		value, err := gitText(ctx, wt.Path, nil, args...)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(wt.Path, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	index := gitAt("rev-parse", "--path-format=absolute", "--git-path", "index")
	write("hello.txt", "different staged content\n")
	_ = gitAt("add", "hello.txt")
	write("hello.txt", "attempt one\n")
	if err := os.MkdirAll(filepath.Join(wt.Path, ".codex", "tasks"), 0700); err != nil {
		t.Fatal(err)
	}
	write(".codex/tasks/evidence", "private runtime")
	write("ignored-secret", "ignored content")
	write("flip", "single file\n")
	indexBefore, refBefore, headBefore := read(index), gitAt("symbolic-ref", "HEAD"), gitAt("rev-parse", "HEAD")
	before, err := r.AttemptSnapshot(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	write("hello.txt", "attempt two\n")
	if err := os.Remove(filepath.Join(wt.Path, "flip")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(wt.Path, "flip"), 0700); err != nil {
		t.Fatal(err)
	}
	write("flip/child", "nested content\n")
	write("legacy.txt", "text with a legacy byte: \xff\n")
	write(".codex/tasks/evidence", "changed private runtime")
	write("ignored-secret", "changed ignored content")
	after, err := r.AttemptSnapshot(ctx, wt, true)
	if err != nil {
		t.Fatal(err)
	}
	product, err := r.Snapshot(ctx, wt)
	if err != nil || product.ID != after.Product {
		t.Fatalf("capture lost end product: %+v %v", product, err)
	}
	diff := ports.AttemptDiff{AttemptIdentity: ports.AttemptIdentity{Task: wt.Task.ID,
		AttemptSelector: ports.AttemptSelector{Run: "run-0123456789abcdef0123456789abcdef", Attempt: 2}},
		Dispatch: 42, Before: &before, After: &after}
	diff.Artifact, err = r.SaveAttemptDiff(ctx, wt, diff)
	if err != nil {
		t.Fatal(err)
	}

	write("hello.txt", "attempt three\n")
	if !bytes.Equal(indexBefore, read(index)) || refBefore != gitAt("symbolic-ref", "HEAD") || headBefore != gitAt("rev-parse", "HEAD") {
		t.Fatal("capturing the attempt modified the original index or ref")
	}
	if err := r.Remove(ctx, wt); err != nil {
		t.Fatal(err)
	}
	files, err := r.ReadAttemptDiff(ctx, diff)
	if err != nil || len(files) != 4 {
		t.Fatalf("artifact after checkout removal: %+v %v", files, err)
	}
	middle := files[2]
	if middle.Path != "hello.txt" || !strings.Contains(middle.Patch, "-attempt one\n+attempt two\n") ||
		strings.Contains(middle.Patch, "attempt three") || !contract.AttemptLineExists(middle, "before", 1) ||
		!contract.AttemptLineExists(middle, "after", 1) || contract.AttemptLineExists(middle, "after", 2) {
		t.Fatalf("middle attempt drifted: %+v", middle)
	}
	if files[0].Path != "flip" || strings.Contains(files[0].Patch, "nested content") ||
		files[1].Path != "flip/child" || strings.Contains(files[1].Patch, "single file") {
		t.Fatalf("file-to-directory change mixed paths: %+v", files)
	}
	if legacy := files[3]; legacy.Path != "legacy.txt" || legacy.Gap != "non_utf8" || legacy.Patch != "" {
		t.Fatalf("non-UTF-8 file did not retain metadata with a line gap: %+v", legacy)
	}
	diff.Attempt++
	if _, err := r.ReadAttemptDiff(ctx, diff); err == nil {
		t.Fatal("artifact accepted a different attempt")
	}
}

func TestAttemptSnapshotAndPatchLimits(t *testing.T) {
	r, wt, _ := syntheticRepository(t, true)
	ctx := t.Context()
	before, err := r.AttemptSnapshot(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	requireLimit := func(err error) {
		t.Helper()
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrArtifactTooLarge {
			t.Fatalf("want content limit, got %v", err)
		}
	}
	name := filepath.Join(wt.Path, "large.txt")
	if err := os.WriteFile(name, bytes.Repeat([]byte("fixture patch line\n"), diffPatchLimit/10), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := r.AttemptSnapshot(ctx, wt, true)
	if err != nil {
		t.Fatal(err)
	}
	diff := ports.AttemptDiff{AttemptIdentity: ports.AttemptIdentity{Task: wt.Task.ID,
		AttemptSelector: ports.AttemptSelector{Run: "run-0123456789abcdef0123456789abcdef", Attempt: 1}},
		Dispatch: 1, Before: &before, After: &after}
	id, err := r.SaveAttemptDiff(ctx, wt, diff)
	requireLimit(err)
	if id != "" {
		t.Fatal("patch limit retained a partial artifact")
	}
	if err := os.Truncate(name, attemptFileBytes+1); err != nil {
		t.Fatal(err)
	}
	_, err = r.AttemptSnapshot(ctx, wt, true)
	requireLimit(err)
}

func TestAttemptSnapshotTracksSubmoduleCheckout(t *testing.T) {
	r, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	module := filepath.Join(wt.Path, "module")
	if err := os.Mkdir(module, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		argv := append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@invalid"}, args...)
		out, err := gitText(ctx, dir, nil, argv...)
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return out
	}
	run(module, "init", "--object-format=sha1")
	run(module, "commit", "--allow-empty", "-m", "initial submodule")
	first := run(module, "rev-parse", "HEAD")
	run(module, "commit", "--allow-empty", "-m", "later submodule")
	second := run(module, "rev-parse", "HEAD")
	run(module, "checkout", "--detach", first)
	run(wt.Path, "add", "--", "module")
	staged := run(wt.Path, "ls-files", "--stage", "--", "module")
	before, err := r.AttemptSnapshot(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	startProduct, err := r.Snapshot(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	run(module, "checkout", "--detach", second)
	after, err := r.AttemptSnapshot(ctx, wt, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := run(wt.Path, "ls-files", "--stage", "--", "module"); staged != got {
		t.Fatalf("snapshot changed the staged gitlink: %q to %q", staged, got)
	}
	if got := run(wt.Path, "ls-tree", string(before.Tree), "module"); got != "160000 commit "+first+"\tmodule" {
		t.Fatalf("wrong starting gitlink: %q", got)
	}
	if got := run(wt.Path, "ls-tree", string(after.Tree), "module"); got != "160000 commit "+second+"\tmodule" {
		t.Fatalf("ending tree missed the unstaged gitlink: %q", got)
	}
	product, err := r.Snapshot(ctx, wt)
	if err != nil || product.ID != after.Product {
		t.Fatalf("ending snapshot did not bind to observed product: %+v, %v", product, err)
	}
	diff := ports.AttemptDiff{AttemptIdentity: ports.AttemptIdentity{Task: wt.Task.ID,
		AttemptSelector: ports.AttemptSelector{Run: "run-0123456789abcdef0123456789abcdef", Attempt: 1}},
		Dispatch: 1, Before: &before, After: &after}
	diff.Artifact, err = r.SaveAttemptDiff(ctx, wt, diff)
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.ReadAttemptDiff(ctx, diff)
	if err != nil || len(files) != 1 || files[0].Path != "module" || files[0].Status != "M" || files[0].Gap != "submodule" {
		t.Fatalf("unstaged submodule movement missing from diff: %+v, %v", files, err)
	}

	run(module, "checkout", "--detach", first)
	publicationBefore, err := rawSnapshot(ctx, wt, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, remove string }{
		{"deinitialized with empty directory", filepath.Join(module, ".git")},
		{"removed directory", module},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.RemoveAll(tc.remove); err != nil {
				t.Fatal(err)
			}
			removed, err := r.AttemptSnapshot(ctx, wt, true)
			if err != nil {
				t.Fatal(err)
			}
			if got := run(wt.Path, "ls-files", "--stage", "--", "module"); got != staged {
				t.Fatalf("capturing removal changed the staged gitlink: %q to %q", staged, got)
			}
			publicationAfter, err := rawSnapshot(ctx, wt, nil, false, nil)
			if err != nil || publicationAfter.id != publicationBefore.id || publicationAfter.entries["module"] != (entry{"160000", first}) {
				t.Fatalf("publication no longer retains the indexed gitlink: %+v, %v", publicationAfter, err)
			}
			product, err := r.Snapshot(ctx, wt)
			if err != nil || product.ID != removed.Product || removed.Product == startProduct.ID {
				t.Fatalf("ending observation did not capture the changed product: before=%+v after=%+v, %v", startProduct, product, err)
			}
			changed := diff
			changed.After = &removed
			changed.Artifact, err = r.SaveAttemptDiff(ctx, wt, changed)
			if err != nil {
				t.Fatal(err)
			}
			files, err := r.ReadAttemptDiff(ctx, changed)
			if err != nil || len(files) != 1 || files[0].Path != "module" || files[0].Status != "D" || files[0].Gap != "submodule" {
				t.Fatalf("submodule checkout removal missing from diff: %+v, %v", files, err)
			}
		})
	}
}

func TestAttemptDiffSkipsBinaryPatchBudget(t *testing.T) {
	r, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	before, err := r.AttemptSnapshot(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 2*diffPatchLimit)
	_, _ = rand.NewChaCha8([32]byte{}).Read(data)
	data[0] = 0
	if err := os.WriteFile(filepath.Join(wt.Path, "a-binary.dat"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "hello.txt"), []byte("updated text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := r.AttemptSnapshot(ctx, wt, true)
	if err != nil {
		t.Fatal(err)
	}
	diff := ports.AttemptDiff{AttemptIdentity: ports.AttemptIdentity{Task: wt.Task.ID,
		AttemptSelector: ports.AttemptSelector{Run: "run-0123456789abcdef0123456789abcdef", Attempt: 1}},
		Dispatch: 1, Before: &before, After: &after}
	diff.Artifact, err = r.SaveAttemptDiff(ctx, wt, diff)
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.ReadAttemptDiff(ctx, diff)
	if err != nil || len(files) != 2 {
		t.Fatalf("mixed diff lost file evidence: %+v, %v", files, err)
	}
	if binary := files[0]; binary.Path != "a-binary.dat" || binary.Status != "A" || binary.Gap != "binary" || binary.Patch != "" {
		t.Fatalf("wrong metadata for large binary: %+v", binary)
	}
	if modified := files[1]; modified.Path != "hello.txt" || !strings.Contains(modified.Patch, "-base\n+updated text\n") ||
		!contract.AttemptLineExists(modified, "after", 1) || !contract.AttemptLineExists(modified, "before", 1) {
		t.Fatalf("binary change obscured text lines: %+v", modified)
	}
}
