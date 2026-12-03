package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestRuntimeChecksRepairAndExhaustion(t *testing.T) {
	for _, repair := range []bool{true, false} {
		name := "exhausted"
		if repair {
			name = "repair"
		}
		t.Run(name, func(t *testing.T) {
			var reviewer map[string]any
			if !repair {
				reviewer = map[string]any{"agent": map[string]any{"kind": "codex"}}
			}
			r := newReviewRegression(t, reviewer, nil)
			r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
				t.Fatal("failed checks reached reviewer")
				return ports.ReviewResult{}
			}
			calls := 0
			r.onCheck = func(ports.ExecRequest) int {
				calls++
				if repair && r.workerCalls == 2 {
					return 0
				}
				return 7
			}
			state, reason, check := ports.TaskState("blocked"), ports.ErrorCode("CHECKS_FAILED"), "failed"
			if repair {
				state, reason, check = "completed", "", "passed"
			}
			r.run(t, state, reason)
			receipts, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
			must(t, err)
			if r.workerCalls != 2 || calls != 2 || len(receipts) != 1 || string(receipts[0].State) != check {
				t.Fatalf("attempts=%d checks=%d receipts=%+v", r.workerCalls, calls, receipts)
			}
		})
	}
}

func TestRuntimeReviewFormatRepair(t *testing.T) {
	for _, mode := range []string{"fresh_only", "resume_if_supported"} {
		t.Run(mode, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "session_mode": mode, "max_review_rounds": 2}, nil)
			const detail = "findings[0].lines: fixture format diagnostic"
			var calls []ports.ReviewRequest
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				calls = append(calls, req)
				result := ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: detail}
				if len(calls) == 2 {
					result = regressionVerdict("request_changes", regressionFinding("F1"))
				}
				if len(calls) == 4 {
					result = regressionVerdict("approve")
				}
				result.SessionID = pointer("fixture-session")
				return result
			}
			r.run(t, "completed", "")
			if len(calls) != 4 || r.workerCalls != 2 {
				t.Fatalf("format retries consumed a worker attempt or review round: %d/%d", len(calls), r.workerCalls)
			}
			for i, req := range calls {
				retry := i%2 == 1
				if req.Binding.Round != i/2+1 || req.Hooks.Exec.Stop == nil ||
					strings.Contains(req.Prompt, detail) != retry ||
					(req.ResumeSessionID != nil) != (i > 0 && mode == "resume_if_supported") {
					t.Fatalf("incorrect format dispatch %d: %+v", i, req)
				}
				if retry && (req.Worktree != calls[i-1].Worktree || req.Binding.Product != calls[i-1].Binding.Product) {
					t.Fatal("format retry changed the product binding")
				}
			}
			reviews, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
			must(t, err)
			if len(reviews.Items) != 2 || decode[map[string]any](t, reviews.Items[1])["verdict"] != "approve" {
				t.Fatalf("unexpected settled reviews: %+v", reviews)
			}
		})
	}
}

