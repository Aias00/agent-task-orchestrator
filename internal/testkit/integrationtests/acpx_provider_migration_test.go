package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

const syntheticACPApprove = `{"verdict":"approve","summary":"reviewed","findings":[],"checked_items":["criterion fixture\nrule fixture behavior\noriginal verified\nvariant verified"],"residual_risks":[],"assessments":{"requirements":{"conclusion":"pass","summary":"requested change verified"},"code_quality":{"conclusion":"pass","summary":"quality checked"},"missing_evidence":[]}}`

type acpMigrationJournal struct {
	ports.ACPJournal
	beforeDispatch func(context.Context, ports.ACPDispatch) error
}

func (j acpMigrationJournal) AuthorizeACPDispatch(ctx context.Context, d ports.ACPDispatch) error {
	return j.beforeDispatch(ctx, d)
}

type acpMigrationInspector struct {
	ports.ProcessInspector
	mu     sync.Mutex
	groups map[int]ports.ProcessGroup
	exited map[int]bool
}

func (f *acpMigrationInspector) add(g ports.ProcessGroup) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groups[g.PGID] = g
}
func (f *acpMigrationInspector) retire(g ports.ProcessGroup) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exited[g.PGID] = true
}
func (f *acpMigrationInspector) Identify(ctx context.Context, pid int) (ports.ProcessIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if g, ok := f.groups[pid]; ok {
		return g.Leader, nil
	}
	return f.ProcessInspector.Identify(ctx, pid)
}
func (f *acpMigrationInspector) Inspect(ctx context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.groups[id.PID]
	if !ok {
		return f.ProcessInspector.Inspect(ctx, id)
	}
	state := ports.ProcessLive
	if f.exited[id.PID] {
		state = ports.ProcessExited
	}
	parent := id.PID - 1
	if g.Leader != id {
		state = ports.ProcessOther
	}
	return ports.ProcessObservation{Identity: id, Disposition: state, GroupID: &g.PGID, ParentPID: &parent}, nil
}
func (f *acpMigrationInspector) Members(_ context.Context, pg int) ([]ports.ProcessIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.groups[pg]
	if !ok || f.exited[pg] {
		return nil, nil
	}
	return []ports.ProcessIdentity{g.Leader}, nil
}
func (f *acpMigrationInspector) StopOwnedGroup(_ context.Context, g ports.ProcessGroup, _ time.Duration) (ports.ProcessDisposition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if known, ok := f.groups[g.PGID]; !ok || known.Leader != g.Leader {
		return ports.ProcessUnknown, contract.Error(ports.ErrCleanupBlocked, nil)
	}
	f.exited[g.PGID] = true
	return ports.ProcessExited, nil
}

type acpMigrationBridge struct {
	t                                 *testing.T
	r                                 *reviewRegression
	inspector                         *acpMigrationInspector
	group, launchGroup                ports.ProcessGroup
	sequence                          int
	mode                              string
	request, launch, turn, sessionSHA string
	frames                            chan []byte
	close                             sync.Once
	prompted                          chan<- string
	seenPrompt                        bool
}

