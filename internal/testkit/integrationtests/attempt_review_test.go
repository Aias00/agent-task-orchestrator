package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestAttemptReviewWorkbenchAndRecovery(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 3}, nil)
	r.queries.Git = r.engine.Products.(*gitops.Repository)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "config", "diff.suppressBlankEmpty", "true")
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		extra := ""
		if r.workerCalls >= 3 {
			extra = "# inserted heading\n"
		}
		source := fmt.Sprintf("# fixture heading\n%s\n# turn %d\n# fixture tail\n", extra, r.workerCalls)
		must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte(source), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		finding := regressionFinding("F" + fmt.Sprint(req.Binding.Run.Attempt))
		finding.Title += fmt.Sprint(req.Binding.Run.Attempt)
		finding.Evidence = "exception regression fixture\ncause edit changed the condition\nreproduction replay branch\nimpact incorrect result"
		return regressionVerdict("request_changes", finding)
	}
	original := r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	r.prepareRecheck(t)
	recheck := r.prep.RunID
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		if req.Binding.Run.RunID != recheck {
			t.Fatalf("review ran with the wrong run: %+v", req.Binding)
		}
		return regressionVerdict("request_changes", regressionFinding("RECHECK"))
	}
	row := r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	if r.workerCalls != 3 || original.Product == nil || row.Product == nil || row.Product.ID != original.Product.ID ||
		row.Product.Run.RunID != recheck || row.Product.ProducingRun != runOne || row.Product.ProducingAttempt != 3 {
		t.Fatalf("recheck lost producing attempt or verification run: original=%+v rechecked=%+v", original.Product, row.Product)
	}
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	recheckEvents := map[string]ports.EventRef{}
	for _, event := range events {
		if event.Ref.RunID != nil && *event.Ref.RunID == recheck &&
			(event.Kind == "checks_finished" || event.Kind == "review_result_recorded") {
			recheckEvents[event.Kind] = event.Ref
		}
	}
	if len(recheckEvents) != 2 {
		t.Fatalf("recheck did not record independent checks and review: %+v", recheckEvents)
	}
	f := newIssueWorkbench(t, r.localFixture)
	native := application.NativeProjectTasks{Backend: f.app, Authorizer: f.app.Authorization, Queries: f.queries, Commands: f.app}
	f.projects.TeamTasks = application.NativeTeamTasks{NativeProjectTasks: native, Queries: f.queries}
	created := f.call(t, "POST", "/api/v1/issues", "line-review-issue", map[string]any{
		"project_id": f.project.ID, "title": "Line review", "objective": "Review the exact change",
	})
	requireReply(t, created, "")
	issue := decode[ports.Issue](t, created.Data)
	must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		return tx.PutLink(ports.IssueTaskLink{Issue: issue.ID, Control: f.projects.Repository.Control(),
			Root: taskOne, Owner: "fixture", Actor: "fixture", Purpose: "review changes", Primary: true})
	}))
	base := "/api/v1/issues/" + string(issue.ID)
	taskPath := base + "/tasks/" + string(taskOne)
	list := f.call(t, "GET", taskPath+"?operation=evidence&section=attempts&limit=2", "", nil)
	requireReply(t, list, "")
	listed := decode[ports.AttemptList](t, list.Data)
	if len(listed.Items) != 2 || listed.Items[0].Attempt != 3 || listed.Items[1].Attempt != 2 || listed.NextCursor == nil {
		t.Fatalf("missing attempt history: %+v", listed)
	}
	nextPage := f.call(t, "GET", fmt.Sprintf("%s?operation=evidence&section=attempts&limit=2&cursor=%d", taskPath, *listed.NextCursor), "", nil)
	requireReply(t, nextPage, "")
	if got := decode[ports.AttemptList](t, nextPage.Data); len(got.Items) != 1 || got.Items[0].Attempt != 1 || got.NextCursor != nil {
		t.Fatalf("wrong next attempt page: %+v", got)
	}
	diffPath := func(attempt int) string {
		return fmt.Sprintf("%s?operation=diff&run_id=%s&attempt=%d", taskPath, runOne, attempt)
	}
	read := func(attempt int) ports.AttemptDiff {
		t.Helper()
		data := f.call(t, "GET", diffPath(attempt), "", nil)
		requireReply(t, data, "")
		return decode[struct {
			Diff ports.AttemptDiff `json:"attempt_diff"`
		}](t, data.Data).Diff
	}
	old, current := read(2), read(3)
	if old.Gap != "" || len(old.Files) != 1 || old.CurrentProduct != "" ||
		!strings.Contains(old.Files[0].Patch, "-# turn 1\n") || !strings.Contains(old.Files[0].Patch, "+# turn 2\n") ||
		current.Gap != "" || current.CurrentProduct != row.Product.ID || current.CurrentRun != recheck || len(current.Files) != 1 ||
		!strings.Contains(current.Files[0].Patch, "\n \n") {
		t.Fatalf("wrong version bindings: old=%+v current=%+v", old, current)
	}
	evidence := f.call(t, "GET", fmt.Sprintf("/api/v1/tasks/%s/evidence?section=diff&run_id=%s&attempt=2", taskOne, runOne), "", nil)
	requireReply(t, evidence, "")
	if !bytes.Contains(evidence.Data, []byte(old.Artifact)) || !bytes.Contains(evidence.Data, []byte("+# turn 2")) {
		t.Fatalf("evidence differs from selected diff: %s", evidence.Data)
	}
	requireReply(t, f.call(t, "GET", diffPath(2), "", nil, f.other.Token), ports.ErrNotFound)

	mcp := workflowMCP(t, f.localFixture, f.handler, "ato_diff", map[string]any{"task_id": taskOne, "run_id": runOne, "attempt": 2})
	requireReply(t, mcp, "")
	if !bytes.Contains(mcp.Data, []byte(old.Artifact)) {
		t.Fatalf("wrong attempt selected through MCP: %s", mcp.Data)
	}
	var output, stderr bytes.Buffer
	code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &output, Err: &stderr},
		[]string{"project", "diff", string(taskOne), "--run-id", string(runOne), "--attempt", "2", "--stat"})
	if code != 0 {
		t.Fatalf("CLI failed (%d): %s %s", code, output.Bytes(), stderr.Bytes())
	}
	stats := decode[envelope.Result](t, output.Bytes())
	requireReply(t, stats, "")
	if !bytes.Contains(stats.Data, []byte(old.Artifact)) || bytes.Contains(stats.Data, []byte("+# turn 2")) {
		t.Fatalf("CLI stat returned a different artifact or included the patch: %s", stats.Data)
	}

	workflow := base + "/workflow"
	body := func(diff ports.AttemptDiff, repairRun ports.RunID, line int) map[string]any {
		return map[string]any{"action": "propose_repair", "expected_revision": issue.Revision, "reason": "Inspect both changed lines",
			"repair": ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: taskOne}, Run: &repairRun, Product: row.Product.ID,
				Review: &ports.AttemptReview{AttemptSelector: diff.AttemptSelector, Artifact: diff.Artifact, Comments: []ports.AttemptLineComment{
					{Path: "app.py", Side: "before", Line: 3, Text: "Retain the branch condition"},
					{Path: "app.py", Side: "after", Line: line, Text: "Handle the missing input"},
				}}}}
	}
	requireReply(t, f.call(t, "POST", workflow, "stale-attempt", body(old, recheck, 3)), ports.ErrProductChanged)
	requireReply(t, f.call(t, "POST", workflow, "stale-repair-run", body(current, runOne, 4)), ports.ErrProductChanged)
	requireReply(t, f.call(t, "POST", workflow, "nonexistent-line", body(current, recheck, 3)), ports.ErrInvalidEvidence)
	requireReply(t, f.call(t, "POST", workflow, "unauthorized-line", body(current, recheck, 4), f.other.Token), ports.ErrNotFound)
	proposal := f.call(t, "POST", workflow, "two-line-comments", body(current, recheck, 4))
	requireReply(t, proposal, "")
	repair := decode[ports.IssueWorkflow](t, proposal.Data).Repair
	if repair == nil || repair.Request.Run == nil || *repair.Request.Run != recheck || repair.Request.Review == nil ||
		repair.Request.Review.Run != runOne || len(repair.Request.Review.Comments) != 2 || repair.Request.Review.Artifact != current.Artifact {
		t.Fatalf("proposal lost the original anchors: %+v", repair)
	}
	for i, anchor := range repair.Request.Review.Comments {
		side, tree, line, want := "before", current.Before.Tree, 3, "# turn 2"
		if i == 1 {
			side, tree, line, want = "after", current.After.Tree, 4, "# turn 3"
		}
		frozen := strings.Split(string(git(r.prep.Worktree.Path, "show", string(tree)+":"+anchor.Path)), "\n")
		if anchor.Side != side || anchor.Line != line || len(frozen) < anchor.Line || frozen[anchor.Line-1] != want {
			t.Fatalf("stored anchor %+v does not locate %q in frozen %s tree: %q", anchor, want, side, frozen)
		}
	}

	f.app.Worktrees, f.app.Products, f.app.Locks = r.engine.Worktrees, r.engine.Products, platform.Locks{}
	var launches []ports.RunPreparation
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches = append(launches, p)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	approvalBody := map[string]any{"action": "apply_repair", "expected_revision": issue.Revision + 1, "reason": "Return to development"}
	approval := f.call(t, "POST", workflow, "approve-lines", approvalBody)
	requireReply(t, approval, "")
	inputPath := fmt.Sprintf("/api/v1/tasks/%s/inputs", taskOne)
	inputBody := map[string]string{"text": "Use the synthetic appendix."}
	supplement := f.call(t, "POST", inputPath, "second-material", inputBody)
	requireReply(t, supplement, "")
	supplementReplay := f.call(t, "POST", inputPath, "second-material", inputBody)
	requireReply(t, supplementReplay, "")
	replay := f.call(t, "POST", workflow, "two-line-comments", body(current, recheck, 4))
	requireReply(t, replay, "")
	requireReply(t, f.call(t, "POST", workflow, "two-line-comments", body(current, recheck, 9)), ports.ErrRequestConflict)
	again := f.call(t, "POST", workflow, "approve-lines", approvalBody)
	requireReply(t, again, "")
	inputs, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if !bytes.Equal(proposal.Data, replay.Data) || !bytes.Equal(approval.Data, again.Data) || !bytes.Equal(supplement.Data, supplementReplay.Data) || len(launches) != 1 ||
		len(inputs) != 2 || inputs[0].Repair == nil || inputs[0].Repair.Product != row.Product.ID || inputs[0].Repair.Run != recheck || inputs[1].Repair != nil {
		t.Fatalf("replayed proposal or approval lost identity: launches=%d inputs=%+v", len(launches), inputs)
	}
	listedInputs := f.call(t, "GET", inputPath, "", nil)
	requireReply(t, listedInputs, "")
	inputEvidence := decode[struct {
		Inputs []struct {
			Repair *ports.RepairInputSource `json:"repair_source"`
		} `json:"inputs"`
	}](t, listedInputs.Data)
	if len(inputEvidence.Inputs) != 2 || inputEvidence.Inputs[0].Repair == nil ||
		*inputEvidence.Inputs[0].Repair != *inputs[0].Repair || inputEvidence.Inputs[1].Repair != nil {
		t.Fatalf("material read omitted the repair provenance: %s", listedInputs.Data)
	}

	otherTask := ports.TaskBinding{ID: taskTwo, Kind: ports.StandaloneTask, Repository: f.repo}
	otherWT, err := r.queries.Git.Create(f.ctx, otherTask, r.prep.Frozen)
	must(t, err)
	otherRun := ports.RunPreparation{Task: otherTask, RunID: runTwo, Kind: ports.RunInitial, Frozen: r.prep.Frozen, Worktree: &otherWT}
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: otherTask}, Spec: r.prep.Frozen,
		Origin: ports.SubmissionOrigin{Kind: "api"}, Worktree: &otherWT}, Run: &otherRun})
	must(t, err)
	requireReply(t, f.call(t, "GET", fmt.Sprintf("%s?operation=diff&run_id=%s&attempt=1", taskPath, runTwo), "", nil), ports.ErrNotFound)
	unobserved, err := f.queries.Diff(f.ctx, auth.LocalCaller(), ports.DiffRequest{Target: ports.TaskTarget{TaskID: taskTwo},
		Attempt: &ports.AttemptSelector{Run: runTwo, Attempt: 1}})
	must(t, err)
	if unobserved.Attempt == nil || unobserved.Attempt.Gap != "snapshot_unobserved" {
		t.Fatalf("legacy gap absent: %+v", unobserved)
	}
	privateKey := ports.RequestKey("private-sibling-material")
	_, err = f.store.AppendInput(f.ctx, otherTask, "fixture", ports.OriginREST, ports.InputAddRequest{
		Mutation: ports.Mutation{Key: &privateKey}, Text: "Synthetic sibling-only material.",
	})
	must(t, err)

	r.prep = launches[0]
	edit := r.onWorker
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{FailureCode: pointer(ports.ErrorCode("EXECUTABLE_UNAVAILABLE"))}
	}
	failed := r.run(t, "blocked", "EXECUTABLE_UNAVAILABLE")
	failedResume := r.prep.RunID
	events, err = r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	var material, unissued, originalReview ports.EventRef
	var failedDispatch ports.EventID
	for _, event := range events {
		switch event.Kind {
		case "task_input_stored":
			record := decode[struct {
				ID string `json:"input_id"`
			}](t, event.Detail)
			if record.ID == inputs[1].ID {
				material = event.Ref
			}
		case "review_result_recorded":
			if event.Ref.RunID != nil && *event.Ref.RunID == runOne {
				originalReview = event.Ref
			}
		case "worker_dispatch_open":
			if event.Ref.RunID != nil && *event.Ref.RunID == failedResume {
				failedDispatch = event.Ref.ID
			}
		case "worker_dispatch_resolved":
			if event.Ref.RunID != nil && *event.Ref.RunID == failedResume {
				receipt := decode[struct {
					Dispatch ports.EventID     `json:"dispatch_id"`
					State    ports.EffectState `json:"state"`
				}](t, event.Detail)
				if receipt.Dispatch != failedDispatch || receipt.State != ports.EffectNotIssued {
					t.Fatalf("unexpected settlement of the failed dispatch: %s", event.Detail)
				}
				unissued = event.Ref
			}
		}
	}
	if material.ID == 0 || unissued.ID == 0 || originalReview.ID == 0 {
		t.Fatalf("missing ledger evidence: material=%+v resolution=%+v review=%+v", material, unissued, originalReview)
	}
	resume, err := contract.NewID("run")
	must(t, err)
	r.prep.ExpectedRowRevision, r.prep.RunID = failed.Revision, ports.RunID(resume)
	r.prep.Request = nil
	_, err = r.store.PrepareRun(r.ctx, r.prep)
	must(t, err)

	var resumePrompt string
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		resumePrompt = req.Prompt
		return edit(req)
	}
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult { return regressionVerdict("approve") }
	r.run(t, "completed", "")
	delta := strings.SplitN(resumePrompt, "Changes since the previous worker dispatch.", 2)
	if len(delta) != 2 || !strings.Contains(delta[1], `"kind":"repair_material"`) ||
		!strings.Contains(delta[1], `"kind":"supplemental_material"`) || !strings.Contains(delta[1], `"result":"request_changes"`) ||
		!strings.Contains(delta[1], string(row.Product.ID)) || strings.Contains(resumePrompt, "Synthetic sibling-only material.") {
		t.Fatalf("handoff delta lost source or previous product: %v", delta[len(delta)-1])
	}
	var summary struct {
		Previous *ports.RunID `json:"previous_dispatch_run_id"`
		Items    []struct {
			Kind     string          `json:"kind"`
			Ref      ports.EventRef  `json:"evidence"`
			Product  ports.ProductID `json:"product_id"`
			Result   string          `json:"result"`
			Dispatch ports.EventID   `json:"dispatch_id"`
		} `json:"observations"`
	}
	must(t, json.NewDecoder(strings.NewReader(strings.SplitN(delta[1], "\n", 2)[1])).Decode(&summary))
	if summary.Previous == nil || *summary.Previous != runOne {
		t.Fatalf("recovery did not retain the producing dispatch baseline: %+v", summary.Previous)
	}
	wantEvidence := map[ports.EventID]struct {
		kind     string
		ref      ports.EventRef
		dispatch ports.EventID
	}{
		material.ID:       {"supplemental_material", material, 0},
		unissued.ID:       {"worker_dispatch_resolved", unissued, failedDispatch},
		originalReview.ID: {"review_result_recorded", originalReview, 0},
	}
	for _, item := range summary.Items {
		if want, ok := wantEvidence[item.Ref.ID]; ok {
			if item.Kind != want.kind || item.Dispatch != want.dispatch ||
				item.Ref.TaskID != want.ref.TaskID || item.Ref.SourceInstance != want.ref.SourceInstance ||
				(item.Ref.RunID == nil) != (want.ref.RunID == nil) ||
				item.Ref.RunID != nil && *item.Ref.RunID != *want.ref.RunID ||
				item.Kind == "worker_dispatch_resolved" && item.Result != string(ports.EffectNotIssued) {
				t.Fatalf("handoff changed recovery evidence: %+v", item)
			}
			delete(wantEvidence, item.Ref.ID)
		}
		want, ok := recheckEvents[item.Kind]
		if !ok || want.ID != item.Ref.ID {
			continue
		}
		result := "passed"
		if item.Kind == "review_result_recorded" {
			result = "request_changes"
		}
		if item.Ref.RunID == nil || *item.Ref.RunID != recheck || item.Ref.TaskID != taskOne ||
			item.Ref.SourceInstance != want.SourceInstance || item.Product != row.Product.ID || item.Result != result {
			t.Fatalf("handoff changed recheck evidence: %+v", item)
		}
		delete(recheckEvents, item.Kind)
	}
	if len(recheckEvents) != 0 {
		t.Fatalf("resumed worker missed recheck evidence: %+v", recheckEvents)
	}
	if len(wantEvidence) != 0 {
		t.Fatalf("resumed worker missed recovery evidence: %+v", wantEvidence)
	}
	reopened := read(3)
	if reopened.Artifact != current.Artifact || reopened.CurrentProduct != "" || reopened.CurrentRun != "" || reopened.Files[0].Patch != current.Files[0].Patch {
		t.Fatalf("original comment lines shifted after repair: %+v", reopened)
	}
	must(t, os.Remove(filepath.Join(r.queries.Git.ArtifactsDir, string(taskOne), "attempt-"+string(old.Artifact)+".json")))
	missing := read(2)
	if missing.Gap != "artifact_unavailable" || missing.Artifact != old.Artifact {
		t.Fatalf("missing artifact did not retain its frozen reference: %+v", missing)
	}
	r.onWorker = edit
	must(t, r.engine.Execute(f.ctx, otherRun))
	checkClusterAttemptDiff(t, f.localFixture, otherRun, r.queries.Git)
}

