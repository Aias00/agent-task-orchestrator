package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"

	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"

	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestWorkflowBoundInputAcrossTransports(t *testing.T) {
	f := newLocal(t)
	before := f.seed(t, taskOne, "", f.repo)
	hidden := f.repo
	hidden.Root, hidden.Key, hidden.Alias = f.root+"/private", ports.RepoKey(f.root+"/private/.git"), "private"
	f.seed(t, taskTwo, "", hidden)
	principal := f.cfg.Principals["fixture"]
	f.app.RejectMaterial = func(value []byte) bool { return bytes.Contains(value, []byte(principal.Token)) }
	h := f.handler()
	path := "/api/v1/tasks/" + string(taskOne) + "/inputs"
	material := map[string]any{"path": "app.py", "commit": string(before.Spec.Base)}
	put := func(fields map[string]any, key string) []byte {
		t.Helper()
		raw, err := json.Marshal(fields)
		must(t, err)
		r := replyFrom(t, h, request(f.ctx, "POST", path, string(raw), key))
		if r.OK {
			return r.Data
		}
		return []byte(r.Error.Code)
	}
	const text = "Use the existing helper."
	raw := put(map[string]any{"text": text, "materials": []any{material}}, "input-1")
	record := decode[ports.InputRecord](t, raw)
	if record.Revision != 1 || record.Origin != ports.OriginREST || len(record.Materials) != 1 ||
		record.Materials[0].Path == nil || *record.Materials[0].Path != "app.py" ||
		record.Materials[0].Commit == nil || *record.Materials[0].Commit != before.Spec.Base {
		t.Fatalf("material was not retained: %s", raw)
	}
	ctx := auth.WithPrincipal(f.ctx, principal)
	caller := auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority)
	args := map[string]any{"task_id": string(taskOne), "request_id": "input-1", "text": text, "materials": []any{material}}
	replay := workflowMCP(t, f, h, "ato_input_add", args)
	requireReply(t, replay, "")
	if !bytes.Equal(replay.Data, raw) {
		t.Fatalf("replay changed receipt: %s vs %s", replay.Data, raw)
	}
	args["text"] = "changed contents"
	requireReply(t, f.gw.Call(ctx, caller, ports.OpInputAdd, args), ports.ErrRequestConflict)
	human := auth.Principal{Name: "human", Authority: ports.LocalAuthority, Repos: principal.Repos,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}}
	requireReply(t, f.gw.Call(auth.WithPrincipal(f.ctx, human), auth.NetworkCaller(human, ports.OriginMCP, ports.LocalAuthority), ports.OpInputAdd, args), ports.ErrForbidden)
	args["task_id"], args["request_id"] = string(taskTwo), "hidden"
	requireReply(t, f.gw.Call(ctx, caller, ports.OpInputAdd, args), ports.ErrNotFound)
	requireReply(t, f.gw.Call(ctx, caller, ports.OpInputList, map[string]any{"task_id": string(taskTwo)}), ports.ErrNotFound)
	for _, invalid := range []map[string]any{
		{"path": "/fixture/absolute"}, {"path": "src/../../synthetic"}, {"path": ".git/config"},
		{"path": "src/.env.local"}, {"url": "https://example.invalid/input"}, {"commit": "HEAD"},
	} {
		got := put(map[string]any{"text": text, "materials": []any{invalid}}, "bad")
		if string(got) != string(ports.ErrUsage) {
			t.Fatalf("invalid material %+v returned %s", invalid, got)
		}
	}
	if got := put(map[string]any{"text": principal.Token}, "secret"); string(got) != string(ports.ErrInvalidEvidence) {
		t.Fatalf("credential reached material admission: %s", got)
	}
	if got := put(map[string]any{"text": text, "expected_product": map[string]any{
		"product_id": "product-" + strings.Repeat("a", 64), "run_id": runOne,
	}}, "external-binding"); string(got) != string(ports.ErrUsage) {
		t.Fatalf("REST accepted an internal repair binding: %s", got)
	}
	view := replyFrom(t, h, request(f.ctx, "GET", path, "", ""))
	requireReply(t, view, "")
	inputs := decode[struct{ Inputs []ports.InputRecord }](t, view.Data).Inputs
	after, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	runs, err := f.store.Runs(f.ctx, taskOne)
	must(t, err)
	if len(inputs) != 1 || (inputs[0].ID != record.ID || inputs[0].Revision != record.Revision || inputs[0].Digest != record.Digest || !reflect.DeepEqual(inputs[0].Materials, record.Materials)) || !bytes.Equal(after.Spec.Document, before.Spec.Document) || len(runs) != 0 {
		t.Fatalf("input changed task state or history: inputs=%s, runs=%d", view.Data, len(runs))
	}
}

