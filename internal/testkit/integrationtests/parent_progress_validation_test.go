package integrationtests

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type graphCheckFunc func(context.Context, ports.CheckRequest) (ports.CheckSet, error)

func (fn graphCheckFunc) RunChecks(ctx context.Context, req ports.CheckRequest) (ports.CheckSet, error) {
	return fn(ctx, req)
}

type progressNodeAuthority struct {
	cluster.ParentNodeAuthority
	checkpoint requirementClusterAuthority
}

func (a progressNodeAuthority) Parent(ctx context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	return a.checkpoint.Parent(ctx, id)
}

type progressClusterAuthority struct {
	requirementClusterAuthority
}

func (a progressClusterAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	ready := a.node.Instance != ""
	return []ports.NodeObservation{{Binding: a.node, Current: ready, Ready: ready}}, nil
}

func TestParentProgressValidationFlow(t *testing.T) {
	const finalCheck = "test -f alpha.txt && test -f beta.txt"
	f, spec := prepareGitGraph(t, 1, finalCheck, false,
		graphChild{name: "alpha", validationScope: ports.ValidationFocused, covers: true},
		graphChild{name: "beta", dependsOn: []string{"alpha"}},
	)
	trust := &requirementReadScope{Authorizer: host.LocalTrust{Rows: f.store, Parents: f.authority, Repos: f.queries.Repos}}
	commands := &application.ParentCommands{Local: f.app, Engine: f.engine,
		Service: parent.Service{Authority: f.authority, Auth: trust}}
	f.app.Parent, f.queries.Parent = commands, commands
	f.app.Codec, f.gw.Backend.Codec = f.executor.Codec, f.executor.Codec
	f.app.Authorization, f.queries.Auth, f.gw.Backend.Authorizer = trust, trust, trust
	f.queries.Git, f.queries.Runtime = f.repoGit, f.executor.RuntimeRoot
	identity, err := (platform.Inspector{}).Identify(f.ctx, os.Getpid())
	must(t, err)
	f.process.self = &identity
	f.app.Origin = func(context.Context, ports.Caller) (ports.SubmissionOrigin, error) {
		return ports.SubmissionOrigin{Kind: "codex", SessionID: pointer(session)}, nil
	}

	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	f.cfg.Principals["fixture"] = operator
	f.cfg.AllowedOrigins = map[string]bool{taskBrowserFixtureOrigin: true}
	handler := f.handler()
	body := submitBody(t, spec)
	validated := replyFrom(t, handler, request(f.ctx, "POST", "/api/v1/validate", body, ""))
	requireReply(t, validated, "")
	preview := decode[struct {
		SpecSHA  ports.SHA256 `json:"spec_sha256"`
		Children []struct {
			Scope      ports.ValidationScope `json:"validation_scope"`
			Acceptance []ports.Criterion
		}
	}](t, validated.Data)
	if len(preview.Children) != 2 || len(preview.Children[0].Acceptance) != 1 || preview.Children[0].Scope != ports.ValidationFocused ||
		preview.Children[1].Scope != "" ||
		!reflect.DeepEqual(preview.Children[0].Acceptance[0].Checks, [][]string{{"/bin/sh", "-c", "test -f alpha.txt"}}) ||
		!reflect.DeepEqual(preview.Children[0].Acceptance[0].CoversParent, []string{"check"}) {
		t.Fatalf("unexpected validation preview: %s", validated.Data)
	}
	submitted := replyFrom(t, handler, request(f.ctx, "POST", "/api/v1/tasks", body, "parent-progress-validation"))
	requireReply(t, submitted, "")
	f.parentID = decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, submitted.Data).ID
	state, err := f.authority.Parent(f.ctx, f.parentID)
	must(t, err)
	alpha, beta := state.Children[0].Task.ID, state.Children[1].Task.ID
	browserPath := presentation.TaskWebPath(f.parentID)
	cookie := signInTaskBrowser(t, handler, browserPath, operator.Token)
	if state.Definition.Digest != preview.SpecSHA || state.Definition.Children[0].Spec.Contract.ValidationScope != ports.ValidationFocused ||
		bytes.Contains(state.Definition.Children[1].Spec.Document, []byte(`"validation_scope"`)) {
		t.Fatalf("frozen graph differs from the preview: %s", state.Definition.Document)
	}

	type statusDocument struct {
		Status   string                       `json:"status"`
		Activity *ports.ParentActivitySummary `json:"activity"`
		Coverage []ports.RequirementCoverage  `json:"requirement_coverage"`
		Notices  []struct {
			Kind  ports.NoticeKind
			State ports.NoticeState
		} `json:"parent_exception_delivery"`
	}
	target := "/api/v1/tasks/" + string(f.parentID)
	readStatus := func() statusDocument {
		rep := replyFrom(t, handler, request(f.ctx, "GET", target, "", ""))
		requireReply(t, rep, "")
		return decode[statusDocument](t, rep.Data)
	}
	checkChildEvidence := func(status statusDocument, want string, run ports.RunPreparation) ports.RequirementCoverage {
		t.Helper()
		if len(status.Coverage) != 1 || status.Coverage[0].ID != "check" || status.Coverage[0].Status != want ||
			len(status.Coverage[0].Contributions) != 1 {
			t.Fatalf("coverage should be %s with one contribution: %+v", want, status.Coverage)
		}
		row := status.Coverage[0]
		evidence := row.Contributions[0]
		receipts, err := f.store.CurrentChecks(f.ctx, run.Task.ID, &run.RunID)
		must(t, err)
		if len(receipts) != 1 || evidence.Status != "passed" || evidence.Source != ports.ProofHostCheck ||
			evidence.TaskID != alpha || evidence.ReceiptID == "" || evidence.ReceiptID != receipts[0].Proof.ReceiptID ||
			evidence.RunID == nil || *evidence.RunID != run.RunID || evidence.Generation == nil ||
			*evidence.Generation != *run.Task.Generation {
			t.Fatalf("public child evidence does not bind the independent host check: %+v", evidence)
		}
		return row
	}

	f.executor.Workers[ports.ProviderCodex] = fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult {
		switch req.Dispatch.Run.Task.ID {
		case alpha:
			if !strings.Contains(req.Prompt, `"validation_scope":"focused"`) ||
				!strings.Contains(req.Prompt, "Worker validation scope is focused.") ||
				!strings.Contains(req.Prompt, `"covers_parent":["check"]`) {
				t.Fatalf("child dispatch lost the frozen validation plan: %s", req.Prompt)
			}
			run := req.Dispatch.Run
			row := fmt.Sprintf(`id="progress-%s-%s-%d-implement-worker-1"`, alpha, run.RunID, *run.Task.Generation)
			link := presentation.TaskWebPath(alpha) + "?run_id=" + string(run.RunID)
			page := readTaskBrowser(handler, browserPath, cookie)
			body := page.Body.String()
			if page.Code != 200 || !strings.Contains(body, "子任务已验收 <strong>0 / 2</strong>") ||
				strings.Count(body, row) != 1 || !strings.Contains(body, `href="`+link+`"`) {
				t.Fatalf("parent browser lost active child progress with zero accepted: %d %s", page.Code, body)
			}
		case beta:
			if strings.Contains(req.Prompt, `"validation_scope"`) {
				t.Fatalf("legacy child received a scope: %s", req.Prompt)
			}
		default:
			t.Fatal("final verifier invoked a worker")
		}
		result, err := f.worker.RunWorker(f.ctx, req)
		must(t, err)
		return result
	})

	f.tick(t)
	if len(f.launched) != 1 || f.launched[0].Task.ID != alpha {
		t.Fatalf("expected first child dispatch: %+v", f.launched)
	}
	must(t, f.executor.Execute(f.ctx, f.launched[0]))
	f.tick(t)
	if len(f.launched) != 2 || f.launched[1].Task.ID != beta {
		t.Fatalf("expected dependent child dispatch: %+v", f.launched)
	}

	// Age the isolated parent into a stable notification interval.
	const interval = 10 * time.Minute
	db := openSQLite(t, sqlite.ParentPath(f.path))
	_, err = db.ExecContext(f.ctx, "UPDATE workflows SET created_at=? WHERE id=?",
		float64(time.Now().Add(-11*time.Minute).Unix()), f.parentID)
	closeErr := db.Close()
	must(t, err)
	must(t, closeErr)
	var notices <-chan ports.NoticeAttempt
	var stopObserver func()
	checks := f.executor.Checks
	f.executor.Checks = graphCheckFunc(func(ctx context.Context, req ports.CheckRequest) (ports.CheckSet, error) {
		if req.Binding.Task.ID == beta {
			current := readStatus()
			row := checkChildEvidence(current, "child_evidence_final_pending", f.launched[0])
			a := current.Activity
			if row.FinalEvidence != nil || current.Status != "running" || a == nil ||
				a.Passed != 1 || a.Running != 1 || a.Observed != 1 ||
				len(a.Members) != 1 || a.Members[0].TaskID != beta || a.Members[0].Stage != "verify" {
				t.Fatalf("unexpected live parent status: %+v, activity %+v", current, a)
			}
			trust.hidden = beta
			filtered := readStatus()
			trust.hidden = ""
			if filtered.Activity == nil || filtered.Activity.Running != 1 || filtered.Activity.Observed != 0 ||
				!reflect.DeepEqual(filtered.Coverage, current.Coverage) {
				t.Fatalf("local status exposed activity outside the member grant: %+v", filtered)
			}
			checkpoint, err := f.authority.Parent(ctx, f.parentID)
			must(t, err)
			controller := checkClusterProgress(t, f, checkpoint, current.Coverage, beta)
			notices, stopObserver = startProgressObserver(t, f, interval, controller.ParentActivity)
			progress := awaitProgressNotice(t, notices, ports.NoticeProgress)
			if progress.TaskID != f.parentID || !strings.Contains(progress.Body, "子任务 1/2 已通过，1 项处于运行状态") ||
				!strings.Contains(progress.Body, "1 项检查") {
				t.Fatalf("Observer progress disagrees with status: %+v", progress)
			}
		}
		return checks.RunChecks(ctx, req)
	})
	must(t, f.executor.Execute(f.ctx, f.launched[1]))
	state = f.tick(t)
	if len(f.launched) != 3 || !f.launched[2].VerificationOnly || f.launched[2].Task.ID != state.Final.Task.ID {
		t.Fatalf("expected independent final verification: %+v", f.launched)
	}
	final := f.launched[2]
	pending := readStatus()
	if row := checkChildEvidence(pending, "child_evidence_final_pending", f.launched[0]); row.FinalEvidence != nil ||
		pending.Status == "completed" || pending.Activity == nil || pending.Activity.Passed != 2 || !pending.Activity.FinalRunning {
		t.Fatalf("child checks opened the final gate: %+v", pending)
	}
	beforeFinal, err := f.store.NoticeHistory(f.ctx, final.Task.ID)
	must(t, err)
	for _, notice := range beforeFinal {
		if notice.Kind == ports.NoticeParent {
			t.Fatalf("completion was queued before final verification: %+v", notice)
		}
	}

	must(t, f.executor.Execute(f.ctx, final))
	f.tick(t)
	completion := awaitProgressNotice(t, notices, ports.NoticeParent)
	stopObserver()
	deliveries, err := f.store.NoticeHistory(f.ctx, final.Task.ID)
	must(t, err)
	completions := 0
	for _, notice := range deliveries {
		if notice.Kind == ports.NoticeParent {
			completions++
			if notice.ID != completion.ID || notice.State != ports.NoticeSent {
				t.Fatalf("completion delivery was not retained as sent: %+v", notice)
			}
		}
	}
	if completions != 1 {
		t.Fatalf("expected one retained completion delivery: %+v", deliveries)
	}
	after := readStatus()
	row := checkChildEvidence(after, "passed", f.launched[0])
	finalChecks, err := f.store.CurrentChecks(f.ctx, final.Task.ID, &final.RunID)
	must(t, err)
	if after.Status != "completed" || after.Activity == nil || after.Activity.Passed != 2 || after.Activity.FinalRunning ||
		row.FinalEvidence == nil || row.FinalEvidence.TaskID != final.Task.ID || row.FinalEvidence.Source != ports.ProofHostCheck ||
		row.FinalEvidence.RunID == nil || *row.FinalEvidence.RunID != final.RunID || len(finalChecks) != 1 ||
		row.FinalEvidence.ReceiptID == "" || row.FinalEvidence.ReceiptID != finalChecks[0].Proof.ReceiptID ||
		len(finalChecks[0].Invocations) != 1 ||
		!reflect.DeepEqual(finalChecks[0].Invocations[0].Argv, []string{"/bin/sh", "-c", finalCheck}) ||
		completion.TaskID != final.Task.ID {
		t.Fatalf("final status, host check and notice disagree: %+v, %+v, %+v", after, finalChecks, completion)
	}
	mcp := workflowMCP(t, f.localFixture, handler, "ato_status", map[string]any{"task_id": string(f.parentID)})
	requireReply(t, mcp, "")
	if public := decode[statusDocument](t, mcp.Data); !reflect.DeepEqual(after, public) {
		t.Fatalf("REST and MCP status differ: %+v, %+v", after, public)
	}
	var stdout, stderr bytes.Buffer
	if code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &stdout, Err: &stderr}, []string{"status", string(f.parentID), "--overview"}); code != 0 ||
		!strings.Contains(stdout.String(), "Passed 2/2") || !strings.Contains(stdout.String(), row.FinalEvidence.ReceiptID) {
		t.Fatalf("CLI overview lost progress or final evidence (%d): %s %s", code, &stdout, &stderr)
	}
	if len(after.Notices) != 1 || after.Notices[0].Kind != ports.NoticeProgress || after.Notices[0].State != ports.NoticeSent {
		t.Fatalf("expected one retained progress delivery: %+v", after.Notices)
	}
}

