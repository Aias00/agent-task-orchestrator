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
	for _, tc := range []struct {
		name            string
		setup           func(t *testing.T, wt ports.Worktree, checkout string, oid string)
		absent, invalid bool
	}{
		{name: "uninitialized", absent: true},
		{name: "detached", setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			writeGitlinkFixture(t, filepath.Join(checkout, ".git/HEAD"), oid+"\n")
		}},
		{name: "loose ref precedes packed ref", setup: func(t *testing.T, _ ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(checkout, ".git")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/main\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "refs/heads/main"), oid+"\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "packed-refs"), strings.Repeat("0", len(oid))+" refs/heads/main\n")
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
		}},
		{name: "absolute gitfile within worktree", setup: func(t *testing.T, wt ports.Worktree, checkout, oid string) {
			gitdir := filepath.Join(wt.Path, "module-metadata")
			writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: "+gitdir+"\n")
			writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), oid+"\n")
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
			oid := strings.Repeat("a", 40)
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
			indexed := entry{"160000", strings.Repeat("b", 40)}
			got, err := observedGitlink(fd, wt, "", name, expected, indexed)
			if tc.invalid {
				if err == nil || got != (entry{}) {
					t.Fatalf("unsafe metadata returned %+v, %v", got, err)
				}
				return
			}
			want := entry{indexed.mode, oid}
			if tc.absent {
				want = entry{}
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
	fd, err := openGitlinkPointer(rootFD, ports.Worktree{Path: root}, "", "module", checkoutFD)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := os.Rename(gitdir, filepath.Join(root, "renamed")); err != nil {
		t.Fatal(err)
	}
	writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), strings.Repeat("b", 64)+"\n")
	if got, err := gitlinkHEAD(fd); err != nil || got != want {
		t.Fatalf("read HEAD after replacement = %q, %v", got, err)
	}
}

func TestAttemptSnapshotReadsAbsorbedGitlink(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	const module = "module"
	checkout := filepath.Join(wt.Path, module)
	gitdir := filepath.Join(string(wt.Task.Repository.Key), "modules", module)
	observed := strings.Repeat("a", 40)
	writeGitlinkFixture(t, filepath.Join(checkout, ".git"), "gitdir: "+gitdir+"\n")
	writeGitlinkFixture(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/main\n")
	writeGitlinkFixture(t, filepath.Join(gitdir, "packed-refs"), observed+" refs/heads/main\n")
	if _, err := git(ctx, wt.Path, nil, nil, "update-index", "--add", "--cacheinfo", "160000,"+string(wt.Base)+","+module); err != nil {
		t.Fatal(err)
	}
	snapshot, err := repo.AttemptSnapshot(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := gitText(ctx, wt.Path, nil, "ls-tree", string(snapshot.Tree), "--", module)
	if want := "160000 commit " + observed + "\t" + module; err != nil || got != want {
		t.Fatalf("snapshot gitlink = %q, %v, want %q", got, err, want)
	}
}

func TestAttemptSnapshotReadsLinkedWorktreeSubmodule(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	const module = "module"
	source := t.TempDir()
	run := func(dir string, env []string, args ...string) string {
		t.Helper()
		argv := append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@invalid"}, args...)
		out, err := gitText(ctx, dir, env, argv...)
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return out
	}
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