func TestRuntimeReviewRetryTripwiresAndExhaustedDetail(t *testing.T) {
	for _, action := range []string{"exhausted", "mutation", "stop"} {
		t.Run(action, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil)
			row, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			reviewerDoc := ports.JSONDocument(`{"agent":{"kind":"codex"},"checklist":["Override checklist"]}`)
			binding := row.Summary.Task
			db, err := sql.Open("sqlite", r.path)
			must(t, err)
			defer db.Close()
			_, err = db.ExecContext(r.ctx, "UPDATE tasks SET reviewer_json=? WHERE id=?", string(reviewerDoc), binding.ID)
			must(t, err)
			const secret = "synthetic-secret-runtime-review"
			const detail = "findings[0].severity: check the permitted values"
			r.engine.Redact = func(s string) string { return strings.ReplaceAll(s, secret, "[redacted]") }
			calls := 0
			if action == "stop" {
				r.onCheck = func(ports.ExecRequest) int {
					_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					must(t, err)
					return 0
				}
			}
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				calls++
				if !strings.Contains(req.Prompt, "Override checklist") || strings.Contains(req.Prompt, secret) {
					t.Fatal("override checklist or credential filtering lost")
				}
				switch action {
				case "mutation":
					must(t, os.WriteFile(filepath.Join(req.Worktree, "rogue"), []byte("synthetic mutation"), 0600))
				}
				return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: detail + " " + secret}
			}
			switch action {
			case "mutation":
				r.run(t, "blocked", "MUTATION_VIOLATION")
			case "stop":
				r.run(t, "stopped", ports.ErrStopped)
			default:
				r.run(t, "blocked", "INVALID_PROTOCOL")
				var next string
				must(t, db.QueryRowContext(r.ctx, "SELECT next_step FROM tasks WHERE id=?", taskOne).Scan(&next))
				if next != detail+" [redacted]" {
					t.Fatalf("actionable guidance missing: %q", next)
				}
				status := replyFrom(t, r.handler(), request(r.ctx, "GET", "/api/v1/tasks/"+string(taskOne), "", ""))
				requireReply(t, status, "")
				if got := decode[map[string]any](t, status.Data)["next_step"]; got != next {
					t.Fatalf("status lost actionable guidance: %v", got)
				}
				events, err := r.store.Events(r.ctx, taskOne, nil, 200)
				must(t, err)
				if !slices.ContainsFunc(events, func(e ports.Event) bool {
					return e.Kind == "review_failed" && strings.Contains(string(e.Detail), detail) && !strings.Contains(string(e.Detail), secret)
				}) {
					t.Fatal("redacted failure evidence absent")
				}
			}
			wantCalls := 1
			if action == "exhausted" {
				wantCalls = 3
			}
			if action == "stop" {
				wantCalls = 0
			}
			if calls != wantCalls || r.workerCalls != 1 {
				t.Fatalf("unexpected dispatches %d/%d", calls, r.workerCalls)
			}
		})
	}
}

func TestRuntimeAtomicStartupFences(t *testing.T) {
	f := newLocal(t)
	row := f.seed(t, taskOne, runOne, f.repo)
	id := ports.ProcessIdentity{PID: 123, Birth: "fixture-birth"}
	claim := ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: id}
	must(t, f.store.MarkRunStarted(f.ctx, claim))
	for _, wrong := range []ports.ProcessIdentity{{PID: 124, Birth: id.Birth}, {PID: id.PID, Birth: "reused"}} {
		invalid := claim
		invalid.Identity = wrong
		_, err := f.store.ClaimRun(f.ctx, invalid)
		requireCode(t, err, ports.ErrBindingChanged)
	}
	_, err := f.store.ClaimRun(f.ctx, claim)
	must(t, err)
	_, err = f.store.ClaimRun(f.ctx, claim)
	requireCode(t, err, ports.ErrBusy)
	_, err = f.store.RequestStop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &claim.RunID})
	must(t, err)
	requireCode(t, f.store.MarkRunStarted(f.ctx, claim), ports.ErrStopped)
	must(t, f.store.SettleStop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &claim.RunID}, ports.ProcessExited))
	current, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	_, err = f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: runTwo, Kind: ports.RunResume,
		ExpectedRowRevision: current.Revision, Frozen: row.Spec, Worktree: row.Worktree})
	must(t, err)
	_, err = f.store.ClaimRun(f.ctx, claim)
	requireCode(t, err, ports.ErrStopped)
	old, err := f.store.Run(f.ctx, runOne)
	must(t, err)
	if old.State != ports.RunSettled || old.Executor == nil || *old.Executor != id || old.Outcome == nil || *old.Outcome != "stopped" {
		t.Fatalf("old start changed settled run: %+v", old)
	}
	claim.RunID = runTwo
	_, err = f.store.ClaimRun(f.ctx, claim)
	must(t, err)
}

func TestRuntimeInvalidResumeLeavesLedgerUntouched(t *testing.T) {
	f := newLocal(t)
	caller := auth.LocalCaller()
	_, err := f.app.Resume(f.ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}},
		LegacyTimeoutSeconds: pointer(int64(-5))})
	requireCode(t, err, ports.ErrUsage)
	for _, value := range []string{`true`, `false`, `5.0`, `"3600"`, `9223372036854775808`, `-5`} {
		h := f.handler()
		body := `{"timeout_seconds":` + value + `}`
		requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks/"+string(taskOne)+"/resume", body, "synthetic-rejected-timeout")), ports.ErrUsage)
	}
	runs, err := f.store.Runs(f.ctx, taskOne)
	requireCode(t, err, ports.ErrNotFound)
	tasks, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	events, err := f.store.Events(f.ctx, taskOne, nil, 200)
	must(t, err)
	if len(runs)+len(tasks)+len(events) != 0 {
		t.Fatal("invalid argument mutated the ledger")
	}
}