func (b *acpMigrationBridge) Group() ports.ProcessGroup { return b.group }
func (b *acpMigrationBridge) emit(doc map[string]any) {
	row, err := json.Marshal(doc)
	must(b.t, err)
	b.frames <- append(row, '\n')
}
func (b *acpMigrationBridge) identity(kind string) map[string]any {
	return map[string]any{"type": kind, "request_id": b.request, "record_id": b.request, "launch_id": b.launch,
		"turn_id": b.turn, "session_sha256": b.sessionSHA, "rpc_id": b.sequence}
}
func (b *acpMigrationBridge) finish(delivery, transport, status string, cancel bool) {
	receipt := b.identity("receipt")
	receipt["delivery"], receipt["transport"], receipt["turn_status"] = delivery, transport, status
	receipt["cancel_requested"], receipt["cancel_written"], receipt["cancel_acknowledged"] = cancel, cancel, cancel
	if delivery == "unsent" {
		receipt["rpc_id"] = nil
	}
	b.emit(receipt)
	b.emit(map[string]any{"type": "cleanup", "launch_id": b.launch})
	code := "OK"
	if cancel {
		code = "STOPPED"
	}
	if delivery == "unsent" {
		code = "ACPX_DISPATCH_REJECTED"
	}
	b.emit(map[string]any{"type": "done", "code": code, "no_process": false, "verdict": syntheticACPApprove})
	_ = b.CloseInput()
}
func (b *acpMigrationBridge) Write(ctx context.Context, data []byte) error {
	row := decode[map[string]any](b.t, data)
	switch row["type"] {
	case "start":
		b.request = row["request_id"].(string)
		b.launch = fmt.Sprintf("10000000-0000-4000-8000-%012d", b.sequence)
		b.turn = fmt.Sprintf("20000000-0000-4000-8000-%012d", b.sequence)
		b.sessionSHA = string(contract.SHA256([]byte(fmt.Sprintf("opaque-private-session-%d", b.sequence))))
		b.emit(map[string]any{"type": "launch", "pid": b.launchGroup.Leader.PID, "group_id": b.launchGroup.PGID, "launch_id": b.launch})
	case "ack":
		if row["for"] == "launch" {
			b.emit(b.identity("dispatch"))
			return nil
		}
		if row["ok"] != true {
			b.finish("unsent", "not_dispatched", "cancelled", false)
			return nil
		}
		s, err := b.r.store.ACPReviewStatus(ctx, taskOne, &b.r.prep.RunID)
		if err != nil || s["dispatch_recorded"] != true {
			return fmt.Errorf("prompt before durable dispatch: %v %w", s, err)
		}
		if b.seenPrompt {
			return fmt.Errorf("prompt replayed for %s", b.request)
		}
		b.seenPrompt = true
		b.prompted <- b.request
		switch b.mode {
		case "drop":
			_ = b.CloseInput()
		case "hold":
		case "mutate":
			must(b.t, os.WriteFile(filepath.Join(b.r.prep.Worktree.Path, "rogue.txt"), []byte("synthetic mutation"), 0600))
			b.finish("finished", "response", "completed", false)
		default:
			b.finish("finished", "response", "completed", false)
		}
	case "stop":
		if b.seenPrompt {
			b.finish("finished", "response", "cancelled", true)
		}
	default:
		return fmt.Errorf("unexpected bridge message: %s", data)
	}
	return nil
}
func (b *acpMigrationBridge) CloseInput() error {
	b.close.Do(func() { close(b.frames) })
	return nil
}
func (b *acpMigrationBridge) ReadStdout(ctx context.Context, buf []byte) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case frame, ok := <-b.frames:
		if !ok {
			return 0, io.EOF
		}
		if len(frame) > len(buf) {
			return 0, io.ErrShortBuffer
		}
		return copy(buf, frame), nil
	}
}
func (b *acpMigrationBridge) ReadStderr(context.Context, []byte) (int, error) { return 0, io.EOF }
func (b *acpMigrationBridge) ProbeExit(ctx context.Context) (ports.ProcessDisposition, error) {
	obs, err := b.inspector.Inspect(ctx, b.group.Leader)
	return obs.Disposition, err
}
func (b *acpMigrationBridge) Reap(context.Context) (ports.ProcessResult, error) {
	b.inspector.retire(b.group)
	return ports.ProcessResult{Code: "OK", Cleanup: ports.ProcessExited}, nil
}

type acpMigrationExec struct {
	ports.Exec
	start func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error)
}

func (e acpMigrationExec) Start(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ChildProcess, error) {
	return e.start(ctx, req, hooks)
}

