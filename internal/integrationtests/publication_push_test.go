package integrationtests

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type publicationPreparationFault struct {
	*gitops.Repository
	effect func(context.Context, ports.GitCandidate) (ports.GitPublication, error)
}

func (g publicationPreparationFault) PreparePublicationPush(ctx context.Context, c ports.GitCandidate, legacy ports.RunID, fresh bool) (ports.GitPublication, *ports.LandingPush, error) {
	if fresh {
		pub, err := g.effect(ctx, c)
		return pub, nil, err
	}
	return g.Repository.PreparePublicationPush(ctx, c, legacy, fresh)
}

type lostPushReply struct {
	*gitops.Repository
	fault func(context.Context, ports.GitCandidate, ports.PublicationPush) error
}

func (g lostPushReply) DeliverPublication(ctx context.Context, c ports.GitCandidate, p ports.PublicationPush, start bool) (*ports.LandingReceipt, error) {
	if start {
		return nil, g.fault(ctx, c, p)
	}
	return g.Repository.DeliverPublication(ctx, c, p, false)
}

func publicationReviewer(t *testing.T) ports.ReviewerConfig {
	t.Helper()
	cfg, err := contract.NormalizeReviewerOverride([]byte(`{"agent":{"kind":"codex"}}`))
	must(t, err)
	return *cfg
}

func TestRetryHostGitReconcilesOriginalPush(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	for _, test := range []struct {
		name, branch, hook string
		send               bool
	}{
		{"remote updated without receipt", "main", ":\n", true},
		{"plus in fallback ref", "release+local", ":\n", true},
		{"unicode fallback ref", "发布", ":\n", true},
		{"known rejection without settlement", "main", "exit 1\n", true},
		{"interrupted before send", "main", ":\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, retryOptIn, func(c map[string]any) { c["push_on_completion"] = true })
			git := fixtureGit(t, r.localFixture)
			git(r.repo.Root, "branch", "-M", test.branch)
			bare := filepath.Join(r.root, "origin.git")
			git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
			git(r.repo.Root, "remote", "add", "origin", bare)
			must(t, os.MkdirAll(filepath.Join(bare, "hooks"), 0700))
			hook := "#!/bin/sh\necho receive >> attempts\n" + test.hook
			must(t, os.WriteFile(filepath.Join(bare, "hooks", "pre-receive"), []byte(hook), 0700))
			other, err := sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "synthetic", false, r.process)
			must(t, err)
			defer other.Close()
			repo := r.engine.Products.(*gitops.Repository)
			started := 0
			r.engine.Products = lostPushReply{Repository: repo, fault: func(ctx context.Context, c ports.GitCandidate, p ports.PublicationPush) error {
				started++
				_, err := other.RequestStop(ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &c.Run.RunID})
				requireCode(t, err, ports.ErrBusy)
				key := ports.RequestKey("during-push")
				_, err = other.AppendInput(ctx, c.Run.Task, "@local", ports.OriginCLI, ports.InputAddRequest{
					Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}, Text: "during push",
				})
				requireCode(t, err, ports.ErrBusy)
				if test.send {
					got, err := repo.DeliverPublication(ctx, c, p, true)
					must(t, err)
					if got.Push == "pushed" {
						// Leave only the real remote ref update as recovery evidence.
						removePublicationPushFile(t, repo)
					} else if got.Push != "failed" {
						t.Fatalf("expected a known remote rejection, got %+v", got)
					}
				}
				return contract.Error(ports.ErrRequestUnresolved, nil)
			}}
			requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrRequestUnresolved)
			prior := r.prep.RunID
			pending, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			if pending.HostGit == nil || !pending.HostGit.PushPending || pending.Stop || started != 1 {
				t.Fatalf("expected the original protected send, got %+v", pending.HostGit)
			}
			cfg := publicationReviewer(t)
			requireCode(t, other.SetReviewer(r.ctx, pending, cfg), ports.ErrBusy)
			retryPrepareKind(t, r, ports.RunHostGit)
			r.engine.Products = repo
			switch test.name {
			case "known rejection without settlement":
				// Receipts settle even when the original endpoint is offline.
				must(t, os.Rename(bare, bare+".offline"))
				r.run(t, "blocked", ports.ErrHostPushFailed)
				_, err := other.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne})
				must(t, err)
				bare += ".offline"
			case "remote updated without receipt", "plus in fallback ref", "unicode fallback ref":
				row := r.run(t, "completed", "")
				landing := row.HostGit.Landing
				if landing == nil || landing.Push != "observed" || landing.Target != "refs/heads/"+test.branch ||
					string(git(bare, "rev-parse", landing.Target)) != string(landing.Head) {
					t.Fatalf("expected explicit remote observation, got %+v", row.HostGit)
				}
				// The completed SQLite receipt is sufficient, even if the host
				// artifact for the original run has since been removed.
				files, err := filepath.Glob(filepath.Join(repo.ArtifactsDir, string(taskOne), "*.push"))
				must(t, err)
				for _, path := range files {
					must(t, os.Remove(path))
				}
				r.prep.ChecksOnly = true
				r.prepareRecheck(t)
				rechecked := r.run(t, "completed", "")
				must(t, other.SetReviewer(r.ctx, rechecked, cfg))
				reviewed, err := r.store.Task(r.ctx, taskOne)
				must(t, err)
				if reviewed.Reviewer == nil || reviewed.Reviewer.Agent.Kind != ports.ProviderCodex {
					t.Fatalf("settled publication prevented reviewer update: %+v", reviewed.Reviewer)
				}
			default:
				for range 2 {
					requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrRequestUnresolved)
				}
				_, err := other.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne})
				requireCode(t, err, ports.ErrBusy)
			}
			original, err := r.store.Run(r.ctx, prior)
			must(t, err)
			attempts, err := os.ReadFile(filepath.Join(bare, "attempts"))
			if test.send {
				must(t, err)
				if string(attempts) != "receive\n" || original.Reason != nil && *original.Reason == ports.ErrHostFinalizationPending {
					t.Fatalf("original attempt was reissued or left pending: %q, %+v", attempts, original)
				}
			} else if !os.IsNotExist(err) || original.Reason == nil || *original.Reason != ports.ErrHostFinalizationPending {
				t.Fatalf("unknown send was reissued or settled: %q, %+v", attempts, original)
			}
		})
	}
}