func checkClusterAttemptDiff(t *testing.T, f *localFixture, prep ports.RunPreparation, git *gitops.Repository) {
	t.Helper()
	node := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "node-first"}
	public := prep.Task
	public.ID, public.Node = "task-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", &node
	a := &environmentAuthority{row: ports.ClusterTask{Task: public, Spec: prep.Frozen,
		Placement: ports.Placement{Node: node, Repo: f.repo.Alias, LocalTaskID: prep.Task.ID}}}
	n := &cluster.Node{Binding: node, Authority: a, Repositories: map[ports.RepoAlias]ports.Repository{f.repo.Alias: f.repo},
		Runtime: cluster.LocalNodeRuntime{Store: f.store, Git: git, Host: &host.RuntimeHost{Queries: f.queries}}}
	service := cluster.Service{Authority: a, Auth: a, NodesRPC: n, RPCTimeout: 3 * time.Second}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Principal: "fixture"}
	target := ports.TaskTarget{TaskID: public.ID}
	sel := ports.AttemptSelector{Run: prep.RunID, Attempt: 1}
	view, err := service.Diff(f.ctx, caller, ports.DiffRequest{Target: target, Attempt: &sel})
	must(t, err)
	if view.Attempt == nil || view.Attempt.Task != public.ID || view.Attempt.Gap != "" || len(view.Attempt.Files) != 1 {
		t.Fatalf("cluster diff lost the logical task or frozen patch: %+v", view.Attempt)
	}
	evidence, err := service.Evidence(f.ctx, caller, ports.EvidenceRequest{Target: target, Attempt: &sel, Section: pointer(ports.EvidenceDiff)})
	must(t, err)
	var body struct {
		Diff ports.AttemptDiff `json:"attempt_diff"`
	}
	must(t, json.Unmarshal(evidence.Document, &body))
	if body.Diff.Task != public.ID || body.Diff.Artifact != view.Attempt.Artifact || body.Diff.Files[0].Patch != view.Attempt.Files[0].Patch {
		t.Fatalf("cluster evidence diverged from diff: %+v", body.Diff)
	}
}

