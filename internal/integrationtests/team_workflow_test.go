package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

// teamExecutor is a deterministic node fixture. The real engine still owns
// the launch, dependency manifests, product export and manual acceptance.
type teamExecutor struct {
	ports.ChildBackend
	launches map[string]int
	runs     map[ports.TaskID]ports.RunID
	unknown  string
}

func (b *teamExecutor) LaunchChild(_ context.Context, e ports.ChildExecution, _ ports.RunKind) (ports.RunID, error) {
	b.launches[e.Child.Task.ChildName]++
	digest := contract.SHA256([]byte(fmt.Sprintf("%s/%d", e.Child.Task.ID, e.Child.Generation)))
	run := ports.RunID("run-" + digest[:32])
	b.runs[e.Child.Task.ID] = run
	return run, nil
}
func (b *teamExecutor) QueryChild(_ context.Context, e ports.ChildExecution) (out ports.ChildReport, err error) {
	id := b.runs[e.Child.Task.ID]
	if id == "" {
		out.State = "absent"
		return out, nil
	}
	now := time.Unix(100, 0)
	binding := ports.RunBinding{Task: e.Child.Task, RunID: id, Attempt: 1, Owner: "fixture"}
	if e.Child.Task.ChildName == b.unknown {
		return ports.ChildReport{State: "unknown", Run: &ports.RunRecord{State: ports.RunSettled, Binding: binding, FinishedAt: &now}}, nil
	}
	var docs []ports.JSONDocument
	for _, in := range e.Inputs {
		doc, err := task.InputRecordDocument(in)
		if err != nil {
			return out, err
		}
		docs = append(docs, doc)
	}
	input, err := task.FreezeInputDocuments(e.Child.Task.ID, docs, nil)
	if err != nil {
		return out, err
	}
	a := teamArtifact(e, id)
	out.State = "verified"
	out.Run = &ports.RunRecord{Binding: binding, State: ports.RunSettled, FinishedAt: &now}
	out.Product = &ports.Product{ID: a.ProductID, Run: binding, Base: e.Frozen.Base, Tree: &a.Tree, InputRevision: &input.Revision, InputSHA256: &input.Digest}
	return out, nil
}
func teamArtifact(e ports.ChildExecution, id ports.RunID) ports.DependencyProduct {
	digest := contract.SHA256([]byte(id))
	tree := ports.GitOID(strings.Repeat("a", 40))
	if e.Manifest.InputTree != nil {
		tree = *e.Manifest.InputTree
	}
	return ports.DependencyProduct{ChildName: e.Child.Task.ChildName, TaskID: e.Child.Task.ID, RunID: id, Generation: e.Child.Generation,
		ProductID: ports.ProductID("product-" + digest), Commit: ports.GitOID(digest[:40]), Tree: tree}
}
func (b *teamExecutor) ExportChild(_ context.Context, e ports.ChildExecution) (ports.DependencyProduct, error) {
	return teamArtifact(e, b.runs[e.Child.Task.ID]), nil
}
func (*teamExecutor) SyncChildInputs(context.Context, ports.ChildExecution) error { return nil }
func (*teamExecutor) StopChild(context.Context, ports.ChildExecution) error       { return nil }

func teamChild(t *testing.T, p ports.ParentSnapshot, name string) ports.ChildSnapshot {
	t.Helper()
	if name == parent.Final {
		return p.Final
	}
	for _, c := range p.Children {
		if c.Task.ChildName == name {
			return c
		}
	}
	t.Fatalf("missing child %s", name)
	return ports.ChildSnapshot{}
}