func TestRuntimeTransientRetryAndStopDuringBackoff(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "retry"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil)
			ctx := r.ctx
			const delay = 3.0
			meta, err := contract.Encode(map[string]any{"failure": map[string]any{"source": "fixture", "code": "TEMPORARY",
				"category": "rate_limit", "phase": "pre_execution", "execution": "none", "side_effects": "none", "retry_after_seconds": delay}})
			must(t, err)
			start := time.Now()
			stopResult := make(chan error, 1)
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if r.workerCalls == 1 {
					if stop {
						go func() {
							for ctx.Err() == nil {
								events, err := r.store.Events(ctx, taskOne, nil, 200)
								if err != nil {
									stopResult <- err
									return
								}
								if slices.ContainsFunc(events, func(e ports.Event) bool { return e.Kind == "worker_failure_evidence" }) {
									_, err = r.store.RequestStop(ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
									stopResult <- err
									return
								}
								time.Sleep(10 * time.Millisecond)
							}
							stopResult <- ctx.Err()
						}()
					}
					start = time.Now()
					return ports.WorkerResult{Status: ports.WorkerFailed, Metadata: meta}
				}
				if stop || time.Since(start) < time.Duration(delay*float64(time.Second)) ||
					!strings.Contains(req.Prompt, "ATO handoff") || !strings.Contains(req.Prompt, "before retrying it") ||
					!strings.Contains(req.Prompt, `"authorization":"temporary files only"`) ||
					!strings.Contains(req.Prompt, `"acceptance"`) {
					t.Fatalf("retry lost delay or frozen handoff: %s", req.Prompt)
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
			}
			if stop {
				row := r.run(t, "stopped", ports.ErrStopped)
				must(t, <-stopResult)
				if !row.Stop || r.workerCalls != 1 {
					t.Fatalf("STOP failed to fence retry: %+v", row)
				}
			} else {
				r.run(t, "completed", "")
				if r.workerCalls != 2 {
					t.Fatalf("worker calls: %d", r.workerCalls)
				}
			}
			events, err := r.store.Events(ctx, taskOne, nil, 200)
			must(t, err)
			if !slices.ContainsFunc(events, func(e ports.Event) bool {
				return e.Kind == "worker_failure_evidence" && strings.Contains(string(e.Detail), `"category":"rate_limit"`) &&
					strings.Contains(string(e.Detail), `"safe_to_retry":true`)
			}) {
				t.Fatal("rate limit incident not persisted")
			}
		})
	}
}

