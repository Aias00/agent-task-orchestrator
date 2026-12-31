package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
)

// A real executor resumes a native task. The provider can observe only an
// already claimed action, and the next call sees the preceding settlement.
func TestSuccessorNativeExecutionLoop(t *testing.T) {
	for i, name := range []string{"before_checks", "during_repair"} {
		t.Run(name, func(t *testing.T) {
			exerciseWorkerRetry(t, i+1)
		})
	}
}

func exerciseWorkerRetry(t *testing.T, failAt int) {
	t.Helper()
	ctx := t.Context()
	nchecks := 0
	f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		nchecks++
		return processResult(1, "--- FAIL: TestOne (0.1s)\nFAIL example.org/fixture 0.1s\n"), nil
	}))
	provider := f.executor.Workers[ports.ProviderCodex]
	f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, NextStep: "fixture"}
	})
	row := f.run(t, "blocked", "WORKER_BLOCKED")
	loc, err := task.ExecutionLocation(row.Summary.Task, "fixture")
	fingerprintMust(t, err)
	head := ports.BudgetHead{Location: loc, Contract: row.Spec.Digest, Fence: 1}
	policy, err := task.SuccessorBudgetPolicy(row.Spec, row.Reviewer)
	fingerprintMust(t, err)
	ledger := f.store.SuccessorBudgets()
	_, err = ledger.SeedBudget(ctx, successor.History(t, head, policy))
	fingerprintMust(t, err)
	calls, grants, failures := 0, 0, 0
	f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
		snap, err := ledger.ReadBudget(ctx, loc)
		fingerprintMust(t, err)
		if snap.Open != 1 || snap.Execution.Reserved != 1 || snap.Execution.Used != failures || grants != calls+1 {
			t.Fatalf("provider without authority %+v", snap)
		}
		calls++
		// If the authorized repair itself fails, the execution retry needs
		// a fresh permit without claiming the old disposition a second time.
		if calls == failAt {
			failures++
			return ports.WorkerResult{Reported: true, Status: ports.WorkerFailed, Summary: "retry worker"}
		}
		result, err := provider.RunWorker(ctx, req)
		fingerprintMust(t, err)
		return result
	})
	f.executor.RecheckExecutionGrant = func(_ context.Context, b ports.BudgetRun, stage ports.BudgetStage, _ string, digest ports.SHA256) error {
		if b.Head != head || stage != ports.BudgetWorker || digest != row.Spec.Digest {
			t.Fatal("stale participant")
		}
		grants++
		return nil
	}
	f.prepare(t, ports.RunResume)
	f.run(t, "blocked", "CHECKS_FAILED")
	d, err := ledger.ReadBudget(ctx, loc)
	fingerprintMust(t, err)
	if d.Open != 0 || d.Execution.Used != 1 || d.Execution.Total != 1 || d.Verification.Used != 2 || grants != 3 || calls != 3 || nchecks != 2 {
		t.Fatalf("calls=%d checks=%d grants=%d %+v", calls, nchecks, grants, d)
	}
	f.prepare(t, ports.RunResume)
	f.run(t, "blocked", "CHECKS_FAILED")
	if calls != 4 || grants != 4 || nchecks != 3 {
		t.Fatalf("calls=%d checks=%d grants=%d", calls, nchecks, grants)
	}
	f.prepare(t, ports.RunResume)
	f.run(t, "blocked", "CHECKS_FAILED")
	if calls != 4 || grants != 4 || nchecks != 3 {
		t.Fatal("exhausted run dispatched")
	}
}

// Cut the controller at a durable review boundary. The next member and the
// controller defer never have an opportunity to release the reservation.
type stoppedReview struct {
	ports.VerificationTx
	afterVerdict bool
	stop         func()
}

func (s stoppedReview) SaveReviewMember(ctx context.Context, r ports.ReviewReceipt) error {
	err := s.VerificationTx.SaveReviewMember(ctx, r)
	if err == nil && !s.afterVerdict {
		s.stop()
		return contract.Error(ports.ErrStopped, nil)
	}
	return err
}

func (s stoppedReview) FinishReviewGroup(ctx context.Context, f ports.GroupFinish) (ports.ReviewGroup, error) {
	g, err := s.VerificationTx.FinishReviewGroup(ctx, f)
	if err == nil && f.AbortCode == nil && s.afterVerdict {
		s.stop()
		return g, contract.Error(ports.ErrStopped, nil)
	}
	return g, err
}

func successorReviewVerdict(fix string) *ports.ReviewVerdict {
	return &ports.ReviewVerdict{
		Verdict: "request_changes", Summary: "fixture",
		CheckedItems: []string{"criterion behavior\nrule behavior\noriginal case fail | empty | example.txt#change | failed\nvariant case pass | absent | example.txt | passed"},
		Findings: []ports.Finding{{ID: "F1", Severity: "blocker", Category: "correctness", File: "example.txt", Lines: "L1",
			Title: "failure", Evidence: "fixture", RequiredFix: "item empty | example.txt#change | " + fix + "\noriginal empty\nvariant absent"}},
		Assessments: &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: "pass", Summary: "fixture"},
			CodeQuality: ports.Assessment{Conclusion: "pass", Summary: "fixture"}},
	}
}