func TestRetryHostGitRecheckSkippedPush(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	for _, shape := range []string{"empty", "already contained"} {
		t.Run(shape, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, retryOptIn, func(c map[string]any) { c["push_on_completion"] = true })
			git := fixtureGit(t, r.localFixture)
			git(r.repo.Root, "branch", "-M", "main")
			bare := filepath.Join(r.root, "origin.git")
			git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
			git(r.repo.Root, "remote", "add", "origin", bare)
			base := string(git(bare, "rev-parse", "main"))
			if shape == "empty" {
				r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
					return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
				}
			} else {
				change := []byte("# equivalent change\n")
				must(t, os.WriteFile(filepath.Join(r.repo.Root, "app.py"), change, 0600))
				git(r.repo.Root, "commit", "-am", "same local change")
				r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
					must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), change, 0600))
					return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
				}
			}
			row := r.run(t, "completed", "")
			if row.HostGit.Landing == nil || row.HostGit.Landing.Push != "skipped" {
				t.Fatalf("expected a skipped send: %+v", row.HostGit)
			}
			r.prep.ChecksOnly = true
			r.prepareRecheck(t)
			r.run(t, "completed", "")
			if string(git(bare, "rev-parse", "main")) != base {
				t.Fatal("skipped publication modified the remote")
			}
			if shape == "already contained" {
				git(r.repo.Root, "update-ref", "-d", "refs/ato/landed/"+string(row.HostGit.Candidate.Commit)+"/refs/heads/main")
				r.prepareRecheck(t)
				r.run(t, "blocked", ports.ErrHostGitConflict)
			}
		})
	}
}