func TestRuntimeUnknownRequiresBoundRecoveryBeforeResume(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	const secret = "synthetic-secret-unknown"
	r.engine.Redact = func(s string) string { return strings.ReplaceAll(s, secret, "[redacted]") }
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Status: ports.WorkerFailed, Summary: "token=" + secret,
			Metadata: ports.JSONDocument(`{"failure":{"source":"fixture","code":"STREAM_LOST","category":"network","phase":"submitted","execution":"unknown","side_effects":"occurred"}}`)}
	}
	row := r.run(t, "blocked", ports.ErrExecutionUnknown)
	if r.workerCalls != 1 {
		t.Fatal("replayed unknown stream")
	}
	uncertainty, err := r.store.ExecutionUncertainty(r.ctx, taskOne, &r.prep.RunID)
	must(t, err)
	if uncertainty["execution"] != "unknown" {
		t.Fatalf("missing unknown evidence: %+v", uncertainty)
	}
	evidence, err := r.store.RuntimeEvidence(r.ctx, taskOne, ports.EvidenceRuntime, 0, 10)
	must(t, err)
	raw, err := json.Marshal(evidence)
	must(t, err)
	if strings.Contains(string(raw), secret) {
		t.Fatal("secret escaped into runtime evidence")
	}
	pending, err := r.store.RecoveryEvidence(r.ctx, taskOne, r.prep.RunID)
	must(t, err)
	token := decode[struct {
		Token ports.SHA256 `json:"recovery_token"`
	}](t, pending).Token
	resume := ports.RunPreparation{Task: row.Summary.Task, RunID: runTwo, Kind: ports.RunResume, ExpectedRowRevision: row.Revision, Frozen: row.Spec, Worktree: row.Worktree}
	_, err = r.store.PrepareRun(r.ctx, resume)
	requireCode(t, err, ports.ErrExecutionUnknown)
	caller := auth.LocalCaller()
	base := ports.RecoverRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}, RunID: r.prep.RunID,
		RecoveryToken: ports.SHA256(strings.Repeat("0", 64)), EvidenceSHA256: ports.SHA256(strings.Repeat("a", 64))}
	_, err = r.app.Recover(r.ctx, caller, base)
	requireCode(t, err, ports.ErrStaleRequest)
	base.RecoveryToken = token
	saved, err := r.app.Recover(r.ctx, caller, base)
	must(t, err)
	replayed, err := r.app.Recover(r.ctx, caller, base)
	must(t, err)
	active, err := r.store.ActiveRunID(r.ctx, taskOne)
	must(t, err)
	if !bytes.Equal(saved.Detail, replayed.Detail) || active == nil || *active != r.prep.RunID {
		t.Fatal("recovery changed the run or replay receipt")
	}
	row, err = r.store.Task(r.ctx, taskOne)
	must(t, err)
	resume.ExpectedRowRevision = row.Revision
	_, err = r.store.PrepareRun(r.ctx, resume)
	must(t, err)
	r.prep = resume
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if !strings.Contains(req.Prompt, string(base.EvidenceSHA256)) {
			t.Fatal("handoff lost the bound human evidence digest")
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	r.run(t, "completed", "")
}

func TestRuntimeStopRechecksChildAndPreservesRecheckOwner(t *testing.T) {
	for _, scenario := range []string{"late", "unproven", "settled", "closed_acp"} {
		t.Run(scenario, func(t *testing.T) {
			f := newLocal(t)
			row := f.seed(t, taskOne, runOne, f.repo)
			claim := ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: ports.ProcessIdentity{PID: 123, Birth: "owner"}}
			late := ports.ProcessIdentity{PID: 125, Birth: "late"}
			child := ports.ProcessIdentity{PID: 124, Birth: "child"}
			if scenario == "settled" {
				fixtureSQL(t, f, "UPDATE runs SET phase='settled' WHERE id=?", runOne)
				fixtureSQL(t, f, "UPDATE tasks SET status='blocked' WHERE id=?", taskOne)
				_, err := f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: runTwo, Kind: ports.RunRecheck,
					ExpectedRowRevision: row.Revision, Frozen: row.Spec, Worktree: row.Worktree})
				must(t, err)
				claim.RunID = runTwo
			}
			if scenario == "closed_acp" {
				fixtureSQL(t, f, `UPDATE tasks SET reviewer_json='{"members":[{"id":"acp","agent":{"kind":"codex_acpx"}},{"id":"cli","agent":{"kind":"codex"}}]}' WHERE id=?`, taskOne)
				fixtureSQL(t, f, `INSERT INTO acpx_reviews(request_id,task_id,run_id,round,bridge_json,member_id,receipt_json,cleanup,bridge_closed)
					VALUES('finished',?,?,1,'{}','acp','{"delivery":"finished"}','verified_gone',1)`, taskOne, runOne)
			}
			_, err := f.store.ClaimRun(f.ctx, claim)
			must(t, err)
			if scenario != "closed_acp" {
				fixtureSQL(t, f, "UPDATE runs SET child_pid=?,child_pid_identity=? WHERE id=?", child.PID, child.Birth, claim.RunID)
			}
			var signaled []int
			proc := &runtimeStopProcess{ProcessInspector: f.process}
			before := ports.ProcessLive
			proc.inspect = func(id ports.ProcessIdentity) ports.ProcessDisposition {
				if scenario == "settled" && id == claim.Identity && before == ports.ProcessLive {
					before = ports.ProcessExited
					must(t, f.store.SettleStop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &claim.RunID}, ports.ProcessExited))
					return ports.ProcessLive
				}
				return ports.ProcessAbsent
			}
			proc.stop = func(group ports.ProcessGroup) (ports.ProcessDisposition, error) {
				pid := group.Leader.PID
				signaled = append(signaled, pid)
				if scenario == "unproven" && pid == child.PID {
					return ports.ProcessUnknown, errors.New("synthetic cleanup missing")
				}
				if scenario == "late" && pid == claim.Identity.PID {
					fixtureSQL(t, f, "UPDATE runs SET child_pid=?,child_pid_identity=? WHERE id=?", late.PID, late.Birth, claim.RunID)
				}
				return ports.ProcessExited, nil
			}
			stopper := runtime.Stopper{Rows: f.store, Runs: f.store, Inspector: proc, ACP: f.store}
			receipt, err := stopper.Stop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &claim.RunID})
			must(t, err)
			settled, err := f.store.Run(f.ctx, claim.RunID)
			must(t, err)
			switch scenario {
			case "late":
				if !slices.Equal(signaled, []int{child.PID, claim.Identity.PID, late.PID}) || settled.Child != nil {
					t.Fatalf("late child escaped: %v %+v", signaled, settled)
				}
			case "unproven":
				row, err := f.store.Task(f.ctx, taskOne)
				must(t, err)
				if receipt.State != ports.EffectUnknown || settled.Child == nil || *settled.Child != child ||
					row.Summary.State != "blocked" || row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrCleanupBlocked {
					t.Fatalf("lost cleanup blocker: %+v %+v %+v", receipt, settled, row.Summary)
				}
			case "settled":
				if slices.Contains(signaled, claim.Identity.PID) || settled.State != ports.RunSettled {
					t.Fatalf("stopped cooperative recheck owner: %v %+v", signaled, settled)
				}
			case "closed_acp":
				if !slices.Equal(signaled, []int{claim.Identity.PID}) || settled.State != ports.RunSettled {
					t.Fatalf("closed ACP hid executor: %v %+v", signaled, settled)
				}
			}
		})
	}
}

