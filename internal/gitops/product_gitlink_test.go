package gitops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

func TestObservedGitlinkMetadata(t *testing.T) {
	const name = "nested/module"
	_, source, _ := syntheticRepository(t, false)
	oid := string(source.Base)
	object := filepath.Join("objects", oid[:2], oid[2:])
	commit, err := os.ReadFile(filepath.Join(string(source.Task.Repository.Key), object))
	if err != nil {
		t.Fatal(err)
	}
	storeCommit := func(t *testing.T, dir string) {
		t.Helper()
		writeGitlinkFixture(t, filepath.Join(dir, object), string(commit))
	}
	for _, tc := range []struct {
		name            string
		setup           func(t *testing.T, wt ports.Worktree, checkout string, oid string)
		absent, invalid bool
	}{
		{name: "uninitialized", absent: true},
		{name: "detached", setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			writeGitlinkFixture(t, filepath.Join(checkout, ".git/HEAD"), oid+"\n")
			storeCommit(t, filepath.Join(checkout, ".git"))
		}},
		{name: "loose ref precedes packed ref", setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(checkout, ".git")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/main\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "refs/heads/main"), oid+"\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "packed-refs"), strings.Repeat("0", len(oid))+" refs/heads/main\n")
			storeCommit(t, gitdir)
		}},
		{name: "relative gitfile to absorbed module with packed ref", setup: func(t *testing.T, wt ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(string(wt.Task.Repository.Key), "modules/module")
			rel, err := filepath.Rel(checkout, gitdir)
			if err != nil {
				t.Fatal(err)
			}
			writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: "+rel+"\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/main\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "packed-refs"), "# pack-refs with: peeled fully-peeled sorted\n"+
				strings.Repeat("0", len(oid))+" refs/heads/main-extra\n"+oid+" refs/heads/main\n")
			storeCommit(t, gitdir)
		}},
		{name: "absolute gitfile within worktree", setup: func(t *testing.T, wt ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(wt.Path, "module-metadata")
			writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: "+gitdir+"\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), oid+"\n")
			storeCommit(t, gitdir)
		}},
		{name: "dot-git symlink", invalid: true, setup: func(t *testing.T, wt ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(wt.Path, "module-metadata")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), oid+"\n")
			linkGitlinkFixture(t, gitdir, filepath.Join(checkout, ".git"))
		}},
		{name: "gitfile outside trusted roots", invalid: true, setup: func(t *testing.T, wt ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(string(wt.Task.Repository.Key), "modules-other/module")
			writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: "+gitdir+"\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), oid+"\n")
		}},
		{name: "symlink in gitfile path", invalid: true, setup: func(t *testing.T, wt ports.Worktree, checkout, oid string) {
			outside := filepath.Join(filepath.Dir(wt.Path), "elsewhere")
			writeGitlinkFixture(t, filepath.Join(outside, "module/HEAD"), oid+"\n")
			alias := filepath.Join(string(wt.Task.Repository.Key), "modules")
			if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
				t.Fatal(err)
			}
			linkGitlinkFixture(t, outside, alias)
			writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: "+filepath.Join(alias, "module")+"\n")
		}},
		{name: "HEAD symlink", invalid: true, setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(checkout, ".git")
			writeGitlinkFixture(t, filepath.Join(gitdir, "elsewhere"), oid+"\n")
			linkGitlinkFixture(t, "elsewhere", filepath.Join(gitdir, "HEAD"))
		}},
		{name: "symbolic ref traversal", invalid: true, setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			writeGitlinkFixture(t, filepath.Join(checkout, ".git/HEAD"), "ref: refs/../../elsewhere\n")
			writeGitlinkFixture(t, filepath.Join(checkout, "elsewhere"), oid+"\n")
		}},
		{name: "loose ref symlink", invalid: true, setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(checkout, ".git")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/main\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "packed-refs"), oid+" refs/heads/main\n")
			linkGitlinkFixture(t, "packed-refs", filepath.Join(gitdir, "refs"))
		}},
		{name: "packed refs symlink", invalid: true, setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(checkout, ".git")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/main\n")
			writeGitlinkFixture(t, filepath.Join(checkout, "packed"), oid+" refs/heads/main\n")
			linkGitlinkFixture(t, "../packed", filepath.Join(gitdir, "packed-refs"))
		}},
		{name: "HEAD FIFO", invalid: true, setup: func(t *testing.T, _ ports.Worktree, checkout, _ string) {
			gitdir := filepath.Join(checkout, ".git")
			if err := os.Mkdir(gitdir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(gitdir, "HEAD"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			wt := ports.Worktree{Path: filepath.Join(root, "checkout"), Task: ports.TaskBinding{
				Repository: ports.Repository{Key: ports.RepoKey(filepath.Join(root, "repo/.git"))},
			}}
			checkout := filepath.Join(wt.Path, name)
			if err := os.MkdirAll(checkout, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(t, wt, checkout, oid)
			}
			fd, err := worktreeFD(wt.Path)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(fd)
			var expected unix.Stat_t
			if err = unix.Stat(checkout, &expected); err != nil {
				t.Fatal(err)
			}
			got, err := observedGitlink(t.Context(), fd, wt, "", name, expected, strings.Repeat("b", len(oid)))
			if tc.invalid {
				if err == nil || got != (gitlinkObservation{}) {
					t.Fatalf("unsafe metadata returned %+v, %v", got, err)
				}
				return
			}
			want := gitlinkObservation{head: oid, commit: oid}
			if tc.absent {
				want = gitlinkObservation{}
			}
			if err != nil || got != want {
				t.Fatalf("observed gitlink = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

func TestGitlinkHEADUsesOpenedDirectoryAfterRename(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "module")
	gitdir := filepath.Join(root, "module-metadata")
	want := strings.Repeat("a", 64)
	writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: ../module-metadata\n")
	writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/main\n")
	writeGitlinkFixture(t, filepath.Join(gitdir, "refs/heads/main"), want+"\n")
	rootFD, err := worktreeFD(root)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(rootFD)
	checkoutFD, err := unix.Openat(rootFD, "module", directoryOpenFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(checkoutFD)
	fd, _, err := openGitlinkPointer(rootFD, ports.Worktree{Path: root}, "", "module", checkoutFD)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := os.Rename(gitdir, filepath.Join(root, "renamed")); err != nil {
		t.Fatal(err)
	}
	writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), strings.Repeat("b", 64)+"\n")
	if got, err := gitlinkHEAD(fd, fd); err != nil || got != want {
		t.Fatalf("read HEAD after replacement = %q, %v", got, err)
	}
}

func TestAttemptSnapshotReadsAbsorbedGitlink(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	const module = "module"
	checkout := filepath.Join(wt.Path, module)
	gitdir := filepath.Join(string(wt.Task.Repository.Key), "modules", module)
	if err := os.MkdirAll(filepath.Dir(gitdir), 0700); err != nil {
		t.Fatal(err)
	}
	run := gitlinkTestGit(t)
	run(wt.Path, nil, "init", "--object-format=sha1", "--initial-branch=main", "--separate-git-dir="+gitdir, checkout)
	run(checkout, nil, "commit", "--allow-empty", "-m", "absorbed submodule")
	observed := run(checkout, nil, "rev-parse", "HEAD")
	run(checkout, nil, "gc", "--quiet")
	run(wt.Path, nil, "update-index", "--add", "--cacheinfo", "160000,"+string(wt.Base)+","+module)
	snapshot, err := repo.AttemptSnapshot(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := gitText(ctx, wt.Path, nil, "ls-tree", string(snapshot.Tree), "--", module)
	if want := "160000 commit " + observed + "\t" + module; err != nil || got != want {
		t.Fatalf("snapshot gitlink = %q, %v, want %q", got, err, want)
	}
	// The loose tag's target is in a pack that has not yet been added to
	// the private object view. Resolving it requires reading the tag header.
	message := filepath.Join(t.TempDir(), "annotation")
	writeGitlinkFixture(t, message, strings.Repeat("fixture annotation\n", 8192))
	run(checkout, nil, "tag", "-a", "-F", message, "observed")
	tag := run(checkout, nil, "rev-parse", "refs/tags/observed")
	if _, err := os.Stat(filepath.Join(gitdir, "objects", tag[:2], tag[2:])); err != nil {
		t.Fatalf("fixture tag is not loose: %v", err)
	}
	writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), tag+"\n")
	product, err := repo.Snapshot(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if tagged, err := repo.AttemptSnapshot(ctx, wt, true); err != nil || tagged.Tree != snapshot.Tree || tagged.Product != product.ID {
		t.Fatalf("closing snapshot of a tagged commit = %+v, %v, want tree %s and product %s", tagged, err, snapshot.Tree, product.ID)
	}

	blob, err := git(ctx, checkout, nil, []byte("synthetic blob"), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	badTag, err := git(ctx, checkout, nil, []byte("object "+observed+"\n"), "hash-object", "--literally", "-t", "tag", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	for _, oid := range []string{strings.Repeat("a", 40), strings.TrimSpace(string(blob)), strings.TrimSpace(string(badTag))} {
		writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), oid+"\n")
		for _, end := range []bool{false, true} {
			_, err := repo.AttemptSnapshot(ctx, wt, end)
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrInvalidEvidence {
				t.Fatalf("non-commit HEAD %q, end=%t: %v", oid, end, err)
			}
		}
	}
	outsideObjects := filepath.Join(string(wt.Task.Repository.Key), "objects")
	writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), string(wt.Base)+"\n")
	writeGitlinkFixture(t, filepath.Join(gitdir, "objects", "info", "alternates"), outsideObjects+"\n")
	if _, err := repo.AttemptSnapshot(ctx, wt, true); err == nil {
		t.Fatal("snapshot accepted a commit from an external alternate")
	}
	oid := string(wt.Base)
	path := filepath.Join(gitdir, "objects", oid[:2], oid[2:])
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	linkGitlinkFixture(t, filepath.Join(outsideObjects, oid[:2], oid[2:]), path)
	if _, err := repo.AttemptSnapshot(ctx, wt, true); err == nil {
		t.Fatal("snapshot accepted a symlink to an external object")
	}
}

func TestAttemptSnapshotReadsLinkedWorktreeSubmodule(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	const module = "module"
	source := t.TempDir()
	run := gitlinkTestGit(t)
	run(source, nil, "init", "--object-format=sha1")
	run(source, nil, "commit", "--allow-empty", "-m", "initial submodule")
	first := run(source, nil, "rev-parse", "HEAD")
	run(source, nil, "commit", "--allow-empty", "-m", "later submodule")
	second := run(source, nil, "rev-parse", "HEAD")
	localClone := append(append([]string(nil), gitEnvironment...), "GIT_ALLOW_PROTOCOL=file")
	run(wt.Path, localClone, "submodule", "add", "--", source, module)
	checkout := filepath.Join(wt.Path, module)
	run(checkout, nil, "checkout", "--detach", first)
	gitDir := run(wt.Path, nil, "rev-parse", "--absolute-git-dir")
	if got, want := run(checkout, nil, "rev-parse", "--absolute-git-dir"), filepath.Join(gitDir, "modules", module); got != want {
		t.Fatalf("submodule Git directory = %q, want %q", got, want)
	}
	staged := run(wt.Path, nil, "ls-files", "--stage", "--", module)
	if !strings.HasPrefix(staged, "160000 "+second+" ") {
		t.Fatalf("staged gitlink = %q, want commit %s", staged, second)
	}
	snapshot, err := repo.AttemptSnapshot(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := run(wt.Path, nil, "ls-tree", string(snapshot.Tree), "--", module), "160000 commit "+first+"\t"+module; got != want {
		t.Fatalf("snapshot gitlink = %q, want %q", got, want)
	}
	product, err := repo.Snapshot(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	closing, err := repo.AttemptSnapshot(ctx, wt, true)
	if err != nil || closing.Tree != snapshot.Tree || closing.Product != product.ID {
		t.Fatalf("closing snapshot = %+v, %v, want tree %s and product %s", closing, err, snapshot.Tree, product.ID)
	}

	otherModules := filepath.Join(filepath.Dir(gitDir), "other-worktree", "modules", module)
	writeGitlinkFixture(t, filepath.Join(otherModules, "HEAD"), first+"\n")
	writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: "+otherModules+"\n")
	for _, end := range []bool{false, true} {
		_, err := repo.AttemptSnapshot(ctx, wt, end)
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrInvalidEvidence {
			t.Fatalf("snapshot end=%t: expected metadata boundary error, got %v", end, err)
		}
	}
}

func TestAttemptSnapshotReadsAttachedSubmoduleWorktree(t *testing.T) {
	t.Run("files", func(t *testing.T) { testAttemptSnapshotReadsAttachedSubmoduleWorktree(t, false) })
	t.Run("reftable", func(t *testing.T) { testAttemptSnapshotReadsAttachedSubmoduleWorktree(t, true) })
}

func testAttemptSnapshotReadsAttachedSubmoduleWorktree(t *testing.T, reftable bool) {
	t.Helper()
	repo, wt, _ := syntheticRepository(t, false)
	run := gitlinkTestGit(t)
	const module = "module"
	checkout := filepath.Join(wt.Path, module)
	parentGitDir := run(wt.Path, nil, "rev-parse", "--absolute-git-dir")
	common := filepath.Join(parentGitDir, "modules", module)
	if err := os.MkdirAll(filepath.Dir(common), 0700); err != nil {
		t.Fatal(err)
	}
	primary := t.TempDir()
	args := []string{"init", "--object-format=sha1", "--separate-git-dir=" + common}
	if reftable {
		args = append(args, "--ref-format=reftable")
	}
	if _, code, err := gitLimit(t.Context(), primary, nil, nil, 4096, args...); err != nil {
		if code == 129 && reftable {
			t.Skip("system Git does not support reftable")
		}
		t.Fatal(err)
	}
	run(primary, nil, "commit", "--allow-empty", "-m", "initial")
	base := run(primary, nil, "rev-parse", "HEAD")
	run(primary, nil, "worktree", "add", "-b", "attached", checkout)
	run(checkout, nil, "commit", "--allow-empty", "-m", "attached")
	observed := run(checkout, nil, "rev-parse", "HEAD")
	admin := run(checkout, nil, "rev-parse", "--absolute-git-dir")
	run(wt.Path, nil, "update-index", "--add", "--cacheinfo", "160000,"+base+","+module)

	for _, packed := range []bool{false, true} {
		if packed {
			run(primary, nil, "gc", "--quiet")
		}
		snapshot, err := repo.AttemptSnapshot(t.Context(), wt, true)
		if err != nil {
			t.Fatalf("attached submodule, packed=%t: %v", packed, err)
		}
		if got, want := run(wt.Path, nil, "ls-tree", string(snapshot.Tree), "--", module), "160000 commit "+observed+"\t"+module; got != want {
			t.Fatalf("snapshot linked gitlink = %q, want %q", got, want)
		}
	}

	outside := filepath.Join(filepath.Dir(parentGitDir), "sibling", "modules", module)
	writeGitlinkFixture(t, filepath.Join(outside, "refs", "heads", "attached"), observed+"\n")
	writeGitlinkFixture(t, filepath.Join(admin, "commondir"), outside+"\n")
	_, err := repo.AttemptSnapshot(t.Context(), wt, true)
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrInvalidEvidence {
		t.Fatalf("out-of-bound commondir: %v", err)
	}
}

func gitlinkTestGit(t *testing.T) func(string, []string, ...string) string {
	t.Helper()
	return func(dir string, env []string, args ...string) string {
		t.Helper()
		argv := append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@invalid"}, args...)
		out, err := gitText(t.Context(), dir, env, argv...)
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return out
	}
}

func writeGitlinkFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func linkGitlinkFixture(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}