func TestSuccessorReviewProviders(t *testing.T) {
	for _, name := range []string{"single", "scope_retry", "panel", "cross_review", "single_protocol_exhausted", "panel_aborted", "repair_source", "review_denied", "panel_denied", "review_stale", "panel_stale", "stop_between_members", "stop_after_verdict"} {
		interrupted := name == "stop_between_members" || name == "stop_after_verdict"
		panel := name == "panel" || name == "cross_review" || name == "panel_aborted" || name == "panel_denied" || name == "panel_stale" || interrupted
		cross := name == "cross_review"
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				return processResult(0, ""), nil
			}), func(spec, _ map[string]any) {
				cfg := map[string]any{"max_review_rounds": 1}
				agent := map[string]any{"kind": "codex"}
				if panel {
					other := agent
					if cross {
						cfg["cross_review"] = true
						other = map[string]any{"kind": "agy"}
					}
					cfg["members"] = []any{map[string]any{"id": "first", "agent": agent}, map[string]any{"id": "second", "agent": other}}
				} else {
					cfg["agent"] = agent
				}
				spec["reviewer"] = cfg
			})
			provider := f.executor.Workers[ports.ProviderCodex]
			f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
				return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, NextStep: "fixture"}
			})
			row := f.run(t, "blocked", "WORKER_BLOCKED")
			loc, err := task.ExecutionLocation(row.Summary.Task, "fixture")
			fingerprintMust(t, err)
			head := ports.BudgetHead{Location: loc, Contract: row.Spec.Digest, Fence: 1}
			policy, err := task.SuccessorBudgetPolicy(row.Spec, row.Reviewer)
			fingerprintMust(t, err)
			ledger := f.store.SuccessorBudgets()
			_, err = ledger.SeedBudget(ctx, successor.History(t, head, policy))
			fingerprintMust(t, err)
			f.executor.Workers[ports.ProviderCodex] = provider
			reviews, grants := 0, 0
			f.executor.RecheckExecutionGrant = func(_ context.Context, b ports.BudgetRun, stage ports.BudgetStage, member string, digest ports.SHA256) error {
				if stage == ports.BudgetReviewCall {
					if digest == "" || (member != "") != panel {
						t.Fatal("missing effective identity")
					}
					grants++
					if name == "review_stale" || name == "panel_stale" {
						return contract.Error(ports.ErrStaleRequest, nil)
					}
					if name == "review_denied" || name == "panel_denied" {
						return contract.Error(ports.ErrForbidden, nil)
					}
				}
				return nil
			}
			const oldFix = "prior-private-finding-fix"
			f.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: fingerprintReview(func() ports.ReviewResult {
				reviews++
				live, err := ledger.ReadBudget(ctx, loc)
				fingerprintMust(t, err)
				if reviews != grants || live.Open != 2 || live.Review.Reserved != 1 || live.Review.Used != 0 {
					t.Fatalf("review effect %d %+v", reviews, live)
				}
				if reviews == 1 && name == "scope_retry" {
					verdict := successorReviewVerdict(oldFix)
					verdict.CheckedItems = nil
					return ports.ReviewResult{OK: true, Code: "OK", Verdict: verdict}
				}
				if reviews == 1 || name == "single_protocol_exhausted" || name == "panel_aborted" || (cross && reviews == 4) {
					return ports.ReviewResult{Code: "INVALID_PROTOCOL"}
				}
				return ports.ReviewResult{OK: true, Code: "OK", Responses: []ports.FindingResponse{{FindingID: "F1", Disposition: "agree", Rationale: "fixture"}}, Verdict: successorReviewVerdict(oldFix)}
			})}
			if cross {
				f.executor.Reviewers[ports.ProviderAGY] = f.executor.Reviewers[ports.ProviderCodex]
			}
			f.prepare(t, ports.RunResume)
			if interrupted {
				observed := 0
				after := name == "stop_after_verdict"
				f.executor.Verify = stoppedReview{VerificationTx: f.executor.Verify, afterVerdict: after, stop: func() {
					observed++
					req := ports.StopRequest{TaskID: loc.Local, ExpectedRun: &f.prep.RunID}
					_, err := f.store.RequestStop(ctx, req)
					fingerprintMust(t, err)
					fingerprintMust(t, f.store.SettleStop(ctx, req, ports.ProcessExited))
					fingerprintMust(t, f.store.SettleStop(ctx, req, ports.ProcessExited))
				}}
				execErr := f.executor.Execute(ctx, f.prep)
				d, err := ledger.ReadBudget(ctx, loc)
				fingerprintMust(t, err)
				want := 0
				if after {
					want = 1
				}
				if observed != 1 || reviews != 2+want || grants != reviews || d.Open != 0 || d.Uncertain != 0 || d.Review.Reserved != 0 ||
					d.Review.Used != want || d.Review.Total != int64(want) {
					t.Fatalf("stop=%d providers=%d grants=%d execution=%v window=%+v open=%d", observed, reviews, grants, execErr, d.Review, d.Open)
				}
				return
			}
			if name == "review_denied" || name == "panel_denied" || name == "review_stale" || name == "panel_stale" {
				err = f.executor.Execute(ctx, f.prep)
				d, readErr := ledger.ReadBudget(ctx, loc)
				fingerprintMust(t, readErr)
				if reviews != 0 || grants != 1 || d.Open != 0 || d.Review.Reserved != 0 || d.Review.Used != 0 {
					t.Fatalf("denied effect calls=%d grants=%d err=%v budget=%+v", reviews, grants, err, d)
				}
				return
			}
			if name == "single_protocol_exhausted" || name == "panel_aborted" {
				fingerprintMust(t, f.executor.Execute(ctx, f.prep))
				d, err := ledger.ReadBudget(ctx, loc)
				fingerprintMust(t, err)
				if reviews != 3 || grants != 3 || d.Open != 0 || d.Review.Reserved != 0 || d.Review.Used != 0 || d.Review.Total != 0 {
					t.Fatalf("incomplete review: %d calls, %d checks, %+v", reviews, grants, d)
				}
				return
			}
			stopped := f.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
			after, err := ledger.ReadBudget(ctx, loc)
			fingerprintMust(t, err)
			want := 2 + len(policy.Members)/2
			if cross {
				want = 6
			}
			if reviews != want || grants != reviews || after.Open != 0 || after.Review.Used != 1 || after.Review.Total != 1 {
				t.Fatalf("calls=%d grants=%d %+v", reviews, grants, after)
			}
			if name == "repair_source" {
				if stopped.Product == nil {
					t.Fatal("missing reviewed product")
				}
				submit := func(key ports.RequestKey, expected *ports.AcceptanceBinding) error {
					_, err := f.store.AppendInput(ctx, row.Summary.Task, "fixture", ports.OriginCLI, ports.InputAddRequest{
						Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: loc.Local}, Key: &key}, Text: "Repair the reviewed product", ExpectedProduct: expected,
					})
					return err
				}
				fingerprintMust(t, submit("ordinary", nil))
				ordinary, err := ledger.ReadBudget(ctx, loc)
				fingerprintMust(t, err)
				if ordinary.Review != after.Review {
					t.Fatal("ordinary input reset the review allowance")
				}
				selected := ports.AcceptanceBinding{RunID: stopped.Product.Run.RunID, ProductID: stopped.Product.ID}
				fingerprintMust(t, submit("standalone", &selected))
				repaired, err := ledger.ReadBudget(ctx, loc)
				fingerprintMust(t, err)
				if repaired.Review.Used != 0 || repaired.Review.Total != 1 || repaired.Review.Series == after.Review.Series {
					t.Fatalf("verified work order failed to open a new review series: %+v", repaired)
				}
				return
			}
			pending, err := f.store.Questions(ctx, &loc.Local, nil)
			fingerprintMust(t, err)
			if len(pending) != 1 || pending[0].Kind != ports.ReviewBudgetQuestion {
				t.Fatal("missing approval")
			}
			if name == "single" {
				// STOP supersedes the open question, not the exhausted series.
				// With no continuation reference the next attempt must ask again
				// before dispatch and the answer still belongs to the old verdict.
				req := ports.StopRequest{TaskID: loc.Local, ExpectedRun: &f.prep.RunID}
				_, err = f.store.RequestStop(ctx, req)
				fingerprintMust(t, err)
				fingerprintMust(t, f.store.SettleStop(ctx, req, ports.ProcessExited))
				before := pending[0].ID
				f.prepare(t, ports.RunResume)
				f.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
				if reviews != want || f.calls != 1 {
					t.Fatalf("review limit crossed before approval, workers=%d reviews=%d", f.calls, reviews)
				}
				open := "open"
				pending, err = f.store.Questions(ctx, &loc.Local, &open)
				fingerprintMust(t, err)
				if len(pending) != 1 || pending[0].ID == before || pending[0].RunID == nil || *pending[0].RunID != f.prep.RunID {
					t.Fatalf("missing pre-dispatch question %+v", pending)
				}
			}
			_, err = f.store.RecordAnswer(ctx, loc.Local, ports.AnswerRequest{QuestionID: pending[0].ID, Answer: "3", Actor: ports.Caller{Authority: ports.LocalAuthority, Principal: "operator", Origin: ports.OriginCLI}})
			fingerprintMust(t, err)
			approved, err := ledger.ReadBudget(ctx, loc)
			fingerprintMust(t, err)
			if approved.Pending != 3 || approved.Review.Limit != 1 {
				t.Fatal(approved)
			}
			if cross {
				src, err := f.store.ReadTakeoverSource(ctx, f.prep.Task)
				fingerprintMust(t, err)
				calls := make(map[ports.ReviewPhase]int)
				for _, p := range src.Inventory {
					if p.Role == "reviewer" {
						if p.Member == "" || p.Input != src.Evidence.Binding.InputDigest || p.Product != src.Evidence.Binding.Product {
							t.Fatalf("unbound panel participant %+v", p)
						}
						calls[ports.ReviewPhase(p.Phase)]++
					}
				}
				if calls[ports.ReviewInitial] != 3 || calls[ports.ReviewResponse] != 3 {
					t.Fatalf("lost a panel member, format retry or cross response: %+v", calls)
				}
			}
			f.prepare(t, ports.RunResume)
			f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
				if req.Prompt == "" {
					t.Fatal("missing successor contract")
				}
				if strings.Contains(req.Prompt, oldFix) {
					t.Fatal("budget-only resume forwarded a prior finding")
				}
				return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, NextStep: "granted resume"}
			})
			f.run(t, "blocked", "WORKER_BLOCKED")
			credited, err := ledger.ReadBudget(ctx, loc)
			fingerprintMust(t, err)
			if credited.Pending != 0 || credited.Approved != 3 || credited.Review.Used != 1 || credited.Review.Limit != 4 || credited.Open != 0 {
				t.Fatal(credited)
			}
		})
	}
}