func TestRetryHostGitRefusesDriftAfterPush(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	for _, beforeRetry := range []bool{false, true} {
		timing := "while receiver is waiting"
		if beforeRetry {
			timing = "before interrupted send recovery"
		}
		for _, drift := range []string{"task ref", "product"} {
			t.Run(timing+"/"+drift, func(t *testing.T) {
				r := newReviewRegression(t, nil, nil, retryOptIn, func(c map[string]any) { c["push_on_completion"] = true })
				git := fixtureGit(t, r.localFixture)
				git(r.repo.Root, "branch", "-M", "main")
				bare := filepath.Join(r.root, "origin.git")
				git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
				git(r.repo.Root, "remote", "add", "origin", bare)
				gate := "#!/bin/sh\necho receive >> attempts\n"
				if !beforeRetry {
					gate += "while test ! -f release; do sleep 0.1; done\n"
				}
				must(t, os.MkdirAll(filepath.Join(bare, "hooks"), 0700))
				must(t, os.WriteFile(filepath.Join(bare, "hooks", "pre-receive"), []byte(gate), 0700))
				repo := r.engine.Products.(*gitops.Repository)
				if beforeRetry {
					r.engine.Products = lostPushReply{Repository: repo, fault: func(ctx context.Context, c ports.GitCandidate, p ports.PublicationPush) error {
						_, err := repo.DeliverPublication(ctx, c, p, true)
						must(t, err)
						removePublicationPushFile(t, repo)
						return contract.Error(ports.ErrRequestUnresolved, nil)
					}}
					requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrRequestUnresolved)
				}
				done := make(chan error, 1)
				if !beforeRetry {
					go func() { done <- r.engine.Execute(r.ctx, r.prep) }()
					release := filepath.Join(bare, "release")
					t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
					for {
						if _, err := os.Stat(filepath.Join(bare, "attempts")); err == nil {
							break
						}
						select {
						case err := <-done:
							t.Fatalf("receiver never started: %v", err)
						case <-r.ctx.Done():
							t.Fatal(r.ctx.Err())
						case <-time.After(25 * time.Millisecond):
						}
					}
				}
				row, err := r.store.Task(r.ctx, taskOne)
				must(t, err)
				c := row.HostGit.Candidate
				want := ports.ErrProductChanged
				restore := func() { must(t, os.Remove(filepath.Join(row.Worktree.Path, "extra"))) }
				if drift == "task ref" {
					next := string(git(r.repo.Root, "commit-tree", string(c.Tree), "-p", string(c.Commit), "-m", "same tree"))
					git(r.repo.Root, "update-ref", c.Ref, next, string(c.Commit))
					want = ports.ErrHostGitConflict
					restore = func() { git(r.repo.Root, "update-ref", c.Ref, string(c.Commit), next) }
				} else {
					must(t, os.WriteFile(filepath.Join(row.Worktree.Path, "extra"), []byte("different product"), 0600))
				}
				if beforeRetry {
					retryPrepareKind(t, r, ports.RunHostGit)
					r.engine.Products = repo
					requireCode(t, r.engine.Execute(r.ctx, r.prep), want)
				} else {
					must(t, os.WriteFile(filepath.Join(bare, "release"), nil, 0600))
					requireCode(t, <-done, want)
				}
				row, err = r.store.Task(r.ctx, taskOne)
				must(t, err)
				if row.Summary.State != "blocked" || !row.HostGit.PushPending ||
					string(git(bare, "rev-parse", "main")) != string(c.Commit) {
					t.Fatalf("drift overrode the local or remote result: %+v", row.HostGit)
				}
				restore()
				must(t, os.Rename(bare, bare+".offline"))
				retryPrepareKind(t, r, ports.RunHostGit)
				r.run(t, "completed", "")
				attempts, err := os.ReadFile(filepath.Join(bare+".offline", "attempts"))
				must(t, err)
				if string(attempts) != "receive\n" {
					t.Fatalf("settlement retried the original send: %q", attempts)
				}
			})
		}
	}
}