func TestRecheckOfChangedProductDoesNotInheritProducingAttempt(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}}, nil)
	r.queries.Git = r.engine.Products.(*gitops.Repository)
	first := r.run(t, "completed", "")
	must(t, os.WriteFile(filepath.Join(r.prep.Worktree.Path, "app.py"), []byte("# changed before recheck\n"), 0600))
	r.prepareRecheck(t)
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		return regressionVerdict("request_changes", regressionFinding("DRIFT"))
	}
	rechecked := r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	if first.Product == nil || rechecked.Product == nil || rechecked.Product.ID == first.Product.ID ||
		rechecked.Product.ProducingRun != "" || rechecked.Product.ProducingAttempt != 0 {
		t.Fatalf("changed product inherited an unrelated attempt: %+v", rechecked.Product)
	}
	view, err := r.queries.Diff(r.ctx, auth.LocalCaller(), ports.DiffRequest{Target: ports.TaskTarget{TaskID: taskOne},
		Attempt: &ports.AttemptSelector{Run: runOne, Attempt: 1}})
	must(t, err)
	if view.Attempt == nil || view.Attempt.Gap != "" || len(view.Attempt.Files) != 1 ||
		view.Attempt.CurrentProduct != "" || view.Attempt.CurrentRun != "" {
		t.Fatalf("original diff lost its evidence or became actionable for the new product: %+v", view.Attempt)
	}
}