// Keep legacy branch evidence exactly as written by the normal executor, then
// bootstrap a ledger using only the sealed inventory. In particular the
// failure receipts, validation retries and panel calls are not budget events.
func TestSuccessorImportProviderHistory(t *testing.T) {
	for _, name := range []string{"failed_check", "single_retry", "panel_retry", "panel_interrupted", "protocol_exhausted", "acpx_protocol_exhausted"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			provider := ports.ProviderCodex
			if name == "acpx_protocol_exhausted" {
				provider = ports.ProviderACPX
			}
			f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				if name == "failed_check" {
					return processResult(1, "--- FAIL: TestOne (0.01s)\nFAIL example.org/fixture 0.1s\n"), nil
				}
				return processResult(0, ""), nil
			}), func(spec, worker map[string]any) {
				if name == "failed_check" {
					worker["acceptance"] = append(worker["acceptance"].([]map[string]any),
						map[string]any{"id": "second", "kind": "command", "description": "fixture behavior 2", "checks": [][]string{{"fixture-check"}}})
					return
				}
				agent := map[string]any{"kind": provider}
				cfg := map[string]any{"max_review_rounds": 1}
				if name == "panel_retry" || name == "panel_interrupted" {
					cfg["members"] = []any{map[string]any{"id": "first", "agent": agent}, map[string]any{"id": "second", "agent": agent}}
				} else {
					cfg["agent"] = agent
				}
				spec["reviewer"] = cfg
			})
			calls := 0
			f.executor.ACP = f.store
			f.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{provider: fingerprintReview(func() ports.ReviewResult {
				calls++
				if calls == 1 || name == "protocol_exhausted" || name == "panel_interrupted" {
					return ports.ReviewResult{Code: "INVALID_PROTOCOL"}
				}
				return ports.ReviewResult{OK: true, Code: "OK", Verdict: successorReviewVerdict("repair")}
			})}
			executeBeforeAdmission(t, f)
			loc, err := task.ExecutionLocation(f.prep.Task, "fixture")
			fingerprintMust(t, err)
			head := ports.BudgetHead{Location: loc, Contract: f.prep.Frozen.Digest, Fence: 1}

			pending, err := f.store.Questions(ctx, &f.prep.Task.ID, nil)
			fingerprintMust(t, err)
			if len(pending) > 0 {
				if _, err = f.store.ReadTakeoverSource(ctx, f.prep.Task); err == nil {
					t.Fatal("open question admitted")
				}
				_, err = f.store.RecordAnswer(ctx, f.prep.Task.ID, ports.AnswerRequest{QuestionID: pending[0].ID, Answer: "3", Actor: ports.Caller{Authority: ports.LocalAuthority, Principal: "operator", Origin: ports.OriginCLI}})
				fingerprintMust(t, err)
			}
			src, err := f.store.ReadTakeoverSource(ctx, f.prep.Task)
			if err != nil {
				snapshot, readErr := f.store.ReadStallSnapshot(ctx, f.prep.Task, nil)
				fingerprintMust(t, readErr)
				t.Fatalf("read source: %v; binding %+v execution %v, missing %+v, uncertainty %s, question %+v", err, snapshot.Facts.Binding, snapshot.Execution.State, snapshot.Facts.Missing, snapshot.Facts.Uncertainty, snapshot.Facts.Question)
			}
			snap := src.Snapshot
			if len(pending) > 0 && !slices.ContainsFunc(src.Evidence.References, func(r task.SourceRef) bool { return r.Field == "findings[0].required_fix" }) {
				t.Fatal("missing unresolved review finding")
			}
			if src.Evidence.Product == nil || src.Evidence.Product.Dispatch != src.Evidence.Binding.Dispatch || len(src.Inventory) == 0 ||
				!slices.ContainsFunc(src.Evidence.References, func(r task.SourceRef) bool { return r.Kind == "diff_ref" && r.Event == src.Evidence.Product.Dispatch }) {
				t.Fatalf("missing producer: %+v", src.Evidence)
			}
			if name == "failed_check" {
				view, err := presentation.StallView(f.prep.Task, task.StallObservation{Facts: snap.Facts, Checks: snap.Checks, Goal: snap.Objective}, nil)
				fingerprintMust(t, err)
				e := src.Evidence
				e.Identity, e.Policy, e.Version.Budget = successor.Digest("identity"), successor.Digest("policy"), successor.Digest("budget")
				i := slices.IndexFunc(e.References, func(r task.SourceRef) bool { return r.Kind == "failed_criterion" })
				if i < 0 {
					t.Fatal("missing criterion")
				}
				var failures []task.SourceRef
				for _, r := range e.References {
					if r.Kind == "failed_criterion" && r.Event == e.References[i].Event {
						failures = append(failures, r)
					}
				}
				if len(failures) != 2 || failures[0].Field == failures[1].Field || failures[0].Content == failures[1].Content {
					t.Fatal("single failure field was broadened", failures)
				}
				item := task.HandoffSelection{Ref: e.References[i], Recipient: "author", Role: "author", ApprovedBy: "owner", Projection: successor.Digest("behavior"), Permission: successor.Digest("permission")}
				seal, err := task.BindSource(snap.Facts, e, view, []task.HandoffSelection{item, item})
				if err != nil {
					t.Fatalf("bind native source: %v %+v, gaps %+v", err, e.Binding, snap.Facts.Missing)
				}
				var frozen task.TakeoverSource
				fingerprintMust(t, json.Unmarshal(seal.Document, &frozen))
				if len(frozen.Handoff) != 1 || frozen.Handoff[0] != item || frozen.Handoff[0].Ref == failures[1] {
					t.Fatal("wrong selection")
				}
				if !slices.ContainsFunc(e.References, func(r task.SourceRef) bool { return r.Kind == "failed_command" }) {
					t.Fatal("missing command reference")
				}
				target := loc
				target.Key.Task, target.Local = "new", "new"
				recipient := ports.RoleGrant{Site: target.Site, ParticipantSlot: ports.ParticipantSlot{Role: item.Role}}
				revoked := false
				reader := sqlite.HandoffAccess{Store: f.store, Origin: f.prep.Task, Policy: func(_ context.Context, dst ports.ExecutionLocation, actual ports.RoleGrant, selection task.HandoffSelection, value string) (ports.SHA256, string, error) {
					if revoked || dst != target || !reflect.DeepEqual(actual, recipient) || selection != item {
						return "", "", errors.New("denied")
					}
					return item.Permission, value, nil
				}}
				content, grant, leaf, err := reader.AuthorizedLeaf(ctx, target, recipient, item)
				fingerprintMust(t, err)
				if content != item.Ref.Content || grant != item.Permission || leaf != "behavior" {
					t.Fatal("unexpected field")
				}
				moved := target
				moved.Key.Task, moved.Local = "other", "other"
				if _, _, _, err = reader.AuthorizedLeaf(ctx, moved, recipient, item); err == nil {
					t.Fatal("target changed")
				}
				other := recipient
				other.Member = "other"
				if _, _, _, err = reader.AuthorizedLeaf(ctx, target, other, item); err == nil {
					t.Fatal("recipient changed")
				}
				revoked = true
				if _, _, _, err = reader.AuthorizedLeaf(ctx, target, recipient, item); err == nil {
					t.Fatal("revoked grant reused")
				}
			}

			fingerprintMust(t, err)
			history, err := f.store.ReadBudgetHistory(ctx, head, snap.Version)
			fingerprintMust(t, err)
			sealed, err := f.store.SuccessorBudgets().SeedBudget(ctx, history)
			fingerprintMust(t, err)
			if sealed.Open != 0 || sealed.Execution.Total != 0 {
				t.Fatal(sealed)
			}
			if name == "failed_check" {
				if sealed.Verification.Used != 2 || sealed.Verification.Total != 2 || f.calls != 2 {
					t.Fatal(sealed)
				}
			} else if name == "protocol_exhausted" || name == "panel_interrupted" || name == "acpx_protocol_exhausted" {
				want := 3
				if provider == ports.ProviderACPX {
					want = 1
				}
				if calls != want || sealed.Review.Used != 0 || sealed.Review.Total != 0 || sealed.Review.Reserved != 0 {
					t.Fatal(calls, sealed)
				}
			} else if calls != 2+len(sealed.Policy.Members)/2 || sealed.Review.Used != 1 || sealed.Review.Total != 1 || sealed.Pending != 3 {
				t.Fatal(calls, sealed)
			}
		})
	}
}

