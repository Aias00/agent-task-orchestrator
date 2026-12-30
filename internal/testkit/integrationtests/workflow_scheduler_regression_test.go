package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestWorkflowPublishedProductAndExplicitRecheck(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a", manual: true}}, false)
	first := g.tick(t)
	g.finish(t, "a")
	waiting := g.tick(t)
	ch := waiting.Children[0]
	approval := &ports.AcceptanceBinding{RunID: *ch.RunID, ProductID: ch.Artifact.ProductID, Generation: ch.Generation, InputSHA256: ch.Manifest.Digest}
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandAccept, Actor: "human",
		Fence: ports.ParentFence{ChildName: "a"}, Acceptance: approval, Note: []byte("inspected fixture")}))
	g.tick(t)
	g.finish(t, parent.Final)
	completed := g.tick(t)
	if completed.Status != "completed" || completed.Children[0].Approval == nil || completed.Final.Artifact == nil ||
		completed.Children[0].Task.ID != first.Children[0].Task.ID {
		t.Fatalf("expected accepted completed product: %s", completed.Document)
	}
	child, err := g.store.Task(g.ctx, ch.Task.ID)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(child.Worktree.Path, "a.txt"), []byte("synthetic drift"), 0600))
	unchanged := g.tick(t)
	if !slices.Equal(completed.Document, unchanged.Document) {
		t.Fatalf("background tick rewrote published product: %s", unchanged.Document)
	}
	must(t, g.engine.RecheckFinalLocal(g.ctx, g.parentID, true))
	queued, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if queued.Status != "queued" || queued.Final.State != "retry_pending" || queued.Final.Task.ID != completed.Final.Task.ID ||
		queued.Final.Generation != completed.Final.Generation || queued.Children[0].Approval == nil {
		t.Fatalf("explicit recheck checkpoint: %s", queued.Document)
	}
	invalidated := g.tick(t)
	if invalidated.Status == "completed" || invalidated.Children[0].Approval != nil ||
		invalidated.Children[0].State != "invalidated" || invalidated.Final.Artifact != nil {
		t.Fatalf("recheck allowed stale dependency approval or product: %s", invalidated.Document)
	}
	if len(g.launches) != 2 {
		t.Fatalf("recheck dispatched against drift: %d launches", len(g.launches))
	}
}

func TestWorkflowRebuildCompletedUpstream(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}, {name: "join", deps: []string{"a", "b"}}}, false)
	g.tick(t)
	g.finish(t, "a")
	g.finish(t, "b")
	g.tick(t)
	g.finish(t, "join")
	g.tick(t)
	g.finish(t, parent.Final)
	before := g.tick(t)
	if before.Status != "completed" {
		t.Fatalf("initial run: %s", before.Document)
	}
	previous := map[string]ports.TaskRecord{}
	previousRun := map[string]ports.RunID{}
	for _, ch := range append(slices.Clone(before.Children), before.Final) {
		row, err := g.store.Task(g.ctx, ch.Task.ID)
		must(t, err)
		previous[ch.Task.ChildName] = row
		previousRun[ch.Task.ChildName] = *ch.RunID
	}
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}))
	original := g.executor.Workers[ports.ProviderCodex]
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		if r.Dispatch.Run.Task.ChildName == "a" {
			err := os.WriteFile(filepath.Join(r.Worktree, "a.txt"), []byte("new input"), 0600)
			return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
		}
		return original.RunWorker(ctx, r)
	})
	g.tick(t)
	g.finish(t, "a")
	replacement := g.tick(t)
	if replacement.Children[0].State != "passed" || replacement.Children[2].State != "running" {
		t.Fatalf("replacement did not unblock join: %s", replacement.Document)
	}
	join, err := g.store.Task(g.ctx, before.Children[2].Task.ID)
	must(t, err)
	text, err := os.ReadFile(filepath.Join(join.Worktree.Path, "a.txt"))
	must(t, err)
	if string(text) != "new input" {
		t.Fatalf("join did not use replacement worktree input: %q", text)
	}
	g.finish(t, "join")
	g.tick(t)
	g.finish(t, parent.Final)
	after := g.tick(t)
	if after.Status != "completed" || *after.Children[1].RunID != *before.Children[1].RunID {
		t.Fatalf("unexpected rebuilt graph: %s", after.Document)
	}
	for _, ch := range []ports.ChildSnapshot{after.Children[0], after.Children[2], after.Final} {
		prior := previous[ch.Task.ChildName]
		row, err := g.store.Task(g.ctx, ch.Task.ID)
		must(t, err)
		_, err = os.Stat(prior.Worktree.Path)
		must(t, err)
		runs, err := g.store.Runs(g.ctx, ch.Task.ID)
		must(t, err)
		history := decode[struct{ History []json.RawMessage }](t, ch.Document).History
		if ch.Task.ID != prior.Summary.Task.ID || ch.Generation != 1 || row.Worktree.Path == prior.Worktree.Path ||
			*ch.RunID == previousRun[ch.Task.ChildName] || len(runs) != 2 || len(history) != 1 {
			t.Fatalf("replacement lost bindings or history: %+v, runs=%d", ch, len(runs))
		}
	}
}

