package integrationtests

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestPanelsCrossMalformedResponseFailsClosed(t *testing.T) {
	for _, mode := range []string{"duplicate", "missing", "invented", "blank", "revised", "stop", "mutation"} {
		t.Run(mode, func(t *testing.T) {
			r := newReviewRegression(t, regressionGroup(true), nil)
			var calls []string
			dirs := map[string]bool{}
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				member := *req.Binding.MemberID
				calls = append(calls, string(req.Binding.Phase)+"/"+member)
				dirs[req.RuntimeDir] = true
				if req.Binding.Phase == ports.ReviewInitial {
					f := regressionFinding(member + "-finding")
					f.Severity = "major"
					return regressionVerdict("approve", f)
				}
				if member == "first" {
					return panelResponse(regressionVerdict("approve"), "agree", "second-finding")
				}
				v := panelResponse(regressionVerdict("approve"), "agree", "first-finding")
				switch mode {
				case "duplicate":
					v.Responses = append(v.Responses, v.Responses[0])
				case "missing":
					v.Responses = nil
				case "invented":
					v.Responses[0].FindingID = "invented"
				case "blank":
					v.Responses[0].Rationale = " "
				case "revised":
					v.Verdict.Verdict = "request_changes"
				case "stop":
					c := ports.ProcessIdentity{PID: 813, Birth: "fixture-response-child"}
					must(t, req.Hooks.Exec.Started(ports.ProcessGroup{Leader: c, PGID: c.PID}))
					r.process.disposition = ports.ProcessAbsent
					_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					must(t, err)
				case "mutation":
					must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte("response mutation"), 0600))
				}
				return v
			}
			wantCalls, state, reason := 6, ports.TaskState("blocked"), ports.ErrorCode("INVALID_PROTOCOL")
			if mode == "stop" {
				wantCalls, state, reason = 4, "stopped", ports.ErrStopped
			} else if mode == "mutation" {
				wantCalls, reason = 4, "MUTATION_VIOLATION"
			}
			r.run(t, state, reason)
			view, _ := panelStatus(t, r)
			if len(calls) != wantCalls || len(dirs) != wantCalls || view.Approved || view.State != "incomplete" ||
				view.Initial != 2 || view.Responses != 1 || panelGroup(t, r).Verdict != nil {
				t.Fatalf("invalid cross response acquired approval or lost partial evidence: %v %+v", calls, view)
			}
			if mode == "mutation" {
				// Restore the reviewer-mutated path before rechecking the original
				// candidate. The earlier invalid review must remain unusable.
				must(t, os.WriteFile(filepath.Join(r.prep.Worktree.Path, "app.py"), []byte("# turn 1"), 0600))
			}
			r.prep.ChecksOnly = true
			r.prepareRecheck(t)
			r.run(t, "blocked", "REVIEW_REQUIRED")
		})
	}
}

func panelsCheckChildApproval(t *testing.T, r *reviewRegression, approved bool) {
	t.Helper()
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	binding := row.Summary.Task
	binding.Kind, binding.ParentID, binding.Generation = ports.ChildTask, new(taskTwo), new(ports.Generation(0))
	ex := ports.ChildExecution{Parent: taskTwo, Child: ports.ChildSnapshot{Task: binding}, Frozen: row.Spec}
	b := parent.LocalBackend{Store: r.store, Git: r.engine.Worktrees.(*gitops.Repository), Runtime: historicalChildRuntime{store: r.store}}
	// Present the product as a generation-zero child at the real workflow gate.
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='child_task' WHERE id=?", taskOne)
	report, err := b.QueryChild(r.ctx, ex)
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='cli' WHERE id=?", taskOne)
	must(t, err)
	if approved {
		if report.State != "verified" || report.Product == nil || row.Product == nil || report.Product.ID != row.Product.ID {
			t.Fatalf("current independent checks and review did not verify the child product: %+v", report)
		}
	} else {
		public := decode[struct{ Error ports.ErrorCode }](t, report.Document)
		if report.State != "blocked" || report.Product != nil || public.Error != ports.ErrChecksRequired {
			t.Fatalf("incomplete review authorized workflow product: %+v", report)
		}
	}
}

