package application_test

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestHistoricalBusinessHandoffAndDelivery(t *testing.T) {
	f := projectSetup(t)
	issue, native := triggerLinkedIssue(t, f)
	f.app.TriggerGrantCurrent = func(_ ports.Caller, repo ports.RepoAlias, _ ports.Scope) bool { return repo == "demo" }
	rule := ports.TriggerRule{Project: issue.Project, ID: "legacy", Version: 1, Repository: "demo", Source: "manual", Action: "resume", Root: native.binding.ID, Issue: issue.ID}
	trigger := ports.TriggerReceipt{ID: "historical-trigger", Project: issue.Project, Rule: rule.ID, Version: 1, Issue: issue.ID, State: "pending", At: time.Now()}
	vcs := ports.VCSReceipt{ID: "historical-delivery", State: "unknown", Subject: ports.VCSSubject{Project: issue.Project, Issue: issue.ID, Root: native.binding.ID, Remote: "retired"}}
	projectMust(t, f.app.Repository.Write(t.Context(), func(tx ports.ProjectWriteTx) error {
		if err := tx.InsertTriggerVersion(ports.TriggerVersion{Rule: rule, Caller: operator}); err != nil {
			return err
		}
		if err := tx.InsertTriggerRecord(ports.TriggerRecord{Receipt: trigger}); err != nil {
			return err
		}
		return tx.InsertVCSIntent(ports.VCSIntent{Receipt: vcs, Caller: operator, Issued: true, Marker: "historical-marker"})
	}))
	_, err := f.app.PutTriggerRule(t.Context(), operator, application.TriggerAdminRequest{Rule: rule}, "")
	projectCode(t, err, ports.ErrUnsupportedCapability)
	_, err = f.app.FireTrigger(t.Context(), operator, issue.Project, rule.ID, ports.TriggerDelivery{Source: "manual", ID: "next"})
	projectCode(t, err, ports.ErrUnsupportedCapability)
	projectCode(t, f.app.AdvanceTriggers(t.Context()), ports.ErrUnsupportedCapability)
	receipt, err := f.app.ReconcileTrigger(t.Context(), operator, issue.Project, rule.ID, trigger.ID)
	projectMust(t, err)
	if receipt.State != "skipped" || receipt.Reason != "external_handoff" || native.resumes != 0 {
		t.Fatalf("unexpected reconciliation: %+v, resumes=%d", receipt, native.resumes)
	}
	_, err = f.app.CreateVCS(t.Context(), operator, application.VCSWriteRequest{})
	projectCode(t, err, ports.ErrUnsupportedCapability)
	_, err = f.app.RefreshVCS(t.Context(), operator, vcs.ID)
	projectCode(t, err, ports.ErrUnsupportedCapability)
	results, err := f.app.IssueVCS(t.Context(), operator, issue.ID)
	projectMust(t, err)
	if len(results) != 1 || results[0].ID != vcs.ID {
		t.Fatalf("history without provider config: %+v", results)
	}
	link := ports.ExternalDelivery{URL: "https://example.invalid/review/12"}
	for range 2 {
		got, err := f.app.SettleHistoricalVCS(t.Context(), operator, vcs.ID, "record-result", link)
		projectMust(t, err)
		if got.External == nil || *got.External != link || got.State != "accepted" {
			t.Fatalf("historical outcome: %+v", got)
		}
	}
	out, err := f.app.RecordIssueDelivery(t.Context(), operator, ports.IssueMutation{Issue: issue.ID, Expected: issue.Revision, Key: "report-link"}, native.binding.ID, link)
	projectMust(t, err)
	if out.Delivery == nil || out.DeliveryTask != native.binding.ID {
		t.Fatalf("result record: %+v", out)
	}
	timeline, err := f.app.IssueTimeline(t.Context(), operator, issue.ID, "", 50)
	projectMust(t, err)
	seen := map[string]bool{}
	for _, event := range timeline.Items {
		seen[event.Kind] = true
	}
	if !seen["issue.vcs_observed"] || !seen["issue.delivery_recorded"] {
		t.Fatalf("delivery history: %+v", timeline.Items)
	}
}