func TestProviderMigrationACPReview(t *testing.T) {
	for _, mode := range []string{"normal", "joint", "mutation", "drop", "reject", "revoke", "cancel", "recheck_stop"} {
		t.Run(mode, func(t *testing.T) {
			reviewer := map[string]any{"agent": map[string]any{"kind": "codex_acpx"}}
			if mode == "joint" {
				reviewer = map[string]any{"members": []map[string]any{
					{"id": "one", "agent": map[string]any{"kind": "codex_acpx"}},
					{"id": "two", "agent": map[string]any{"kind": "codex_acpx"}},
				}}
			}
			r := newReviewRegression(t, reviewer, nil)
			defer func() {
				if t.Failed() {
					row, _ := r.store.Task(r.ctx, taskOne)
					t.Logf("last task: %+v", row.Summary)
				}
			}()
			install := func(name string) string {
				p := filepath.Join(r.root, name)
				must(t, os.WriteFile(p, nil, 0700))
				return p
			}
			host := &provider.ACPXConfig{Node: install("synthetic-node"), Runtime: install("synthetic-runtime.js"), Launcher: install("synthetic launcher")}
			inspector := &acpMigrationInspector{ProcessInspector: &fakeProcess{disposition: ports.ProcessLive}, groups: map[int]ports.ProcessGroup{}, exited: map[int]bool{}}
			r.process.children = inspector
			r.engine.Inspector = inspector
			r.engine.ACP = r.store
			if mode == "reject" || mode == "revoke" {
				r.engine.ACP = acpMigrationJournal{ACPJournal: r.store, beforeDispatch: func(ctx context.Context, d ports.ACPDispatch) error {
					if mode == "reject" {
						return contract.Error(ports.ErrBindingChanged, nil)
					}
					if err := r.store.AuthorizeACPDispatch(ctx, d); err != nil {
						return err
					}
					_, err := r.store.RequestStop(ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					return err
				}}
			}
			defer closeBridgeFixture(t, inspector)
			prompts := make(chan string, 4)
			calls, checks := 0, 0
			r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
			adapter := provider.Adapter{Inspector: inspector, Config: provider.Config{ACPX: host, Env: []string{"GITHUB_TOKEN=synthetic-ambient-secret", "NODE_OPTIONS=synthetic"}}}
			adapter.Exec = acpMigrationExec{start: func(_ context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ChildProcess, error) {
				calls++
				for _, entry := range req.Env {
					if strings.HasPrefix(entry, "GITHUB_TOKEN=") || strings.HasPrefix(entry, "NODE_OPTIONS=") {
						t.Fatalf("ambient config reached bridge: %s", entry)
					}
				}
				if req.Role != ports.ProcessBridge || len(req.Argv) != 2 || req.Argv[0] != host.Node || filepath.Base(req.Directory) != "native" {
					t.Fatalf("wrong ACP bridge: %+v", req)
				}
				group := func(pid int) ports.ProcessGroup {
					return ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: pid, Birth: fmt.Sprintf("synthetic-%d", pid)}, PGID: pid}
				}
				base := 100000 + calls*2
				b := &acpMigrationBridge{t: t, r: r, inspector: inspector, group: group(base), launchGroup: group(base + 1), sequence: calls,
					mode: mode, frames: make(chan []byte, 8), prompted: prompts}
				if mode == "cancel" || mode == "recheck_stop" && calls > 1 {
					b.mode = "hold"
				}
				if mode == "mutation" {
					b.mode = "mutate"
				}
				inspector.add(b.group)
				inspector.add(b.launchGroup)
				if err := hooks.Started(b.group); err != nil {
					return nil, err
				}
				return b, nil
			}}
			r.engine.Reviewers[ports.ProviderACPX] = adapter
			r.app.Stopper = atoruntime.Stopper{Rows: r.store, Runs: r.store, ACP: r.store, Inspector: inspector}
			r.app.Worktrees = r.engine.Worktrees
			r.app.Products = r.engine.Products
			r.app.Launcher = launchFunc{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
				t.Error("unresolved review was replayed")
				return ports.LaunchReceipt{State: ports.EffectUnknown}, nil
			}}
			cancelRun := func() {
				t.Helper()
				// Entering the review runs real Git subprocesses under the race detector.
				const fixtureTimeout = 30 * time.Second
				ctx, cancel := context.WithCancel(r.ctx)
				result := make(chan error, 1)
				go func() {
					defer close(result)
					result <- r.engine.Execute(ctx, r.prep)
				}()
				defer func() {
					cancel()
					<-result
				}()
				select {
				case <-prompts:
				case err := <-result:
					t.Fatalf("review finished before cancellation injection: %v", err)
				case <-time.After(fixtureTimeout):
					t.Fatal("synthetic ACP bridge never received the prompt")
				}
				if mode == "cancel" {
					_, err := r.app.Recheck(r.ctx, auth.LocalCaller(), ports.RecheckRequest{TaskID: taskOne})
					requireCode(t, err, ports.ErrBusy)
				}
				_, err := r.app.Stop(r.ctx, auth.LocalCaller(), ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}})
				must(t, err)
				select {
				case err := <-result:
					must(t, err)
				case <-time.After(fixtureTimeout):
					t.Fatal("STOP did not settle the ACP run")
				}
				run, err := r.store.Run(r.ctx, r.prep.RunID)
				must(t, err)
				if run.Outcome == nil || *run.Outcome != "stopped" || run.Child != nil {
					t.Fatalf("run not settled after cancellation: %+v", run)
				}
			}
			switch mode {
			case "normal":
				r.run(t, "completed", "")
				r.prep.VerificationOnly = true
				r.prepareRecheck(t)
				r.run(t, "completed", "")
			case "joint":
				r.run(t, "completed", "")
				panel, err := r.store.ReadReviewGroup(r.ctx, taskOne, nil)
				must(t, err)
				if panel == nil || panel.Verdict == nil || panel.Verdict.Verdict != "approve" {
					t.Fatalf("ACP panel: %+v", panel)
				}
			case "mutation":
				r.run(t, "blocked", "MUTATION_VIOLATION")
				reviews, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
				must(t, err)
				if len(reviews.Items) != 0 {
					t.Fatalf("mutating reviewer published verdict: %s", reviews.Items)
				}
			case "drop":
				r.run(t, "blocked", ports.ErrACPXDeliveryUnknown)
				_, err := r.app.Stop(r.ctx, auth.LocalCaller(), ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}})
				must(t, err)
				state, err := r.store.Task(r.ctx, taskOne)
				must(t, err)
				if state.Summary.State != "blocked" || state.Summary.Blocker == nil || *state.Summary.Blocker != ports.ErrACPXDeliveryUnknown {
					t.Fatalf("STOP overwrote unknown delivery: %+v", state.Summary)
				}
				_, err = r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}})
				requireCode(t, err, ports.ErrACPXDeliveryUnknown)
				_, err = r.app.Recheck(r.ctx, auth.LocalCaller(), ports.RecheckRequest{TaskID: taskOne, ChecksOnly: true})
				requireCode(t, err, ports.ErrACPXDeliveryUnknown)
				_, err = r.app.Cleanup(r.ctx, auth.LocalCaller(), ports.CleanupRequest{TaskID: taskOne, Confirm: true})
				requireCode(t, err, ports.ErrCleanupBlocked)
				if _, err := os.Stat(r.prep.Worktree.Path); err != nil {
					t.Fatalf("cleanup removed a worktree with unresolved delivery: %v", err)
				}
				runs, err := r.store.Runs(r.ctx, taskOne)
				must(t, err)
				if len(runs) != 1 {
					t.Fatalf("ambiguous delivery appended a run: %+v", runs)
				}
			case "reject", "revoke":
				must(t, r.engine.Execute(r.ctx, r.prep))
				if len(prompts) != 0 {
					t.Fatal("bridge prompted after authorization failure or STOP")
				}
				row, err := r.store.Task(r.ctx, taskOne)
				must(t, err)
				if row.Summary.State != "blocked" || row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrACPXDeliveryUnknown {
					t.Fatalf("unexpected authorization failure settlement: %+v", row.Summary)
				}
			case "cancel", "recheck_stop":
				if mode == "recheck_stop" {
					r.run(t, "completed", "")
					<-prompts
					r.prep.VerificationOnly = true
					r.prepareRecheck(t)
				}
				cancelRun()
			}
			status, err := r.store.ACPReviewStatus(r.ctx, taskOne, nil)
			must(t, err)
			delivery, dispatch := "finished", true
			if mode == "drop" || mode == "revoke" {
				delivery = "unknown"
			}
			if mode == "reject" {
				delivery, dispatch = "unsent", false
			}
			if status["execution_cleanup_verified"] != true || status["group_cleanup"] != "verified_gone" ||
				status["delivery"] != delivery || status["dispatch_recorded"] != dispatch {
				t.Fatalf("ACP public status: %+v", status)
			}
			if mode == "cancel" || mode == "recheck_stop" {
				ack, known := status["cancel_acknowledged"].(*bool)
				if !known || ack == nil || !*ack {
					t.Fatalf("no correlated cancellation: %+v", status)
				}
			}
			wantCalls := 1
			if mode == "normal" || mode == "joint" || mode == "recheck_stop" {
				wantCalls = 2
			}
			if calls != wantCalls || checks < 1 {
				t.Fatalf("launches=%d, want %d; independent checks=%d", calls, wantCalls, checks)
			}
			if mode == "joint" || mode == "normal" {
				inspectACPJournal(t, r, mode)
			}
			native := 0
			must(t, filepath.WalkDir(r.engine.RuntimeRoot, func(path string, entry os.DirEntry, err error) error {
				if err == nil && entry.IsDir() && filepath.Base(path) == "native" {
					native++
				}
				return err
			}))
			if native != 0 {
				t.Fatalf("%d native private directories survived verified cleanup", native)
			}
		})
	}
}