func TestWorkflowCompletedInputRejectionAndRESTDiscovery(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	fixtureSQL(t, f, "UPDATE tasks SET status='completed' WHERE id=?", taskOne)
	h := f.handler()
	path := "/api/v1/tasks/" + string(taskOne) + "/inputs"
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path, `{"text":"Follow-up"}`, "future")), ports.ErrInputTaskCompleted)
	inputs, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if len(inputs) != 0 {
		t.Fatalf("completed task stored an input: %+v", inputs)
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request(f.ctx, "GET", "/api/v1/openapi.json", "", ""))
	api := decode[struct {
		Paths map[string]struct {
			Post struct {
				OperationID string `json:"operationId"`
			}
		}
	}](t, decode[envelope.Result](t, response.Body.Bytes()).Data)
	for suffix, operation := range map[string]ports.Operation{"/inputs": ports.OpInputAdd, "/receipts/ack": ports.OpReceiptAck} {
		if got := api.Paths["/api/v1/tasks/{task_id}"+suffix].Post.OperationID; got != string(operation) {
			t.Fatalf("OpenAPI POST %s operationId = %q, want %q", suffix, got, operation)
		}
	}
	for path := range api.Paths {
		if strings.Contains(path, "/workflows") {
			t.Fatalf("unexpected dedicated workflow route %q", path)
		}
	}
}

func TestWorkflowReceiptConsumerAndCursorBinding(t *testing.T) {
	f := newLocal(t)
	p := workflowService(t, f)
	r := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, []byte(workflowServiceSpec)), "receipt-parent"))
	requireReply(t, r, "")
	id := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, r.Data).ID
	initial, err := p.Parent(f.ctx, id)
	must(t, err)
	child := initial.Children[0].Task.ID
	updateWorkflowFixture(t, p, initial, func(doc map[string]any) {
		node := doc["nodes"].(map[string]any)["first"].(map[string]any)
		node["state"], node["error"] = "blocked", "CHECKS_FAILED"
	})
	bot := f.cfg.Principals["fixture"]
	botCtx := auth.WithPrincipal(f.ctx, bot)
	botCaller := auth.NetworkCaller(bot, ports.OriginMCP, ports.LocalAuthority)
	type receipt struct {
		ChildID *ports.TaskID `json:"child_task_id"`
		ID      string        `json:"receipt_id"`
		Cursor  int64
	}
	read := func(id ports.TaskID, consumer string) []receipt {
		t.Helper()
		r := f.gw.Call(botCtx, botCaller, ports.OpReceipts, map[string]any{"task_id": string(id), "consumer": consumer})
		requireReply(t, r, "")
		return decode[struct{ Receipts []receipt }](t, r.Data).Receipts
	}
	rows := read(id, "controller")
	if len(rows) != 1 || rows[0].ChildID == nil || *rows[0].ChildID != child {
		t.Fatalf("unexpected child receipts: %+v", rows)
	}
	event := rows[0]
	args := map[string]any{"task_id": string(id), "consumer": "controller", "receipt_id": event.ID, "cursor": event.Cursor + 1, "request_id": "wrong-cursor"}
	requireReply(t, f.gw.Call(botCtx, botCaller, ports.OpReceipts, map[string]any{"task_id": string(child), "consumer": "controller"}), ports.ErrParentTaskControl)
	human := auth.Principal{Name: "human", Authority: ports.LocalAuthority, Repos: bot.Repos,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}}
	humanCtx := auth.WithPrincipal(f.ctx, human)
	humanCaller := auth.NetworkCaller(human, ports.OriginMCP, ports.LocalAuthority)
	visible := f.gw.Call(humanCtx, humanCaller, ports.OpReceipts, map[string]any{"task_id": string(id), "consumer": "controller"})
	requireReply(t, visible, "")
	if humanRows := decode[struct{ Receipts []receipt }](t, visible.Data).Receipts; len(humanRows) != 1 || humanRows[0].ID != event.ID {
		t.Fatalf("read-scoped human receipt projection: %s", visible.Data)
	}
	requireReply(t, f.gw.Call(humanCtx, humanCaller, ports.OpReceiptAck, args), ports.ErrForbidden)
	requireReply(t, f.gw.Call(botCtx, botCaller, ports.OpReceiptAck, args), ports.ErrStaleRequest)
	args["cursor"], args["request_id"] = event.Cursor, "correct-cursor"
	requireReply(t, f.gw.Call(botCtx, botCaller, ports.OpReceiptAck, args), "")
	if len(read(id, "controller")) != 0 {
		t.Fatal("acknowledged receipt remained in this consumer's queue")
	}
	if other := read(id, "another"); len(other) != 1 || other[0].ID != event.ID {
		t.Fatalf("other consumer lost its receipt: %+v", other)
	}
	current, err := p.Parent(f.ctx, id)
	must(t, err)
	if current.Children[0].State != "blocked" {
		t.Fatal("acknowledging a receipt changed the child state")
	}
}