type workflowDriverAuthority struct {
	ports.ParentAuthority
	ports.ParentLeaseAuthority
	leaseCalls int
	cancel     context.CancelFunc
	reads      int
	writes     int
	page       []ports.TaskID
}

func (a *workflowDriverAuthority) AcquireParentLease(ctx context.Context, id ports.TaskID, wait bool) (ports.FileLease, error) {
	a.leaseCalls++
	return a.ParentLeaseAuthority.AcquireParentLease(ctx, id, wait)
}

func (a *workflowDriverAuthority) ActiveParents(context.Context, *ports.TaskID, int) ([]ports.TaskID, error) {
	return a.page, nil
}

func (a *workflowDriverAuthority) Parent(ctx context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	a.reads++
	row, err := a.ParentAuthority.Parent(ctx, id)
	if a.cancel != nil {
		a.cancel()
	}
	return row, err
}

func (a *workflowDriverAuthority) SaveTransition(ctx context.Context, change ports.ParentTransition) error {
	a.writes++
	return a.ParentAuthority.SaveTransition(ctx, change)
}

func TestWorkflowDriverStopsWithinPage(t *testing.T) {
	f := newLocal(t)
	p, row := seedParent(t, f)
	row = updateWorkflowFixture(t, p, row, func(doc map[string]any) { doc["status"] = "completed" })
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	a := &workflowDriverAuthority{ParentAuthority: p, ParentLeaseAuthority: p, cancel: cancel, page: []ports.TaskID{row.Task.ID, row.Task.ID}}
	e := parent.Engine{Authority: a, LocalLeases: a}
	err := e.RunLocal(ctx, time.Millisecond, func(err error) { t.Errorf("driver reported: %v", err) })
	if err != context.Canceled || a.leaseCalls != 1 || a.reads != 1 || a.writes != 0 {
		t.Fatalf("driver after in-page cancellation: leases=%d reads=%d writes=%d err=%v", a.leaseCalls, a.reads, a.writes, err)
	}
}

type workflowStopBackend struct {
	ports.ChildBackend
	stop   []string
	report string
}

func (b *workflowStopBackend) StopChild(_ context.Context, ex ports.ChildExecution) error {
	name := ex.Child.Task.ChildName
	b.stop = append(b.stop, name)
	if name == "left" {
		return contract.Error(ports.ErrNodeUnavailable, &ex.Child.Task.ID)
	}
	return nil
}

func (b *workflowStopBackend) QueryChild(_ context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	state := b.report
	if state == "" {
		state = "stopped"
	}
	return ports.ChildReport{State: state, Run: &ports.RunRecord{State: ports.RunSettled,
		Binding: ports.RunBinding{Task: ex.Child.Task, RunID: *ex.Child.RunID}}}, nil
}

func TestWorkflowStopContinuesPastUnreachableChild(t *testing.T) {
	f := newLocal(t)
	p, row := seedParentGraph(t, f, []string{"left", "right"}, json.RawMessage(`[
	{"id":"left","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}},
	{"id":"right","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]`))
	row = updateWorkflowFixture(t, p, row, func(doc map[string]any) {
		doc["status"] = "running"
		nodes := doc["nodes"].(map[string]any)
		for name, run := range map[string]ports.RunID{"left": runOne, "right": runTwo} {
			node := nodes[name].(map[string]any)
			node["state"], node["run_id"] = "running", run
		}
	})
	must(t, p.RequestParentStop(f.ctx, row.Task.ID, row.Epoch))
	b := &workflowStopBackend{}
	e := parent.Engine{Authority: p, LocalLeases: p, Backend: b}
	must(t, e.TickLocal(f.ctx, row.Task.ID))
	after, err := p.Parent(f.ctx, row.Task.ID)
	must(t, err)
	if !slices.Equal(b.stop, []string{"left", "right"}) || after.Status != "stopping" || after.Children[0].State != "unknown" ||
		decode[struct{ Error ports.ErrorCode }](t, after.Children[0].Document).Error != ports.ErrNodeUnavailable || after.Children[1].State != "stopped" {
		t.Fatalf("unreachable node blocked sibling stop: events=%v parent=%s", b.stop, after.Document)
	}
}

func TestWorkflowSubtreeEpochRaceKeepsStop(t *testing.T) {
	f := newLocal(t)
	p, before := seedParent(t, f)
	before = updateWorkflowFixture(t, p, before, func(doc map[string]any) {
		doc["nodes"].(map[string]any)["child"].(map[string]any)["state"] = "passed"
	})
	racing := workflowStopBeforeSave{ParentAuthority: p}
	e := parent.Engine{Authority: racing, LocalLeases: p}
	err := e.ControlLocal(f.ctx, before.Task.ID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "child"}})
	requireCode(t, err, ports.ErrBusy)
	after, err := p.Parent(f.ctx, before.Task.ID)
	must(t, err)
	if !after.Stop || after.Epoch <= before.Epoch || !slices.Equal(after.Document, before.Document) || after.Children[0].Generation != before.Children[0].Generation {
		t.Fatalf("racing resume overrode STOP: %s", after.Document)
	}
}

type workflowStopBeforeSave struct{ ports.ParentAuthority }

