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
