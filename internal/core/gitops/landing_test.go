package gitops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type landingFixture struct {
	t    *testing.T
	repo *Repository
	wt   ports.Worktree
	root string
	c    ports.GitCandidate
}

func newLandingFixture(t *testing.T) *landingFixture {
	t.Helper()
	r, wt, _ := syntheticRepository(t, true)
	f := &landingFixture{t: t, repo: r, wt: wt, root: wt.Task.Repository.Root}
	f.git("branch", "-M", "main")
	f.write(wt.Path, "hello.txt", "verified\n")
	f.write(wt.Path, "new-file", "new\n")
	f.prepare()
	return f
}

func (f *landingFixture) prepare() {
	t, r, wt := f.t, f.repo, f.wt
	t.Helper()
	product, err := r.Snapshot(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	product.Run = ports.RunBinding{Task: wt.Task, RunID: "run-0123456789abcdef0123456789abcdef"}
	f.c, err = r.PrepareCommit(t.Context(), wt, ports.GitCandidate{Run: product.Run, Product: product})
	if err != nil {
		t.Fatal(err)
	}
}

func (f *landingFixture) write(dir, name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *landingFixture) git(args ...string) string {
	f.t.Helper()
	out, err := gitText(f.t.Context(), f.root, nil, args...)
	if err != nil {
		f.t.Fatalf("git %q: %v", args, err)
	}
	return out
}

func (f *landingFixture) advance(path string) string {
	f.t.Helper()
	f.write(f.root, path, "concurrent\n")
	f.git("add", "--", path)
	f.git("-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "commit", "-m", "advance")
	return f.git("rev-parse", "HEAD")
}

func (f *landingFixture) publish() {
	f.t.Helper()
	p, err := f.repo.PublishRefCAS(f.t.Context(), f.c)
	if err != nil || p.State != ports.EffectApplied || p.RefHead == nil || *p.RefHead != f.c.Commit {
		f.t.Fatalf("publication: %+v, %v", p, err)
	}
}

func (f *landingFixture) reconcile(want ports.EffectState) {
	f.t.Helper()
	p, err := f.repo.ReconcileRef(f.t.Context(), f.c)
	if err != nil || p.State != want || p.RefHead == nil || *p.RefHead != f.c.Commit {
		f.t.Fatalf("reconciliation: %+v, %v", p, err)
	}
}

func (f *landingFixture) assertConflict() {
	f.t.Helper()
	old := f.git("rev-parse", "main")
	status := f.git("status", "--porcelain=v1", "-z")
	pub, err := f.repo.PublishRefCAS(f.t.Context(), f.c)
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrHostGitConflict || pub.State != ports.EffectRejected ||
		f.git("rev-parse", f.c.Ref) != string(f.c.Commit) || f.git("rev-parse", "main") != old ||
		f.git("status", "--porcelain=v1", "-z") != status {
		f.t.Fatalf("unsafe conflict result: %+v, %v", pub, err)
	}
}

func TestPublishPrimaryBranch(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires ATO_INTEGRATION_GIT=1")
	}
	for _, branch := range []string{"main", "fallback"} {
		t.Run(branch, func(t *testing.T) {
			f := newLandingFixture(t)
			f.git("branch", "-M", branch)
			f.publish()
			if f.git("rev-parse", branch) != string(f.c.Commit) || f.git("status", "--porcelain=v1") != "" {
				t.Fatal("candidate did not fast-forward and synchronize the checked-out branch")
			}
			if branch == "fallback" {
				f.git("checkout", "-b", "other", string(f.wt.Base))
				f.reconcile(ports.EffectApplied)
				f.publish()
				if f.git("rev-parse", "HEAD") != string(f.wt.Base) {
					t.Fatal("recovery changed the landing target after a branch switch")
				}
			}
		})
	}
	t.Run("non-conflicting advance", func(t *testing.T) {
		f := newLandingFixture(t)
		parent := f.advance("concurrent")
		f.publish()
		if f.git("show", "-s", "--format=%P", "main") != parent || f.git("status", "--porcelain=v1") != "" ||
			f.git("show", "main:concurrent") != "concurrent" || f.git("show", "main:hello.txt") != "verified" {
			t.Fatal("landing failed to preserve both products on a single parent")
		}
		message := "Complete ATO task " + string(f.wt.Task.ID) + "\n\nVerified run: " + string(f.c.Run.RunID) + "\nProduct: " + string(f.c.Product.ID) + "\nATO-Publication: primary-branch-v1"
		if got := strings.TrimSuffix(f.git("show", "-s", "--format=%B", "main"), "\n"); got != message {
			t.Fatalf("unexpected landing message %q", got)
		}
		// Even a subsequent change to the landed file must survive recovery.
		head := f.advance("hello.txt")
		f.reconcile(ports.EffectApplied)
		f.publish()
		if f.git("rev-parse", "main") != head {
			t.Fatal("recovery repeated a linear landing")
		}
	})
	for _, branch := range []string{"main", "elsewhere"} {
		t.Run("rename into protected path/"+branch, func(t *testing.T) {
			f := newLandingFixture(t)
			spec, err := f.repo.policy(t.Context(), f.wt)
			if err != nil {
				t.Fatal(err)
			}
			spec.Guardrails.ProtectedPaths = []string{"protected"}
			f.repo.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }
			if err := os.Mkdir(filepath.Join(f.root, "protected"), 0700); err != nil {
				t.Fatal(err)
			}
			f.git("mv", "hello.txt", "protected/hello.txt")
			f.git("-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "commit", "-m", "protect hello")
			main := f.git("rev-parse", "main")
			if branch != "main" {
				f.git("checkout", "-b", branch, string(f.wt.Base))
			}
			pub, err := f.repo.PublishRefCAS(t.Context(), f.c)
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrGuardrailViolation || pub.State != ports.EffectRejected ||
				f.git("rev-parse", "main") != main || f.git("rev-parse", f.c.Ref) != string(f.c.Commit) ||
				f.git("status", "--porcelain=v1") != "" {
				t.Fatalf("protected rename publication: %+v, %v", pub, err)
			}
		})
	}
	t.Run("text conflict", func(t *testing.T) {
		f := newLandingFixture(t)
		f.advance("hello.txt")
		pub, err := f.repo.PublishRefCAS(t.Context(), f.c)
		var api *ports.APIError
		if !errors.As(err, &api) || api.Conflict == nil || api.Conflict.Category != landingConflictTextMerge ||
			api.Conflict.FrozenBase != f.c.Expected || api.Conflict.Candidate != f.c.Commit ||
			api.Conflict.TargetHead == "" || len(api.Conflict.Paths) != 1 || api.Conflict.Paths[0] != "hello.txt" ||
			pub.Conflict == nil || pub.Conflict.Category != landingConflictTextMerge {
			t.Fatalf("text conflict evidence: %+v, %+v, %v", pub, api, err)
		}
		f.assertConflict()
	})
	t.Run("stale candidate evidence", func(t *testing.T) {
		f := newLandingFixture(t)
		bad := f.c
		bad.Commit = ports.GitOID(strings.Repeat("0", 40))
		pub, err := f.repo.PublishRefCAS(t.Context(), bad)
		var api *ports.APIError
		if !errors.As(err, &api) || api.Conflict == nil || api.Conflict.Category != landingConflictInvalid ||
			api.Conflict.Candidate != bad.Commit || pub.Conflict == nil {
			t.Fatalf("stale candidate evidence: %+v, %v", pub, err)
		}
	})
	for _, change := range []string{"unstaged", "staged", "untracked"} {
		t.Run(change, func(t *testing.T) {
			f := newLandingFixture(t)
			name := "hello.txt"
			if change == "untracked" {
				name = "new-file"
			}
			f.write(f.root, name, "mine\n")
			if change == "staged" {
				f.git("add", "--", name)
			}
			f.assertConflict()
			got, err := os.ReadFile(filepath.Join(f.root, name))
			if err != nil || string(got) != "mine\n" {
				t.Fatalf("lost user edit: %q, %v", got, err)
			}
		})
	}
	t.Run("unrelated dirty file", func(t *testing.T) {
		f := newLandingFixture(t)
		f.write(f.root, "zz_deleted", "staged\n")
		f.git("add", "--", "zz_deleted")
		f.write(f.root, "zz_deleted", "unstaged\n")
		f.publish()
		got, err := os.ReadFile(filepath.Join(f.root, "zz_deleted"))
		if err != nil || string(got) != "unstaged\n" || f.git("show", ":zz_deleted") != "staged" || f.git("status", "--porcelain=v1") != "MM zz_deleted" {
			t.Fatalf("unrelated edits changed: %q, %v", got, err)
		}
	})
	t.Run("overlapping staging at final fence", func(t *testing.T) {
		f := newLandingFixture(t)
		afterWitness := 0
		pub, err := f.repo.PublishWithFence(t.Context(), f.c, func(context.Context) error {
			if f.git("rev-parse", f.c.Ref) == string(f.c.Commit) {
				afterWitness++
				if afterWitness == 3 {
					f.write(f.root, "hello.txt", "staged at fence\n")
					f.git("add", "--", "hello.txt")
					f.write(f.root, "hello.txt", "base\n")
				}
			}
			return nil
		})
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrHostGitConflict || pub.State != ports.EffectRejected ||
			f.git("rev-parse", "main") != string(f.c.Expected) || f.git("rev-parse", f.c.Ref) != string(f.c.Commit) ||
			f.git("show", ":hello.txt") != "staged at fence" || f.git("status", "--porcelain=v1") != "MM hello.txt" {
			t.Fatalf("overlapping staging crossed the target CAS: %+v, %v", pub, err)
		}
	})
	t.Run("orphan checkout", func(t *testing.T) {
		f := newLandingFixture(t)
		f.git("switch", "--orphan", "unborn")
		f.write(f.root, "hello.txt", "orphan work\n")
		f.git("add", "--", "hello.txt")
		status := f.git("status", "--porcelain=v1")
		f.publish()
		f.reconcile(ports.EffectApplied)
		if f.git("symbolic-ref", "HEAD") != "refs/heads/unborn" || f.git("show-ref", "--heads", "main") != string(f.c.Commit)+" refs/heads/main" ||
			f.git("status", "--porcelain=v1") != status || f.git("show", ":hello.txt") != "orphan work" {
			t.Fatal("landing changed the unborn checkout")
		}
	})
	t.Run("two tasks share pending checkout", func(t *testing.T) {
		a := newLandingFixture(t)
		task := a.wt.Task
		task.ID = "task-1123456789abcdef0123456789abcdef"
		spec, err := a.repo.policy(t.Context(), a.wt)
		if err != nil {
			t.Fatal(err)
		}
		wt, err := a.repo.Create(t.Context(), task, spec)
		if err != nil {
			t.Fatal(err)
		}
		b := &landingFixture{t: t, repo: a.repo, root: a.root, wt: wt}
		b.write(wt.Path, "second", "second product\n")
		b.prepare()
		stop := errors.New("first task stopped after target CAS")
		_, err = a.repo.PublishWithFence(t.Context(), a.c, func(context.Context) error {
			if a.git("rev-parse", "main") == string(a.c.Commit) {
				return stop
			}
			return nil
		})
		if !errors.Is(err, stop) {
			t.Fatalf("first task missed interruption: %v", err)
		}
		b.assertConflict()
		a.reconcile(ports.EffectPrepared)
		a.publish()
		b.publish()
		tip := b.git("rev-parse", "main")
		if b.git("rev-parse", "main^") != string(a.c.Commit) {
			t.Fatal("second landing did not follow the first")
		}
		a.publish()
		b.publish()
		a.reconcile(ports.EffectApplied)
		b.reconcile(ports.EffectApplied)
		if b.git("rev-parse", "main") != tip || b.git("status", "--porcelain=v1") != "" ||
			b.git("show", ":hello.txt") != "verified" || b.git("show", ":second") != "second product" {
			t.Fatal("recovery did not synchronize both products at the original tip")
		}
	})
	t.Run("other checkout", func(t *testing.T) {
		f := newLandingFixture(t)
		f.git("checkout", "-b", "elsewhere")
		f.write(f.root, "hello.txt", "mine\n")
		f.publish()
		if f.git("rev-parse", "HEAD") != string(f.wt.Base) || f.git("rev-parse", "main") != string(f.c.Commit) ||
			f.git("status", "--porcelain=v1") != " M hello.txt" {
			t.Fatal("landing disturbed a different checkout")
		}
	})
	for _, ref := range []string{"task", "main"} {
		t.Run("interrupted after "+ref+" CAS", func(t *testing.T) {
			f := newLandingFixture(t)
			watched := f.c.Ref
			if ref == "main" {
				watched = "refs/heads/main"
			}
			stop := errors.New("interrupted after CAS")
			_, err := f.repo.PublishWithFence(t.Context(), f.c, func(context.Context) error {
				if f.git("rev-parse", watched) == string(f.c.Commit) {
					return stop
				}
				return nil
			})
			if !errors.Is(err, stop) {
				t.Fatalf("missed interruption: %v", err)
			}
			f.reconcile(ports.EffectPrepared)
			if ref == "main" {
				// A two-tree read can recreate an unstaged deletion even
				// though the index still contains the expected parent entry.
				path := filepath.Join(f.root, "hello.txt")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				f.assertConflict()
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("recovery undid local deletion: %v", err)
				}
				f.reconcile(ports.EffectPrepared)
				f.git("update-index", "--assume-unchanged", "hello.txt")
				f.assertConflict()
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("recovery undid deletion hidden by index flags: %v", err)
				}
				f.git("update-index", "--no-assume-unchanged", "hello.txt")
				f.git("restore", "--", "hello.txt")
			}
			f.publish()
			f.reconcile(ports.EffectApplied)
			f.publish()
			if f.git("rev-parse", "main") != string(f.c.Commit) || f.git("status", "--porcelain=v1") != "" {
				t.Fatal("recovery failed to finish the original landing")
			}
		})
	}
	t.Run("switch away after sync observes main", func(t *testing.T) {
		f := newLandingFixture(t)
		f.git("branch", "other", string(f.c.Expected))
		afterCAS := 0
		pub, err := f.repo.PublishWithFence(t.Context(), f.c, func(ctx context.Context) error {
			if f.git("rev-parse", "main") == string(f.c.Commit) {
				afterCAS++
				if afterCAS == 2 {
					f.git("switch", "--discard-changes", "other")
				}
			}
			return nil
		})
		if err != nil || pub.State != ports.EffectApplied || f.git("symbolic-ref", "HEAD") != "refs/heads/other" ||
			f.git("rev-parse", "main") != string(f.c.Commit) || f.git("status", "--porcelain=v1") != "" ||
			f.git("show", ":hello.txt") != "base" {
			t.Fatalf("branch switch during checkout sync: %+v, %v", pub, err)
		}
		f.reconcile(ports.EffectApplied)
	})
	t.Run("interrupted after checkout sync", func(t *testing.T) {
		f := newLandingFixture(t)
		stop := errors.New("interrupted after read-tree")
		_, err := f.repo.PublishWithFence(t.Context(), f.c, func(context.Context) error {
			if f.git("rev-parse", "main") == string(f.c.Commit) && f.git("status", "--porcelain=v1") == "" {
				return stop
			}
			return nil
		})
		if !errors.Is(err, stop) {
			t.Fatalf("missed checkout sync interruption: %v", err)
		}
		f.reconcile(ports.EffectPrepared)
		f.git("restore", "--source=HEAD^", "--staged", "--worktree", "--", "hello.txt")
		f.assertConflict()
		data, err := os.ReadFile(filepath.Join(f.root, "hello.txt"))
		if err != nil || string(data) != "base\n" || f.git("show", ":hello.txt") != "base" {
			t.Fatalf("recovery overwrote the staged edit: %q, %v", data, err)
		}
		f.git("restore", "--source=HEAD", "--staged", "--worktree", "--", "hello.txt")
		f.publish()
		f.reconcile(ports.EffectApplied)
	})
	for _, dirty := range []bool{false, true} {
		name := "clean"
		if dirty {
			name = "dirty"
		}
		t.Run("switch onto main at CAS/"+name, func(t *testing.T) {
			f := newLandingFixture(t)
			f.git("checkout", "-b", "elsewhere")
			if dirty {
				f.write(f.root, "hello.txt", "mine\n")
			}
			afterWitness := 0
			pub, err := f.repo.PublishWithFence(t.Context(), f.c, func(context.Context) error {
				if f.git("rev-parse", f.c.Ref) == string(f.c.Commit) {
					afterWitness++
					if afterWitness == 3 {
						f.git("checkout", "main")
					}
				}
				return nil
			})
			if f.git("symbolic-ref", "HEAD") != "refs/heads/main" || f.git("rev-parse", f.c.Ref) != string(f.c.Commit) {
				t.Fatal("branch switch or task publication did not happen")
			}
			if dirty {
				var api *ports.APIError
				data, readErr := os.ReadFile(filepath.Join(f.root, "hello.txt"))
				if !errors.As(err, &api) || api.Code != ports.ErrHostGitConflict || api.Conflict == nil ||
					api.Conflict.Category != landingConflictDirty || api.Conflict.Candidate != f.c.Commit ||
					api.Conflict.TargetRef != "refs/heads/main" || api.Conflict.TargetHead != f.c.Expected || pub.State != ports.EffectRejected ||
					f.git("rev-parse", "HEAD") != string(f.c.Expected) || readErr != nil || string(data) != "mine\n" {
					t.Fatalf("dirty branch switch: %+v, %v", pub, err)
				}
				f.reconcile(ports.EffectPrepared)
				return
			}
			if err != nil || pub.State != ports.EffectApplied || f.git("rev-parse", "HEAD") != string(f.c.Commit) ||
				f.git("status", "--porcelain=v1") != "" || f.git("show", ":hello.txt") != "verified" {
				t.Fatalf("clean branch switch: %+v, %v", pub, err)
			}
			f.reconcile(ports.EffectApplied)
		})
	}
	t.Run("concurrent CAS", func(t *testing.T) {
		f := newLandingFixture(t)
		// Inject a concurrent move at the last fence before the target CAS.
		afterWitness := 0
		var parent string
		_, err := f.repo.PublishWithFence(t.Context(), f.c, func(context.Context) error {
			if f.git("rev-parse", f.c.Ref) == string(f.c.Commit) {
				afterWitness++
				if afterWitness == 3 {
					parent = f.advance("concurrent")
				}
			}
			return nil
		})
		if err != nil || parent == "" || f.git("show", "-s", "--format=%P", "main") != parent || f.git("status", "--porcelain=v1") != "" {
			t.Fatalf("CAS retry failed: %v", err)
		}
	})
}