func (a workflowStopBeforeSave) SaveTransition(ctx context.Context, change ports.ParentTransition) error {
	if err := a.ParentAuthority.RequestParentStop(ctx, change.Before.Task.ID, change.Before.Epoch); err != nil {
		return err
	}
	return a.ParentAuthority.SaveTransition(ctx, change)
}

func TestWorkflowExecutorHonorsParentStop(t *testing.T) {
	for _, when := range []string{"before_worker", "inside_worker"} {
		t.Run(when, func(t *testing.T) {
			g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b", deps: []string{"a"}}}, false)
			first := g.tick(t)
			launch := g.launch(t, "a")
			calls := 0
			stop := func() { must(t, g.authority.RequestParentStop(g.ctx, g.parentID, first.Epoch)) }
			g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
				calls++
				if when == "before_worker" {
					t.Fatal("parent STOP permitted worker dispatch")
				}
				stopped, err := req.Hooks.Exec.Stop(ctx)
				must(t, err)
				if stopped {
					t.Fatal("executor reported STOP before it was requested")
				}
				stop()
				stopped, err = req.Hooks.Exec.Stop(ctx)
				must(t, err)
				if !stopped {
					t.Fatal("running worker could not observe parent STOP")
				}
				return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, nil
			})
			if when == "before_worker" {
				stop()
			}
			g.finish(t, "a")
			row, err := g.store.Task(g.ctx, launch.Task.ID)
			must(t, err)
			checks, err := g.store.CurrentChecks(g.ctx, launch.Task.ID, &launch.RunID)
			must(t, err)
			after := g.tick(t)
			if row.Summary.State != "stopped" || !row.Stop || row.Product != nil || len(checks) != 0 ||
				after.Status != "stopped" || after.Children[1].State != "pending" || len(g.launches) != 1 {
				t.Fatalf("parent STOP did not fence effects: calls=%d, child=%s, parent=%s, receipts=%d", calls, row.Summary.State, after.Document, len(checks))
			}
			if when == "inside_worker" && calls != 1 {
				t.Fatalf("worker calls: %d", calls)
			}
		})
	}
}

func TestWorkflowSettledReadsAndTicksSkipTerminalBackend(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	g.tick(t)
	g.finish(t, "a")
	g.tick(t)
	g.finish(t, parent.Final)
	before := g.tick(t)
	if before.Status != "completed" {
		t.Fatalf("fixture did not complete: %s", before.Document)
	}
	trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	g.gw.Backend.Authorizer, g.app.Authorization, g.queries.Auth = trust, trust, trust
	g.queries.Parent = &application.ParentCommands{Local: g.app, Service: parent.Service{Authority: g.authority, Auth: trust}}
	counter := &workflowCountWrites{ParentAuthority: g.authority}
	g.engine.Authority = counter
	g.engine.Backend = nil
	for _, path := range []string{"/trace", "/inbox"} {
		url := "/api/v1/tasks/" + string(before.Children[0].Task.ID) + path
		requireReply(t, replyFrom(t, g.handler(), request(g.ctx, "GET", url, "", "")), "")
	}
	after := g.tick(t)
	if counter.writes != 0 || !slices.Equal(before.Document, after.Document) {
		t.Fatalf("background polling wrote the settled checkpoint: %s", after.Document)
	}
}