func checkClusterProgress(t *testing.T, f *gitGraphFixture, checkpoint ports.ParentSnapshot, coverage []ports.RequirementCoverage, running ports.TaskID) cluster.Service {
	t.Helper()
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "fixture-instance"}
	d := &checkpoint.Definition
	d.Integration, d.FinalExecution = &node.Node, &node.Node
	d.NodeRepositories = map[ports.NodeID]ports.Repository{node.Node: f.repo}
	for i := range d.Children {
		d.Children[i].Execution = &node.Node
	}
	authority := progressClusterAuthority{requirementClusterAuthority{snapshot: checkpoint, node: node, inputs: f.authority}}
	queries := &host.RuntimeHost{Queries: f.queries, Node: &node}
	rpc := &cluster.Node{Binding: node, Repositories: f.queries.Repos, Parent: &cluster.ParentNode{
		Authority: progressNodeAuthority{checkpoint: authority.requirementClusterAuthority},
		Runtime:   cluster.LocalNodeRuntime{Store: f.store, Host: queries},
	}, Observation: func(context.Context) (ports.NodeObservation, error) {
		return ports.NodeObservation{Binding: node, Current: true, Ready: true}, nil
	}}
	grants := cluster.Grants{Authority: authority, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		"fixture": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
			Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {f.repo.Alias: true}}},
	}}
	trust := &requirementReadScope{Authorizer: grants}
	controller := cluster.Service{Authority: authority, Auth: trust, NodesRPC: rpc, RPCTimeout: time.Second}
	gateway := *f.gw
	gateway.Backend.Queries, gateway.Backend.Authorizer = controller, trust
	principal := f.cfg.Principals["fixture"]
	principal.Authority = ports.ClusterAuthority
	caller := auth.NetworkCaller(principal, ports.OriginREST, ports.ClusterAuthority)
	ctx := auth.WithPrincipal(f.ctx, principal)
	status := func() (ports.ParentActivitySummary, []ports.RequirementCoverage) {
		reply := gateway.Call(ctx, caller, ports.OpStatus, map[string]any{"task_id": string(f.parentID), "overview": true})
		requireReply(t, reply, "")
		view := decode[struct {
			Activity ports.ParentActivitySummary `json:"activity"`
			Coverage []ports.RequirementCoverage `json:"requirement_coverage"`
		}](t, reply.Data)
		return view.Activity, view.Coverage
	}
	activity, clusterCoverage := status()
	if !reflect.DeepEqual(clusterCoverage, coverage) || activity.Passed != 1 || activity.Running != 1 ||
		activity.Observed != 1 || len(activity.Members) != 1 ||
		activity.Members[0].TaskID != running || activity.Members[0].Stage != "verify" {
		t.Fatalf("cluster public status differs from local: %+v, %+v", activity, clusterCoverage)
	}
	surface := func() presentation.TaskSurface {
		reply := gateway.Call(ctx, caller, ports.OpTaskSurface, map[string]any{"task_id": string(f.parentID)})
		requireReply(t, reply, "")
		return decode[presentation.TaskSurface](t, reply.Data)
	}
	view := surface()
	if len(view.Members) < 2 {
		t.Fatalf("cluster surface lost checkpoint members: %+v", view.Members)
	}
	row := view.Members[1]
	if view.AcceptanceProgress == nil || view.AcceptanceProgress.Passed != 1 || view.AcceptanceProgress.Total != 2 ||
		row.ID != running || row.Progress == nil || row.Progress.Stage != "verify" || row.Progress.Step != "checks" ||
		row.TimelineRun == nil || row.Run == nil || *row.TimelineRun != *row.Run {
		t.Fatalf("cluster surface lost active progress or trace binding: %+v", view)
	}
	trust.hidden = running
	view = surface()
	if view.AcceptanceProgress == nil || !view.AcceptanceProgress.VisibleOnly || view.AcceptanceProgress.Total != 1 {
		t.Fatalf("cluster surface exposed counts outside the member grant: %+v", view.AcceptanceProgress)
	}
	for _, row := range view.Members {
		if row.ID == running {
			t.Fatalf("cluster surface exposed activity outside the member grant: %+v", row)
		}
	}
	activity, clusterCoverage = status()
	if activity.Observed != 0 || activity.Running != 1 || !reflect.DeepEqual(clusterCoverage, coverage) {
		t.Fatalf("cluster status exposed activity outside the member grant: %+v, %+v", activity, clusterCoverage)
	}
	trust.hidden = coverage[0].Contributions[0].TaskID
	activity, clusterCoverage = status()
	if activity.Observed != 1 || len(clusterCoverage) != 1 ||
		clusterCoverage[0].Status != "pending" || len(clusterCoverage[0].Contributions) != 0 {
		t.Fatalf("cluster status exposed the receipt outside the member grant: %+v, %+v", activity, clusterCoverage)
	}
	trust.hidden = ""

	offline := authority
	offline.node.Instance = ""
	controller.Authority = offline
	gateway.Backend.Queries = controller
	activity, clusterCoverage = status()
	if activity.Observed != 0 || activity.Running != 1 || len(clusterCoverage) != 1 ||
		clusterCoverage[0].Status != "pending" || len(clusterCoverage[0].Contributions) != 1 ||
		clusterCoverage[0].Contributions[0].ReceiptID != "" {
		t.Fatalf("unreachable node lost checkpoint progress or supplied evidence: %+v, %+v", activity, clusterCoverage)
	}
	view = surface()
	if len(view.Members) < 2 || view.Members[1].ID != running {
		t.Fatalf("unreachable node lost checkpoint members: %+v", view.Members)
	}
	row = view.Members[1]
	if row.Run == nil || row.Generation == nil || row.Progress == nil || row.Progress.State != "unknown" ||
		row.Progress.Stage != "" || row.Progress.Step != "" {
		t.Fatalf("unreachable node lost the run binding or supplied activity: %+v", row)
	}
	controller.Authority = authority
	return controller
}