func TestTeamWorkflowRepairRebuildsOnlyAffectedProducts(t *testing.T) {
	f := newLocal(t)
	codec, raw := configureAdmission(t, f)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	parents, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, parents.Close()) })
	trust := host.LocalTrust{Rows: f.store, Parents: parents, Repos: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
	f.app.Authorization, f.gw.Backend.Authorizer = trust, trust
	node := &teamExecutor{launches: map[string]int{}, runs: map[ports.TaskID]ports.RunID{}}
	engine := &parent.Engine{Authority: parents, LocalLeases: parents, Backend: node, Integration: fixtureIntegration{integrate: func(_ context.Context, e ports.ChildExecution) (ports.IntegrationManifest, error) {
		doc := decode[record.Object](t, e.Manifest.Document)
		must(t, doc.Set("base_commit", e.Frozen.Base))
		must(t, doc.Set("input_tree", strings.Repeat("b", 40)))
		encoded, err := contract.Encode(doc)
		if err != nil {
			return ports.IntegrationManifest{}, err
		}
		return parent.ReadManifest(encoded)
	}}}
	f.app.Parent = &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: parents, Auth: trust}, Engine: engine}
	spec := decode[map[string]json.RawMessage](t, raw)
	delete(spec, "worktree")
	delete(spec, "reviewer")
	worker := json.RawMessage(`{"objective":"migrate interface","scope":"fixture","authorization":"fixture only","acceptance":[{"id":"proof","kind":"manual","description":"Review the exact produced version"}]}`)
	spec["worker_contract"] = worker
	spec["max_parallel"] = json.RawMessage("3")
	spec["children"], err = json.Marshal([]any{
		map[string]any{"child_key": "upstream", "depends_on": []string{}, "worker_contract": worker},
		map[string]any{"child_key": "consumer", "depends_on": []string{"upstream"}, "worker_contract": worker},
		map[string]any{"child_key": "independent", "depends_on": []string{}, "worker_contract": worker},
	})
	must(t, err)
	must(t, sqlite.MigrateProjects(f.ctx, f.path, "team-fixture"))
	store, err := sqlite.OpenProjects(f.ctx, f.path, "team-fixture", false)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	native := application.NativeProjectTasks{Authorizer: trust, Backend: f.app, Reload: host.ReloadProjectCaller(f.cfg)}
	lost := false
	repairAuthority := func(ctx context.Context, c ports.Caller, key ports.RequestKey, req ports.GraphRepair, apply bool) (ports.GraphReceipt, error) {
		receipt, err := engine.GraphRepairLocal(ctx, c, key, req, apply)
		if apply && err == nil && !lost {
			lost = true
			return ports.GraphReceipt{}, context.DeadlineExceeded
		}
		return receipt, err
	}
	app := &application.Projects{Repository: store, Tasks: native, TeamTasks: application.NativeTeamTasks{NativeProjectTasks: native, Parents: parents, Queries: f.queries, Repair: repairAuthority}}
	f.gw.Backend.Projects = app
	id := application.ProjectIdentityAdmin{Repository: store}
	must(t, id.PutPrincipal(f.ctx, ports.ProjectPrincipal{ID: "fixture", Kind: ports.HumanPrincipal, Active: true}))
	h := f.handler()
	rest := func(method, path, key string, body any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(body)
		must(t, err)
		r := replyFrom(t, h, request(f.ctx, method, path, string(raw), key))
		requireReply(t, r, "")
		return r.Data
	}
	w := decode[ports.Workspace](t, rest("POST", "/api/v1/workspaces", "team-workspace", map[string]any{"name": "Fixture"}))
	p := decode[ports.Project](t, rest("POST", "/api/v1/workspaces/"+string(w.ID)+"/projects", "team-project", map[string]any{"name": "Interface", "repositories": []string{"demo"}}))
	base := "/api/v1/projects/" + string(p.ID)
	i := decode[ports.Issue](t, rest("POST", base+"/issues", "issue", map[string]any{"title": "Migrate interface", "objective": "Update consumer"}))
	issuePath := "/api/v1/issues/" + string(i.ID)
	save := func(kind string, body any) {
		rest("POST", base+"/team/"+kind, "write-"+kind, map[string]any{"name": "development", "expected_revision": 0, "body": body})
	}
	save("squad", ports.SquadConfig{Leader: "fixture", Members: []ports.PrincipalID{"fixture"}})
	save("workflow", ports.TeamTemplate{Squad: ports.TeamRef{Name: "development", Revision: 1}, Stages: []ports.TeamStage{
		{Stage: ports.IssueDevelop, Assignee: "fixture", Gate: ports.GateVerified, Member: "upstream"},
		{Stage: ports.IssueReview, Assignee: "fixture", Gate: ports.GatePassed, ReturnTo: ports.IssueDevelop},
		{Stage: ports.IssueArchived, Gate: ports.GateHandoff},
	}})
	act := func(action, key string, body map[string]any) ports.IssueWorkflow {
		current := decode[ports.Issue](t, rest("GET", issuePath, "", nil))
		body["action"], body["expected_revision"] = action, current.Revision
		return decode[ports.IssueWorkflow](t, rest("POST", issuePath+"/workflow", key, body))
	}
	act("adopt", "adopt", map[string]any{"template": ports.TeamRef{Name: "development", Revision: 1}})
	queued := decode[ports.DispatchReceipt](t, rest("POST", issuePath+"/dispatches", "dispatch", map[string]any{
		"expected_revision": 2, "repo": "demo", "spec": spec, "purpose": "DAG delivery",
	}))
	receipt, err := app.DispatchProjectIntent(f.ctx, queued.ID)
	must(t, err)
	if receipt.State != ports.DispatchAccepted {
		t.Fatalf("native submission failed: %+v", receipt)
	}
	root := receipt.Root
	snapshot := func() ports.ParentSnapshot { p, err := parents.Parent(f.ctx, root); must(t, err); return p }
	accept := func(c ports.ChildSnapshot) error {
		return engine.ControlLocal(f.ctx, root, parent.Control{Kind: ports.CommandAccept, Actor: "fixture", Note: []byte("Examined this product"),
			Fence: ports.ParentFence{ChildName: c.Task.ChildName}, Acceptance: &ports.AcceptanceBinding{ProductID: c.Artifact.ProductID, RunID: c.Artifact.RunID, Generation: c.Generation, InputSHA256: c.Manifest.Digest}})
	}
	ticks := 0
	tick := func() {
		t.Helper()
		ticks++
		if err := engine.TickLocal(f.ctx, root); err != nil {
			t.Fatalf("tick %d: %v, state %s", ticks, err, snapshot().Document)
		}
	}
	// Observe the development product before manual acceptance.
	tick()
	node.unknown = "upstream"
	tick()
	if p := snapshot(); p.Status != "reconciling" || record.Get[ports.ErrorCode](decode[record.Object](t, p.Document), "reason") != ports.ErrExecutionUnknown ||
		teamChild(t, p, "upstream").State != "unknown" || node.launches["upstream"] != 1 || node.launches["consumer"] != 0 {
		t.Fatalf("uncertain execution must reconcile before dispatching its consumer: %s", p.Document)
	}
	node.unknown = ""
	tick()
	old := teamChild(t, snapshot(), "upstream")
	target := ports.TeamTaskTarget{TaskID: root, ChildTaskID: &old.Task.ID}
	if old.State != "awaiting_acceptance" || old.Artifact == nil {
		t.Fatalf("expected reviewable product: %+v", old)
	}
	act("advance", "review", map[string]any{"reason": "Ready for technical review", "target": target, "product_id": old.Artifact.ProductID})
	must(t, accept(old))
	independent := teamChild(t, snapshot(), "independent")
	must(t, accept(independent))
	tick()
	tick()
	consumer := teamChild(t, snapshot(), "consumer")
	must(t, accept(consumer))
	tick()
	tick()
	prev := snapshot()
	if prev.Final.State != "awaiting_acceptance" {
		t.Fatalf("expected pending final decision: %+v", prev.Final)
	}
	must(t, accept(prev.Final))
	// Before completion settles, return a bound product from review.
	facts := decode[ports.TeamTaskFacts](t, rest("POST", issuePath+"/workflow/evidence", "", map[string]any{"target": target}))
	repair := ports.GraphRepair{Target: target, Expected: facts.GraphRevision, Epoch: facts.Epoch, Generation: facts.Generation, Run: facts.Run, Product: facts.Product, Criterion: "proof", RepairChild: "repair-interface"}
	proposal := act("propose_repair", "propose", map[string]any{"reason": "Cover missing compatibility case", "repair": repair})
	if proposal.Repair == nil || !slices.Equal(proposal.Repair.Preview.Invalidated, []string{"upstream", "consumer", parent.Final}) ||
		len(proposal.Repair.Preview.Retained) != 1 || proposal.Repair.Preview.Retained[0].Task != independent.Task.ID {
		t.Fatalf("wrong proposal impact: %+v", proposal.Repair)
	}
	current := decode[ports.Issue](t, rest("GET", issuePath, "", nil))
	approval := map[string]any{"action": "apply_repair", "expected_revision": current.Revision, "reason": "Authorize the repair plan"}
	rawApproval, err := json.Marshal(approval)
	must(t, err)
	lostReply := replyFrom(t, h, request(f.ctx, "POST", issuePath+"/workflow", string(rawApproval), "apply"))
	if lostReply.OK || len(snapshot().Graph) != 1 {
		t.Fatalf("fixture lost the successful native write: %+v", lostReply)
	}
	pending := decode[ports.IssueWorkflow](t, rest("GET", issuePath+"/workflow", "", nil))
	if pending.Repair.ApplyKey != "apply" || pending.Repair.Receipt != nil || pending.Stage != ports.IssueReview {
		t.Fatalf("torn approval lost its durable intent: %+v", pending)
	}
	applied := decode[ports.IssueWorkflow](t, rest("POST", issuePath+"/workflow", "apply", approval))
	replay := decode[ports.IssueWorkflow](t, rest("POST", issuePath+"/workflow", "apply", approval))
	if applied.Stage != ports.IssueDevelop || applied.Repair.Receipt == nil || replay.Repair.Receipt.Revision != 1 || replay.Repair.Receipt.Digest != applied.Repair.Receipt.Digest {
		t.Fatalf("repair must return to development with a replayable graph receipt: %+v %+v", applied, replay)
	}
	after := snapshot()
	changed := teamChild(t, after, "upstream")
	retained := teamChild(t, after, "independent")
	if after.Definition.Digest != prev.Definition.Digest || len(after.Graph) != 1 || len(after.Children) != 4 ||
		changed.Task.ID != old.Task.ID || changed.Generation != old.Generation+1 || changed.Artifact != nil || changed.Approval != nil ||
		retained.Generation != independent.Generation || retained.Artifact.ProductID != independent.Artifact.ProductID || retained.Approval == nil ||
		after.Final.Approval != nil || after.Final.Artifact != nil {
		t.Fatalf("revision replaced contract, discarded history, or kept stale product: %+v", after.Graph)
	}
	repairTask, err := parents.ResolveMember(f.ctx, *applied.Repair.Receipt.RepairTask)
	must(t, err)
	if repairTask == nil || repairTask.ParentID == nil || *repairTask.ParentID != root {
		t.Fatal("repair node did not acquire a normal task identity")
	}
	history := record.Get[[]record.Object](decode[record.Object](t, changed.Document), "history")
	if len(history) != 1 || record.Get[record.Object](history[0], "acceptance") == nil {
		t.Fatal("old decision missing from historical generation")
	}
	// A restarted engine loads the overlay and requires the new repair product.
	reopened, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })
	engine.Authority, engine.LocalLeases = reopened, reopened
	tick()
	tick()
	fix := teamChild(t, snapshot(), "repair-interface")
	if fix.State != "awaiting_acceptance" || node.launches["upstream"] != 1 {
		t.Fatalf("affected child ran before repair approval: %+v", fix)
	}
	must(t, accept(fix))
	tick()
	tick()
	fresh := teamChild(t, snapshot(), "upstream")
	if fresh.State != "awaiting_acceptance" || fresh.Approval != nil || fresh.Artifact.ProductID == old.Artifact.ProductID {
		t.Fatal("old approval covered new product")
	}
	requireCode(t, accept(old), ports.ErrProductChanged)
	oldBinding := task.MemberAcceptance(old)
	oldOccurrence := task.MemberDecision(old.Task.ID, *oldBinding)
	replayBody, err := json.Marshal(map[string]any{
		"child_task_id": old.Task.ID, "occurrence_id": oldOccurrence.ID, "evidence": "Examined this product",
	})
	must(t, err)
	replayed := replyFrom(t, h, request(f.ctx, "POST", taskPath(root)+"/accept", string(replayBody), "replay-old-occurrence"))
	decision := decisionFromMutation(t, replayed)
	if decision.Occurrence.ID != oldOccurrence.ID || decision.Actor != "fixture" {
		t.Fatalf("historical decision was not replayed: %+v", decision)
	}
	if current := teamChild(t, snapshot(), "upstream"); current.State != "awaiting_acceptance" || current.Approval != nil {
		t.Fatalf("replaying historical acceptance affected the new generation: %+v", current)
	}
	must(t, accept(fresh))
	tick()
	tick()
	must(t, accept(teamChild(t, snapshot(), "consumer")))
	tick()
	tick()
	must(t, accept(snapshot().Final))
	tick()
	if snapshot().Status != "completed" || node.launches["independent"] != 1 || node.launches["consumer"] != 2 || node.launches[parent.Final] != 2 {
		t.Fatalf("unexpected execution after repair: %+v", node.launches)
	}
	latest := decode[ports.Issue](t, rest("GET", issuePath, "", nil))
	stale, err := json.Marshal(map[string]any{"action": "advance", "expected_revision": latest.Revision, "reason": "Old review record", "target": target, "product_id": old.Artifact.ProductID})
	must(t, err)
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", issuePath+"/workflow", string(stale), "old-product")), ports.ErrChecksRequired)
	act("advance", "review-new", map[string]any{"reason": "Fresh development product", "target": target, "product_id": fresh.Artifact.ProductID})
	finished := act("advance", "close-new", map[string]any{"reason": "Accepted rebuilt graph", "target": ports.TeamTaskTarget{TaskID: root}, "product_id": snapshot().Final.Artifact.ProductID})
	if finished.Stage != ports.IssueArchived {
		t.Fatalf("issue failed to complete after repair: %+v", finished)
	}
	c := auth.NetworkCaller(f.cfg.Principals["fixture"], ports.OriginREST, ports.LocalAuthority)
	repair.Reason = "Try a competing old plan"
	_, err = engine.GraphRepairLocal(f.ctx, c, "old-graph", repair, true)
	requireCode(t, err, ports.ErrStaleRequest)
}