func TestWorkflowCLIParentRoundTripAndMemberTrace(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	codec := g.executor.Codec.(contract.Codec)
	g.app.ResolveRepository, g.app.Codec = codec.ResolveRepository, codec
	g.gw.Backend.Codec = codec
	trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	g.gw.Backend.Authorizer, g.app.Authorization, g.queries.Auth = trust, trust, trust
	commands := &application.ParentCommands{Local: g.app, Engine: g.engine, Service: parent.Service{Auth: trust, Authority: g.authority}}
	g.queries.Parent, g.app.Parent = commands, commands
	var out, stderr bytes.Buffer
	opts := cli.Options{Gateway: g.gw, Host: &host.Services{App: g.app, Queries: g.queries}, Out: &out, Err: &stderr}
	run := func(args ...string) envelope.Result {
		t.Helper()
		out.Reset()
		stderr.Reset()
		exit := cli.Run(g.ctx, opts, args)
		result := decode[envelope.Result](t, out.Bytes())
		if (exit == 0) != result.OK {
			t.Fatalf("cli %v: status=%d, stdout=%s stderr=%s", args, exit, out.String(), stderr.String())
		}
		return result
	}
	spec := decode[map[string]any](t, []byte(workflowServiceSpec))
	spec["repo"], spec["base_ref"] = g.repo.Root, g.admission.Definition.Spec.Base
	raw, err := json.Marshal(spec)
	must(t, err)
	path := filepath.Join(g.root, "workflow.json")
	must(t, os.WriteFile(path, raw, 0600))
	requireReply(t, run("project", "validate", "--repo", g.repo.Root, "--spec", path), "")
	submitted := run("run", "--repo", g.repo.Root, "--spec", path, "--request-id", "workflow-cli")
	requireReply(t, submitted, "")
	submittedID := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, submitted.Data).ID
	submittedRow, err := g.authority.Parent(g.ctx, submittedID)
	must(t, err)
	child := string(submittedRow.Children[0].Task.ID)
	stopped := run("stop", child)
	requireReply(t, stopped, ports.ErrParentTaskControl)
	if stopped.Error.TaskID == nil || *stopped.Error.TaskID != submittedID {
		t.Fatalf("child STOP did not bind parent: %+v", stopped)
	}
	evidence := run("project", "evidence", string(submittedID), "--child-task-id", child, "--section", "manifest")
	requireReply(t, evidence, "")
	if decode[struct {
		ID string `json:"task_id"`
	}](t, evidence.Data).ID != child {
		t.Fatalf("manifest did not select %s: %s", child, evidence.Data)
	}

	g.tick(t)
	g.finish(t, "a")
	g.tick(t)
	g.finish(t, parent.Final)
	done := g.tick(t)
	for _, member := range []ports.ChildSnapshot{done.Children[0], done.Final} {
		id := string(member.Task.ID)
		legacy := run("project", "trace", id)
		requireReply(t, legacy, "")
		type trace struct {
			ID     string `json:"task_id"`
			Parent string `json:"parent_task_id"`
			Child  string `json:"child_key"`
			Events []struct{ ID int64 }
			Next   *int64 `json:"next_cursor"`
		}
		initial := decode[trace](t, legacy.Data)
		if len(initial.Events) < 4 {
			t.Fatalf("fixture trace appears truncated: %+v", initial)
		}
		addresses := [][]string{{id}, {string(g.parentID), "--child-task-id", id}}
		if member.Task.ChildName == parent.Final {
			addresses = append(addresses, []string{string(g.parentID)})
		}
		for _, address := range addresses {
			for _, op := range []string{"trace", "evidence"} {
				args := append([]string{"project", op}, address...)
				args = append(args, "--limit", "2", "--cursor", strconv.FormatInt(initial.Events[0].ID, 10))
				if op == "evidence" {
					args = append(args, "--section", "trace")
				}
				reply := run(args...)
				requireReply(t, reply, "")
				page := decode[trace](t, reply.Data)
				if page.ID != id || page.Parent != string(g.parentID) || page.Child != member.Task.ChildName ||
					len(page.Events) != 2 || page.Events[0] != initial.Events[1] || page.Events[1] != initial.Events[2] ||
					page.Next == nil || *page.Next != page.Events[1].ID {
					t.Fatalf("trace selector %v: %s", args, reply.Data)
				}
			}
		}
	}
}

func TestWorkflowResumeRejectsInvalidatingSibling(t *testing.T) {
	f := newLocal(t)
	p, row := seedParentGraph(t, f, []string{"left", "right"}, json.RawMessage(`[
	{"id":"left","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}},
	{"id":"right","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]`))
	row = updateWorkflowFixture(t, p, row, func(doc map[string]any) {
		nodes := doc["nodes"].(map[string]any)
		nodes["left"].(map[string]any)["state"] = "passed"
		nodes["right"].(map[string]any)["state"] = "invalidating"
	})
	e := parent.Engine{Authority: p, LocalLeases: p}
	requireCode(t, e.ControlLocal(f.ctx, row.Task.ID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "left"}}), ports.ErrNotResumable)
	after, err := p.Parent(f.ctx, row.Task.ID)
	must(t, err)
	if !slices.Equal(after.Document, row.Document) || after.Epoch != row.Epoch {
		t.Fatal("rejected resume modified the DAG")
	}
}

type workflowInterruptedPreparation struct {
	ports.ChildBackend
	calls int
}

func (b *workflowInterruptedPreparation) SyncChildInputs(ctx context.Context, ex ports.ChildExecution) error {
	if ex.Child.Generation == 1 && ex.Child.Task.ChildName == "a" && b.calls == 0 {
		b.calls++
		return contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
	}
	return b.ChildBackend.SyncChildInputs(ctx, ex)
}

func TestWorkflowReplacementSurvivesPreparationFailure(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	g.tick(t)
	g.finish(t, "a")
	g.tick(t)
	g.finish(t, parent.Final)
	before := g.tick(t)
	if before.Status != "completed" {
		t.Fatalf("fixture did not complete: %s", before.Document)
	}
	old := before.Children[0]
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}))
	fail := &workflowInterruptedPreparation{ChildBackend: g.engine.Backend}
	g.engine.Backend = fail
	interrupted := g.tick(t).Children[0]
	if interrupted.State != "preparing" || interrupted.Generation != 1 || interrupted.RunID != nil || interrupted.Task.ID != old.Task.ID {
		t.Fatalf("interrupted replacement altered its binding: %+v", interrupted)
	}
	nextEngine := *g.engine
	nextEngine.Backend = fail.ChildBackend
	g.engine = &nextEngine
	after := g.tick(t).Children[0]
	if after.State != "running" || after.Task.ID != old.Task.ID || after.Generation != 1 ||
		after.RunID == nil || *after.RunID == *old.RunID || after.Manifest.Digest != interrupted.Manifest.Digest {
		t.Fatalf("replacement did not reuse its plan: %+v", after)
	}
}