func TestWorkflowLateChildInputFencesDescendants(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}, {name: "c"},
		{name: "join", deps: []string{"a", "b", "c"}}}, false)
	first := g.tick(t)
	g.finish(t, "a")
	ch := first.Children[0]
	key := ports.RequestKey("late-child")
	const material = "Use updated synthetic context."
	caller := auth.LocalCaller()
	_, err := g.authority.AppendParentInput(g.ctx, ch.Task, ports.RequestIntent{Caller: caller, Operation: ports.OpInputAdd, Key: key},
		ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: ch.Task.ID}, Key: &key}, Text: material})
	must(t, err)
	blocked := g.tick(t)
	updated := blocked.Children[0]
	reason := decode[struct{ Error ports.ErrorCode }](t, updated.Document).Error
	if updated.State != "blocked" || reason != ports.ErrInputPending || blocked.Children[2].State != "running" || blocked.Children[3].State != "pending" {
		t.Fatalf("late input crossed dependency gate: %s", blocked.Document)
	}
	readReceipts := func() []ports.ParentReceipt {
		t.Helper()
		page, err := g.authority.ReadReceipts(g.ctx, caller.Principal, ports.ReceiptsRequest{ParentID: g.parentID, Consumer: "fixture"})
		must(t, err)
		return page.Receipts
	}
	prior := ""
	for _, receipt := range readReceipts() {
		if receipt.ChildID != nil && *receipt.ChildID == ch.Task.ID && bytes.Contains(receipt.Detail, []byte(ports.ErrInputPending)) {
			prior = receipt.ID
		}
	}
	if prior == "" {
		t.Fatal("INPUT_PENDING did not create a receipt")
	}
	g.finish(t, "b")
	g.finish(t, "c")
	g.tick(t)
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}))
	original := g.executor.Workers[ports.ProviderCodex]
	sawPrompt := false
	fixtureExecutorFields(g.executor).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		sawPrompt = strings.Contains(req.Prompt, material)
		return original.RunWorker(ctx, req)
	})
	restarted := g.tick(t)
	if restarted.Children[0].RunID == nil || *restarted.Children[0].RunID == *ch.RunID {
		t.Fatalf("rebuild did not start a replacement run: %s", restarted.Document)
	}
	g.finish(t, "a")
	refreshed := g.tick(t)
	if !sawPrompt || refreshed.Children[0].Generation != 1 || refreshed.Children[3].Generation != 1 || refreshed.Final.Generation != 1 {
		t.Fatalf("input did not reach replacement generation: %s", refreshed.Document)
	}
	for _, receipt := range readReceipts() {
		if receipt.ID == prior && !receipt.CurrentGeneration {
			return
		}
	}
	t.Fatal("historical input receipt was lost or remained current")
}

func TestWorkflowFinalMaterialPreservesManualGate(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "join", deps: []string{"a"}}}, true)
	before, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	key := ports.RequestKey("final-material")
	target := before.Final.Task
	_, err = g.authority.AppendParentInput(g.ctx, target, ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpInputAdd, Key: key},
		ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: target.ID}, Key: &key}, Text: "Synthetic inspection context"})
	must(t, err)
	g.tick(t)
	g.finish(t, "a")
	g.tick(t)
	g.finish(t, "join")
	g.tick(t)
	g.finish(t, parent.Final)
	after := g.tick(t)
	if after.Status != "waiting_input" || after.Final.State != "awaiting_acceptance" || after.Final.Approval != nil {
		t.Fatalf("material bypassed final human gate: %s", after.Document)
	}
	row, err := g.store.Task(g.ctx, target.ID)
	must(t, err)
	run, err := g.store.Run(g.ctx, *after.Final.RunID)
	must(t, err)
	progress, _, err := runtime.ReadExecutionEvidence(g.ctx, g.store, g.store, row, run)
	must(t, err)
	if progress.Selected == nil || *progress.Selected != 1 || progress.Prepared != nil {
		t.Fatalf("final material selection/provider offer: %+v", progress)
	}
	for _, ch := range after.Children {
		rows, err := g.store.StoredInputs(g.ctx, ch.Task.ID)
		must(t, err)
		if len(rows) != 0 {
			t.Fatalf("final material reached child %s: %+v", ch.Task.ID, rows)
		}
	}
}