type interruptedWorkerDispatch struct {
	ports.LocalRunTx
	interrupt *int
}

func (tx interruptedWorkerDispatch) OpenDispatch(ctx context.Context, intent ports.DispatchIntent) (ports.DispatchIntent, error) {
	opened, err := tx.LocalRunTx.OpenDispatch(ctx, intent)
	if err == nil {
		panic(tx.interrupt)
	}
	return opened, err
}

func TestResumeHandoffRetainsEvidenceAcrossReconciledDispatch(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 1}, nil)
	usePanelsLauncher(r)
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		return regressionVerdict("request_changes", regressionFinding("original-review"))
	}
	initial := r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	grant := pendingReviewBudget(t, r)
	requireReply(t, panelsCLI(t, r, "answer", string(grant.ID), "--answer", "+1"), "")
	key := ports.RequestKey("material-after-review")
	_, err := r.store.AppendInput(r.ctx, initial.Summary.Task, "fixture", ports.OriginREST,
		ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: "Use the supplemental fixture after the review."})
	must(t, err)
	amended, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	interrupted := ports.RunPreparation{Task: amended.Summary.Task, RunID: runTwo, Kind: ports.RunResume,
		ExpectedRowRevision: amended.Revision, Frozen: amended.Spec, Worktree: amended.Worktree}
	_, err = r.store.PrepareRun(r.ctx, interrupted)
	must(t, err)
	halt := new(int)
	r.engine.Runs = interruptedWorkerDispatch{LocalRunTx: r.store, interrupt: halt}
	func() {
		defer func() {
			if recovered := recover(); recovered != halt {
				t.Fatalf("expected interruption after durable dispatch open, panic=%v", recovered)
			}
		}()
		must(t, r.engine.Execute(r.ctx, interrupted))
	}()
	r.engine.Runs = r.store
	if r.workerCalls != 1 {
		t.Fatalf("interrupted dispatch invoked the worker: %d total calls", r.workerCalls)
	}

	r.process.disposition = ports.ProcessAbsent
	_, err = r.app.Stopper.Stop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &interrupted.RunID})
	must(t, err)
	target := ports.TaskTarget{TaskID: taskOne}
	caller := auth.LocalCaller()
	resume := ports.ResumeRequest{Target: target, Foreground: true}
	_, err = r.app.Resume(r.ctx, caller, resume)
	requireCode(t, err, ports.ErrExecutionUnknown)
	recovery, err := r.store.RecoveryEvidence(r.ctx, taskOne, interrupted.RunID)
	must(t, err)
	pending := decode[struct {
		Dispatch ports.EventID `json:"worker_event_id"`
		Token    ports.SHA256  `json:"recovery_token"`
	}](t, recovery)
	_, err = r.app.Recover(r.ctx, caller, ports.RecoverRequest{Mutation: ports.Mutation{Target: target}, RunID: interrupted.RunID,
		RecoveryToken: pending.Token, EvidenceSHA256: contract.SHA256([]byte("synthetic operator observation"))})
	must(t, err)
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	var originalDispatch, review, material, resolution, reconciliation ports.EventID
	for _, event := range events {
		switch event.Kind {
		case "worker_dispatch_open":
			if event.Ref.RunID != nil && *event.Ref.RunID == runOne {
				originalDispatch = event.Ref.ID
			}
		case "review_result_recorded":
			review = event.Ref.ID
		case "task_input_stored":
			material = event.Ref.ID
		case "worker_dispatch_resolved":
			if event.Ref.RunID != nil && *event.Ref.RunID == interrupted.RunID {
				receipt := decode[struct {
					Event ports.EventID `json:"reconciled_event_id"`
				}](t, event.Detail)
				if receipt.Event != pending.Dispatch {
					t.Fatalf("recovery receipt did not reconcile the open dispatch: %s", event.Detail)
				}
				resolution = event.Ref.ID
			}
		case "runtime_reconciliation":
			reconciliation = event.Ref.ID
		}
	}
	if min(originalDispatch, review, material, pending.Dispatch, resolution, reconciliation) == 0 {
		t.Fatal("missing evidence for the original review or dispatch recovery")
	}

	r.process.disposition = ports.ProcessLive
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult { return regressionVerdict("approve") }
	edit := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		_, section, found := strings.Cut(req.Prompt, "Changes since the previous worker dispatch.")
		_, body, _ := strings.Cut(section, "\n")
		var summary struct {
			Dispatch struct {
				Revision ports.Revision `json:"revision"`
				Ref      ports.EventRef `json:"evidence"`
			} `json:"previous_dispatch"`
			Unknown []string `json:"unknown"`
			Items   []struct {
				Kind     string          `json:"kind"`
				Ref      ports.EventRef  `json:"evidence"`
				Product  ports.ProductID `json:"product_id"`
				Result   string          `json:"result"`
				Dispatch ports.EventID   `json:"dispatch_id"`
			} `json:"observations"`
		}
		if !found {
			t.Fatal("missing incremental handoff")
		}
		must(t, json.NewDecoder(strings.NewReader(body)).Decode(&summary))
		if summary.Dispatch.Ref.ID != originalDispatch || summary.Dispatch.Revision != 0 ||
			!slices.Contains(summary.Unknown, "worker_dispatch_effect") {
			t.Fatalf("unknown dispatch advanced the confirmed baseline: %s", body)
		}
		want := map[ports.EventID]string{
			review: "review_result_recorded", material: "supplemental_material", pending.Dispatch: "worker_dispatch_open",
			resolution: "worker_dispatch_resolved", reconciliation: "runtime_reconciliation",
		}
		for _, item := range summary.Items {
			if kind, ok := want[item.Ref.ID]; ok {
				if item.Ref.TaskID != taskOne || item.Kind != kind ||
					(item.Ref.ID == pending.Dispatch || item.Ref.ID == resolution) &&
						(item.Result != string(ports.EffectUnknown) || item.Dispatch != pending.Dispatch) ||
					item.Ref.ID == review && (item.Product != initial.Product.ID || item.Result != "request_changes") {
					t.Fatalf("unexpected recovery observation: %+v", item)
				}
				delete(want, item.Ref.ID)
			}
		}
		if len(want) != 0 {
			t.Fatalf("missing recovery observations %v from %s", want, body)
		}
		return edit(req)
	}
	_, err = r.app.Resume(r.ctx, caller, resume)
	must(t, err)
	finished, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if finished.Summary.State != "completed" || r.workerCalls != 2 {
		t.Fatalf("recovery did not complete: %s, worker calls=%d", finished.Summary.State, r.workerCalls)
	}
}