// Run the sync in a subprocess so the simulated host death skips Go defers
// and leaves exactly the locks and index files that recovery will encounter.
func TestPublishCheckoutInterruption(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires ATO_INTEGRATION_GIT=1")
	}
	const interrupted = 81
	if phase := os.Getenv("ATO_TEST_SYNC_PHASE"); phase != "" {
		root := os.Getenv("ATO_TEST_SYNC_ROOT")
		commit := ports.GitOID(os.Getenv("ATO_TEST_SYNC_COMMIT"))
		env, err := checkoutEnv(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		target := landingTarget{ref: "refs/heads/main", witness: commit,
			syncRef: "refs/worktree/ato-pending-sync/" + string(commit) + "/refs/heads/main"}
		if phase == "during-read-tree" {
			// Git checks out hello.txt first. A required smudge failure on
			// new-file terminates the actual unpack before it can publish its index.
			env = append(env, "GIT_CONFIG_COUNT=2",
				"GIT_CONFIG_KEY_0=filter.interrupt.smudge", "GIT_CONFIG_VALUE_0=test \"$(cat hello.txt)\" != verified && cat",
				"GIT_CONFIG_KEY_1=filter.interrupt.required", "GIT_CONFIG_VALUE_1=true")
		}
		err = (&Repository{}).syncLanding(t.Context(), root, env, target, func(ctx context.Context) error {
			pending, err := optionalOID(ctx, root, target.syncRef)
			if err != nil || pending != commit {
				return err
			}
			content, err := os.ReadFile(filepath.Join(root, "hello.txt"))
			if err == nil && (phase == "before-read-tree" && string(content) == "base\n" ||
				phase == "before-index-install" && string(content) == "verified\n") {
				os.Exit(interrupted)
			}
			return err
		})
		var api *ports.APIError
		if phase == "during-read-tree" && errors.As(err, &api) && api.Code == ports.ErrHostGitConflict {
			os.Exit(interrupted)
		}
		t.Fatalf("missed interruption at %s: %v", phase, err)
	}
	for _, phase := range []string{"before-read-tree", "during-read-tree", "before-index-install"} {
		t.Run(phase, func(t *testing.T) {
			f := newLandingFixture(t)
			stop := errors.New("stop after main CAS")
			_, err := f.repo.PublishWithFence(t.Context(), f.c, func(context.Context) error {
				if f.git("rev-parse", "main") == string(f.c.Commit) {
					return stop
				}
				return nil
			})
			if !errors.Is(err, stop) {
				t.Fatal(err)
			}
			if phase == "during-read-tree" {
				attr := f.git("rev-parse", "--path-format=absolute", "--git-path", "info/attributes")
				f.write(filepath.Dir(attr), filepath.Base(attr), "new-file filter=interrupt\n")
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPublishCheckoutInterruption$")
			cmd.Env = append(os.Environ(), "ATO_TEST_SYNC_PHASE="+phase, "ATO_TEST_SYNC_ROOT="+f.root, "ATO_TEST_SYNC_COMMIT="+string(f.c.Commit))
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != interrupted || f.git("show", ":hello.txt") != "base" {
				t.Fatalf("wrong crash boundary: %v, %s", err, out)
			}
			if phase == "during-read-tree" {
				data, err := os.ReadFile(filepath.Join(f.root, "hello.txt"))
				_, pendingFile := os.Lstat(filepath.Join(f.root, "new-file"))
				if err != nil || string(data) != "verified\n" || !os.IsNotExist(pendingFile) {
					t.Fatalf("expected a partially updated worktree: %q, %v, %v", data, err, pendingFile)
				}
				f.write(f.root, "hello.txt", "user edit after interruption\n")
				f.assertConflict()
				data, err = os.ReadFile(filepath.Join(f.root, "hello.txt"))
				if err != nil || string(data) != "user edit after interruption\n" {
					t.Fatalf("partial checkout recovery lost user edit: %q, %v", data, err)
				}
				f.write(f.root, "hello.txt", "verified\n")
			}
			f.reconcile(ports.EffectPrepared)
			f.publish()
			f.reconcile(ports.EffectApplied)
			if f.git("rev-parse", "main") != string(f.c.Commit) || f.git("status", "--porcelain=v1") != "" {
				t.Fatal("retry did not synchronize the existing landing")
			}
		})
	}
}

func addBareOrigin(t *testing.T, root string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	if _, err := git(t.Context(), root, nil, nil, "init", "--bare", "--template=", bare); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), root, nil, nil, "config", "remote.origin.url", "file://"+bare); err != nil {
		t.Fatal(err)
	}
	return bare
}