func TestWorkflowStandaloneInputDoesNotSettleUnknownOrStoppedRun(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	caller := auth.LocalCaller()
	input := func(key string) {
		t.Helper()
		k := ports.RequestKey(key)
		_, err := f.app.InputAdd(f.ctx, caller, ports.InputAddRequest{Mutation: ports.Mutation{
			Target: ports.TaskTarget{TaskID: taskOne}, Key: &k}, Text: "Synthetic material"})
		must(t, err)
	}
	input("unknown")
	run, err := f.store.Run(f.ctx, runOne)
	must(t, err)
	if run.State != ports.RunLaunching || run.Stop {
		t.Fatalf("material settled an unclaimed launch: %+v", run)
	}
	_, err = f.app.Stop(f.ctx, caller, ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}})
	must(t, err)
	stopped, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	input("after-stop")
	after, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	active, err := f.store.ActiveRunID(f.ctx, taskOne)
	must(t, err)
	inputs, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	runs, err := f.store.Runs(f.ctx, taskOne)
	must(t, err)
	if !stopped.Stop || !after.Stop || stopped.Summary.State != after.Summary.State || active == nil || *active != runOne ||
		len(inputs) != 2 || inputs[1].Revision != 2 || len(runs) != 1 {
		t.Fatalf("material changed stopped execution: %s -> %s, %v, runs=%d", stopped.Summary.State, after.Summary.State, active, len(runs))
	}
}

func TestWorkflowStandaloneRepairInputBindsCurrentProduct(t *testing.T) {
	f := newLocal(t)
	row := f.seed(t, taskOne, runOne, f.repo)
	binding := ports.AcceptanceBinding{ProductID: ports.ProductID("product-" + strings.Repeat("a", 64)), RunID: runOne}
	product, err := contract.Encode(map[string]any{"product_id": binding.ProductID, "run_id": runOne})
	must(t, err)
	fixtureSQL(t, f, "UPDATE tasks SET status='blocked',product_json=? WHERE id=?", string(product), taskOne)

	key := ports.RequestKey("fixture-repair")
	req := ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key},
		Text: "Synthetic repair input", ExpectedProduct: &binding}
	caller := auth.LocalCaller()
	invalid := binding
	invalid.Generation = 1
	malformed := req
	malformed.ExpectedProduct = &invalid
	_, err = f.app.InputAdd(f.ctx, caller, malformed)
	requireCode(t, err, ports.ErrUsage)
	_, err = f.store.AppendInput(f.ctx, row.Summary.Task, caller.Principal, caller.Origin, malformed)
	requireCode(t, err, ports.ErrUsage)
	first, err := f.app.InputAdd(f.ctx, caller, req)
	must(t, err)
	stale := binding
	stale.RunID = runTwo
	malformed.ExpectedProduct = &stale
	_, err = f.app.InputAdd(f.ctx, caller, malformed)
	requireCode(t, err, ports.ErrRequestConflict)
	staleKey := ports.RequestKey("fixture-stale-repair")
	malformed.Key = &staleKey
	_, err = f.store.AppendInput(f.ctx, row.Summary.Task, caller.Principal, caller.Origin, malformed)
	requireCode(t, err, ports.ErrProductChanged)
	fixtureSQL(t, f, "UPDATE tasks SET stop_requested=1 WHERE id=?", taskOne)
	stoppedKey := ports.RequestKey("fixture-stopped-repair")
	stopped := req
	stopped.Key = &stoppedKey
	_, err = f.store.AppendInput(f.ctx, row.Summary.Task, caller.Principal, caller.Origin, stopped)
	requireCode(t, err, ports.ErrStopped)
	replay, err := f.app.InputAdd(f.ctx, caller, req)
	must(t, err)
	rows, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if first.Revision != 1 || replay.ID != first.ID || len(rows) != 1 || rows[0].ID != first.ID {
		t.Fatalf("repair input was not stored exactly once: first=%+v replay=%+v rows=%+v", first, replay, rows)
	}
}

