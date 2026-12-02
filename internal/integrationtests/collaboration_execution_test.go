package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

func TestMaterialAmendmentsAcrossCLIAndREST(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.seed(t, taskTwo, "", f.repo)
	const origin = "https://fixture.invalid"
	f.cfg.AllowedOrigins = map[string]bool{origin: true}
	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	f.cfg.Principals["fixture"] = operator
	h := f.handler()
	path := "/api/v1/tasks/" + string(taskOne)
	appendInput := func(key, body string) envelope.Result {
		t.Helper()
		return replyFrom(t, h, request(f.ctx, "POST", path+"/inputs", body, key))
	}
	first := appendInput("first", `{"text":"before delivery"}`)
	requireReply(t, first, "")
	input := decode[ports.InputRecord](t, first.Data)
	run := f.claim(t, taskOne, runOne)
	frozen, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)

	// A snapshot remains historical even if withdrawal wins the race against
	// offering the prepared prompt. Only one of the two effects can succeed.
	offer := make(chan error, 1)
	go func() {
		_, err := f.store.OfferInputs(f.ctx, run, frozen, ports.ProcessWorker, nil, contract.SHA256([]byte("fixture prompt")))
		offer <- err
	}()
	withdraw := fmt.Sprintf(`{"withdraw_input_id":%q}`, input.ID)
	out := appendInput("withdraw-before-offer", withdraw)
	if err := <-offer; err == nil {
		requireReply(t, out, ports.ErrInputRebuildRequired)
	} else {
		requireCode(t, err, ports.ErrStaleRequest)
		requireReply(t, out, "")
	}
	again, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	if !reflect.DeepEqual(frozen, again) {
		t.Fatalf("amendment changed a frozen snapshot: before=%+v after=%+v", frozen, again)
	}

	late := appendInput("late", `{"text":"queued while running"}`)
	requireReply(t, late, "")
	lateID := decode[ports.InputRecord](t, late.Data).ID
	var stdout, stderr bytes.Buffer
	code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &stdout, Err: &stderr},
		[]string{"input-add", string(taskOne), "--request-id", "cli-withdraw", "--withdraw-input-id", lateID})
	if code != 0 {
		t.Fatalf("CLI withdrawal: %s %s", stdout.String(), stderr.String())
	}
	receipt := decode[ports.InputRecord](t, decode[envelope.Result](t, stdout.Bytes()).Data)
	if receipt.Withdraws != lateID {
		t.Fatalf("missing withdrawal target: %+v", receipt)
	}
	mcpTarget := appendInput("mcp-target", `{"text":"withdraw through MCP"}`)
	requireReply(t, mcpTarget, "")
	mcpID := decode[ports.InputRecord](t, mcpTarget.Data).ID
	mcp := workflowMCP(t, f, h, "ato_input_add", map[string]any{
		"task_id": taskOne, "request_id": "mcp-withdraw", "withdraw_input_id": mcpID,
	})
	requireReply(t, mcp, "")
	mcpReplay := appendInput("mcp-withdraw", fmt.Sprintf(`{"withdraw_input_id":%q}`, mcpID))
	requireReply(t, mcpReplay, "")
	if decode[ports.InputRecord](t, mcpReplay.Data).ID != decode[ports.InputRecord](t, mcp.Data).ID {
		t.Fatalf("REST did not replay the MCP amendment: %s / %s", mcpReplay.Data, mcp.Data)
	}
	requireReply(t, appendInput("withdraw-again", fmt.Sprintf(`{"withdraw_input_id":%q}`, lateID)), ports.ErrStaleRequest)
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks/"+string(taskTwo)+"/inputs",
		fmt.Sprintf(`{"text":"wrong task","supersedes_input_id":%q}`, lateID), "other")), ports.ErrStaleRequest)

	target := input.ID
	if out.OK {
		standalone := appendInput("new-target", `{"text":"replacement target"}`)
		requireReply(t, standalone, "")
		target = decode[ports.InputRecord](t, standalone.Data).ID
	}
	change := fmt.Sprintf(`{"text":"updated reference","supersedes_input_id":%q}`, target)
	replacement := appendInput("replace", change)
	requireReply(t, replacement, "")
	if replay := appendInput("replace", change); string(replay.Data) != string(replacement.Data) {
		t.Fatalf("idempotent replay changed: %s / %s", replay.Data, replacement.Data)
	}
	view := replyFrom(t, h, request(f.ctx, "GET", path+"/surface?details=true", "", ""))
	requireReply(t, view, "")
	surface := decode[presentation.TaskSurface](t, view.Data)
	active, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	active = ports.ActiveInputs(active)
	if len(active) != 1 || active[0].Supersedes != target || active[0].Text != "updated reference" ||
		!slices.ContainsFunc(surface.Details.Inputs, func(row presentation.StoredInput) bool { return row.Withdraws == lateID }) ||
		!slices.ContainsFunc(surface.Details.Inputs, func(row presentation.StoredInput) bool { return row.Supersedes == target }) ||
		surface.Task.Inputs.Covered != nil || surface.Task.Inputs.Acknowledged != nil {
		t.Fatalf("material audit or active view mismatch: %+v, %s", active, view.Data)
	}

	var session *http.Cookie
	form := func(values url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, origin+presentation.TaskWebPath(taskTwo), strings.NewReader(values.Encode())).WithContext(f.ctx)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if session != nil {
			r.AddCookie(session)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	login := form(url.Values{"action": {"login"}, "credential": {operator.Token}})
	if cookies := login.Result().Cookies(); login.Code == http.StatusSeeOther && len(cookies) == 1 {
		session = cookies[0]
	} else {
		t.Fatalf("browser sign-in failed: %d %s", login.Code, login.Body)
	}
	first = replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks/"+string(taskTwo)+"/inputs", `{"text":"browser fixture"}`, "browser-target"))
	requireReply(t, first, "")
	id := decode[ports.InputRecord](t, first.Data).ID
	w := form(url.Values{"action": {"input_add"}, "request_id": {"browser-withdraw"}, "withdraw_input_id": {id}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "材料已存储，修订 2") {
		t.Fatalf("browser withdrawal failed: %d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest(http.MethodGet, origin+presentation.TaskWebPath(taskTwo), nil).WithContext(f.ctx)
	r.AddCookie(session)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "撤回 <code>"+id+"</code>") {
		t.Fatalf("browser did not retain the amendment: %d %s", w.Code, w.Body)
	}
}

func TestRegisteredCheckSharedWaitAndRecovery(t *testing.T) {
	f := newLocal(t)
	task := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	doc := json.RawMessage(`{"worker_contract":{"acceptance":[{"id":"fixture","kind":"command","checks":[["/bin/sh","-c","test -f input.txt"]]}]}}`)
	base := ports.GitOID(strings.Repeat("1", 40))
	spec := ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: base}
	wt := ports.Worktree{Task: task, Path: filepath.Join(f.root, string(taskOne)), Ref: "ato/" + string(taskOne), Base: base}
	must(t, os.Mkdir(wt.Path, 0700))
	must(t, os.WriteFile(filepath.Join(wt.Path, "input.txt"), []byte("initial"), 0600))
	_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: task}, Spec: spec, Worktree: &wt,
		Origin: ports.SubmissionOrigin{Kind: "api"}},
		Run: &ports.RunPreparation{Task: task, RunID: runOne, Kind: ports.RunInitial, Frozen: spec}})
	must(t, err)
	f.seed(t, taskTwo, "", f.repo)
	run := f.claim(t, taskOne, runOne)
	run.Attempt = 1
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	input, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	req := ports.CheckRequest{Binding: run, Worktree: wt, Snapshot: &product, Inputs: input, Criteria: row.Spec.Contract.Acceptance}

	var calls atomic.Int32
	started, finish := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	observed := make(chan struct{}, 3)
	type waitObservation struct{}
	f.process.onInspect = func(ctx context.Context) {
		if first, ok := ctx.Value(waitObservation{}).(*sync.Once); ok {
			first.Do(func() { observed <- struct{}{} })
		}
	}
	probe := &changingProduct{id: product}
	runner := verification.Checks{Tx: f.store, Tasks: f.store, Products: probe, Env: []string{"PATH=/usr/bin:/bin"},
		Exec: fixtureExec(func(ctx context.Context, r ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-finish:
			case <-ctx.Done():
				return ports.ProcessResult{}, ctx.Err()
			}
			return (platform.Executor{}).Run(ctx, r, hooks)
		})}
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	go func() {
		_, err := runner.RunChecks(ctx, req)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("check failed before launch: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	reader := f.cfg.Principals["fixture"]
	reader.Name, reader.Token, reader.Scopes = "reader", "reader-token", map[ports.Scope]bool{ports.ScopeRead: true}
	f.cfg.Principals[reader.Name] = reader
	h := f.handler()
	path := "/api/v1/tasks/" + string(taskOne) + "/evidence?section=checks"
	initial := replyFrom(t, h, request(ctx, "GET", path, "", ""))
	requireReply(t, initial, "")
	check := decode[ports.CheckExecution](t, initial.Data)
	if check.ID == "" || check.State != "running" || check.Run != runOne || check.Result != nil {
		t.Fatalf("bad registered check: %s", initial.Data)
	}

	// A second launch request goes through the normal verifier and hits the
	// dispatch fence even when the first caller is still running.
	_, err = runner.RunChecks(ctx, req)
	requireCode(t, err, ports.ErrExecutionUnknown)
	for _, change := range []func(*ports.CheckRequest){
		func(r *ports.CheckRequest) { r.Worktree.Path = filepath.Join(f.root, "another-worktree") },
		func(r *ports.CheckRequest) { r.Binding.OwnerEpoch = pointer(ports.Epoch(2)) },
		func(r *ports.CheckRequest) { r.Binding.Task.Generation = pointer(ports.Generation(2)) },
		func(r *ports.CheckRequest) {
			r.Snapshot = pointer(ports.ProductID("product-" + strings.Repeat("b", 64)))
		},
	} {
		changed := req
		changed.Dispatch = &ports.EventRef{ID: check.Dispatch, TaskID: taskOne, RunID: pointer(runOne), SourceInstance: check.Source}
		change(&changed)
		_, err := runner.RunChecks(ctx, changed)
		requireCode(t, err, ports.ErrBindingChanged)
	}
	other := "/api/v1/tasks/" + string(taskTwo) + "/evidence?section=checks&check_id=" + check.ID
	requireReply(t, replyFrom(t, h, request(ctx, "GET", other, "", "")), ports.ErrNotFound)
	waitPath := path + "&check_id=" + check.ID + "&wait_seconds=5"
	results := make(chan envelope.Result, 2)
	wait := func(waitCtx context.Context, token string, ch chan<- envelope.Result) {
		waitCtx = context.WithValue(waitCtx, waitObservation{}, &sync.Once{})
		r := request(waitCtx, "GET", waitPath, "", "")
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var result envelope.Result
		_ = json.Unmarshal(w.Body.Bytes(), &result)
		ch <- result
	}
	abandon, abandonWait := context.WithCancel(ctx)
	canceled := make(chan envelope.Result, 1)
	go wait(abandon, reader.Token, canceled)
	go wait(ctx, reader.Token, results)
	go wait(ctx, "fixture-token", results)
	for range 3 {
		select {
		case <-observed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	abandonWait()
	select {
	case result := <-canceled:
		if result.OK {
			t.Fatalf("canceled reader received a result before checks settled: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if calls.Load() != 1 {
		t.Fatalf("launch count before settlement = %d", calls.Load())
	}
	close(finish)
	must(t, <-done)
	left, right := <-results, <-results
	requireReply(t, left, "")
	requireReply(t, right, "")
	receipt := decode[ports.CheckExecution](t, left.Data)
	if !bytes.Equal(left.Data, right.Data) || receipt.ID != check.ID || receipt.Result == nil ||
		!receipt.Result.Passed || len(receipt.Result.ReceiptIDs) != 1 || calls.Load() != 1 {
		t.Fatalf("waiters received differing execution results: %s / %s, calls=%d", left.Data, right.Data, calls.Load())
	}
	var stdout, stderr bytes.Buffer
	if cli.Run(ctx, cli.Options{Gateway: f.gw, Out: &stdout, Err: &stderr},
		[]string{"project", "evidence", string(taskOne), "--section", "checks", "--check-id", check.ID, "--wait-seconds", "1"}) != 0 {
		t.Fatalf("CLI wait failed: %s %s", stdout.String(), stderr.String())
	}
	cliResult := decode[envelope.Result](t, stdout.Bytes())
	if !reflect.DeepEqual(decode[ports.CheckExecution](t, cliResult.Data), receipt) {
		t.Fatalf("CLI did not receive the same check receipt: %s", cliResult.Data)
	}
	node := ports.NodeBinding{Cluster: "synthetic-cluster", Node: "edge", Instance: "node-incarnation"}
	logical := task
	logical.ID, logical.Node = taskTwo, &node
	clusterSpec := row.Spec
	clusterSpec.Repo = f.repo
	authority := &environmentAuthority{row: ports.ClusterTask{Task: logical, Spec: clusterSpec, Status: "running",
		Placement: ports.Placement{Node: node, Repo: f.repo.Alias, LocalTaskID: taskOne}}}
	remote := &cluster.Node{Binding: node, Authority: authority, Repositories: map[ports.RepoAlias]ports.Repository{f.repo.Alias: f.repo},
		Runtime: cluster.LocalNodeRuntime{Store: f.store, Git: &gitops.Repository{WorktreesDir: f.root}, Host: &host.RuntimeHost{Queries: f.queries}}}
	service := cluster.Service{Authority: authority, Auth: authority, NodesRPC: &environmentNode{Node: remote}, RPCTimeout: 3 * time.Second}
	section := ports.EvidenceChecks
	clusterReceipt, err := service.Evidence(ctx, ports.Caller{Authority: ports.ClusterAuthority, Principal: "fixture"},
		ports.EvidenceRequest{Target: ports.TaskTarget{TaskID: taskTwo}, Section: &section, CheckID: check.ID})
	must(t, err)
	want := receipt
	want.Task = taskTwo
	if clusterReceipt.Target.ID != taskTwo || !reflect.DeepEqual(decode[ports.CheckExecution](t, clusterReceipt.Document), want) {
		t.Fatalf("cluster receipt was not bound to its public task: %s", clusterReceipt.Document)
	}

	reopened, err := sqlite.OpenLocal(ctx, f.path, contract.Codec{}, "synthetic", false, &fakeProcess{disposition: ports.ProcessAbsent})
	must(t, err)
	defer reopened.Close()
	retained, err := reopened.ReadCheckExecution(ctx, taskOne, nil, check.ID)
	must(t, err)
	if !reflect.DeepEqual(retained, receipt) {
		t.Fatalf("reopen lost result: %+v / %+v", retained, receipt)
	}

	// A settled earlier attempt cannot hide changes in the next run. Prepare
	// another run with a different product and execute the same frozen argv.
	fixtureSQL(t, f, "UPDATE runs SET phase='settled',outcome='blocked' WHERE id=?", runOne)
	fixtureSQL(t, f, "UPDATE tasks SET status='blocked' WHERE id=?", taskOne)
	row, err = f.store.Task(ctx, taskOne)
	must(t, err)
	_, err = f.store.PrepareRun(ctx, ports.RunPreparation{Task: task, RunID: runTwo, Kind: ports.RunRecheck,
		Frozen: row.Spec, Worktree: row.Worktree, ExpectedRowRevision: row.Revision, ChecksOnly: true})
	must(t, err)
	req.Binding = f.claim(t, taskOne, runTwo)
	req.Binding.Attempt = 1
	req.Inputs, err = f.store.FreezeInputs(ctx, req.Binding)
	must(t, err)
	newProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	must(t, os.WriteFile(filepath.Join(wt.Path, "input.txt"), []byte("changed"), 0600))
	probe.id, req.Snapshot = newProduct, &newProduct
	runner.Exec = fixtureExec(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
		calls.Add(1)
		return ports.ProcessResult{Cleanup: ports.ProcessUnknown}, nil
	})
	_, err = runner.RunChecks(ctx, req)
	requireCode(t, err, ports.ErrCleanupBlocked)
	unknown, err := reopened.ReadCheckExecution(ctx, taskOne, pointer(runTwo), "")
	must(t, err)
	if unknown.ID == "" || unknown.ID == check.ID || unknown.State != "unknown" || unknown.Result != nil ||
		unknown.Product == nil || *unknown.Product != newProduct || unknown.Class != "recheck_host_checks" {
		t.Fatalf("unknown replay or bad binding after reopen: %+v", unknown)
	}
	_, err = runner.RunChecks(ctx, req)
	requireCode(t, err, ports.ErrExecutionUnknown)
	if calls.Load() != 2 {
		t.Fatalf("unknown execution was restarted: calls=%d", calls.Load())
	}
	fixtureSQL(t, f, "UPDATE runs SET phase='settled',outcome='blocked' WHERE id=?", runTwo)
	fixtureSQL(t, f, "UPDATE tasks SET status='blocked' WHERE id=?", taskOne)
	recovery, err := f.store.RecoveryEvidence(ctx, taskOne, runTwo)
	must(t, err)
	token := decode[struct {
		Token ports.SHA256 `json:"recovery_token"`
	}](t, recovery).Token
	body := fmt.Sprintf(`{"run_id":%q,"recovery_token":%q,"evidence_sha256":%q}`,
		runTwo, token, contract.SHA256([]byte("fixture reconciliation")))
	rec := replyFrom(t, h, request(ctx, "POST", "/api/v1/tasks/"+string(taskOne)+"/recover", body, "recover-check"))
	requireReply(t, rec, "")
	prior, err := reopened.ReadCheckExecution(ctx, taskOne, nil, unknown.ID)
	must(t, err)
	if prior.State != "operator_reconciled" || prior.Result != nil {
		t.Fatalf("reconciliation became a check outcome: %+v", prior)
	}
}

func (f *localFixture) nativeTurnEvent(t *testing.T, run ports.RunBinding, turn ports.NativeTurn, kind string) {
	t.Helper()
	hooks := provider.JournalHooks(f.ctx, &provider.ChildOwnership{Run: run, Runtime: f.store}, ports.ExecHooks{}, f.store)
	detail, err := contract.Encode(map[string]string{"thread_id": turn.ThreadID, "turn_id": turn.TurnID})
	must(t, err)
	must(t, hooks.Event(f.ctx, ports.ProviderEvent{Kind: kind, Run: run, Native: &turn, Detail: detail}))
}

func TestMaterialNativeReceiptDoesNotCoverLateInput(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	run := f.claim(t, taskOne, runOne)
	run.Attempt = 1
	snapshot, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	path := "/api/v1/tasks/" + string(taskOne)
	h := f.handler()
	add := func(key, body string) ports.InputRecord {
		t.Helper()
		result := replyFrom(t, h, request(f.ctx, "POST", path+"/inputs", body, key))
		requireReply(t, result, "")
		return decode[ports.InputRecord](t, result.Data)
	}
	status := func() *presentation.TaskInputSummary {
		t.Helper()
		result := replyFrom(t, h, request(f.ctx, "GET", path+"/surface?details=true", "", ""))
		requireReply(t, result, "")
		return decode[presentation.TaskSurface](t, result.Data).Task.Inputs
	}
	begin := func(native ports.NativeTurn) (*ports.LiveInputOffer, ports.LiveInputReceipt, error) {
		t.Helper()
		rows, err := f.store.StoredInputs(f.ctx, taskOne)
		must(t, err)
		must(t, f.store.GrantLiveInput(f.ctx, ports.LiveInputGrant{Run: run, Records: rows}))
		delivery := provider.NativeDelivery{Run: run, Selected: snapshot, Tx: f.store, Tasks: f.store, Materials: f.store}
		offer, err := delivery.Offer(f.ctx, run, native)
		must(t, err)
		if offer == nil {
			t.Fatal("expected pending native material")
		}
		receipt, err := delivery.BeginDelivery(f.ctx, *offer)
		return offer, receipt, err
	}
	native := ports.NativeTurn{ThreadID: "fixture-thread", TurnID: "fixture-turn"}
	first := add("native-first", `{"text":"updated fixture requirement"}`)
	if got := status(); got == nil || got.DeliveryMode != "native" || got.Stored != first.Revision || got.Acknowledged != nil ||
		got.Offered != nil || got.Covered != nil {
		t.Fatalf("storage implied native delivery: %+v", got)
	}
	_, _, err = begin(native)
	requireCode(t, err, ports.ErrBindingChanged)
	f.nativeTurnEvent(t, run, native, "native_turn_started")
	_, _, err = begin(ports.NativeTurn{ThreadID: native.ThreadID, TurnID: "stale-turn"})
	requireCode(t, err, ports.ErrBindingChanged)
	_, receipt, err := begin(native)
	must(t, err)
	delivery := provider.NativeDelivery{Run: run, Selected: snapshot, Tx: f.store, Tasks: f.store, Materials: f.store}
	receipt.State = ports.EffectUnknown
	must(t, delivery.SettleDelivery(f.ctx, receipt))
	if _, err = delivery.Offer(f.ctx, run, native); err == nil {
		t.Fatal("unknown delivery allowed another offer")
	}
	if got := status(); got == nil || got.NativeDelivery != "delivery_unknown" || got.Offered == nil ||
		*got.Offered != first.Revision || got.Acknowledged != nil || got.Covered != nil {
		t.Fatalf("ambiguous delivery implied acknowledgment: %+v", got)
	}
	denied := replyFrom(t, h, request(f.ctx, "POST", path+"/inputs",
		fmt.Sprintf(`{"withdraw_input_id":%q}`, first.ID), "after-offer"))
	requireReply(t, denied, ports.ErrInputRebuildRequired)
	stale := receipt
	stale.State, stale.Offer.Native.TurnID = ports.EffectApplied, "stale-turn"
	requireCode(t, delivery.SettleDelivery(f.ctx, stale), ports.ErrBindingChanged)
	receipt.State = ports.EffectApplied
	must(t, delivery.SettleDelivery(f.ctx, receipt))
	if got := status(); got == nil || got.NativeDelivery != "runtime_acknowledged" || got.Acknowledged == nil ||
		*got.Acknowledged != first.Revision || got.Covered != nil || !got.Pending {
		t.Fatalf("runtime acknowledgment became product coverage: %+v", got)
	}
	replace := add("replacement", fmt.Sprintf(`{"text":"revised fixture requirement","supersedes_input_id":%q}`, first.ID))
	offer, reject, err := begin(native)
	must(t, err)
	if len(offer.Records) != 1 || offer.Records[0].ID != replace.ID || offer.Records[0].Supersedes != first.ID {
		t.Fatalf("unexpected replacement offer: %+v", offer)
	}
	reject.State, reject.Rejection = ports.EffectRejected, "live_unsupported"
	must(t, delivery.SettleDelivery(f.ctx, reject))
	if got := status(); got == nil || got.NativeDelivery != "live_unsupported" || got.Acknowledged == nil ||
		*got.Acknowledged != first.Revision || got.Covered != nil {
		t.Fatalf("rejected runtime delivery advanced acknowledgment: %+v", got)
	}
	add("withdraw-rejected", fmt.Sprintf(`{"withdraw_input_id":%q}`, replace.ID))
	add("native-after-terminal", `{"text":"fixture for the next turn"}`)
	f.nativeTurnEvent(t, run, native, "native_turn_terminal")
	_, _, err = begin(native)
	requireCode(t, err, ports.ErrBindingChanged)
	result := replyFrom(t, h, request(f.ctx, "GET", path+"/surface?details=true", "", ""))
	requireReply(t, result, "")
	history := decode[presentation.TaskSurface](t, result.Data).Details.Receipts
	if !slices.ContainsFunc(history, func(r presentation.TaskInputReceipt) bool {
		return r.Stage == "native_rejected" && r.Rejection == "live_unsupported" && r.Input == replace.ID
	}) {
		t.Fatalf("native rejection history was lost: %+v", history)
	}
}