func TestRetryHostGitRevalidatesLegacyPushProduct(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	for _, file := range []string{"app.py", "README.md"} {
		t.Run(file, func(t *testing.T) {
			r := newReviewRegression(t, nil, map[string]any{"protected_paths": []string{"README.md"}}, retryOptIn,
				func(c map[string]any) { c["push_on_completion"] = true })
			git := fixtureGit(t, r.localFixture)
			git(r.repo.Root, "branch", "-M", "main")
			bare := filepath.Join(r.root, "origin.git")
			git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
			git(r.repo.Root, "remote", "add", "origin", bare)
			repo := r.engine.Products.(*gitops.Repository)
			r.engine.Products = publicationPreparationFault{Repository: repo, effect: func(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
				pub, err := repo.PublishRefCAS(ctx, c)
				must(t, err)
				if pub.Landing == nil || pub.Landing.Push != "pushed" || pub.Landing.Intent != "" {
					t.Fatalf("expected a historical push receipt: %+v", pub)
				}
				return pub, contract.Error(ports.ErrRequestUnresolved, nil)
			}}
			requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrRequestUnresolved)
			// The historical database had neither a send claim nor a protocol tag.
			fixtureSQL(t, r.localFixture, "UPDATE tasks SET product_json=json_remove(product_json,'$.host_finalization.push_protocol') WHERE id=?", taskOne)
			pending, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			c := pending.HostGit.Candidate
			files, err := filepath.Glob(filepath.Join(repo.ArtifactsDir, string(taskOne), "*.push"))
			must(t, err)
			if pending.HostGit.State != ports.EffectUnknown || pending.HostGit.PushPending || len(files) != 1 ||
				ports.GitOID(git(bare, "rev-parse", "main")) != c.Commit {
				t.Fatalf("expected the real send and lost historical settlement: %+v, %v", pending.HostGit, files)
			}
			receipt, err := os.ReadFile(files[0])
			must(t, err)
			must(t, os.Rename(bare, bare+".offline"))
			path := filepath.Join(pending.Worktree.Path, file)
			original, err := os.ReadFile(path)
			must(t, err)
			must(t, os.WriteFile(path, []byte("drift after legacy send\n"), 0600))
			want := ports.ErrProductChanged
			if file == "README.md" {
				want = ports.ErrGuardrailViolation
			}
			r.engine.Products = repo
			retryPrepareKind(t, r, ports.RunHostGit)
			requireCode(t, r.engine.Execute(r.ctx, r.prep), want)
			blocked, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			if blocked.Summary.State != "blocked" || blocked.HostGit.State != ports.EffectUnknown ||
				blocked.HostGit.LegacyPushRun != c.Run.RunID || blocked.HostGit.Landing != nil {
				t.Fatalf("drift incorrectly settled the original send: %+v", blocked.HostGit)
			}
			must(t, os.WriteFile(path, original, 0600))
			retryPrepareKind(t, r, ports.RunHostGit)
			finished := r.run(t, "completed", "")
			after, err := os.ReadFile(files[0])
			must(t, err)
			files, err = filepath.Glob(filepath.Join(repo.ArtifactsDir, string(taskOne), "*.push"))
			must(t, err)
			if finished.HostGit.Landing == nil || finished.HostGit.Landing.Push != "pushed" ||
				finished.HostGit.Landing.Head != c.Commit || !bytes.Equal(receipt, after) || len(files) != 1 {
				t.Fatalf("original receipt was replaced during recovery: %+v, %v", finished.HostGit, files)
			}
		})
	}
}

func TestRetryHostGitPushLeavesUnwitnessedCASPending(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	r := newReviewRegression(t, nil, nil, retryOptIn, func(c map[string]any) { c["push_on_completion"] = true })
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	bare := filepath.Join(r.root, "origin.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
	git(r.repo.Root, "remote", "add", "origin", bare)
	wt := r.prep.Worktree
	file := filepath.Join(wt.Path, "app.py")
	repo := r.engine.Products.(*gitops.Repository)
	r.engine.Products = publicationPreparationFault{Repository: repo, effect: func(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
		must(t, os.WriteFile(file, []byte("drift after candidate saved"), 0600))
		pub, _, err := repo.PreparePublicationPush(ctx, c, "", true)
		return pub, err
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrProductChanged)
	pending, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	commit := pending.HostGit.Candidate.Commit
	if pending.HostGit.State != ports.EffectUnknown || commit == "" || commit == wt.Base || pending.HostGit.PushPending {
		t.Fatalf("expected a candidate without a send: %+v", pending.HostGit)
	}
	must(t, os.WriteFile(file, []byte("# turn 1"), 0600))
	r.engine.Products = repo
	retryPrepareKind(t, r, ports.RunHostGit)
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrRequestUnresolved)
	final, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if final.HostGit.State != ports.EffectUnknown || final.HostGit.Candidate.Commit != commit || final.HostGit.PushPending ||
		ports.GitOID(git(r.repo.Root, "rev-parse", wt.Ref)) != wt.Base ||
		ports.GitOID(git(r.repo.Root, "rev-parse", "main")) != wt.Base ||
		ports.GitOID(git(bare, "rev-parse", "main")) != wt.Base || r.workerCalls != 1 {
		t.Fatalf("recovery performed a new publication: %+v", final.HostGit)
	}
}

func removePublicationPushFile(t *testing.T, repo *gitops.Repository) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repo.ArtifactsDir, string(taskOne), "*.push"))
	must(t, err)
	if len(files) != 1 {
		t.Fatalf("expected one terminal push receipt, got %d", len(files))
	}
	must(t, os.Remove(files[0]))
}