func TestAttemptReviewMemberGenerationFence(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "member", manual: true}}, false)
	g.queries.Git = g.repository
	trust := host.LocalTrust{Rows: g.store, Parents: g.authority, Repos: g.queries.Repos}
	g.app.Authorization, g.queries.Auth, g.gw.Backend.Authorizer = trust, trust, trust
	g.queries.Parent = &application.ParentCommands{Local: g.app, Service: parent.Service{Authority: g.authority, Auth: trust}, Engine: g.engine}
	g.tick(t)
	g.finish(t, "member")
	current := g.tick(t)
	member := current.Children[0]
	if member.State != "awaiting_acceptance" || member.Artifact == nil || member.RunID == nil {
		t.Fatalf("fixture did not retain a current product: %+v", member)
	}

	f := newIssueWorkbench(t, g.localFixture)
	native := application.NativeProjectTasks{Backend: f.app, Authorizer: trust, Queries: f.queries, Commands: f.app}
	f.projects.TeamTasks = application.NativeTeamTasks{NativeProjectTasks: native, Queries: f.queries, Parents: g.authority, Repair: g.engine.GraphRepairLocal}
	created := f.call(t, "POST", "/api/v1/issues", "member-line-issue", map[string]any{
		"project_id": f.project.ID, "title": "Member line review", "objective": "Review the pinned member product",
	})
	requireReply(t, created, "")
	issue := decode[ports.Issue](t, created.Data)
	must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		return tx.PutLink(ports.IssueTaskLink{Issue: issue.ID, Control: f.projects.Repository.Control(),
			Root: current.Task.ID, Owner: "fixture", Actor: "fixture", Purpose: "review changes", Primary: true})
	}))
	base := "/api/v1/issues/" + string(issue.ID)
	endpoint := fmt.Sprintf("%s/tasks/%s?child_task_id=%s&operation=diff&run_id=%s&attempt=1", base, current.Task.ID, member.Task.ID, *member.RunID)
	read := func() ports.AttemptDiff {
		t.Helper()
		reply := f.call(t, "GET", endpoint, "", nil)
		requireReply(t, reply, "")
		return decode[struct {
			Diff ports.AttemptDiff `json:"attempt_diff"`
		}](t, reply.Data).Diff
	}
	diff := read()
	if diff.Generation == nil || *diff.Generation != member.Generation || diff.CurrentProduct != member.Artifact.ProductID ||
		len(diff.Files) != 1 || diff.Gap != "" {
		t.Fatalf("failed to bind member review to its generation: %+v", diff)
	}

	target := ports.TeamTaskTarget{TaskID: current.Task.ID, ChildTaskID: &member.Task.ID}
	facts, err := parent.TeamFacts(current, target)
	must(t, err)
	prior := ports.GraphRepair{Target: target, Expected: facts.GraphRevision, Epoch: facts.Epoch, Generation: facts.Generation,
		Run: facts.Run, Product: facts.Product, Reason: "Independent graph repair"}
	review := prior
	review.Review = &ports.AttemptReview{AttemptSelector: diff.AttemptSelector, Artifact: diff.Artifact,
		Comments: []ports.AttemptLineComment{{Path: "member.txt", Side: "after", Line: 1, Text: "Document the expected output."}}}
	workflow := base + "/workflow"
	submit := map[string]any{"action": "propose_repair", "expected_revision": issue.Revision, "reason": "Explain this line", "repair": review}
	proposal := f.call(t, "POST", workflow, "old-member-line-review", submit)
	requireReply(t, proposal, "")
	_, err = g.engine.GraphRepairLocal(g.ctx, g.admission.Request.Caller, "independent-member-revision", prior, true)
	must(t, err)
	requireReply(t, f.call(t, "POST", workflow, "try-old-review", map[string]any{
		"action": "apply_repair", "expected_revision": issue.Revision + 1, "reason": "Apply the original line review",
	}), ports.ErrStaleRequest)
	snapshot, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if len(snapshot.Graph) != 1 {
		t.Fatalf("old line review issued a second graph repair: %+v", snapshot.Graph)
	}
	historical := read()
	if historical.Artifact != diff.Artifact || historical.CurrentProduct != "" || historical.Files[0].Patch != diff.Files[0].Patch {
		t.Fatalf("old generation's line moved or remained actionable: %+v", historical)
	}
	replay := f.call(t, "POST", workflow, "old-member-line-review", submit)
	requireReply(t, replay, "")
	if !bytes.Equal(replay.Data, proposal.Data) {
		t.Fatalf("replay lost the original generation receipt: %s / %s", replay.Data, proposal.Data)
	}

	g.tick(t)
	newRun := g.launch(t, "member")
	if newRun.Kind != ports.RunInitial || newRun.Task.Generation == nil || *newRun.Task.Generation != member.Generation+1 {
		t.Fatalf("repair failed to dispatch the rebuilt generation: %+v", newRun)
	}
	worker := g.executor.Workers[ports.ProviderCodex]
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		delta := strings.SplitN(req.Prompt, "Changes since the previous worker dispatch.", 2)
		if len(delta) != 2 || !strings.Contains(delta[1], string(*member.RunID)) ||
			!strings.Contains(delta[1], string(member.Artifact.ProductID)) || !strings.Contains(delta[1], `"kind":"repair_material"`) {
			t.Fatalf("new member generation lost its incremental repair handoff: %s", req.Prompt)
		}
		return worker.RunWorker(ctx, req)
	})
	g.finish(t, "member")
}