func TestTeamWorkflowGraphCASAndStop(t *testing.T) {
	f := newLocal(t)
	p, initial := seedParentGraph(t, f, []string{"up", "down"}, json.RawMessage(`[
  {"id":"up","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
  {"id":"down","depends_on":["up"],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
 ]`))
	actor := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: initial.Task.Owner}
	e := parent.Engine{Authority: p, LocalLeases: p}
	state := decode[record.Object](t, initial.Document)
	nodes := record.Get[map[string]record.Object](state, "nodes")
	must(t, nodes["up"].Set("state", "blocked"))
	must(t, nodes["down"].Set("state", "unknown"))
	write := func(before ports.ParentSnapshot) {
		t.Helper()
		must(t, state.Set("nodes", nodes))
		after := before
		after.Document = mustEncodeTeamState(t, state)
		must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
	}
	write(initial)
	child := teamChild(t, initial, "up")
	req := ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: initial.Task.ID, ChildTaskID: &child.Task.ID}, Reason: "Restore the original contract", RepairChild: "fix", Epoch: initial.Epoch}
	_, err := e.GraphRepairLocal(f.ctx, actor, "unknown-dependent", req, true)
	requireCode(t, err, ports.ErrBusy)
	before, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	if len(before.Graph) != 0 || teamChild(t, before, "down").State != "unknown" {
		t.Fatal("a graph proposal bypassed unknown execution")
	}
	must(t, nodes["down"].Set("state", "pending"))
	write(before)
	started := make(chan struct{})
	errs := make(chan error, 2)
	for _, key := range []ports.RequestKey{"competing-one", "competing-two"} {
		go func() { <-started; _, err := e.GraphRepairLocal(f.ctx, actor, key, req, true); errs <- err }()
	}
	close(started)
	one, two := <-errs, <-errs
	if one != nil {
		one, two = two, one
	}
	must(t, one)
	requireCode(t, two, ports.ErrStaleRequest)
	current, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	if len(current.Graph) != 1 || len(current.Children) != 3 {
		t.Fatal("stale version inserted a second repair")
	}
	must(t, e.RequestStop(f.ctx, initial.Task.ID))
	stopped, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	req.Expected, req.Epoch, req.Generation = 1, stopped.Epoch, teamChild(t, stopped, "up").Generation
	req.RepairChild = "must-not-start"
	_, err = e.GraphRepairLocal(f.ctx, actor, "after-stop", req, true)
	requireCode(t, err, ports.ErrStopped)
	after, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	if !after.Stop || len(after.Graph) != 1 || len(after.Children) != 3 {
		t.Fatal("STOP was bypassed by a graph revision")
	}
}

func mustEncodeTeamState(t *testing.T, o record.Object) ports.JSONDocument {
	t.Helper()
	doc, err := contract.Encode(o)
	must(t, err)
	return doc
}