func executeBeforeAdmission(t *testing.T, f *fingerprintFixture) {
	t.Helper()
	ctx := t.Context()
	row, err := f.store.Run(ctx, f.prep.RunID)
	fingerprintMust(t, err)
	identity, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
	fingerprintMust(t, err)
	f.prep.LaunchToken = successor.Digest(string(f.prep.RunID))
	fingerprintMust(t, f.store.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: row.Binding, Spec: f.prep.Frozen.Digest, Token: f.prep.LaunchToken, Launcher: identity}))
	fingerprintMust(t, f.store.MarkRunStarted(ctx, ports.RunClaim{TaskID: f.prep.Task.ID, RunID: f.prep.RunID, LaunchToken: f.prep.LaunchToken, Identity: identity}))
	fingerprintMust(t, f.executor.Execute(ctx, f.prep))
}

func TestSuccessorImportEnvironmentAndGuardrail(t *testing.T) {
	for _, name := range []string{"host_recheck", "guardrail", "observe"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var check ports.Exec
			policy := ports.VerificationFingerprintV1
			if name == "observe" {
				policy = ""
			}
			if name != "host_recheck" {
				check = fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					if name == "guardrail" {
						t.Fatal("preflight violation reached checks")
					}
					return processResult(1, "--- FAIL: TestOne (0.1s)\nFAIL example.org/fixture 0.1s\n"), nil
				})
			}
			f := newFingerprintFixture(t, 3, policy, check, func(spec, _ map[string]any) {
				if name == "guardrail" {
					spec["guardrails"] = map[string]any{"protected_paths": []string{"example.txt"}}
				}
			})
			executeBeforeAdmission(t, f)
			if name == "host_recheck" {
				for range 2 {
					f.prepare(t, ports.RunRecheck)
					executeBeforeAdmission(t, f)
				}
				seal, err := f.store.ReadTakeoverSource(ctx, f.prep.Task)
				fingerprintMust(t, err)
				p := seal.Evidence.Product
				if p == nil || p.Producer == f.prep.RunID || p.Attempt != 1 || p.Dispatch == 0 ||
					!slices.ContainsFunc(seal.Inventory, func(c ports.Participation) bool {
						return c.Role == "author" && c.Run == p.Producer && c.Dispatch == p.Dispatch &&
							c.Product == p.ID && c.Input == seal.Evidence.Binding.InputDigest && c.Config == seal.Evidence.Spec
					}) {
					t.Fatalf("missing original producer %+v", p)
				}
			}
			native := f.ledger(t)
			if len(native.Issues) != 1 {
				t.Fatal(native)
			}
			loc, err := task.ExecutionLocation(f.prep.Task, "fixture")
			fingerprintMust(t, err)
			head := ports.BudgetHead{Location: loc, Contract: f.prep.Frozen.Digest, Fence: 1}
			snap, err := f.store.ReadStallSnapshot(ctx, f.prep.Task, nil)
			fingerprintMust(t, err)
			h, err := f.store.ReadBudgetHistory(ctx, head, snap.Version)
			fingerprintMust(t, err)
			ledger := f.store.SuccessorBudgets()
			d, err := ledger.SeedBudget(ctx, h)
			fingerprintMust(t, err)
			used, err := ledger.BudgetIssueUsage(ctx, loc, native.Issues[0].VerificationIssueKey)
			fingerprintMust(t, err)
			expected, credits, rechecks := 2, 1, 0
			if name == "host_recheck" {
				expected, credits, rechecks = 0, 0, 2
			}
			if name == "observe" {
				expected, credits = 3, 2
			}
			if d.Open != 0 || d.Verification.Total != int64(expected) || used.AutoReworks != credits || used.EnvironmentRechecks != rechecks ||
				native.Issues[0].AutoReworks != credits || native.Issues[0].EnvironmentRechecks != rechecks {
				t.Fatalf("native %+v, usage %+v, budget %+v", native.Issues[0], used, d)
			}
		})
	}
}

