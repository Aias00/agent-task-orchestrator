package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestRemoteDeliveryPublicCLI(t *testing.T) {
	root := isolated(t)
	layout := host.LayoutFromEnv()
	runCLI := func(ctx context.Context, services *host.Services, args ...string) envelope.Result {
		t.Helper()
		var stdout, stderr bytes.Buffer
		opts := cli.Options{Host: services, Out: &stdout, Err: &stderr}
		if services != nil {
			opts.Gateway = services.Gateway
		}
		code, handled := cli.RunStandalone(ctx, opts, args)
		if !handled {
			code = cli.Run(ctx, opts, args)
		}
		reply := decode[envelope.Result](t, stdout.Bytes())
		if (code == 0) != reply.OK || stderr.Len() != 0 {
			t.Fatalf("CLI exit %d: %s %s", code, &stdout, &stderr)
		}
		return reply
	}
	// The delivery history below belongs to an existing standalone installation.
	_, err := host.Maintenance(t.Context(), layout, "initialize", "local")
	must(t, err)
	requireReply(t, runCLI(t.Context(), nil, "system", "initialize", "--confirm"), "")
	services, err := host.Bootstrap(t.Context())
	must(t, err)
	t.Cleanup(func() { must(t, services.Close()) })
	if services.Controller != nil || services.App.NodeStore {
		t.Fatal("initialization rebound the existing standalone ledger")
	}
	f := &localFixture{ctx: t.Context(), root: root, path: layout.TasksDB, store: services.Local}
	git := fixtureGit(t, f)
	repoPath := filepath.Join(root, "source")
	remote := filepath.Join(root, "fixture-remote.git")
	git(root, "init", "--template=", "--object-format=sha1", repoPath)
	git(root, "init", "--bare", "--template=", "--object-format=sha1", remote)
	git(repoPath, "remote", "add", "origin", remote)
	// The adapter must ignore the primary repository's transport overrides.
	git(repoPath, "config", "remote.origin.uploadpack", "false")
	git(repoPath, "config", "url.ext::false.insteadOf", remote)
	must(t, os.WriteFile(filepath.Join(repoPath, "tracked"), []byte("base\n"), 0600))
	git(repoPath, "add", "tracked")
	git(repoPath, "commit", "-m", "base")
	base := ports.GitOID(git(repoPath, "rev-parse", "HEAD"))
	must(t, os.WriteFile(filepath.Join(repoPath, "tracked"), []byte("accepted\n"), 0600))
	git(repoPath, "add", "tracked")
	git(repoPath, "commit", "-m", "accepted")
	source := ports.GitOID(git(repoPath, "rev-parse", "HEAD"))
	tree := ports.GitOID(git(repoPath, "rev-parse", "HEAD^{tree}"))
	git(repoPath, "commit", "--allow-empty", "-m", "controller extra commit")
	head := ports.GitOID(git(repoPath, "rev-parse", "HEAD"))
	// Populate the local fixture using a second repository, which contains no
	// hostile URL rewrite. No network remote is involved.
	publisher := filepath.Join(root, "fixture-controller")
	git(root, "clone", "--no-hardlinks", repoPath, publisher)
	git(publisher, "push", remote, string(head)+":refs/heads/main")
	git(publisher, "push", remote, string(base)+":refs/heads/other")

	repo, err := services.App.ResolveRepository(t.Context(), repoPath)
	must(t, err)
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: repo}
	doc := json.RawMessage(`{"worker_contract":{"acceptance":[],"commit_on_completion":true}}`)
	spec := ports.FrozenSpec{Repo: repo, Base: base, Digest: contract.SHA256(doc), Document: doc}
	const branch = "ato/" + string(taskOne)
	wt := ports.Worktree{Task: binding, Base: base, Ref: branch, Path: filepath.Join(root, "task-worktree")}
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	// Host finalization normally writes the source SHA only to this nested receipt.
	body := map[string]any{"product_id": product, "run_id": runOne, "base": base, "branch": branch,
		"host_finalization": map[string]any{"state": "completed", "run_id": runOne, "verified_run_id": runOne,
			"product_id": product, "spec_sha256": spec.Digest, "base_commit": base, "branch": branch,
			"tree": tree, "candidate_commit": source, "commit": source}}
	raw, err := json.Marshal(body)
	must(t, err)
	seedDelivery := func(t *testing.T, ledger *localFixture) {
		t.Helper()
		_, err := ledger.store.CreateTask(t.Context(), ports.TaskCreation{
			Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Worktree: &wt, Spec: spec},
			Run:  &ports.RunPreparation{Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: spec},
		})
		must(t, err)
		fixtureSQL(t, ledger, "UPDATE tasks SET status='completed',product_json=? WHERE id=?", string(raw), taskOne)
		fixtureSQL(t, ledger, "UPDATE runs SET phase='settled',outcome='completed',settled_at=created_at WHERE id=?", runOne)
	}
	seedDelivery(t, f)

	command := func(action, ref string, extra ...string) envelope.Result {
		t.Helper()
		return runCLI(t.Context(), services, append([]string{"project", "remote-delivery", action, string(taskOne), ref}, extra...)...)
	}
	get := func(action, ref string, extra ...string) ports.RemoteDeliveryReceipt {
		t.Helper()
		result := command(action, ref, extra...)
		requireReply(t, result, "")
		return decode[ports.RemoteDeliveryReceipt](t, result.Data)
	}
	eventCount := func(kind string) int {
		t.Helper()
		events, err := services.Local.Events(t.Context(), taskOne, nil, 100)
		must(t, err)
		var count int
		for _, e := range events {
			if e.Kind == kind {
				count++
			}
		}
		return count
	}
	beforeRefs := git(repoPath, "for-each-ref")
	beforeIndex, err := os.ReadFile(filepath.Join(string(repo.Key), "index"))
	must(t, err)
	beforeStatus := git(repoPath, "status", "--porcelain")
	const main = "refs/heads/main"
	const other = "refs/heads/other"
	t.Run("embedded", func(t *testing.T) {
		isolated(t)
		_, err := host.InitializeDesktop(t.Context(), host.LayoutFromEnv())
		must(t, err)
		desktop, err := host.Bootstrap(t.Context())
		must(t, err)
		t.Cleanup(func() { must(t, desktop.Close()) })
		if desktop.Controller == nil || !desktop.App.NodeStore {
			t.Fatal("fresh desktop did not bind its execution ledger to the controller")
		}
		// Even the same completed product that permits a legacy intent below
		// cannot authorize a delivery through the node's execution ledger.
		seedDelivery(t, &localFixture{ctx: t.Context(), path: desktop.Layout.TasksDB, store: desktop.Local})
		opts := cli.Options{Host: desktop, Gateway: desktop.Gateway}
		requireReply(t, cliReply(t, t.Context(), opts, "project", "remote-delivery", "intent", string(taskOne), main), ports.ErrTaskControlUnsupported)
		requireReply(t, cliReply(t, t.Context(), opts, "project", "remote-delivery", "reconcile", string(taskOne), main, "node-request"), ports.ErrTaskControlUnsupported)
		receipts, err := desktop.Local.RemoteDeliveryReceipts(t.Context(), taskOne)
		must(t, err)
		if len(receipts) != 0 {
			t.Fatalf("node ledger recorded %d unauthorized deliveries", len(receipts))
		}
	})
	requireReply(t, command("reconcile", main, "no-intent"), ports.ErrNotFound)
	requireReply(t, command("intent", "refs/heads/main:refs/heads/evil"), ports.ErrUsage)
	requireReply(t, command("intent", "refs/heads/../main"), ports.ErrUsage)
	requireReply(t, command("intent", "ext::false"), ports.ErrUsage)
	requireReply(t, command("intent", main, "https://untrusted.invalid/repo"), ports.ErrUsage)
	requireReply(t, command("intent", main, string(source)), ports.ErrUsage)
	git(repoPath, "remote", "set-url", "origin", "ext::false")
	requireReply(t, command("intent", main), ports.ErrInvalidRepo)
	git(repoPath, "remote", "set-url", "origin", "https://fixture-private-token@invalid.example/repo")
	rejected := command("intent", main)
	requireReply(t, rejected, ports.ErrInvalidRepo)
	if strings.Contains(rejected.Error.Message, "fixture-private-token") {
		t.Fatal("origin credentials leaked into diagnostics")
	}
	git(repoPath, "remote", "set-url", "origin", remote)
	if receipt := get("intent", main); receipt.State != "intent_recorded" || receipt.Run != runOne || receipt.Product != product || receipt.Source != source {
		t.Fatalf("wrong intent: %+v", receipt)
	}
	get("intent", main)
	if n := eventCount(ports.RemoteDeliveryIntentEvent); n != 1 {
		t.Fatalf("duplicate intent created %d events", n)
	}

	first := get("reconcile", main, "first")
	if first.State != "verified" || first.Latest == nil || first.Latest.Head != head || first.LastVerified == nil || first.Latest.At.IsZero() {
		t.Fatalf("expected ancestor of a later target head: %+v", first)
	}
	second := get("reconcile", main, "second")
	if second.Latest.At.Equal(first.Latest.At) {
		t.Fatal("expected a fresh observation")
	}
	// A forced update by the fixture controller removes the source ancestor.
	git(publisher, "push", "--force", remote, string(base)+":refs/heads/main")
	duplicate := get("reconcile", main, "first")
	if duplicate.State != "verified" || *duplicate.Latest != *first.Latest || *duplicate.LastVerified != *first.LastVerified || eventCount(ports.RemoteDeliveryObservedEvent) != 2 {
		t.Fatalf("request was re-observed: %+v", duplicate)
	}

	// Cancel the CLI after the durable open, then restart the composition
	// root. The same request completes the open record with a fresh read.
	origin := services.App.RemoteDeliveryOrigin
	cancelled, cancel := context.WithCancel(t.Context())
	services.App.RemoteDeliveryOrigin = func(ctx context.Context, repo ports.Repository) (ports.SHA256, ports.RemoteDeliveryProbe, error) {
		digest, _, err := origin(ctx, repo)
		return digest, func(context.Context, ports.GitOID, string) ports.RemoteDeliveryObservation {
			cancel()
			return ports.RemoteDeliveryObservation{}
		}, err
	}
	if reply := runCLI(cancelled, services, "project", "remote-delivery", "reconcile", string(taskOne), main, "rewrite"); reply.OK {
		t.Fatal("interrupted observation was recorded as a successful command")
	}
	status := runCLI(t.Context(), services, "status", string(taskOne))
	requireReply(t, status, "")
	state := decode[struct {
		Remote []ports.RemoteDeliveryReceipt `json:"remote_delivery"`
	}](t, status.Data)
	if len(state.Remote) != 1 || state.Remote[0].State != "reconciling" || *state.Remote[0].LastVerified != *second.Latest {
		t.Fatalf("interrupted request was not visible: %s", status.Data)
	}
	must(t, services.Close())
	services, err = host.Bootstrap(t.Context())
	must(t, err)
	rewritten := get("reconcile", main, "rewrite")
	if rewritten.State != "not_contained" || rewritten.Latest.Head != base || *rewritten.LastVerified != *second.Latest ||
		!rewritten.Latest.At.After(first.Latest.At) ||
		eventCount(ports.RemoteDeliveryOpenedEvent) != 3 || eventCount(ports.RemoteDeliveryObservedEvent) != 3 {
		t.Fatalf("rewrite was not reconciled with the original witness retained: %+v", rewritten)
	}
	get("intent", other)
	requireReply(t, command("reconcile", other, "first"), ports.ErrRequestConflict)
	if receipt := get("reconcile", other, "other-ref"); receipt.State != "not_contained" || receipt.LastVerified != nil {
		t.Fatalf("verification leaked across refs: %+v", receipt)
	}
	const missing = "refs/heads/missing"
	get("intent", missing)
	if receipt := get("reconcile", missing, "missing"); receipt.State != "target_absent" || receipt.Latest.Head != "" {
		t.Fatalf("missing target: %+v", receipt)
	}
	moved := remote + ".offline"
	must(t, os.Rename(remote, moved))
	if receipt := get("reconcile", main, "offline"); receipt.State != "remote_unavailable" || *receipt.LastVerified != *second.Latest {
		t.Fatalf("unavailable remote: %+v", receipt)
	}
	git(repoPath, "remote", "set-url", "origin", moved)
	requireReply(t, command("reconcile", main, "first"), ports.ErrRequestConflict)
	get("intent", main)
	if receipt := get("reconcile", main, "new-origin"); receipt.State != "not_contained" || receipt.LastVerified != nil || receipt.Origin == first.Origin {
		t.Fatalf("verification leaked across origins: %+v", receipt)
	}

	fixtureSQL(t, f, "UPDATE tasks SET worktree_state='removed' WHERE id=?", taskOne)
	status = runCLI(t.Context(), services, "status", string(taskOne))
	requireReply(t, status, "")
	state = decode[struct {
		Remote []ports.RemoteDeliveryReceipt `json:"remote_delivery"`
	}](t, status.Data)
	if len(state.Remote) != 4 || state.Remote[0].State != "remote_unavailable" || *state.Remote[0].LastVerified != *second.Latest {
		t.Fatalf("cleanup discarded delivery receipts: %s", status.Data)
	}
	trace := runCLI(t.Context(), services, "project", "trace", string(taskOne))
	requireReply(t, trace, "")
	if !bytes.Contains(trace.Data, []byte(ports.RemoteDeliveryObservedEvent)) ||
		bytes.Contains(trace.Data, []byte(remote)) || bytes.Contains(trace.Data, []byte("request_sha256")) {
		t.Fatalf("unexpected trace projection: %s", trace.Data)
	}
	lifecycle := runCLI(t.Context(), services, "trace", string(taskOne), "--limit", "100")
	requireReply(t, lifecycle, "")
	var observed bool
	for _, entry := range decode[ports.LifecycleView](t, lifecycle.Data).Sources["runtime"].Entries {
		if entry.Kind == ports.RemoteDeliveryObservedEvent && entry.Facts["state"] == "verified" &&
			entry.Facts["target_ref"] == main && entry.Facts["remote_head"] == string(head) {
			observed = true
		}
	}
	if !observed {
		t.Fatal("ordinary trace omitted the verified remote observation")
	}
	row, err := services.Local.Task(t.Context(), taskOne)
	must(t, err)
	if row.Summary.State != "completed" || !bytes.Equal(row.Product.Document, raw) {
		t.Fatalf("receipt changed task completion or product: %+v", row.Summary)
	}
	afterIndex, err := os.ReadFile(filepath.Join(string(repo.Key), "index"))
	must(t, err)
	if !bytes.Equal(beforeRefs, git(repoPath, "for-each-ref")) || !bytes.Equal(beforeIndex, afterIndex) ||
		!bytes.Equal(beforeStatus, git(repoPath, "status", "--porcelain")) {
		t.Fatal("remote observation mutated the primary repository")
	}
	if _, err := os.Stat(filepath.Join(string(repo.Key), "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("primary repository got a FETCH_HEAD: %v", err)
	}

	// A retained cleanup SHA and an available branch cannot fill in missing
	// source evidence. A mismatched receipt cannot fall back to a top-level SHA.
	fixtureSQL(t, f, "UPDATE tasks SET product_json=json_set(json_remove(product_json,'$.host_finalization'),'$.retained_commit',?) WHERE id=?", source, taskOne)
	requireReply(t, command("intent", main), ports.ErrInvalidEvidence)
	fixtureSQL(t, f, "UPDATE tasks SET product_json=json_set(?, '$.host_finalization.product_id','wrong', '$.commit',?) WHERE id=?", string(raw), source, taskOne)
	requireReply(t, command("intent", main), ports.ErrInvalidEvidence)
	// A later accepted run with the same product/commit needs a new intent.
	fixtureSQL(t, f, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
		SELECT ?,task_id,'recheck',phase,outcome,created_at,settled_at FROM runs WHERE id=?`, runTwo, runOne)
	fixtureSQL(t, f, `UPDATE tasks SET active_run_id=?,product_json=json_set(
		json_remove(?, '$.host_finalization'), '$.run_id', ?, '$.commit', ?) WHERE id=?`, runTwo, string(raw), runTwo, source, taskOne)
	requireReply(t, command("reconcile", main, "first"), ports.ErrRequestConflict)
	newIntent := get("intent", main)
	if newIntent.Run != runTwo || newIntent.Source != source || newIntent.LastVerified != nil {
		t.Fatalf("verification leaked across runs: %+v", newIntent)
	}
	// A host-only finalization run publishes the earlier verified run's product.
	fixtureSQL(t, f, "UPDATE runs SET kind=? WHERE id=?", ports.RunHostGit, runTwo)
	fixtureSQL(t, f, "UPDATE tasks SET product_json=json_set(?, '$.host_finalization.run_id', ?) WHERE id=?", string(raw), runTwo, taskOne)
	if recovered := get("intent", main); recovered.Run != runOne || recovered.Product != product {
		t.Fatalf("host finalization lost the original verification binding: %+v", recovered)
	}
	fixtureSQL(t, f, "UPDATE tasks SET origin_kind='cluster_host_git' WHERE id=?", taskOne)
	requireReply(t, command("intent", main), ports.ErrClusterTaskConfigRequired)
	services.App.NodeStore = true
	requireReply(t, command("intent", main), ports.ErrTaskControlUnsupported)
}