func closeBridgeFixture(t *testing.T, f *acpMigrationInspector) {
	t.Helper()
	for pid, g := range f.groups {
		if !f.exited[pid] {
			t.Errorf("bridge or launcher group %v retained", g)
		}
	}
}

func inspectACPJournal(t *testing.T, r *reviewRegression, mode string) {
	t.Helper()
	db := openSQLite(t, r.path)
	defer db.Close()
	rows, err := db.QueryContext(r.ctx, "SELECT round, member_id, request_id, launch_json, dispatch_json, receipt_json FROM acpx_reviews ORDER BY rowid")
	must(t, err)
	defer rows.Close()
	requests, turns, sessions := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var members []string
	for rows.Next() {
		var round int
		var member, request, launchJSON, dispatchJSON, receiptJSON string
		must(t, rows.Scan(&round, &member, &request, &launchJSON, &dispatchJSON, &receiptJSON))
		members = append(members, member)
		launch := decode[map[string]any](t, []byte(launchJSON))
		dispatch := decode[map[string]any](t, []byte(dispatchJSON))
		receipt := decode[map[string]any](t, []byte(receiptJSON))
		turn, sessionSHA := dispatch["turn_id"].(string), dispatch["session_sha256"].(string)
		if round != 1 || requests[request] || turns[turn] || sessions[sessionSHA] || launch["launch_id"] != dispatch["launch_id"] ||
			receipt["transport"] != "response" || strings.Contains(dispatchJSON+receiptJSON, "opaque-private-session") {
			t.Fatalf("unexpected ACP journal: round=%d, launch=%s dispatch=%s receipt=%s", round, launchJSON, dispatchJSON, receiptJSON)
		}
		requests[request], turns[turn], sessions[sessionSHA] = true, true, true
	}
	must(t, rows.Err())
	if len(requests) != 2 || mode == "joint" && (members[0] != "one" || members[1] != "two") {
		t.Fatalf("request count=%d members=%v", len(requests), members)
	}
}