func TestSuccessorImportMixedAndVerificationOnly(t *testing.T) {
	for _, name := range []string{"mixed", "verification_only"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			check := fingerprintCheck(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				if r.Argv[0] == "host-check" {
					return ports.ProcessResult{Cleanup: ports.ProcessAbsent, Code: ports.ErrCheckToolMissing}, nil
				}
				return processResult(1, "--- FAIL: TestOne (0.1s)\nFAIL example.org/fixture 0.1s\n"), nil
			})
			f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, check, func(_ map[string]any, worker map[string]any) {
				if name == "mixed" {
					worker["acceptance"] = append(worker["acceptance"].([]map[string]any),
						map[string]any{"id": "host", "kind": "command", "description": "fixture environment", "checks": [][]string{{"host-check"}}})
				}
			})
			executeBeforeAdmission(t, f)
			used, total := 0, int64(0)
			if name == "verification_only" {
				f.prepare(t, ports.RunRecheck)
				executeBeforeAdmission(t, f)
				// Two implementation failures spend retry allowance. The
				// verification-only failure contributes to the audit total.
				used, total = 2, 3
			}
			native := f.ledger(t)
			if native.Latest == nil || native.Latest.RepairAuthorized || name == "mixed" && (len(native.Latest.Issues) != 2 || native.Latest.Action != "host_recheck") {
				t.Fatalf("incorrect failure path: %+v", native.Latest)
			}
			loc, err := task.ExecutionLocation(f.prep.Task, "fixture")
			fingerprintMust(t, err)
			head := ports.BudgetHead{Location: loc, Contract: f.prep.Frozen.Digest, Fence: 1}
			snap, err := f.store.ReadStallSnapshot(ctx, f.prep.Task, nil)
			fingerprintMust(t, err)
			d, err := f.store.SeedCurrentBudget(ctx, head, snap.Version)
			fingerprintMust(t, err)
			if d.Open != 0 || d.Verification.Used != used || d.Verification.Total != total || d.Verification.Reserved != 0 {
				t.Fatalf("wrong charge %+v", d.Verification)
			}
			for _, issue := range native.Issues {
				used, err := f.store.SuccessorBudgets().BudgetIssueUsage(ctx, loc, issue.VerificationIssueKey)
				fingerprintMust(t, err)
				if used.AutoReworks != issue.AutoReworks {
					t.Fatalf("wrong history %+v, native %+v", used, issue)
				}
			}
		})
	}
}

