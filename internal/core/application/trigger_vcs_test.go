package application_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type triggerTaskFixture struct {
	application.NativeProjectTasks
	binding ports.TaskBinding
}

func (n *triggerTaskFixture) AuthorizeTask(_ context.Context, _ ports.Caller, _ ports.TaskTarget, _ ports.Operation) (ports.TaskBinding, error) {
	return n.binding, nil
}

func (n *triggerTaskFixture) CheckProjectTaskRepo(_ context.Context, _ ports.Caller, _ ports.TaskBinding, _ ports.Operation, repo ports.RepoAlias) error {
	if repo != n.binding.Repository.Alias {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	return nil
}

func triggerLinkedIssue(t *testing.T, f projectFixture) (ports.Issue, *triggerTaskFixture) {
	t.Helper()
	i := f.issue(t, "fixture-issue", "Existing issue")
	native := &triggerTaskFixture{binding: ports.TaskBinding{ID: "task-11111111111111111111111111111111", Kind: ports.StandaloneTask,
		Owner: operator.Principal, Repository: ports.Repository{Alias: "demo"}}}
	f.app.Tasks, f.other.Tasks = native, native
	_, err := f.app.LinkIssueTask(t.Context(), operator, ports.LinkIssueTask{IssueMutation: ports.IssueMutation{Issue: i.ID, Expected: i.Revision, Key: "link-root"},
		Root: native.binding.ID, Purpose: "fixture", Primary: true})
	projectMust(t, err)
	i.Revision++
	return i, native
}

func TestHistoricalTaskVCSReadback(t *testing.T) {
	f := projectSetup(t)
	issue, native := triggerLinkedIssue(t, f)
	receipt := ports.VCSReceipt{ID: "retained-vcs", State: "unknown", Subject: ports.VCSSubject{
		Issue: issue.ID, Project: issue.Project, Root: native.binding.ID, Remote: "retired-provider",
	}}
	seedHistoricalRows(t, f.path, func(tx *sql.Tx) {
		seedVCSIntent(t, tx, ports.VCSIntent{Receipt: receipt, Caller: operator, Issued: true, Marker: "retained-correlation"})
	})
	rows, err := f.app.TaskVCS(t.Context(), operator, native.binding.ID)
	projectMust(t, err)
	if len(rows) != 1 || rows[0] != receipt {
		t.Fatalf("unexpected task VCS history: %+v", rows)
	}
	out, err := f.app.ReconcileVCS(t.Context(), operator, receipt.ID)
	projectMust(t, err)
	if out.Correlation != "retained-correlation" || out.State != "unknown" {
		t.Fatalf("reconciliation changed the unsettled receipt: %+v", out)
	}
}

func TestHistoricalWakeupInboxFollowsCurrentAssignmentAndMembership(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	assignee := f.person(t, "recipient", ports.ProjectMember)
	replacement := f.person(t, "replacement", ports.ProjectMember)
	issue := f.issue(t, "fixture-issue", "Issue with a historical reminder")
	assign := func(key ports.RequestKey, c ports.Caller) {
		t.Helper()
		updated, err := f.app.AssignIssue(ctx, operator, ports.IssueMutation{Issue: issue.ID, Key: key, Expected: issue.Revision},
			c.Principal, "Reminder visibility fixture")
		projectMust(t, err)
		issue = updated
	}
	assign("initial-assignment", assignee)
	rule := ports.TriggerRule{Project: issue.Project, ID: "wake", Version: 1, Repository: "demo",
		Action: "remind", Source: "manual", State: "active", Issue: issue.ID}
	reminder := ports.TriggerRecord{Receipt: ports.TriggerReceipt{
		ID: "retained-reminder", Project: rule.Project, Rule: rule.ID, Version: rule.Version,
		Issue: issue.ID, Recipient: assignee.Principal, State: "accepted", At: time.Now(),
	}}
	seedHistoricalRows(t, f.path, func(tx *sql.Tx) {
		seedTriggerVersion(t, tx, ports.TriggerVersion{Rule: rule, Caller: operator})
		seedTriggerRecord(t, tx, reminder)
	})
	checkInbox := func(c ports.Caller, want ports.RequestKey) {
		t.Helper()
		inbox, err := f.app.WakeupInbox(ctx, c)
		projectMust(t, err)
		if want == "" && len(inbox) == 0 || want != "" && len(inbox) == 1 && inbox[0].ID == want {
			return
		}
		t.Fatalf("inbox for %s = %+v, want receipt %q", c.Principal, inbox, want)
	}
	checkInbox(assignee, reminder.Receipt.ID)
	assign("reassign", replacement)
	checkInbox(assignee, "")
	checkInbox(replacement, "")
	assign("restore-assignment", assignee)
	checkInbox(assignee, reminder.Receipt.ID)
	f.member(t, "revoke-recipient", assignee.Principal, ports.ProjectMember, false)
	checkInbox(assignee, "")
}
