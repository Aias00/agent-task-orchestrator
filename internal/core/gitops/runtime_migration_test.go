package gitops

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRuntimeRetainsInitializedAndMissingGitlink(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	source := filepath.Join(t.TempDir(), "source")
	if err := os.Mkdir(source, 0700); err != nil {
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
	run(source, "init", "--object-format=sha1")
	run(source, "commit", "--allow-empty", "-m", "submodule")
	head := run(source, "rev-parse", "HEAD")
	add := exec.CommandContext(ctx, "/usr/bin/git", "-C", wt.Path, "-c", "protocol.file.allow=always", "submodule", "add", source, "module")
	add.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=file"}
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("add local submodule: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "hello.txt"), []byte("retain dirty product"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, initialized := range []bool{true, false} {
		if !initialized {
			if err := os.RemoveAll(filepath.Join(wt.Path, "module")); err != nil {
				t.Fatal(err)
			}
		}
		p, err := repo.Snapshot(ctx, wt)
		if err != nil {
			t.Fatal(err)
		}
		p, err = repo.RetainProduct(ctx, wt, p.ID, true)
		if err != nil || p.RetainedCommit == nil {
			t.Fatalf("retention: %+v %v", p, err)
		}
		if got := run(wt.Path, "ls-tree", string(*p.RetainedCommit), "module"); got != "160000 commit "+head+"\tmodule" {
			t.Fatalf("retention changed initialized=%v gitlink: %q", initialized, got)
		}
	}
}

func TestRuntimeRetentionFencesSwitchedOrDetachedBranch(t *testing.T) {
	for _, checkout := range []string{"detach", "switch"} {
		t.Run(checkout, func(t *testing.T) {
			for _, dirty := range []bool{false, true} {
				repo, wt, _ := syntheticRepository(t, false)
				ctx := t.Context()
				run := func(args ...string) string {
					t.Helper()
					out, err := gitText(ctx, wt.Path, nil, append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@invalid"}, args...)...)
					if err != nil {
						t.Fatalf("git %q: %v", args, err)
					}
					return out
				}
				ref := branchRef(taskID(wt.Task))
				base := run("rev-parse", ref)
				if checkout == "detach" {
					run("checkout", "--detach")
				} else {
					run("checkout", "-b", "fixture-other")
				}
				if err := os.WriteFile(filepath.Join(wt.Path, "committed.txt"), []byte("worker commit"), 0600); err != nil {
					t.Fatal(err)
				}
				run("add", "committed.txt")
				run("commit", "-m", "worker")
				head := run("rev-parse", "HEAD")
				if dirty {
					if err := os.WriteFile(filepath.Join(wt.Path, "dirty.txt"), []byte("uncommitted"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				p, err := repo.Snapshot(ctx, wt)
				if err != nil {
					t.Fatal(err)
				}
				_, err = repo.RetainProduct(ctx, wt, p.ID, true)
				var api *ports.APIError
				if !errors.As(err, &api) || api.Code != ports.ErrBindingChanged {
					t.Fatalf("ref migration %s dirty=%v: %v", checkout, dirty, err)
				}
				if run("rev-parse", ref) != base || run("rev-parse", "HEAD") != head || !strings.Contains(run("show", "HEAD:committed.txt"), "worker commit") {
					t.Fatal("retention changed branch or worker commit despite failed binding")
				}
			}
		})
	}
}