func TestWorkflowStandaloneResumeFreezesPendingInput(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	g.app.Codec = g.executor.Codec
	g.app.ResolveRepository = g.executor.Codec.(contract.Codec).ResolveRepository
	g.app.Worktrees = g.repository
	g.app.Executor = g.executor
	var launched []ports.RunPreparation
	g.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launched = append(launched, p)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	raw, err := contract.Encode(map[string]any{
		"schema_version": 1, "repo": g.repo.Root, "base_ref": g.admission.Definition.Spec.Base,
		"worker_contract": map[string]any{"objective": "fixture", "scope": "local worktree", "authorization": "fixture",
			"acceptance": []map[string]any{{"kind": "command", "id": "check", "description": "inspect", "checks": [][]string{{"/usr/bin/true"}}}}},
	})
	must(t, err)
	caller := auth.LocalCaller()
	submitted, err := g.app.Submit(g.ctx, caller, ports.SubmitRequest{SpecSource: ports.SpecSource{RawSpec: raw, LocalRepoPath: g.repo.Root}})
	must(t, err)
	id := submitted.Task.ID
	const material = "Use synthetic revision one."
	const replacement = "Use the amended synthetic requirement."
	var firstMaterial ports.InputRecord
	var prompts []string
	fixtureExecutorFields(g.executor).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		prompts = append(prompts, req.Prompt)
		if len(prompts) == 1 {
			key := ports.RequestKey("late")
			var err error
			firstMaterial, err = g.app.InputAdd(ctx, caller, ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: id}, Key: &key}, Text: material})
			if err != nil {
				return ports.WorkerResult{}, err
			}
		}
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, nil
	})
	if len(launched) != 1 {
		t.Fatalf("initial launches: %d", len(launched))
	}
	must(t, g.executor.Execute(g.ctx, launched[0]))
	inputState := func(p ports.RunPreparation) (ports.TaskRecord, ports.InputProgress) {
		t.Helper()
		row, err := g.store.Task(g.ctx, id)
		must(t, err)
		run, err := g.store.Run(g.ctx, p.RunID)
		must(t, err)
		progress, _, err := runtime.ReadExecutionEvidence(g.ctx, g.store, g.store, row, run)
		must(t, err)
		return row, progress
	}
	first, pending := inputState(launched[0])
	if first.Summary.Blocker == nil || *first.Summary.Blocker != ports.ErrInputPending || !pending.Pending || pending.Stored != 1 ||
		pending.NativeAck != nil || pending.DeliveryMode != "batch_next_run" || len(prompts) != 1 || strings.Contains(prompts[0], material) {
		t.Fatalf("running append changed first run: blocker=%v inputs=%+v", first.Summary.Blocker, pending)
	}
	transientKey, removeKey, reviseKey := ports.RequestKey("temporary"), ports.RequestKey("withdraw"), ports.RequestKey("replace")
	target := ports.TaskTarget{TaskID: id}
	transient, err := g.app.InputAdd(g.ctx, caller, ports.InputAddRequest{Mutation: ports.Mutation{Target: target, Key: &transientKey}, Text: "Temporary fixture detail"})
	must(t, err)
	_, err = g.app.InputAdd(g.ctx, caller, ports.InputAddRequest{Mutation: ports.Mutation{Target: target, Key: &removeKey}, Withdraws: transient.ID})
	must(t, err)
	revised, err := g.app.InputAdd(g.ctx, caller, ports.InputAddRequest{Mutation: ports.Mutation{Target: target, Key: &reviseKey},
		Text: replacement, Supersedes: firstMaterial.ID})
	must(t, err)
	_, err = g.app.Resume(g.ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: target}})
	must(t, err)
	if len(launched) != 2 {
		t.Fatalf("resume did not reserve a new run: %d", len(launched))
	}
	must(t, g.executor.Execute(g.ctx, launched[1]))
	last, progress := inputState(launched[1])
	_, history := inputState(launched[0])
	if last.Summary.State != "completed" || len(prompts) != 2 || !strings.Contains(prompts[1], replacement) ||
		strings.Contains(prompts[1], material) || strings.Contains(prompts[1], "Temporary fixture detail") ||
		progress.NativeAck != nil || progress.Prepared == nil || *progress.Prepared != revised.Revision ||
		progress.Covered == nil || *progress.Covered != revised.Revision ||
		history.Selected == nil || *history.Selected != 0 {
		t.Fatalf("resume lost input provenance: state=%s current=%+v historical=%+v", last.Summary.State, progress, history)
	}
}