func TestPanelsChecksOnlyAndWorkflowApprovalShareEvidence(t *testing.T) {
	for _, kind := range []string{"single", "ordinary", "cross"} {
		t.Run(kind, func(t *testing.T) {
			cfg := map[string]any{"agent": map[string]string{"kind": "codex"}}
			if kind != "single" {
				cfg = regressionGroup(kind == "cross")
			}
			r := newReviewRegression(t, cfg, nil)
			r.run(t, "completed", "")
			original := r.prep.RunID
			group := int64(0)
			if kind != "single" {
				group = panelGroup(t, r).ID
			}
			r.prep.ChecksOnly = true
			r.prepareRecheck(t)
			r.run(t, "completed", "")
			if r.prep.RunID == original {
				t.Fatal("checks-only recheck did not create distinct verification provenance")
			}
			panelsCheckChildApproval(t, r, true)
			switch kind {
			case "single":
				fixtureSQL(t, r.localFixture, "UPDATE runs SET outcome='stopped' WHERE id=?", original)
			case "ordinary":
				fixtureSQL(t, r.localFixture, "DELETE FROM review_members WHERE group_id=? AND position=0", group)
			case "cross":
				fixtureSQL(t, r.localFixture, "UPDATE review_responses SET receipt_json='{}' WHERE group_id=? AND member_id='second'", group)
				view, _ := panelStatus(t, r)
				if view.Approved {
					t.Fatal("malformed cross receipt left status approval usable")
				}
				panelsCheckChildApproval(t, r, false)
				fixtureSQL(t, r.localFixture, "DELETE FROM review_responses WHERE group_id=? AND member_id='second'", group)
				view, _ = panelStatus(t, r)
				if view.Approved {
					t.Fatal("missing cross receipt left status approval usable")
				}
			}
			panelsCheckChildApproval(t, r, false)
			r.prepareRecheck(t)
			blocked := r.run(t, "blocked", "REVIEW_REQUIRED")
			if kind == "cross" {
				r.prepareRecheck(t)
				identity, err := r.process.Identify(r.ctx, os.Getpid())
				must(t, err)
				run, err := r.store.ClaimRun(r.ctx, ports.RunClaim{TaskID: taskOne, RunID: r.prep.RunID, Identity: identity})
				must(t, err)
				run.Binding.Attempt = 1
				in, err := r.store.FreezeInputs(r.ctx, run.Binding)
				must(t, err)
				row, err := r.store.Task(r.ctx, taskOne)
				must(t, err)
				p := *blocked.Product
				p.Run = run.Binding
				_, err = r.store.SettleRun(r.ctx, ports.RunOutcome{Run: run.Binding,
					ExpectedRevision: row.Revision, ExpectedInputs: in, State: "completed", Product: &p})
				requireCode(t, err, ports.ErrInvalidEvidence)
			}
		})
	}
}