func TestWorkflowFailedIntegrationDoesNotObserveOldRun(t *testing.T) {
	f := newLocal(t)
	p, row := seedParent(t, f)
	row = updateWorkflowFixture(t, p, row, func(doc map[string]any) {
		doc["status"] = "running"
		ch := doc["nodes"].(map[string]any)["child"].(map[string]any)
		ch["state"], ch["generation"], ch["replace"], ch["error"] = "blocked", 1, true, "LAUNCH_FAILED"
		ch["manifest"] = map[string]any{"dependencies": []any{}}
	})
	// Querying an old member through this deliberately absent backend would panic.
	e := parent.Engine{Authority: p, LocalLeases: p}
	must(t, e.TickLocal(f.ctx, row.Task.ID))
	current, err := p.Parent(f.ctx, row.Task.ID)
	must(t, err)
	ch := current.Children[0]
	if ch.State != "blocked" || ch.Generation != 1 || ch.RunID != nil || ch.Manifest == nil || ch.Manifest.Base != "" {
		t.Fatalf("failed integration borrowed old execution: %+v", ch)
	}
}

func TestWorkflowFinalPanelBindsIntegratedProduct(t *testing.T) {
	for _, scenario := range []string{"approved", "mutates"} {
		t.Run(scenario, func(t *testing.T) {
			g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}}, false, regressionGroup(false))
			g.executor.Proof = g.store
			g.executor.Packages = verification.Packages{Git: g.repository, Exec: platform.Executor{}, Env: []string{}}
			var requests []ports.ReviewRequest
			g.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
				requests = append(requests, req)
				if req.Binding.Run.Task.ChildName != parent.Final || !strings.Contains(req.Prompt, "a.txt") || !strings.Contains(req.Prompt, "b.txt") {
					t.Fatalf("reviewer did not get integrated final diff: %.1000s", req.Prompt)
				}
				if scenario == "mutates" {
					must(t, os.WriteFile(filepath.Join(req.Worktree, "rogue.txt"), []byte("synthetic violation"), 0600))
				}
				out := regressionVerdict("approve")
				out.Verdict.CheckedItems = []string{"criterion fixture\nrule final integration\noriginal both present\nvariant both readable"}
				return out
			})}
			g.tick(t)
			g.finish(t, "a")
			g.finish(t, "b")
			finalRunning := g.tick(t)
			if len(requests) != 0 || finalRunning.Final.RunID == nil {
				t.Fatalf("workers entered final panel: %d", len(requests))
			}
			g.finish(t, parent.Final)
			row := g.tick(t)
			final := row.Final
			group, err := g.store.ReadReviewGroup(g.ctx, final.Task.ID, nil)
			must(t, err)
			if scenario == "mutates" {
				reason := decode[struct{ Error ports.ErrorCode }](t, final.Document).Error
				if len(requests) != 1 || reason != "MUTATION_VIOLATION" || row.Status == "completed" || final.Artifact != nil ||
					group != nil && group.Verdict != nil && group.Verdict.Verdict == "approve" {
					t.Fatalf("mutable reviewer authorized final product: calls=%d final=%s group=%+v", len(requests), final.Document, group)
				}
				return
			}
			if len(requests) != 2 || requests[0].Worktree != requests[1].Worktree ||
				requests[0].Binding.MemberID == nil || requests[1].Binding.MemberID == nil ||
				*requests[0].Binding.MemberID == *requests[1].Binding.MemberID ||
				row.Status != "completed" || final.Artifact == nil || group == nil || group.Verdict == nil ||
				group.Verdict.Verdict != "approve" || len(group.Members) != 2 {
				t.Fatalf("final consensus did not bind both reviews: calls=%d final=%s group=%+v", len(requests), final.Document, group)
			}
		})
	}
}

func TestWorkflowPreparedAcceptanceKeepsGateAndExistingArtifact(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a", manual: true}}, false)
	g.tick(t)
	g.finish(t, "a")
	before := g.tick(t)
	ch := before.Children[0]
	if ch.State != "awaiting_acceptance" || ch.Artifact == nil || ch.Approval != nil {
		t.Fatalf("missing unapproved artifact: %+v", ch)
	}
	ref := "refs/ato/workflow-products/" + string(ch.Task.ID) + "/" + string(ch.Artifact.ProductID)
	commit := string(g.git(g.repo.Root, "rev-parse", "--verify", ref))
	ctl := parent.Control{Kind: ports.CommandAccept, Actor: "human", Fence: ports.ParentFence{ChildName: "a"},
		Acceptance: &ports.AcceptanceBinding{ProductID: ch.Artifact.ProductID, RunID: *ch.RunID, Generation: ch.Generation, InputSHA256: ch.Manifest.Digest},
		Note:       []byte("inspected fixture")}
	_, release, err := g.engine.PrepareControlLocal(g.ctx, g.parentID, ctl)
	must(t, err)
	release()
	after, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if !slices.Equal(after.Document, before.Document) || commit != string(ch.Artifact.Commit) ||
		string(g.git(g.repo.Root, "rev-parse", "--verify", ref)) != commit {
		t.Fatalf("preparing approval changed gate or pinned ref: %s", after.Document)
	}
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, ctl))
	approved, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if approved.Children[0].State != "passed" || approved.Children[0].Approval == nil {
		t.Fatalf("apply did not authorize existing product: %s", approved.Document)
	}
}