type runtimeStopProcess struct {
	ports.ProcessInspector
	inspect func(ports.ProcessIdentity) ports.ProcessDisposition
	stop    func(ports.ProcessGroup) (ports.ProcessDisposition, error)
}

func (p *runtimeStopProcess) Inspect(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Disposition: p.inspect(id), Identity: id, GroupID: &id.PID}, nil
}

func (p *runtimeStopProcess) StopOwnedGroup(_ context.Context, group ports.ProcessGroup, _ time.Duration) (ports.ProcessDisposition, error) {
	return p.stop(group)
}

func TestRuntimeLiveGrantReplacementFencesOldOffer(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	b := f.claim(t, taskOne, runOne)
	b.Attempt = 1
	b.Task.Node = &ports.NodeBinding{Node: "fixture-node", Instance: "fixture-instance"}
	snap, err := f.store.FreezeInputs(f.ctx, b)
	must(t, err)
	h := f.handler()
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks/"+string(taskOne)+"/inputs", `{"text":"late fixture"}`, "grant-migration")), "")
	rows, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	n := provider.NativeDelivery{Tx: f.store, Tasks: f.store, Materials: f.store, Run: b, Selected: snap}
	turn := ports.NativeTurn{ThreadID: "fixture-thread", TurnID: "fixture-turn"}
	f.nativeTurnEvent(t, b, turn, "native_turn_started")
	got, err := n.Offer(f.ctx, b, turn)
	must(t, err)
	if got != nil {
		t.Fatal("offered without node grant")
	}
	g := ports.LiveInputGrant{Run: b, Records: rows, Node: b.Task.Node, AuthorityEpoch: pointer(ports.Epoch(1)), Version: pointer(int64(1))}
	must(t, f.store.GrantLiveInput(f.ctx, g))
	prior, err := n.Offer(f.ctx, b, turn)
	must(t, err)
	assertEpoch := func(offer *ports.LiveInputOffer, want int) {
		t.Helper()
		if offer == nil || decode[struct{ Epoch int }](t, offer.Authority).Epoch != want {
			t.Fatalf("expected epoch %d: %+v", want, offer)
		}
	}
	assertEpoch(prior, 1)
	g.AuthorityEpoch, g.Version = pointer(ports.Epoch(2)), pointer(int64(2))
	must(t, f.store.GrantLiveInput(f.ctx, g))
	_, err = n.BeginDelivery(f.ctx, *prior)
	requireCode(t, err, ports.ErrStaleRequest)
	current, err := n.Offer(f.ctx, b, turn)
	must(t, err)
	assertEpoch(current, 2)
	receipt, err := n.BeginDelivery(f.ctx, *current)
	must(t, err)
	_, err = n.BeginDelivery(f.ctx, *current)
	requireCode(t, err, ports.ErrInputDeliveryUnknown)
	unresolved, err := f.store.UnresolvedLiveInput(f.ctx, taskOne)
	must(t, err)
	if len(unresolved) != 1 {
		t.Fatalf("expected a single pending offer: %+v", unresolved)
	}
	receipt.State = ports.EffectApplied
	must(t, n.SettleDelivery(f.ctx, receipt))
	unresolved, err = f.store.UnresolvedLiveInput(f.ctx, taskOne)
	must(t, err)
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	run, err := f.store.Run(f.ctx, runOne)
	must(t, err)
	p, _, err := runtime.ReadExecutionEvidence(f.ctx, f.store, f.store, row, run)
	must(t, err)
	if len(unresolved) != 0 || p.NativeAck == nil || *p.NativeAck != 1 || p.Covered != nil {
		t.Fatalf("ACK changed coverage: %+v", p)
	}
}