func TestPanelsInterruptedReviewRequiresRecoveryAndRestartsAllTurns(t *testing.T) {
	for _, mode := range []string{"ordinary", "cross", "recheck"} {
		t.Run(mode, func(t *testing.T) {
			cross := mode == "cross"
			r := newReviewRegression(t, regressionGroup(cross), nil)
			usePanelsLauncher(r)
			if mode == "recheck" {
				r.run(t, "completed", "")
				r.prepareRecheck(t)
			}
			old := r.prep.RunID
			halt := new(int)
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				if *req.Binding.MemberID == "second" && (req.Binding.Phase == ports.ReviewResponse || !cross) {
					panic(halt)
				}
				result := regressionVerdict("approve")
				result.SessionID = new("old-private-session-" + *req.Binding.MemberID)
				return result
			}
			func() {
				defer func() {
					if recovered := recover(); recovered != halt {
						t.Fatalf("did not reach the synthetic interruption, panic=%v", recovered)
					}
				}()
				if err := r.engine.Execute(r.ctx, r.prep); err != nil {
					t.Fatal(err)
				}
			}()
			r.process.disposition = ports.ProcessAbsent
			view, legacy := panelStatus(t, r)
			if view.State != "incomplete" || view.Approved || cross && view.Responses != 1 ||
				len(legacy) != 0 && string(legacy) != "null" {
				t.Fatalf("interrupted review appears current: %+v %s", view, legacy)
			}
			page, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{})
			must(t, err)
			if len(page.Items) == 0 {
				t.Fatal("missing interrupted review history")
			}
			if mode == "recheck" {
				if len(page.Items) != 2 || decode[struct{ Verdict string }](t, page.Items[0]).Verdict != "approve" {
					t.Fatal("partial recheck erased the previous approved receipt")
				}
			}
			last := decode[panelPublicStatus](t, page.Items[len(page.Items)-1])
			if last.State != "incomplete" {
				t.Fatalf("history obscured owner interruption: %+v", last)
			}
			_, err = r.app.Stopper.Stop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &old})
			must(t, err)
			row, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			run, err := r.store.Run(r.ctx, old)
			must(t, err)
			if row.Summary.State != "blocked" || row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrExecutionUnknown {
				t.Fatalf("STOP erased uncertainty: %+v", row.Summary)
			}
			if mode == "recheck" {
				_, err := r.app.Recheck(r.ctx, auth.LocalCaller(), ports.RecheckRequest{TaskID: taskOne, ChecksOnly: true})
				requireCode(t, err, ports.ErrExecutionUnknown)
			} else {
				_, err := r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Target: ports.TaskTarget{TaskID: taskOne}})
				requireCode(t, err, ports.ErrExecutionUnknown)
			}
			recovery, err := r.store.RecoveryEvidence(r.ctx, taskOne, old)
			must(t, err)
			token := decode[struct {
				Token ports.SHA256 `json:"recovery_token"`
			}](t, recovery).Token
			if token == "" {
				t.Fatalf("missing recovery token: %s", recovery)
			}
			_, err = r.store.RecordRecovery(r.ctx, ports.RecoveryResolution{Run: run.Binding, Token: token,
				Actor: "@local", Evidence: contract.SHA256([]byte("synthetic operator observation"))})
			must(t, err)
			r.process.disposition = ports.ProcessLive
			if mode == "recheck" {
				r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
					t.Fatal("checks-only launched a reviewer")
					return ports.ReviewResult{}
				}
				r.prep.ChecksOnly = true
				r.prepareRecheck(t)
				r.run(t, "blocked", "REVIEW_REQUIRED")
				return
			}
			var turns []string
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				if req.Binding.Run.RunID == old || req.ResumeSessionID != nil {
					t.Fatal("recovery reused interrupted reviewer session/run")
				}
				turns = append(turns, string(req.Binding.Phase)+"/"+*req.Binding.MemberID)
				return regressionVerdict("approve")
			}
			_, err = r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Target: ports.TaskTarget{TaskID: taskOne}, Foreground: true})
			must(t, err)
			done, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			page, err = r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{})
			must(t, err)
			expected := []string{"initial/first", "initial/second"}
			if cross {
				expected = append(expected, "response/first", "response/second")
			}
			if !slices.Equal(turns, expected) || done.Summary.State != "completed" || page.Total == nil || *page.Total != 2 {
				t.Fatalf("recovery did not preserve and restart panel: %v %+v", turns, done.Summary)
			}
		})
	}
}