func startProgressObserver(t *testing.T, f *gitGraphFixture, interval time.Duration, sample ports.ParentActivityReader) (<-chan ports.NoticeAttempt, func()) {
	t.Helper()
	sent := make(chan ports.NoticeAttempt, 4)
	sender := observerFixtureSender(func(ctx context.Context, attempt ports.NoticeAttempt) (*ports.QueueReceipt, error) {
		select {
		case sent <- attempt:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &ports.QueueReceipt{AttemptID: attempt.AttemptID, Binding: attempt.Binding, Target: session, MessageID: observerFixtureReceipt}, nil
	})
	o, err := observer.New(observer.Dependencies{
		Role: observer.LocalAuthority, Lifetime: f.ctx, Locks: platform.Locks{}, LockPath: filepath.Join(f.root, "progress-observer.lock"),
		Process: ports.ProcessIdentity{PID: os.Getpid(), Birth: "fixture-observer"}, Rows: noSampling{f.store}, Parents: f.authority,
		Outbox: f.store, ParentOutbox: record.ParentOutbox{Store: f.authority}, Sender: sender, History: f.store,
		Watchdog: f.store, Inspect: f.process, Diff: f.repoGit, Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true}, nil
		},
		ParentPolicy: func(context.Context, ports.Repository) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true, ProgressInterval: interval}, nil
		},
		ParentProgress: func(ctx context.Context) error {
			for range 2 {
				if err := f.authority.SampleParentProgress(ctx, f.parentID, interval, ports.NotificationVerbose, nil, sample); err != nil {
					return err
				}
			}
			return nil
		},
		Fault: func(code ports.ErrorCode) { t.Errorf("Observer fault: %s", code) },
	}, observer.Schedule{Poll: 20 * time.Millisecond, Sample: time.Hour, ReadTimeout: 2 * time.Second, SendTimeout: time.Second})
	must(t, err)
	stop := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, err := o.StopObserver(ctx)
		must(t, err)
	}
	t.Cleanup(stop)
	_, err = o.StartObserver(f.ctx)
	must(t, err)
	return sent, stop
}

func awaitProgressNotice(t *testing.T, sent <-chan ports.NoticeAttempt, kind ports.NoticeKind) ports.Notification {
	t.Helper()
	select {
	case attempt := <-sent:
		if attempt.Notice.Kind != kind || attempt.Notice.Target == nil || *attempt.Notice.Target != session {
			t.Fatalf("unexpected Observer delivery: %+v, expected %s", attempt.Notice, kind)
		}
		return attempt.Notice
	case <-time.After(8 * time.Second):
		t.Fatalf("Observer did not deliver %s", kind)
		return ports.Notification{}
	}
}