func TestRuntimeDrainReopensAndBlocksAdmissionButKeepsStop(t *testing.T) {
	f := newLocal(t)
	f.queries.Layout = host.LayoutFromEnv()
	row := f.seed(t, taskOne, runOne, f.repo)
	identity := ports.ProcessIdentity{PID: os.Getpid(), Birth: "fixture-birth"}
	claim := ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: identity, RuntimeVersion: "fixture-version"}
	must(t, f.store.MarkRunStarted(f.ctx, claim))
	wrong := claim
	wrong.Identity.Birth = "reuse"
	_, err := f.store.ClaimRun(f.ctx, wrong)
	requireCode(t, err, ports.ErrBindingChanged)
	_, err = f.store.ClaimRun(f.ctx, claim)
	must(t, err)
	caller := auth.LocalCaller()
	_, err = f.app.SetDrain(f.ctx, caller, ports.DrainRequest{Mode: ports.Drain})
	must(t, err)
	reopened, err := sqlite.OpenLocal(f.ctx, f.path, contract.Codec{}, "synthetic", false, f.process)
	must(t, err)
	defer reopened.Close()
	f.queries.Store = reopened
	report, err := f.queries.RuntimeStatus(f.ctx, caller)
	must(t, err)
	if !report.Draining || len(report.ActiveRuns) != 1 || len(report.RunOwners) != 1 || report.RunOwners[0].Runtime.Declaration.Handover != ports.RuntimeHandoverVersion {
		t.Fatalf("lost runtime drain or claim: %+v", report)
	}
	_, err = reopened.ClaimRun(f.ctx, claim)
	requireCode(t, err, ports.ErrBusy)
	row.Summary.Task.ID = taskTwo
	_, err = reopened.CreateTask(f.ctx, ports.TaskCreation{Task: row})
	requireCode(t, err, ports.ErrRuntimeDraining)
	fixtureSQL(t, f, "UPDATE runs SET phase='settled',outcome='blocked' WHERE id=?", runOne)
	fixtureSQL(t, f, "UPDATE tasks SET status='blocked' WHERE id=?", taskOne)
	stopped, err := f.app.Stop(f.ctx, caller, ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}})
	must(t, err)
	saved, err := reopened.Task(f.ctx, taskOne)
	must(t, err)
	if stopped.State != ports.EffectApplied || saved.Summary.State != "stopped" {
		t.Fatalf("draining refused STOP: %+v %+v", stopped, saved)
	}
	_, err = f.app.SetDrain(f.ctx, caller, ports.DrainRequest{Mode: ports.Open})
	must(t, err)
	report, err = f.queries.RuntimeStatus(f.ctx, caller)
	must(t, err)
	if report.Draining {
		t.Fatal("open maintenance gate did not persist")
	}
}

