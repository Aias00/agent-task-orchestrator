package integrationtests

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestSuccessorCLI(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}, "allowed_kinds": []string{"claude", "codex"}, "max_review_rounds": 2}, nil)
	finish := r.onWorker
	reviews := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		reviews++
		return regressionVerdict("approve")
	}
	r.engine.SuccessorMaterial = r.queries.SuccessorMaterial
	r.engine.RecheckExecutionGrant = r.queries.RecheckExecutionGrant
	r.app.Worktrees = r.engine.Worktrees
	r.app.Locks = platform.Locks{}
	r.app.Preflight = func(context.Context, ports.FrozenSpec) error { return nil }
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls == 2 && !strings.Contains(req.Prompt, "Selected predecessor evidence") {
			t.Fatal("handoff absent")
		}
		if r.workerCalls != 2 && strings.Contains(req.Prompt, "Selected predecessor evidence") {
			t.Fatal("handoff inherited without selection")
		}
		if r.workerCalls == 3 {
			return finish(req)
		}
		return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, Summary: "blocked", Blocker: "missing detail", NextStep: "inspect"}
	}
	r.engine.Workers[ports.ProviderClaude] = r.engine.Workers[ports.ProviderCodex]
	r.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		r.process.disposition = ports.ProcessLive
		defer func() { r.process.disposition = ports.ProcessAbsent }()
		row, err := r.store.Run(ctx, p.RunID)
		must(t, err)
		identity, err := r.process.Identify(ctx, os.Getpid())
		must(t, err)
		p.LaunchToken = contract.SHA256([]byte(p.RunID))
		must(t, r.store.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: row.Binding, Spec: p.Frozen.Digest, Token: p.LaunchToken, Launcher: identity}))
		must(t, r.store.MarkRunStarted(ctx, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, LaunchToken: p.LaunchToken, Identity: identity}))
		must(t, r.engine.Execute(ctx, p))
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	_, err := r.app.Launcher.Launch(r.ctx, r.prep)
	must(t, err)
	call := func(action string, req host.SuccessorRequest, want ports.ErrorCode) envelope.Result {
		t.Helper()
		raw, err := json.Marshal(req)
		must(t, err)
		path := filepath.Join(r.root, "request.json")
		must(t, os.WriteFile(path, raw, 0600))
		reply := cliReply(t, r.ctx, cli.Options{Gateway: r.gw, Host: &host.Services{App: r.app, Queries: r.queries}}, "successor", action, path)
		requireReply(t, reply, want)
		return reply
	}
	req := host.SuccessorRequest{Task: taskOne, Agent: json.RawMessage(`{"kind":"claude"}`)}
	r.process.disposition = ports.ProcessLive
	call("preview", req, ports.ErrExecutionUnknown)
	r.process.disposition = ports.ProcessAbsent
	a := call("preview", req, "")
	preview := decode[host.SuccessorPreview](t, a.Data)
	if len(preview.HandoffOptions) == 0 {
		t.Fatal("expected handoff choices")
	}
	unauthorized := req
	unauthorized.HandoffRefs = []task.HandoffRef{{Ref: preview.HandoffOptions[0], Recipient: "reviewer:unknown"}}
	call("preview", unauthorized, ports.ErrInvalidEvidence)
	req.HandoffRefs = []task.HandoffRef{{Ref: preview.HandoffOptions[0], Recipient: "author"}}
	preview = decode[host.SuccessorPreview](t, call("preview", req, "").Data)
	req.Expected = &preview.Expected
	req.Request = "switch-1"
	bad := preview.Expected
	bad.Source = contract.SHA256([]byte("stale"))
	stale := req
	stale.Expected = &bad
	call("create", stale, ports.ErrStaleRequest)
	launcher := r.app.Launcher
	r.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		return ports.LaunchReceipt{}, contract.Error(ports.ErrLaunchFailed, nil)
	}}
	// Two different intents must not fork a predecessor. The winner
	// loses its first launch response after the durable transfer.
	type attempt struct {
		request host.SuccessorRequest
		err     error
	}
	results := make(chan attempt, 2)
	for _, key := range []ports.RequestKey{"switch-1a", "switch-1b"} {
		candidate := req
		candidate.Request = key
		go func() {
			_, e := r.queries.Successor(r.ctx, auth.LocalCaller(), "create", candidate)
			results <- attempt{candidate, e}
		}()
	}
	wins := 0
	for range 2 {
		result := <-results
		if ports.Is(result.err, ports.ErrLaunchFailed) {
			req = result.request
			wins++
		} else if !ports.Is(result.err, ports.ErrBindingChanged) && !ports.Is(result.err, ports.ErrStaleRequest) {
			t.Fatalf("unexpected competing result: %v", result.err)
		}
	}
	if wins != 1 {
		t.Fatalf("created %d successors", wins)
	}
	stale.Request = req.Request
	r.app.Launcher = launcher
	committed := decode[sqlite.SuccessorReceipt](t, call("lookup", host.SuccessorRequest{Task: taskOne, Request: req.Request}, "").Data)
	if r.workerCalls != 1 {
		t.Fatal("lookup launched a worker")
	}
	receipt := decode[sqlite.SuccessorReceipt](t, call("create", req, "").Data)
	if receipt != committed || receipt.Source != taskOne || receipt.Target == taskOne || receipt.Version != preview.BudgetVersion+1 || r.workerCalls != 2 {
		t.Fatalf("bad transfer %+v calls=%d", receipt, r.workerCalls)
	}
	if replay := decode[sqlite.SuccessorReceipt](t, call("create", req, "").Data); replay != receipt || r.workerCalls != 2 {
		t.Fatal("replay changed effect")
	}
	if replay := decode[sqlite.SuccessorReceipt](t, call("lookup", host.SuccessorRequest{Task: taskOne, Request: req.Request}, "").Data); replay != receipt {
		t.Fatal("lookup changed receipt")
	}
	call("create", stale, ports.ErrRequestConflict)
	old, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if err := r.store.SetReviewer(r.ctx, old, *old.Reviewer); !ports.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("old reviewer writable: %v", err)
	}
	if _, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne}); !ports.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("old stop writable: %v", err)
	}
	_, err = r.store.PrepareRun(r.ctx, ports.RunPreparation{Task: old.Summary.Task, RunID: "run-00000000000000000000000000000087", Kind: ports.RunResume, ExpectedRowRevision: old.Revision, Frozen: old.Spec, Worktree: old.Worktree})
	if err == nil {
		t.Fatal("source remained executable")
	}
	newRun, err := r.store.Run(r.ctx, receipt.Run)
	must(t, err)
	if newRun.Preparation == nil || newRun.Preparation.Admission == nil || newRun.Preparation.Admission.Group != receipt.Group {
		t.Fatal("successor launched without budget")
	}
	if _, _, err = r.store.StandaloneGrant(r.ctx, newRun.Preparation.RetryAuthority.Run); err == nil {
		t.Fatal("settled run retained grant")
	}
	if !task.ValidBudgetHead(newRun.Preparation.Admission.Head) {
		t.Fatal("invalid head")
	}

	second := host.SuccessorRequest{Task: receipt.Target, Agent: json.RawMessage(`{"kind":"codex"}`)}
	cfg, err := contract.NormalizeReviewerOverride([]byte(`{"agent":{"kind":"codex"},"allowed_kinds":["claude","codex"],"max_review_rounds":2}`))
	must(t, err)
	second.Reviewer = cfg.Document
	pv := decode[host.SuccessorPreview](t, call("preview", second, "").Data)
	second.Expected = &pv.Expected
	second.Request = "switch-2"
	next := decode[sqlite.SuccessorReceipt](t, call("create", second, "").Data)
	if reviews != 1 {
		row, _ := r.store.Run(r.ctx, next.Run)
		t.Fatalf("review count=%d state=%v outcome=%v reason=%v", reviews, row.State, row.Outcome, row.Reason)
	}
	if next.Group != receipt.Group || r.workerCalls != 3 {
		t.Fatal("chain reset or failed to dispatch")
	}
}