func TestWorkflowStopPreservesIdleReasons(t *testing.T) {
	f := newLocal(t)
	p, row := seedParentGraph(t, f, []string{"a", "b", "c"}, json.RawMessage(`[
	{"id":"a","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}},
	{"id":"b","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}},
	{"id":"c","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]`))
	row = updateWorkflowFixture(t, p, row, func(doc map[string]any) {
		nodes := doc["nodes"].(map[string]any)
		for _, fixture := range []struct{ name, state, reason string }{{"a", "blocked", "CHECKS_FAILED"}, {"b", "waiting_input", "NEEDS_INPUT"}, {"c", "running", ""}} {
			node := nodes[fixture.name].(map[string]any)
			node["state"], node["error"] = fixture.state, fixture.reason
		}
		nodes["c"].(map[string]any)["run_id"] = runOne
	})
	must(t, p.RequestParentStop(f.ctx, row.Task.ID, row.Epoch))
	backend := &workflowStopBackend{report: "verified"}
	e := parent.Engine{Authority: p, LocalLeases: p, Backend: backend}
	must(t, e.TickLocal(f.ctx, row.Task.ID))
	after, err := p.Parent(f.ctx, row.Task.ID)
	must(t, err)
	if after.Status != "stopped" || !slices.Equal(backend.stop, []string{"c"}) {
		t.Fatalf("STOP did not settle independently: %s", after.Document)
	}
	for i, code := range []ports.ErrorCode{"CHECKS_FAILED", "NEEDS_INPUT", ports.ErrStopped} {
		if decode[struct{ Error ports.ErrorCode }](t, after.Children[i].Document).Error != code {
			t.Fatalf("STOP lost member reason: %s", after.Children[i].Document)
		}
	}
}

type workflowFaultyExport struct {
	ports.ChildBackend
	fail bool
}

func (b *workflowFaultyExport) ExportChild(ctx context.Context, ex ports.ChildExecution) (ports.DependencyProduct, error) {
	if b.fail {
		return ports.DependencyProduct{}, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	}
	return b.ChildBackend.ExportChild(ctx, ex)
}

func TestWorkflowInvalidSnapshotRequiresRebuild(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	initial := g.tick(t)
	g.finish(t, "a")
	backend := &workflowFaultyExport{ChildBackend: g.engine.Backend, fail: true}
	g.engine.Backend = backend
	blocked := g.tick(t)
	child := blocked.Children[0]
	if child.State != "blocked" || decode[struct{ Error ports.ErrorCode }](t, child.Document).Error != ports.ErrInvalidEvidence ||
		child.Artifact != nil || blocked.Final.State != "pending" {
		t.Fatalf("invalid export authorized its dependent: %s", blocked.Document)
	}
	must(t, g.engine.RequestStop(g.ctx, g.parentID))
	if stopped := g.tick(t); stopped.Status != "stopped" {
		t.Fatalf("fixture did not stop: %s", stopped.Document)
	}
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}))
	reset, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if reset.Children[0].State != "resetting" || reset.Children[0].Generation != 1 {
		t.Fatalf("invalid product was adopted: %s", reset.Document)
	}
	backend.fail = false
	next := g.tick(t).Children[0]
	if next.State != "running" || next.RunID == nil || *next.RunID == *initial.Children[0].RunID || next.Task.ID != initial.Children[0].Task.ID {
		t.Fatalf("replacement did not retain task identity: %+v", next)
	}
}

type workflowConflictSaveFault struct {
	ports.ParentAuthority
	failed bool
}

func (a *workflowConflictSaveFault) SaveTransition(ctx context.Context, change ports.ParentTransition) error {
	if !a.failed && bytes.Contains(change.After.Document, []byte(`"state":"integration_conflict"`)) {
		a.failed = true
		return errors.New("synthetic crash after Git merge before DAG save")
	}
	return a.ParentAuthority.SaveTransition(ctx, change)
}

func TestWorkflowRestartsFromGitConflictBeforeDAGSave(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}, {name: "join", deps: []string{"a", "b"}}}, false)
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		err := os.WriteFile(filepath.Join(req.Worktree, "collision.txt"), []byte(req.Dispatch.Run.Task.ChildName+"\n"), 0600)
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
	})
	g.tick(t)
	g.finish(t, "a")
	g.finish(t, "b")
	fault := &workflowConflictSaveFault{ParentAuthority: g.authority}
	g.engine.Authority = fault
	if err := g.engine.TickLocal(g.ctx, g.parentID); err == nil || !fault.failed {
		t.Fatalf("crash injection: %v", err)
	}
	persisted, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	join := persisted.Children[2]
	if join.State != "preparing" || bytes.Contains(join.Manifest.Document, []byte(`"conflict"`)) {
		t.Fatalf("DAG prematurely stored conflict: %s", join.Document)
	}
	reopened := *g.engine
	reopened.Authority = g.authority
	g.engine = &reopened
	next := g.tick(t).Children[2]
	if next.State != "integration_conflict" || next.Task.ID != join.Task.ID || len(g.launches) != 2 {
		t.Fatalf("restart lost conflict checkpoint: %s", next.Document)
	}
	evidence := decode[struct {
		Conflict struct {
			Commit   string
			Previous string `json:"previous_head"`
			Paths    []string
		}
		Integration struct {
			Path string `json:"worktree_path"`
		}
	}](t, next.Manifest.Document)
	if evidence.Conflict.Commit != string(g.git(evidence.Integration.Path, "rev-parse", "MERGE_HEAD")) ||
		evidence.Conflict.Previous != string(g.git(evidence.Integration.Path, "rev-parse", "HEAD")) ||
		!slices.Equal(evidence.Conflict.Paths, []string{"collision.txt"}) {
		t.Fatalf("DAG evidence differs from interrupted merge: %+v", evidence.Conflict)
	}
}