func TestSuccessorImportCheckDiagnostic(t *testing.T) {
	ctx := t.Context()
	f := newFingerprintFixture(t, 2, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		fingerprintMust(t, os.WriteFile(filepath.Join(r.Directory, "protected.txt"), []byte("check output"), 0600))
		return processResult(0, ""), nil
	}), func(spec, _ map[string]any) {
		spec["guardrails"] = map[string]any{"protected_paths": []string{"protected.txt"}}
	})
	executeBeforeAdmission(t, f)
	last := f.ledger(t).Latest
	if last == nil || last.Dispatch == nil || last.Guardrail != nil || last.RepairAuthorized ||
		len(last.Issues) != 1 || last.Issues[0].Code != ports.ErrGuardrailViolation {
		t.Fatalf("expected one check batch failure, got %+v", last)
	}
	loc, err := task.ExecutionLocation(f.prep.Task, "fixture")
	fingerprintMust(t, err)
	head := ports.BudgetHead{Location: loc, Contract: f.prep.Frozen.Digest, Fence: 1}
	snap, err := f.store.ReadStallSnapshot(ctx, f.prep.Task, nil)
	fingerprintMust(t, err)
	d, err := f.store.SeedCurrentBudget(ctx, head, snap.Version)
	fingerprintMust(t, err)
	if d.Open != 0 || d.Verification.Used != 0 || d.Verification.Total != 0 || d.Verification.Reserved != 0 {
		t.Fatalf("batch diagnostic charged a second action: %+v", d)
	}
}