func TestProviderMigrationACPOrphanCleanup(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex_acpx"}}, nil)
	binding := r.claim(t, taskOne, r.prep.RunID)
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	owner, err := r.store.Run(r.ctx, binding.RunID)
	must(t, err)
	if owner.Executor == nil {
		t.Fatal("missing synthetic run owner")
	}
	inspector := &acpMigrationInspector{ProcessInspector: &fakeProcess{disposition: ports.ProcessLive}, groups: map[int]ports.ProcessGroup{}, exited: map[int]bool{}}
	process := func(pid int) ports.ProcessGroup {
		return ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: pid, Birth: fmt.Sprintf("synthetic-%d", pid)}, PGID: pid}
	}
	bridge, launch := process(100001), process(100002)
	ownerGroup := ports.ProcessGroup{Leader: *owner.Executor, PGID: owner.Executor.PID}
	for _, g := range []ports.ProcessGroup{ownerGroup, bridge, launch} {
		inspector.add(g)
	}
	must(t, r.store.RecordChild(r.ctx, binding, &bridge.Leader))
	bridgeEvidence, err := contract.Encode(map[string]any{"pid": bridge.PGID, "group_id": bridge.PGID, "birth": bridge.Leader.Birth})
	must(t, err)
	intent := ports.ACPIntent{RequestID: "review-synthetic-orphan", Binding: ports.ReviewerRequestBinding{
		Run: binding, Round: 1, ConfigSHA: row.Reviewer.Digest}, Bridge: bridgeEvidence}
	const launchID = "10000000-0000-4000-8000-000000000001"
	const turnID = "20000000-0000-4000-8000-000000000001"
	must(t, r.store.BeginACP(r.ctx, intent))
	must(t, r.store.RecordACPLaunch(r.ctx, intent, ports.ACPLaunchWitness{LaunchID: launchID, Process: launch}))
	native, err := contract.Encode(map[string]any{"record_id": intent.RequestID, "request_id": intent.RequestID,
		"rpc_id": 1, "session_sha256": contract.SHA256([]byte("synthetic session")), "launch_id": launchID, "turn_id": turnID})
	must(t, err)
	dispatch := ports.ACPDispatch{Intent: intent, RecordID: string(intent.RequestID), LaunchID: launchID, Process: launch, Native: native}
	must(t, r.store.AuthorizeACPDispatch(r.ctx, dispatch))
	writes := 0
	must(t, r.store.WithACPAck(r.ctx, dispatch, "dispatch", func(context.Context) error { writes++; return nil }))
	// Both owners lose their synthetic process identities before STOP opens
	// the ledger. The launcher retains its original witnessed group.
	inspector.retire(ownerGroup)
	inspector.retire(bridge)
	before, err := r.store.ACPReviewStatus(r.ctx, taskOne, nil)
	must(t, err)
	if before["delivery"] != "unknown" || before["execution_cleanup_verified"] != false {
		t.Fatalf("abandoned lease: %+v", before)
	}
	if members, err := inspector.Members(r.ctx, launch.PGID); err != nil || len(members) != 1 || members[0] != launch.Leader {
		t.Fatalf("expected verified orphan %v, got %v (%v)", launch, members, err)
	}
	stopper := atoruntime.Stopper{Rows: r.store, Runs: r.store, ACP: r.store, Inspector: inspector}
	_, err = stopper.Stop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
	must(t, err)
	after, err := r.store.ACPReviewStatus(r.ctx, taskOne, nil)
	must(t, err)
	if after["delivery"] != "unknown" || after["execution_cleanup_verified"] != true || after["group_cleanup"] != "verified_gone" ||
		after["cancel_acknowledged"] != nil || writes != 1 {
		t.Fatalf("STOP invented delivery proof or left an orphan: %+v writes=%d", after, writes)
	}
	closeBridgeFixture(t, inspector)
}