func TestWorkflowRootIntegrationAndFatalGitFailure(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "join", deps: []string{"a"}}}, false)
	first := g.tick(t)
	root := first.Children[0]
	if root.Manifest == nil || root.Manifest.Base != first.Definition.Spec.Base || !bytes.Contains(root.Manifest.Document, []byte(`"integration":null`)) {
		t.Fatalf("root acquired integration checkout: %+v", root.Manifest)
	}
	g.finish(t, "a")
	integration := record.StableTaskID(g.parentID, "input/join/0")
	wt, err := g.repository.Create(g.ctx, ports.TaskBinding{ID: integration, Repository: g.repo}, first.Definition.Spec)
	must(t, err)
	index := string(g.git(wt.Path, "rev-parse", "--path-format=absolute", "--git-path", "index"))
	must(t, os.WriteFile(index+".lock", []byte("synthetic concurrent writer"), 0600))
	next := g.tick(t).Children[1]
	if next.State != "blocked" || decode[struct{ Error ports.ErrorCode }](t, next.Document).Error != ports.ErrLaunchFailed ||
		next.Manifest == nil || bytes.Contains(next.Manifest.Document, []byte(`"conflict"`)) || len(g.launches) != 1 {
		t.Fatalf("fatal Git error was reported as a merge conflict: %s", next.Document)
	}
}

type workflowLaunchEvidence struct {
	ports.ChildBackend
	attempts map[string]int
	runs     map[string]ports.RunID
	stopped  bool
}

func (b *workflowLaunchEvidence) SyncChildInputs(context.Context, ports.ChildExecution) error {
	return nil
}

func (b *workflowLaunchEvidence) LaunchChild(_ context.Context, ex ports.ChildExecution, kind ports.RunKind) (ports.RunID, error) {
	name := ex.Child.Task.ChildName
	b.attempts[name]++
	if name == "a" && !b.stopped {
		return "", contract.Error(ports.ErrLaunchFailed, &ex.Child.Task.ID)
	}
	id, err := contract.NewID("run")
	b.runs[name] = ports.RunID(id)
	if name == "b" && kind == ports.RunInitial {
		return "", contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
	}
	return b.runs[name], err
}

func (b *workflowLaunchEvidence) QueryChild(_ context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	name := ex.Child.Task.ChildName
	if name == "a" && !b.stopped {
		return ports.ChildReport{State: "absent", Document: json.RawMessage(`{"dispatch_not_issued":true}`)}, nil
	}
	if name == "b" && !b.stopped {
		return ports.ChildReport{State: "prepared"}, nil
	}
	run := &ports.RunRecord{Binding: ports.RunBinding{Task: ex.Child.Task, RunID: b.runs[name]}, State: ports.RunRunning}
	state := "running"
	if b.stopped {
		run.State = ports.RunSettled
		state = "stopped"
	}
	return ports.ChildReport{State: state, Run: run}, nil
}

func (b *workflowLaunchEvidence) StopChild(context.Context, ports.ChildExecution) error {
	b.stopped = true
	return nil
}

func TestWorkflowLaunchRetriesRequirePositiveEvidence(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}, {name: "c"}}, false)
	b := &workflowLaunchEvidence{attempts: map[string]int{}, runs: map[string]ports.RunID{}}
	g.engine.Backend = b
	first := g.tick(t)
	if first.Children[2].State != "pending" {
		t.Fatalf("unsettled launch released capacity: %s", first.Document)
	}
	original := b.runs["b"]
	requireCode(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume}), ports.ErrRequestUnresolved)
	for range 6 {
		reopened := *g.engine
		g.engine = &reopened
		g.tick(t)
	}
	row, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if b.attempts["a"] != 3 || b.attempts["b"] != 1 || b.attempts["c"] != 1 ||
		row.Children[0].State != "blocked" || row.Children[1].State != "unknown" || row.Children[2].State != "running" {
		t.Fatalf("restart retried an ambiguous launch or lost capacity: %v %s", b.attempts, row.Document)
	}
	must(t, g.engine.RequestStop(g.ctx, g.parentID))
	stopped := g.tick(t)
	if stopped.Status != "stopped" || stopped.Children[1].RunID == nil || *stopped.Children[1].RunID != original {
		t.Fatalf("STOP did not settle original run: %s", stopped.Document)
	}
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "b"}}))
	next := g.tick(t).Children[1]
	if next.State != "running" || next.Task.ID != first.Children[1].Task.ID || next.RunID == nil || *next.RunID == original {
		t.Fatalf("authorized resume did not use a new run: %+v", next)
	}
}