func TestSuccessorImportTransportBackoff(t *testing.T) {
	for _, name := range []string{"retry", "terminal"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newFingerprintFixture(t, 2, ports.VerificationFingerprintV1, nil)
			calls := 0
			f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(ports.WorkerRequest) ports.WorkerResult {
				calls++
				if calls == 1 || name == "terminal" {
					return ports.WorkerResult{Metadata: ports.JSONDocument(`{"failure":{"phase":"pre_execution","category":"network","execution":"none","side_effects":"none","code":"TRANSPORT","retry_after_seconds":0}}`)}
				}
				if calls == 2 {
					return ports.WorkerResult{Reported: true, Status: ports.WorkerFailed, Summary: "ordinary execution failure"}
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, NextStep: "inspect"}
			})
			executeBeforeAdmission(t, f)
			loc, err := task.ExecutionLocation(f.prep.Task, "fixture")
			fingerprintMust(t, err)
			head := ports.BudgetHead{Location: loc, Contract: f.prep.Frozen.Digest, Fence: 1}
			snap, err := f.store.ReadStallSnapshot(ctx, f.prep.Task, nil)
			fingerprintMust(t, err)
			d, err := f.store.SeedCurrentBudget(ctx, head, snap.Version)
			fingerprintMust(t, err)
			want := 1
			if name == "terminal" {
				want = 0
			}
			if calls != 2+want || d.Execution.Used != want || d.Execution.Total != int64(want) || d.Open != 0 || d.Execution.Reserved != 0 {
				t.Fatalf("calls=%d execution=%+v open=%d", calls, d.Execution, d.Open)
			}
		})
	}
}

// Inject STOP on either side of issue and claim, using the real journal.
// Losing the acknowledgement after claim must keep the unknown effect fenced.
type stopWorkerHost struct {
	*sqlite.Local
	at   string
	stop func()
}

func (s stopWorkerHost) IssueBudgetEffect(ctx context.Context, b ports.RunBinding, run ports.BudgetRun, stage ports.BudgetStage, id ports.EventID) (ports.BudgetDelivery, error) {
	if s.at == "stop_before_issue" {
		s.stop()
	}
	msg, err := s.Local.IssueBudgetEffect(ctx, b, run, stage, id)
	if s.at == "stop_after_issue" && err == nil {
		s.stop()
	}
	return msg, err
}

func (s stopWorkerHost) ClaimBudgetEffect(ctx context.Context, b ports.RunBinding, m ports.BudgetDelivery) (bool, error) {
	if s.at == "stop_before_claim" {
		s.stop()
	}
	ok, err := s.Local.ClaimBudgetEffect(ctx, b, m)
	if s.at == "stop_after_claim" && ok && err == nil {
		s.stop()
		return false, contract.Error(ports.ErrStopped, nil)
	}
	return ok, err
}