func TestRuntimeChildReleasedOnlyAfterCleanupProof(t *testing.T) {
	for _, clean := range []bool{true, false} {
		name := "clean"
		if !clean {
			name = "unverified"
		}
		t.Run(name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil)
			child := ports.ProcessIdentity{PID: 124, Birth: "fixture-child"}
			var ordered []string
			proc := &runtimeStopProcess{ProcessInspector: r.process}
			proc.inspect = func(id ports.ProcessIdentity) ports.ProcessDisposition {
				if id != child {
					t.Fatalf("wrong identity: %+v", id)
				}
				ordered = append(ordered, "probe")
				return ports.ProcessExited
			}
			proc.stop = func(group ports.ProcessGroup) (ports.ProcessDisposition, error) {
				ordered = append(ordered, "cleanup")
				if group.Leader != child {
					t.Fatalf("wrong group: %+v", group)
				}
				durable, err := r.store.Run(r.ctx, r.prep.RunID)
				must(t, err)
				if durable.Child == nil || *durable.Child != child {
					t.Fatal("registry released the child before cleanup")
				}
				if !clean {
					return ports.ProcessUnknown, errors.New("fixture missing cleanup proof")
				}
				return ports.ProcessExited, nil
			}
			r.engine.Inspector = proc
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				must(t, req.Hooks.Exec.Started(ports.ProcessGroup{Leader: child, PGID: child.PID}))
				ordered = append(ordered, "spawn")
				return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
			}
			if !clean {
				requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrCleanupBlocked)
				row, err := r.store.Run(r.ctx, r.prep.RunID)
				must(t, err)
				if row.Child == nil || *row.Child != child || row.State == ports.RunSettled {
					t.Fatalf("unproved cleanup lost child ownership: %+v", row)
				}
				return
			}
			r.run(t, "completed", "")
			row, err := r.store.Run(r.ctx, r.prep.RunID)
			must(t, err)
			if row.Child != nil || !slices.Equal(ordered, []string{"spawn", "probe", "cleanup"}) {
				t.Fatalf("cleanup order: %v, row=%+v", ordered, row)
			}
		})
	}
}

func TestRuntimeCleanupKeepsCallerBudgetForRemoval(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	r.app.Worktrees = r.engine.Worktrees
	r.app.Products = r.engine.Products
	r.app.Control = runtimeRemovalProbe{LocalControlTx: r.store, remove: func(effect context.Context, task ports.TaskRecord) error {
		got, ok := effect.Deadline()
		if !ok || !got.Equal(deadline) || task.Summary.Task.ID != taskOne {
			t.Fatalf("cleanup lost the caller deadline or binding: %v %v %+v", got, ok, task.Summary)
		}
		cancel()
		return effect.Err()
	}}
	_, err := r.app.Cleanup(ctx, auth.LocalCaller(), ports.CleanupRequest{TaskID: taskOne, Confirm: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup did not propagate caller cancellation: %v", err)
	}
}

type runtimeRemovalProbe struct {
	ports.LocalControlTx
	remove func(context.Context, ports.TaskRecord) error
}

func (p runtimeRemovalProbe) RemoveAndRecord(ctx context.Context, task ports.TaskRecord, _ ports.WorktreeRemoval) error {
	return p.remove(ctx, task)
}

func TestRecoveryOfStandaloneStopQueuesOneNotice(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	binding := f.claim(t, taskOne, runOne)
	fixtureSQL(t, f, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
		VALUES(?,?,'worker_dispatch_open','{"attempt":1}',1)`, taskOne, runOne)
	stop := ports.StopRequest{TaskID: taskOne, ExpectedRun: &binding.RunID}
	_, err := f.store.RequestStop(f.ctx, stop)
	must(t, err)
	must(t, f.store.SettleStop(f.ctx, stop, ports.ProcessExited))
	pending, err := f.store.RecoveryEvidence(f.ctx, taskOne, runOne)
	must(t, err)
	token := decode[struct {
		Token ports.SHA256 `json:"recovery_token"`
	}](t, pending).Token
	req := ports.RecoveryResolution{Run: binding, Actor: "fixture", Token: token, Evidence: ports.SHA256(strings.Repeat("a", 64))}
	for range 2 {
		_, err = f.store.RecordRecovery(f.ctx, req)
		must(t, err)
	}
	notices, err := f.store.NoticeHistory(f.ctx, taskOne)
	must(t, err)
	if len(notices) != 1 || notices[0].Kind != ports.NoticeStopped || notices[0].DedupeKey != "stopped:"+string(taskOne)+":"+string(runOne) {
		t.Fatalf("stopped recovery notice: %+v", notices)
	}
}