func TestPanelsACPRequestsShareRoundAndUnknownDeliveryFences(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknown=%v", unknown), func(t *testing.T) {
			cfg := regressionGroup(false)
			members := cfg["members"].([]map[string]any)
			members[0]["agent"] = map[string]string{"kind": "codex_acpx"}
			if !unknown {
				members[1]["agent"] = map[string]string{"kind": "codex_acpx"}
			}
			r := newReviewRegression(t, cfg, nil)
			*fixtureExecutorFields(r.engine).ACP = r.store
			(*fixtureExecutorFields(r.engine).Reviewers)[ports.ProviderACPX] = r.engine.Reviewers[ports.ProviderCodex]
			usePanelsLauncher(r)
			var called []string
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				id := *req.Binding.MemberID
				called = append(called, id)
				acp := req.ACP
				i := ports.ACPIntent{RequestID: ports.RequestID("synthetic-" + id), Binding: req.Binding, Bridge: []byte("{}")}
				must(t, acp.BeginACP(r.ctx, i))
				pid := 815 + len(called)
				g := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: pid, Birth: "fixture-acp"}, PGID: pid}
				launch := fmt.Sprintf("12345678-1234-4234-9234-00000000000%d", len(called))
				must(t, acp.RecordACPLaunch(r.ctx, i, ports.ACPLaunchWitness{LaunchID: launch, Process: g}))
				d := ports.ACPDispatch{Intent: i, LaunchID: launch, Process: g, RecordID: string(i.RequestID),
					Native: []byte(fmt.Sprintf(`{"launch_id":%q,"record_id":%q,"rpc_id":0}`, launch, i.RequestID))}
				must(t, acp.AuthorizeACPDispatch(r.ctx, d))
				delivery, state := "finished", ports.EffectApplied
				if unknown {
					delivery, state = "unknown", ports.EffectUnknown
				}
				must(t, acp.RecordACPReceipt(r.ctx, ports.ACPReceipt{Dispatch: d, State: state, Receipt: []byte(fmt.Sprintf(`{"delivery":%q}`, delivery))}))
				must(t, acp.RecordACPCleanup(r.ctx, i.RequestID, ports.ProcessAbsent, true))
				if unknown {
					return ports.ReviewResult{Code: ports.ErrACPXDeliveryUnknown}
				}
				return regressionVerdict("approve")
			}
			if unknown {
				r.run(t, "blocked", ports.ErrACPXDeliveryUnknown)
				_, err := r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Target: ports.TaskTarget{TaskID: taskOne}})
				requireCode(t, err, ports.ErrACPXDeliveryUnknown)
				requireReply(t, panelsCLI(t, r, "agent", "reviewer", string(taskOne), "--reviewer-id", "first", "--kind", "codex"),
					ports.ErrACPXDeliveryUnknown)
				if !slices.Equal(called, []string{"first"}) || panelGroup(t, r).Verdict != nil {
					t.Fatal("unknown delivery admitted another member")
				}
				return
			}
			r.run(t, "completed", "")
			db := openSQLite(t, r.path)
			defer db.Close()
			rows, err := db.QueryContext(r.ctx, "SELECT member_id,request_id,round FROM acpx_reviews WHERE task_id=? AND run_id=? ORDER BY rowid", taskOne, r.prep.RunID)
			must(t, err)
			defer rows.Close()
			var recordedMembers, requests []string
			for rows.Next() {
				var member, request string
				var round int
				must(t, rows.Scan(&member, &request, &round))
				if round != 1 {
					t.Fatalf("ACP member used a fake review round %d", round)
				}
				recordedMembers, requests = append(recordedMembers, member), append(requests, request)
			}
			must(t, rows.Err())
			if !slices.Equal(recordedMembers, []string{"first", "second"}) || !slices.Equal(requests, []string{"synthetic-first", "synthetic-second"}) {
				t.Fatalf("ACP member request keys collided: %v %v", recordedMembers, requests)
			}
			status, err := r.store.ACPReviewStatus(r.ctx, taskOne, &r.prep.RunID)
			must(t, err)
			if status["member_id"] != "second" {
				t.Fatalf("public ACP status lost last member: %s", status)
			}
		})
	}
}