func TestManualLandingPushKeepsOriginalWitness(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	r := newReviewRegression(t, nil, nil)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	bare := filepath.Join(r.root, "origin.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
	git(r.repo.Root, "remote", "add", "origin", bare)
	row := r.run(t, "completed", "")
	repo := r.engine.Products.(*gitops.Repository)
	check := func(ctx context.Context) error { return ctx.Err() }
	land, err := repo.LandProduct(r.ctx, row, ports.LandRequest{TaskID: taskOne}, check)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(r.repo.Root, "unrelated"), []byte("local only"), 0600))
	git(r.repo.Root, "add", "unrelated")
	git(r.repo.Root, "commit", "-m", "unrelated local change")
	out, err := repo.LandProduct(r.ctx, row, ports.LandRequest{TaskID: taskOne, Push: true}, check)
	must(t, err)
	if out.Head != land.Head || out.Push != "pushed" || string(git(bare, "rev-parse", "main")) != string(land.Head) {
		t.Fatalf("manual delivery did not send the original commit: got %+v, landing %+v", out, land)
	}
	ref := string(git(r.repo.Root, "for-each-ref", "--format=%(refname)", "refs/ato/operator-landed/"))
	git(r.repo.Root, "update-ref", "-d", ref)
	_, err = repo.LandProduct(r.ctx, row, ports.LandRequest{TaskID: taskOne, Push: true}, check)
	requireCode(t, err, ports.ErrHostGitConflict)
}

func TestManualLandingPushAfterCleanupKeepsOriginalWitness(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	r := newReviewRegression(t, nil, nil)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	bare := filepath.Join(r.root, "origin.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
	git(r.repo.Root, "remote", "add", "origin", bare)
	r.run(t, "completed", "")
	r.app.Products, r.app.Worktrees, r.app.Locks = r.engine.Products, r.engine.Worktrees, r.engine.Locks
	caller := auth.LocalCaller()
	first, err := r.app.Land(r.ctx, caller, ports.LandRequest{TaskID: taskOne})
	must(t, err)
	landed := decode[ports.LandingReceipt](t, first.Detail)
	_, err = r.app.Cleanup(r.ctx, caller, ports.CleanupRequest{TaskID: taskOne, Confirm: true})
	must(t, err)
	cleaned, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if cleaned.WorktreeState != "removed" || cleaned.Product.RetainedCommit == nil || *cleaned.Product.RetainedCommit == landed.Head {
		t.Fatalf("cleanup did not establish a different retention commit: %+v", cleaned.Product)
	}
	git(r.repo.Root, "commit", "--allow-empty", "-m", "later local commit")
	next := ports.GitOID(git(r.repo.Root, "rev-parse", "main"))
	out, err := r.app.Land(r.ctx, caller, ports.LandRequest{TaskID: taskOne, Push: true})
	must(t, err)
	sent := decode[ports.LandingReceipt](t, out.Detail)
	if sent.Push != "pushed" || sent.Head != landed.Head ||
		ports.GitOID(git(bare, "rev-parse", "main")) != landed.Head ||
		ports.GitOID(git(r.repo.Root, "rev-parse", "main")) != next {
		t.Fatalf("send did not preserve the original landing: first=%+v send=%+v", landed, sent)
	}
}
