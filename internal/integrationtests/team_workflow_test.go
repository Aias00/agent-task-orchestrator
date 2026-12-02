package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/projectenv"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	atohttp "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

// teamExecutor is a deterministic node fixture. The real engine still owns
// the launch, dependency manifests, product export and manual acceptance.
type teamExecutor struct {
	ports.ChildBackend
	launches     map[string]int
	runs         map[ports.TaskID]ports.RunID
	unknown      string
	firstProduct ports.GitOID
	onLaunch     func(ports.ChildExecution, ports.RunID)
	blocked      func(ports.ChildExecution) bool
	questionOpen bool
	offline      bool
}

func (b *teamExecutor) LaunchChild(_ context.Context, e ports.ChildExecution, _ ports.RunKind) (ports.RunID, error) {
	if b.offline {
		return "", contract.Error(ports.ErrNodeUnavailable, &e.Child.Task.ID)
	}
	b.launches[e.Child.Task.ChildName]++
	digest := contract.SHA256([]byte(fmt.Sprintf("%s/%d/%d", e.Child.Task.ID, e.Child.Generation, b.launches[e.Child.Task.ChildName])))
	run := ports.RunID("run-" + digest[:32])
	b.runs[e.Child.Task.ID] = run
	if b.onLaunch != nil {
		b.onLaunch(e, run)
	}
	return run, nil
}
func (b *teamExecutor) QueryChild(_ context.Context, e ports.ChildExecution) (out ports.ChildReport, err error) {
	if b.offline {
		return out, contract.Error(ports.ErrNodeUnavailable, &e.Child.Task.ID)
	}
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
	if b.blocked != nil && b.blocked(e) {
		document, err := contract.Encode(map[string]bool{"open_questions": b.questionOpen})
		return ports.ChildReport{State: "waiting_input", Run: &ports.RunRecord{Binding: binding, State: ports.RunSettled}, Document: document}, err
	}
	a := b.artifact(e, id)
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
	return b.artifact(e, b.runs[e.Child.Task.ID]), nil
}
func (b *teamExecutor) artifact(e ports.ChildExecution, id ports.RunID) ports.DependencyProduct {
	product := teamArtifact(e, id)
	if b.firstProduct != "" && e.Child.Task.ChildName == "upstream" && e.Child.Generation == 0 {
		product.Commit = b.firstProduct
	}
	return product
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
	app := &application.Projects{LegacyBusiness: true, Repository: store, Tasks: native, TeamTasks: application.NativeTeamTasks{NativeProjectTasks: native, Parents: parents, Queries: f.queries, Repair: repairAuthority}}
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
	acceptance := map[string]any{"operation": "accept", "child_task_id": old.Task.ID, "arguments": map[string]any{
		"product_id": old.Artifact.ProductID, "run_id": old.Artifact.RunID, "generation": old.Generation,
		"input_sha256": old.Manifest.Digest, "evidence": "Examined this product",
	}}
	acceptancePath := issuePath + "/tasks/" + string(root) + "/actions"
	f.app.Journal = &lostNativeDecisionReceipt{RequestJournal: f.journal}
	acceptBody, err := json.Marshal(acceptance)
	must(t, err)
	acceptCall := func() envelope.Result {
		return replyFrom(t, h, request(f.ctx, "POST", acceptancePath, string(acceptBody), "parent-native-acceptance"))
	}
	requireReply(t, acceptCall(), ports.ErrRequestUnresolved)
	f.app.Journal = f.journal
	requireReply(t, acceptCall(), "")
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

func deliveryRepository(t *testing.T, f *localFixture) (contract.Codec, ports.JSONDocument, ports.GitOID, ports.GitOID) {
	t.Helper()
	must(t, os.Mkdir(f.repo.Root, 0700))
	gitPath, err := exec.LookPath("git")
	must(t, err)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, gitPath, append([]string{"-C", f.repo.Root,
			"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("git %v: %v: %s", args, err, exit.Stderr)
		}
		must(t, err)
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	must(t, os.WriteFile(filepath.Join(f.repo.Root, "interface.txt"), []byte("initial interface"), 0600))
	git("add", "interface.txt")
	git("commit", "-qm", "initial interface")
	base := ports.GitOID(git("rev-parse", "HEAD"))
	tree := git("rev-parse", "HEAD^{tree}")
	firstProduct := ports.GitOID(git("commit-tree", tree, "-p", string(base), "-m", "accepted interface"))
	git("update-ref", "refs/heads/accepted-interface", string(firstProduct))
	codec := contract.Codec{GitPath: gitPath, ATOHome: os.Getenv("ATO_HOME"), Exec: fixtureExec(func(ctx context.Context, request ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		cmd := exec.CommandContext(ctx, request.Argv[0], request.Argv[1:]...)
		cmd.Dir = request.Directory
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); ok {
			return ports.ProcessResult{ExitCode: pointer(exit.ExitCode()), Stdout: out, Stderr: exit.Stderr}, nil
		}
		return ports.ProcessResult{ExitCode: pointer(0), Stdout: out}, err
	})}
	f.app.ResolveRepository, f.app.Codec, f.gw.Backend.Codec = codec.ResolveRepository, codec, codec
	spec, err := contract.Encode(map[string]any{"schema_version": 1, "repo": "demo", "base_ref": base,
		"worker_contract": map[string]any{"objective": "Write a compatibility note", "scope": "fixture only", "authorization": "no external services",
			"acceptance": []map[string]any{{"id": "proof", "kind": "manual", "description": "Read the report"}}}})
	must(t, err)
	return codec, spec, base, firstProduct
}

func TestCollaborationDeliveryWorkbench(t *testing.T) {
	f := newLocal(t)
	codec, raw, baseCommit, firstProduct := deliveryRepository(t, f)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	parents, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, parents.Close()) })
	trust := host.LocalTrust{Rows: f.store, Parents: parents, Repos: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
	f.app.Authorization, f.gw.Backend.Authorizer, f.queries.Auth = trust, trust, trust
	node := &teamExecutor{launches: map[string]int{}, runs: map[ports.TaskID]ports.RunID{}, firstProduct: firstProduct, questionOpen: true}
	var question ports.Question
	questionPending := true
	node.onLaunch = func(ex ports.ChildExecution, run ports.RunID) {
		if ex.Child.Task.ChildName != "upstream" || question.ID != "" {
			return
		}
		_, err := f.store.CreateChildTask(f.ctx, ports.TaskRecord{
			Summary: ports.TaskSummary{Task: ex.Child.Task}, Origin: ports.SubmissionOrigin{Kind: "child_task"}, Spec: ex.Frozen,
			Worktree: &ports.Worktree{Task: ex.Child.Task, Path: filepath.Join(f.root, string(ex.Child.Task.ID)),
				Ref: "ato/" + string(ex.Child.Task.ID), Base: ex.Frozen.Base},
		}, ex.Manifest)
		must(t, err)
		fixtureSQL(t, f, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','settled',1)", run, ex.Child.Task.ID)
		fixtureSQL(t, f, "UPDATE tasks SET active_run_id=? WHERE id=?", run, ex.Child.Task.ID)
		question, err = f.store.OpenQuestion(f.ctx, ports.Question{TaskID: ex.Child.Task.ID, Kind: "question", Text: "Preserve the legacy field?", Reason: "compatibility"}, nil)
		must(t, err)
	}
	node.blocked = func(ex ports.ChildExecution) bool { return questionPending && ex.Child.Task.ChildName == "upstream" }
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
	f.queries.Parent = f.app.Parent.(*application.ParentCommands)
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
	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	f.cfg.Principals["fixture"] = operator
	bot := auth.Principal{Name: "delivery-bot", Token: "synthetic-delivery-token", Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"demo": true}}
	f.cfg.Principals[bot.Name] = bot
	f.cfg.AllowedOrigins = map[string]bool{"https://fixture.invalid": true}
	native := application.NativeProjectTasks{Authorizer: trust, Backend: f.app, Reload: host.ReloadProjectCaller(f.cfg), Queries: f.queries, Commands: f.app}
	lost := false
	repairAuthority := func(ctx context.Context, c ports.Caller, key ports.RequestKey, req ports.GraphRepair, apply bool) (ports.GraphReceipt, error) {
		receipt, err := engine.GraphRepairLocal(ctx, c, key, req, apply)
		if apply && err == nil && !lost {
			lost = true
			return ports.GraphReceipt{}, context.DeadlineExceeded
		}
		return receipt, err
	}
	app := &application.Projects{LegacyBusiness: true, Repository: store, Tasks: native, TeamTasks: application.NativeTeamTasks{NativeProjectTasks: native, Parents: parents, Queries: f.queries, Repair: repairAuthority}}
	f.gw.Backend.Projects, f.gw.Backend.Resources = app, app
	f.gw.Backend.Automation = true
	f.gw.Backend.Projects.LegacyBusiness = true
	app.ResourceAuth, app.TeamAuthorization = trust, trust
	available := true
	app.TeamNodes = func(context.Context, ports.Caller) ([]ports.NodeObservation, error) {
		return []ports.NodeObservation{{Ready: available, Current: available, Repositories: []ports.RepoAlias{"demo"},
			Capabilities: ports.DoctorReport{Diagnostics: []ports.CapabilityDiagnostic{{Installed: pointer(true),
				Declaration: ports.CapabilityDeclaration{Name: "worker", Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "batch", Supported: true}}}}}}, nil
	}
	previewDone := make(chan error, 1)
	preview := projectenv.Node{ID: "local", Root: filepath.Join(f.root, "environments"),
		Declarations: []projectenv.Declaration{{Name: "interface", Repository: "demo", Output: "site", TTLSeconds: 30,
			Argv: []string{"/bin/sh", "-c", `/bin/cat interface.txt > "$ATO_PREVIEW_OUTPUT/index.html"; while :; do /bin/sleep 1; done`}}}}
	app.ResourceNode = preview.WithPreviewSandbox(deliveryPreviewSandbox{}, func(err error) { previewDone <- err })
	must(t, host.EnrollProjects(f.ctx, store, f.cfg))
	must(t, (application.ProjectIdentityAdmin{Repository: store}).PutPrincipal(f.ctx, ports.ProjectPrincipal{ID: "@local", Kind: ports.HumanPrincipal, Active: true}))
	h := (&atohttp.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.Operations(true), MCPPath: "/mcp"}).NewHandler()
	const origin = "https://fixture.invalid"
	var cookie *http.Cookie
	browser := func(method, path string, values url.Values) *httptest.ResponseRecorder {
		t.Helper()
		path, _, _ = strings.Cut(path, "#")
		req := httptest.NewRequest(method, origin+path, strings.NewReader(values.Encode())).WithContext(f.ctx)
		if method == "POST" {
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	call := func(method, path, key string, body any, asBrowser bool) envelope.Result {
		t.Helper()
		var buf string
		if body != nil {
			raw, err := json.Marshal(body)
			must(t, err)
			buf = string(raw)
		}
		r := request(f.ctx, method, path, buf, key)
		if asBrowser {
			r.URL.Path = "/workbench" + r.URL.Path
			r.Header.Del("Authorization")
			r.Header.Set("Origin", origin)
			r.AddCookie(cookie)
		}
		return replyFrom(t, h, r)
	}
	rest := func(method, path, key string, body any) json.RawMessage {
		t.Helper()
		r := call(method, path, key, body, cookie != nil)
		requireReply(t, r, "")
		return r.Data
	}
	w := decode[ports.Workspace](t, rest("POST", "/api/v1/workspaces", "team-workspace", map[string]any{"name": "Fixture"}))
	p := decode[ports.Project](t, rest("POST", "/api/v1/workspaces/"+string(w.ID)+"/projects", "team-project", map[string]any{"name": "Interface", "repositories": []string{"demo"}}))
	base := "/api/v1/projects/" + string(p.ID)
	rest("POST", base+"/members", "local-collaborator", map[string]any{"principal": "@local", "role": "admin", "active": true})
	i := decode[ports.Issue](t, rest("POST", base+"/issues", "issue", map[string]any{"title": "Migrate interface", "objective": "Update consumer"}))
	issuePath := "/api/v1/issues/" + string(i.ID)
	save := func(kind string, body any) {
		rest("POST", base+"/team/"+kind, "write-"+kind, map[string]any{"name": "development", "expected_revision": 0, "body": body})
	}
	save("agent", ports.TeamAgentConfig{Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "batch",
		Repositories: []ports.RepoAlias{"demo"}, Model: "fixture-model"})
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
	// Feishu reads the bot-scoped task surface and targets the real open child question.
	tick()
	tick()
	botRequest := request(f.ctx, "GET", "/api/v1/tasks/"+string(root)+"/surface", "", "")
	botRequest.Header.Set("Authorization", "Bearer "+bot.Token)
	surface := decode[presentation.TaskSurface](t, replyFrom(t, h, botRequest).Data)
	text := webhook.FormatTaskStatus(surface, origin)
	deepLink := presentation.TaskQuestionWebPath(question.TaskID, question.ID)
	if !strings.Contains(text, origin+deepLink) || strings.Contains(text, question.Text) {
		t.Fatalf("wrong Feishu question link: %s", text)
	}
	if w := browser("GET", deepLink, nil); w.Code != 401 {
		t.Fatalf("anonymous question returned %d", w.Code)
	}
	wLogin := browser("POST", presentation.TaskWebPath(question.TaskID), url.Values{
		"action": {"login"}, "credential": {operator.Token}, "question_id": {string(question.ID)},
	})
	if wLogin.Code != 303 || wLogin.Header().Get("Location") != deepLink || len(wLogin.Result().Cookies()) != 1 {
		t.Fatalf("could not sign in through Feishu link: %d %s", wLogin.Code, wLogin.Body)
	}
	cookie = wLogin.Result().Cookies()[0]
	if w := browser("GET", "/workbench?issue="+string(i.ID), nil); w.Code != 200 ||
		!strings.Contains(w.Body.String(), "/workbench/delivery.js") || !strings.Contains(w.Body.String(), "/workbench/team.js") {
		t.Fatalf("workbench page did not load collaboration panels: %d %s", w.Code, w.Body)
	}
	if w := browser("GET", "/workbench/team.js", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "ato-issue-workflow") {
		t.Fatalf("team workflow component not served: %d", w.Code)
	}
	if w := browser("GET", deepLink, nil); w.Code != 200 || !strings.Contains(w.Body.String(), question.Text) {
		t.Fatalf("question page: %d %s", w.Code, w.Body)
	}
	if w := browser("POST", presentation.TaskWebPath(question.TaskID), url.Values{
		"action": {"answer"}, "request_id": {"answer-workbench"}, "question_id": {string(question.ID)}, "answer": {"Yes, preserve it."},
	}); w.Code != 200 {
		t.Fatalf("answer: %d %s", w.Code, w.Body)
	}
	node.questionOpen = false
	childActions := issuePath + "/tasks/" + string(root) + "/actions"
	rest("POST", childActions, "new-material", map[string]any{
		"operation": "input_add", "child_task_id": question.TaskID, "arguments": map[string]any{"text": "Maintain v1 field for another release."},
	})
	current := snapshot()
	qChild := teamChild(t, current, "upstream")
	rest("POST", childActions, "resume-workbench", map[string]any{
		"operation": "resume", "child_task_id": question.TaskID,
		"arguments": map[string]any{"expected_binding": ports.ResumeBinding{Run: qChild.RunID, Generation: &qChild.Generation, Epoch: &current.Epoch}},
	})
	questionPending = false
	tick()
	tick()
	old := teamChild(t, snapshot(), "upstream")
	target := ports.TeamTaskTarget{TaskID: root, ChildTaskID: &old.Task.ID}
	if old.State != "awaiting_acceptance" || old.Artifact == nil || old.Input.Covered == nil || *old.Input.Covered != 1 {
		t.Fatalf("expected reviewable product: %+v", old)
	}
	act("advance", "review", map[string]any{"reason": "Ready for technical review", "target": target, "product_id": old.Artifact.ProductID})
	acceptance := map[string]any{"operation": "accept", "child_task_id": old.Task.ID, "arguments": map[string]any{
		"product_id": old.Artifact.ProductID, "run_id": old.Artifact.RunID, "generation": old.Generation,
		"input_sha256": old.Manifest.Digest, "evidence": "Examined this product",
	}}
	acceptancePath := issuePath + "/tasks/" + string(root) + "/actions"
	f.app.Journal = &lostNativeDecisionReceipt{RequestJournal: f.journal}
	requireReply(t, call("POST", acceptancePath, "parent-native-acceptance", acceptance, true), ports.ErrRequestUnresolved)
	f.app.Journal = f.journal
	requireReply(t, call("POST", acceptancePath, "parent-native-acceptance", acceptance, true), "")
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
	issueCurrent := decode[ports.Issue](t, rest("GET", issuePath, "", nil))
	approval := map[string]any{"action": "apply_repair", "expected_revision": issueCurrent.Revision, "reason": "Authorize the repair plan"}
	lostReply := call("POST", issuePath+"/workflow", "apply", approval, true)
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
	upstreamLaunches := node.launches["upstream"]
	tick()
	tick()
	fix := teamChild(t, snapshot(), "repair-interface")
	if fix.State != "awaiting_acceptance" || node.launches["upstream"] != upstreamLaunches {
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
	// The old executor is unavailable. Historical evidence and continuation
	// still use the accepted product retained by the controller.
	node.offline = true
	historical := rest("GET", issuePath+"/tasks/"+string(root)+"?operation=evidence&section=history&child_task_id="+string(old.Task.ID), "", nil)
	if !strings.Contains(string(historical), string(old.Artifact.ProductID)) || strings.Contains(string(historical), "parent_spec_sha256") {
		t.Fatalf("historical acceptance not available as public evidence: %s", historical)
	}
	storeAgain, err := sqlite.OpenProjects(f.ctx, f.path, "team-fixture", false)
	must(t, err)
	t.Cleanup(func() { must(t, storeAgain.Close()) })
	app.Repository = storeAgain
	if got := decode[ports.Issue](t, rest("GET", issuePath, "", nil)); got.Objective != i.Objective || got.Stage != ports.IssueArchived {
		t.Fatalf("restarted ledger lost the original issue: %+v", got)
	}
	other := decode[ports.Issue](t, rest("POST", base+"/issues", "other-issue",
		map[string]any{"title": "Release notes", "objective": "Prepare customer release notes"}))
	if other.ID == i.ID || other.Objective == i.Objective {
		t.Fatal("distinct work was collapsed")
	}
	wt := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = wt
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	rest("POST", base+"/team/agent", "alternate-agent", map[string]any{"name": "release", "expected_revision": 0,
		"body": ports.TeamAgentConfig{Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "batch",
			Repositories: []ports.RepoAlias{"demo"}, Model: "fixture-model"}})
	otherDispatch := decode[ports.DispatchReceipt](t, deliveryCLI(t, f, "issue-dispatch", map[string]any{
		"issue_id": other.ID, "expected_revision": other.Revision, "repo": "demo", "spec": json.RawMessage(raw),
		"purpose": "Release notes", "request_id": "second-issue-dispatch",
		"agents": []ports.TeamPlacement{{Agent: ports.TeamRef{Name: "release", Revision: 1}, Role: ports.ProcessWorker}},
	}).Data)
	otherRun, err := app.DispatchProjectIntent(f.ctx, otherDispatch.ID)
	must(t, err)
	if otherRun.State != ports.DispatchAccepted || otherRun.Root == root || wt.creates != 1 {
		t.Fatalf("second issue did not acquire its own task: %+v", otherRun)
	}
	source := ports.Continuation{Target: target, Run: old.Artifact.RunID, Product: old.Artifact.ProductID, Generation: old.Generation, Material: "Write the compatibility note from the originally approved API."}
	latest = decode[ports.Issue](t, rest("GET", issuePath, "", nil))
	plan := ports.DispatchPlan{Objective: "Prepare release notes from frozen delivery", Inputs: []string{"original interface product"},
		Outputs: []string{"compatibility note"}, Acceptance: []string{"reference the preserved field"}}
	nextSpec := decode[map[string]json.RawMessage](t, raw)
	nextSpec["base_ref"] = json.RawMessage(`"HEAD"`)
	body := map[string]any{"expected_revision": latest.Revision, "repo": "demo", "spec": nextSpec,
		"purpose": "continue accepted deliverable", "continuation": source, "plan": plan,
		"agents": []ports.TeamPlacement{{Agent: ports.TeamRef{Name: "development", Revision: 1}, Role: ports.ProcessWorker,
			Deliverable: "compatibility note", Required: []ports.CapabilityName{"resume"}}}}
	wrongVersion := source
	wrongVersion.Generation = fresh.Generation
	body["continuation"] = wrongVersion
	requireReply(t, call("POST", issuePath+"/dispatches", "mismatched-continuation", body, true), ports.ErrStaleRequest)
	body["continuation"] = source
	available = false
	denied := decode[ports.DispatchReceipt](t, rest("POST", issuePath+"/dispatches", "no-node", body))
	if denied.State != ports.DispatchDenied || denied.Failure != ports.ErrNodeUnavailable || denied.Root != "" {
		t.Fatalf("missing compatible placement was not recorded: %+v", denied)
	}
	replayedDenial := decode[ports.DispatchReceipt](t, rest("GET", issuePath+"/dispatches/"+string(denied.ID), "", nil))
	if replayedDenial.Failure != denied.Failure {
		t.Fatalf("placement denial did not survive receipt lookup: %+v", replayedDenial)
	}
	available = true
	if replay := decode[ports.DispatchReceipt](t, rest("POST", issuePath+"/dispatches", "no-node", body)); replay != denied {
		t.Fatalf("node recovery changed the original denial receipt: %+v", replay)
	}
	body["expected_revision"] = decode[ports.Issue](t, rest("GET", issuePath, "", nil)).Revision
	pendingNext := decode[ports.DispatchReceipt](t, rest("POST", issuePath+"/dispatches", "continue", body))
	if again := decode[ports.DispatchReceipt](t, rest("POST", issuePath+"/dispatches", "continue", body)); again.ID != pendingNext.ID {
		t.Fatal("replayed continuation produced a different intent")
	}
	continued, err := app.DispatchProjectIntent(f.ctx, pendingNext.ID)
	must(t, err)
	if continued.State != ports.DispatchAccepted || continued.Root == root || continued.Root == otherRun.Root || wt.creates != 2 {
		t.Fatalf("continuation did not admit exactly one new root: %+v", continued)
	}
	stored := decode[struct {
		Plan         ports.DispatchPlan         `json:"plan"`
		Agents       []ports.BoundTeamAgent     `json:"agents"`
		Continuation ports.ContinuationEvidence `json:"continuation"`
	}](t, rest("GET", issuePath+"/dispatches/"+string(continued.ID), "", nil))
	if stored.Continuation.Commit != firstProduct || stored.Continuation.Product != old.Artifact.ProductID ||
		stored.Continuation.InputRevision == nil || *stored.Continuation.InputRevision != 1 || stored.Plan.Objective != plan.Objective ||
		len(stored.Agents) != 1 || stored.Agents[0].Agent.Revision != 1 || stored.Agents[0].Model != "fixture-model" {
		t.Fatalf("lost frozen continuation provenance: %+v", stored)
	}
	row, err := f.store.Task(f.ctx, continued.Root)
	must(t, err)
	if row.Spec.Base != firstProduct || !strings.Contains(string(row.Spec.Document), source.Material) {
		t.Fatal("continuation did not use the approved commit and new material")
	}
	body["expected_revision"] = decode[ports.Issue](t, rest("GET", issuePath, "", nil)).Revision
	pendingRevoked := decode[ports.DispatchReceipt](t, rest("POST", issuePath+"/dispatches", "revoked-continuation", body))
	delete(operator.Repos, "demo")
	revoked, err := app.DispatchProjectIntent(f.ctx, pendingRevoked.ID)
	must(t, err)
	operator.Repos["demo"] = true
	if revoked.State != ports.DispatchDenied || revoked.Root != "" || wt.creates != 2 {
		t.Fatalf("revoked authorization crossed native admission: %+v", revoked)
	}
	requireReply(t, call("POST", base+"/issues", "other-issue", map[string]any{"title": "Conflicting input", "objective": "Different material"}, true), ports.ErrRequestConflict)
	deliveryGitAndPreview(t, f, app, base, "/api/v1/issues/"+string(other.ID), other, raw, baseCommit, previewDone, rest, call)
	mcpReply := deliveryMCP(t, f, h, "project_resource_list", map[string]any{"project_id": p.ID})
	requireReply(t, mcpReply, "")
	if resources := decode[ports.ProjectPage[ports.ProjectResource]](t, mcpReply.Data); len(resources.Items) != 1 {
		t.Fatalf("MCP resource search did not read the same workbench snapshot: %+v", resources)
	}
	finalStore, err := sqlite.OpenProjects(f.ctx, f.path, "team-fixture", false)
	must(t, err)
	t.Cleanup(func() { must(t, finalStore.Close()) })
	app.Repository = finalStore
	for _, prior := range []ports.Issue{i, other} {
		actual := decode[ports.Issue](t, rest("GET", "/api/v1/issues/"+string(prior.ID), "", nil))
		if actual.Objective != prior.Objective {
			t.Fatalf("restart lost independent work %s: %+v", prior.ID, actual)
		}
	}
	reloaded := decode[ports.IssueDispatchDetail](t, rest("GET", issuePath+"/dispatches/"+string(continued.ID), "", nil))
	if reloaded.Root != continued.Root || reloaded.Continuation == nil || reloaded.Continuation.Product != source.Product ||
		len(reloaded.Agents) != 1 || reloaded.Agents[0].Agent.Revision != 1 {
		t.Fatalf("restart lost accepted continuation or Agent bindings: %+v", reloaded)
	}
	secondTask := deliveryMCP(t, f, h, "issue_links", map[string]any{"issue_id": other.ID})
	requireReply(t, secondTask, "")
	if links := decode[[]ports.IssueTaskLink](t, secondTask.Data); len(links) != 1 || links[0].Root != otherRun.Root {
		t.Fatalf("restart lost the second issue's task association: %+v", links)
	}

	for agent, root := range map[string]ports.TaskID{"development/1": continued.Root, "release/1": otherRun.Root} {
		report := decode[struct {
			Runs []struct {
				Agent string       `json:"agent"`
				Task  ports.TaskID `json:"task_id"`
				Model string       `json:"model"`
			} `json:"runs"`
		}](t, rest("GET", base+"/insights?agent="+url.QueryEscape(agent), "", nil))
		if len(report.Runs) != 1 || report.Runs[0].Agent != agent || report.Runs[0].Task != root ||
			report.Runs[0].Model != "fixture-model" {
			t.Fatalf("Agent filter aggregated by shared model: %s %+v", agent, report)
		}
	}

	c := auth.NetworkCaller(f.cfg.Principals["fixture"], ports.OriginREST, ports.LocalAuthority)
	repair.Reason = "Try a competing old plan"
	_, err = engine.GraphRepairLocal(f.ctx, c, "old-graph", repair, true)
	requireCode(t, err, ports.ErrStaleRequest)
}