func TestPushOnCompletion(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires ATO_INTEGRATION_GIT=1")
	}
	f := newLandingFixture(t)
	spec, err := f.repo.FrozenSpec(t.Context(), f.wt.Task)
	if err != nil {
		t.Fatal(err)
	}
	spec.Contract.PushOnCompletion = true
	f.repo.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }
	bare := addBareOrigin(t, f.root)
	pub, err := f.repo.PublishRefCAS(t.Context(), f.c)
	if err != nil || pub.Landing == nil || pub.Landing.Push != "pushed" {
		t.Fatalf("push receipt %+v, error %v", pub.Landing, err)
	}
	head, err := gitText(t.Context(), bare, nil, "rev-parse", "refs/heads/main")
	if err != nil || head != string(f.c.Commit) || head != f.git("rev-parse", "main") {
		t.Fatalf("remote main %q, error %v", head, err)
	}
	reconciled, err := f.repo.ReconcileRef(t.Context(), f.c)
	if err != nil || reconciled.State != ports.EffectApplied || reconciled.Landing == nil || *reconciled.Landing != *pub.Landing {
		t.Fatalf("missing durable push receipt: %+v, %v", reconciled, err)
	}
	// Advance only the remote. An ordinary push must preserve this commit.
	remote, err := commitTree(t.Context(), bare, gitEnvironment, f.c.Tree, f.c.Commit, "remote change", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), bare, nil, nil, "update-ref", "refs/heads/main", string(remote)); err != nil {
		t.Fatal(err)
	}
	pub, err = f.repo.PublishRefCAS(t.Context(), f.c)
	if err == nil || pub.State != ports.EffectRejected || pub.Reason == nil || *pub.Reason != ports.ErrLandingRepairRequired {
		t.Fatalf("non-fast-forward push: %+v %v", pub, err)
	}
	head, err = gitText(t.Context(), bare, nil, "rev-parse", "main")
	if err != nil || head != string(remote) {
		t.Fatalf("remote changed on rejected push: %s %v", head, err)
	}
}

func TestLandingRepairPushClassification(t *testing.T) {
	ref := "refs/heads/main"
	for _, status := range []struct {
		summary string
		race    bool
	}{
		{"[rejected] (non-fast-forward)", true},
		{"[rejected] (fetch first)", true},
		{"[remote rejected] (non-fast-forward)", false},
		{"[remote rejected] (protected branch hook declined)", false},
		{"[remote failure] (remote failed to report status)", false},
	} {
		if got := nonFastForwardPush([]byte("!\t"+ref+":"+ref+"\t"+status.summary+"\n"), ref); got != status.race {
			t.Errorf("race=%v for %q", got, status.summary)
		}
	}
}