type workflowRunningObservation struct {
	ports.ChildBackend
	queries int
}

func (b *workflowRunningObservation) QueryChild(_ context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	b.queries++
	return ports.ChildReport{State: "running", Run: &ports.RunRecord{State: ports.RunRunning,
		Binding: ports.RunBinding{Task: ex.Child.Task, RunID: *ex.Child.RunID}}}, nil
}

func TestWorkflowDriverDoesNotSaveUnchangedRunningCheckpoint(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}}, false)
	g.tick(t)
	backend := &workflowRunningObservation{ChildBackend: g.engine.Backend}
	g.engine.Backend = backend
	before := g.tick(t)
	counting := &workflowCountWrites{ParentAuthority: g.authority}
	g.engine.Authority = counting
	backend.queries = 0
	after := g.tick(t)
	if backend.queries != 2 || counting.writes != 0 || !slices.Equal(before.Document, after.Document) {
		t.Fatalf("unchanged background tick: queries=%d writes=%d", backend.queries, counting.writes)
	}
}

func TestWorkflowNotificationUsesDurableProductWitness(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	g.tick(t)
	g.finish(t, "a")
	g.tick(t)
	g.finish(t, parent.Final)
	done := g.tick(t)
	if done.Status != "completed" || done.Final.Artifact == nil {
		t.Fatalf("missing verified final: %s", done.Document)
	}
	input, err := g.store.Task(g.ctx, done.Children[0].Task.ID)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(input.Worktree.Path, "a.txt"), []byte("synthetic drift after publication"), 0600))
	pending, err := g.store.Pending(g.ctx)
	must(t, err)
	var notice *ports.Notification
	for _, n := range pending {
		if n.Kind == ports.NoticeParent {
			notice = &n
			break
		}
	}
	if notice == nil {
		t.Fatalf("missing completion notice: %+v", pending)
	}
	claim, err := g.store.Claim(g.ctx, *notice)
	must(t, err)
	if claim == nil {
		t.Fatal("missing completion claim")
	}
	witness := ports.ParentNoticeWitness{ParentID: g.parentID, FinalID: done.Final.Task.ID, Commit: done.Final.Artifact.Commit, Epoch: done.Epoch, Target: session}
	attempt, err := g.store.Begin(g.ctx, *claim, &witness)
	must(t, err)
	if attempt == nil {
		t.Fatal("source drift alone cancelled a notice for the pinned product")
	}
	history, err := g.store.NoticeHistory(g.ctx, done.Final.Task.ID)
	must(t, err)
	for _, after := range history {
		if after.ID == notice.ID && after.State == ports.NoticeUnknown {
			return
		}
	}
	t.Fatalf("durable send intent missing: %+v", history)
}

type workflowCleanupFault struct {
	ports.ChildBackend
	allow bool
	calls int
}

func (b *workflowCleanupFault) StopChild(ctx context.Context, ex ports.ChildExecution) error {
	b.calls++
	if !b.allow {
		return contract.Error(ports.ErrCleanupBlocked, &ex.Child.Task.ID)
	}
	return b.ChildBackend.StopChild(ctx, ex)
}

func TestWorkflowActiveDriftPersistsBeforeCleanup(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "join", deps: []string{"a"}}}, false)
	g.tick(t)
	g.finish(t, "a")
	pinned := g.tick(t)
	if pinned.Children[0].State != "passed" || pinned.Children[1].State != "running" {
		t.Fatalf("fixture has no pinned dependency and downstream work: %s", pinned.Document)
	}
	upstream, err := g.store.Task(g.ctx, pinned.Children[0].Task.ID)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(upstream.Worktree.Path, "a.txt"), []byte("drift"), 0600))
	fault := &workflowCleanupFault{ChildBackend: g.engine.Backend}
	g.engine.Backend = fault
	blocked := g.tick(t)
	if blocked.Children[0].State != "invalidated" || blocked.Children[1].State != "invalidating" ||
		decode[struct{ Error ports.ErrorCode }](t, blocked.Children[1].Document).Error != ports.ErrCleanupBlocked ||
		blocked.Final.State != "invalidated" || len(g.launches) != 2 || fault.calls != 1 {
		t.Fatalf("cleanup fault erased invalidation or authorized descendants: %s", blocked.Document)
	}
	doc := parentCheckpoint(t, blocked.Document)
	if doc["product"] != nil || doc["notification"] != nil {
		t.Fatalf("invalidation retained current product or notice: %s", blocked.Document)
	}
}

func TestWorkflowRunnerCannotClaimStoppedMember(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	g.tick(t)
	p := g.launch(t, "a")
	_, err := g.store.RequestStop(g.ctx, ports.StopRequest{TaskID: p.Task.ID, ExpectedRun: &p.RunID, RequireExpectedRun: true})
	must(t, err)
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
		t.Fatal("stopped member reached worker")
		return ports.WorkerResult{}, nil
	})
	requireCode(t, g.executor.Execute(g.ctx, p), ports.ErrStopped)
	run, err := g.store.Run(g.ctx, p.RunID)
	must(t, err)
	if !run.Stop || run.State != ports.RunLaunching {
		t.Fatalf("rejected runner altered fenced launch: %+v", run)
	}
}