func TestSuccessorLastFailureAndDispatchGrant(t *testing.T) {
	for _, name := range []string{"stop_before_issue", "stop_after_issue", "stop_before_claim", "stop_after_claim", "revoke", "stale", "execution_exhausted", "transport_backoff", "waiting_input", "worker_blocked"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			attempts := 1
			if name == "transport_backoff" {
				attempts = 2
			}
			f := newFingerprintFixture(t, attempts, ports.VerificationFingerprintV1, nil)
			f.executor.Control = f.store
			f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(ports.WorkerRequest) ports.WorkerResult {
				return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, NextStep: "initial"}
			})
			row := f.run(t, "blocked", "WORKER_BLOCKED")
			loc, err := task.ExecutionLocation(row.Summary.Task, "fixture")
			fingerprintMust(t, err)
			head := ports.BudgetHead{Location: loc, Contract: row.Spec.Digest, Fence: 1}
			policy, err := task.SuccessorBudgetPolicy(row.Spec, row.Reviewer)
			fingerprintMust(t, err)
			ledger := f.store.SuccessorBudgets()
			_, err = ledger.SeedBudget(ctx, successor.History(t, head, policy))
			fingerprintMust(t, err)
			calls, checks := 0, 0
			f.executor.RecheckExecutionGrant = func(_ context.Context, b ports.BudgetRun, stage ports.BudgetStage, member string, digest ports.SHA256) error {
				checks++
				if name == "stale" {
					return contract.Error(ports.ErrStaleRequest, nil)
				}
				if name == "revoke" {
					return contract.Error(ports.ErrForbidden, nil)
				}
				return nil
			}
			f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
				calls++
				if name == "waiting_input" {
					return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "Which fixture?"}
				}
				if name == "worker_blocked" {
					return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, NextStep: "inspect"}
				}
				if name == "transport_backoff" && calls == 1 {
					return ports.WorkerResult{Metadata: ports.JSONDocument(`{"failure":{"phase":"pre_execution","category":"network","execution":"none","side_effects":"none","code":"TRANSPORT","retry_after_seconds":0}}`)}
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerFailed, Summary: "ordinary execution failure"}
			})
			f.prepare(t, ports.RunResume)
			stopped := 0
			if strings.HasPrefix(name, "stop_") {
				f.executor.Runs = stopWorkerHost{Local: f.store, at: name, stop: func() {
					stopped++
					_, err := f.store.RequestStop(ctx, ports.StopRequest{TaskID: f.prep.Task.ID, ExpectedRun: &f.prep.RunID})
					fingerprintMust(t, err)
				}}
			}
			execErr := f.executor.Execute(ctx, f.prep)
			status, err := ledger.ReadBudget(ctx, loc)
			fingerprintMust(t, err)
			if strings.HasPrefix(name, "stop_") {
				now, err := f.store.Task(ctx, f.prep.Task.ID)
				fingerprintMust(t, err)
				if stopped != 1 || calls != 0 || status.Execution.Total != 0 {
					t.Fatalf("STOP=%d calls=%d charged=%d", stopped, calls, status.Execution.Total)
				}
				if name == "stop_after_claim" {
					if now.Summary.State != "blocked" || now.Summary.Blocker == nil || *now.Summary.Blocker != ports.ErrExecutionUnknown || status.Open != 1 || status.Execution.Reserved != 1 {
						t.Fatal("lost claim released", now.Summary.State, status.Open, execErr)
					}
				} else if now.Summary.State != "stopped" || status.Open != 0 || status.Execution.Reserved != 0 || status.Uncertain != 0 {
					t.Fatalf("state=%s open=%d reserved=%d err=%v", now.Summary.State, status.Open, status.Execution.Reserved, execErr)
				}
				return
			}
			fingerprintMust(t, execErr)
			if status.Open != 0 || status.Execution.Reserved != 0 || status.Uncertain != 0 {
				t.Fatal(status)
			}
			if name == "revoke" || name == "stale" {
				if calls != 0 || checks != 1 || status.Execution.Total != 0 {
					t.Fatal("revoked provider called", calls, checks, status)
				}
				return
			}
			if name == "waiting_input" || name == "worker_blocked" {
				if calls != 1 || checks != 1 || status.Execution.Used != 0 || status.Execution.Total != 0 {
					t.Fatalf("non-failure charged %+v", status)
				}
				return
			}
			expected := attempts
			if name == "transport_backoff" {
				expected++
			}
			if calls != expected || checks != expected || status.Execution.Used != attempts || status.Execution.Total != int64(attempts) {
				t.Fatal(calls, checks, status)
			}
			f.prepare(t, ports.RunResume)
			f.run(t, "blocked", "WORKER_FAILED")
			if calls != expected || checks != expected {
				t.Fatal("provider invoked past the inherited execution limit")
			}
			if name == "execution_exhausted" {
				src, err := f.store.ReadTakeoverSource(ctx, f.prep.Task)
				fingerprintMust(t, err)
				s := src.Snapshot
				if src.Evidence.NoDispatchProof <= 0 || s.Facts.Binding.Dispatch != 0 || len(src.Inventory) == 0 {
					t.Fatal("missing settlement or earlier dispatch history")
				}
				view, err := presentation.StallView(f.prep.Task, task.StallObservation{Facts: s.Facts, Checks: s.Checks, Goal: s.Objective}, nil)
				fingerprintMust(t, err)
				e := src.Evidence
				e.Identity, e.Policy, e.Version.Budget = successor.Digest("identity"), successor.Digest("policy"), status.Cursor
				_, err = task.BindSource(s.Facts, e, view, nil)
				fingerprintMust(t, err)
			}
		})
	}
}