func TestHistoricalTriggerDispatchReconcilesWithoutSubmitting(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	issue := f.issue(t, "historical-trigger-issue", "Existing triggered issue")
	rule := ports.TriggerRule{Project: issue.Project, ID: "legacy-create", Version: 1, Repository: "demo", Source: "schedule", Action: "create"}
	f.app.TriggerGrantCurrent = func(_ ports.Caller, repo ports.RepoAlias, _ ports.Scope) bool { return repo == "demo" }
	root := ports.TaskBinding{ID: "task-11111111111111111111111111111111", Kind: ports.StandaloneTask, Owner: operator.Principal}
	lookups := 0
	f.app.Tasks = projectDispatchFixture{
		submit: func(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error) {
			t.Fatal("historical reconciliation attempted to submit a task")
			return ports.SubmissionReceipt{}, nil
		},
		lookup: func(_ context.Context, caller ports.Caller, req ports.SubmitRequest) (*ports.TaskBinding, error) {
			lookups++
			if caller != operator || req.Key == nil || *req.Key != "legacy-issued" {
				t.Fatalf("lookup lost the original request binding: %+v %+v", caller, req)
			}
			return &root, nil
		},
	}
	pending := ports.TriggerReceipt{ID: "legacy-pending", Project: issue.Project, Rule: rule.ID, Version: 1,
		Issue: issue.ID, Dispatch: "dispatch-11111111111111111111111111111111", State: "pending", At: time.Now()}
	issued := pending
	issued.ID, issued.Dispatch, issued.State = "legacy-issued", "dispatch-22222222222222222222222222222222", "in_flight"
	projectMust(t, f.app.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := tx.InsertTriggerVersion(ports.TriggerVersion{Rule: rule, Caller: operator}); err != nil {
			return err
		}
		for _, r := range []ports.TriggerReceipt{pending, issued} {
			d := ports.ProjectDispatchIntent{Receipt: ports.DispatchReceipt{ID: r.Dispatch, Issue: issue.ID, State: ports.DispatchPending},
				Caller: operator, Purpose: "historical fixture", Trigger: &r, Request: ports.SubmitRequest{
					Key: &r.ID, SpecSource: ports.SpecSource{RepoAlias: "demo", RawSpec: ports.JSONDocument(`{"objective":"synthetic"}`)},
				}}
			if err := tx.InsertDispatch(d); err != nil {
				return err
			}
			if r.ID == issued.ID {
				d.Issued, d.Attempt, d.Receipt.State = true, 1, ports.DispatchInFlight
				if err := tx.UpdateDispatch(d, 0); err != nil {
					return err
				}
			}
			if err := tx.InsertTriggerRecord(ports.TriggerRecord{Receipt: r}); err != nil {
				return err
			}
		}
		return nil
	}))
	ready, err := f.app.ReadyProjectDispatches(ctx, 10)
	projectMust(t, err)
	if len(ready) != 0 {
		t.Fatalf("ordinary background queue selected historical trigger dispatches: %v", ready)
	}
	handoff, err := f.app.ReconcileTrigger(ctx, operator, issue.Project, rule.ID, pending.ID)
	projectMust(t, err)
	settled, err := f.app.ReconcileTrigger(ctx, operator, issue.Project, rule.ID, issued.ID)
	projectMust(t, err)
	if handoff.State != "skipped" || handoff.Reason != "external_handoff" || settled.State != "accepted" || settled.Root != root.ID || lookups != 1 {
		t.Fatalf("historical dispatch results: handoff=%+v settled=%+v lookups=%d", handoff, settled, lookups)
	}
}

func TestTaskRepairWithoutOrganizationStage(t *testing.T) {
	f := projectSetup(t)
	issue, native := triggerLinkedIssue(t, f)
	child := ports.TaskID("task-22222222222222222222222222222222")
	run := ports.RunID("run-11111111111111111111111111111111")
	target := ports.TeamTaskTarget{TaskID: native.binding.ID, ChildTaskID: &child}
	product := ports.ProductID("product-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	applied := 0
	f.app.TeamTasks = blockingTeamTasks{
		facts:   ports.TeamTaskFacts{Child: "up", Target: target, State: "passed", Product: product, Generation: 1, Run: &run},
		onApply: func(context.Context) error { applied++; return nil },
	}
	q := ports.IssueTeamAction{IssueMutation: ports.IssueMutation{Issue: issue.ID, Expected: issue.Revision, Key: "advance-disabled"}, Action: "advance", Reason: "old stage"}
	_, err := f.app.IssueTeamAction(t.Context(), operator, q)
	projectCode(t, err, ports.ErrUnsupportedCapability)
	q.Action, q.Key, q.Reason = "propose_repair", "request-bound-repair", "Rebuild the selected product"
	q.Repair = &ports.GraphRepair{Target: target, Generation: 1, Run: &run, Product: product}
	flow, err := f.app.IssueTeamAction(t.Context(), operator, q)
	projectMust(t, err)
	if !flow.Repair.Pending() || flow.Template.Name != "" {
		t.Fatalf("repair depends on a template: %+v", flow)
	}
	q.Action, q.Key, q.Expected, q.Repair = "apply_repair", "apply-bound-repair", q.Expected+1, nil
	flow, err = f.app.IssueTeamAction(t.Context(), operator, q)
	projectMust(t, err)
	after, err := f.app.AuthorizeIssue(t.Context(), operator, issue.ID, ports.IssueRead)
	projectMust(t, err)
	if applied != 1 || flow.Repair.Receipt == nil || after.Stage != issue.Stage || after.Assignee != issue.Assignee {
		t.Fatalf("native settlement changed the issue stage: %+v, repair=%+v, applications=%d", after, flow.Repair, applied)
	}
}
