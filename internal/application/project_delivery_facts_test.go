package application_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestStandaloneDeliveryFactsRequiresIssueAndTaskAccess(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	member := f.person(t, "issue-only-reader", ports.ProjectMember)
	outsider := f.person(t, "task-only-reader", "")
	issue, native := triggerLinkedIssue(t, f)
	root := native.binding.ID
	granted := map[ports.TaskID]ports.TaskBinding{root: native.binding}
	grants := taskGrants{operator.Principal: granted, outsider.Principal: granted}
	f.app.Tasks = projectTaskReads{grants: grants}

	empty, err := f.app.TaskDeliveryFacts(ctx, operator, root)
	projectMust(t, err)
	if empty.TaskID != root || empty.Reports == nil || len(empty.Reports) != 0 {
		t.Fatalf("absent external evidence: %+v", empty)
	}

	const url = "https://reports.fixture.invalid/pull/1"
	recorded, err := f.app.RecordIssueDelivery(ctx, operator, ports.IssueMutation{Issue: issue.ID, Key: "delivery-fixture", Expected: issue.Revision},
		root, ports.ExternalDelivery{URL: url})
	projectMust(t, err)
	now := time.Now().UTC().Add(-time.Hour)
	historical := ports.VCSReceipt{ID: "delivery-history", State: "accepted", Subject: ports.VCSSubject{
		Issue: issue.ID, Project: issue.Project, Root: root,
	}, Fact: &ports.VCSFact{Provider: "GitHub", Repository: "fixture/repo", State: "merged", Base: "main",
		ObservedAt: now, MergeCommit: "04e0815100000000000000000000000000000000"}}
	projectMust(t, f.app.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		return tx.InsertVCSIntent(ports.VCSIntent{Receipt: historical, Caller: operator, Issued: true})
	}))
	for _, c := range []ports.Caller{member, outsider} {
		got, err := f.app.TaskDeliveryFacts(ctx, c, root)
		projectCode(t, err, ports.ErrNotFound)
		if got.TaskID != "" || len(got.Reports) != 0 {
			t.Fatalf("partially authorized read returned evidence: %+v", got)
		}
	}
	got, err := f.app.TaskDeliveryFacts(ctx, operator, root)
	projectMust(t, err)
	if len(got.Reports) != 2 {
		t.Fatalf("authorized reports: %+v", got)
	}
	report, observation := got.Reports[0], got.Reports[1]
	if report.URL != url || report.Actor != string(recorded.Actor) || report.At == nil ||
		!report.At.Equal(recorded.At) || report.Commit != "" || report.Source != recorded.Kind {
		t.Fatalf("task-level report changed meaning: %+v", report)
	}
	if observation.Source != "historical_vcs" || observation.Commit != string(historical.Fact.MergeCommit) ||
		observation.Base != "main" || observation.At == nil || !observation.At.Equal(now) || observation.Actor != "" {
		t.Fatalf("historical observation changed meaning: %+v", observation)
	}
	readAgain, err := f.app.TaskDeliveryFacts(ctx, operator, root)
	projectMust(t, err)
	latest, err := f.app.AuthorizeIssue(ctx, operator, issue.ID, ports.IssueRead)
	projectMust(t, err)
	if !reflect.DeepEqual(got, readAgain) || latest.Revision != recorded.Revision {
		t.Fatal("reading facts changed the issue or its reports")
	}

	grants[member.Principal] = granted
	_, err = f.app.TaskDeliveryFacts(ctx, member, root)
	projectMust(t, err)
	f.member(t, "revoke-member-delivery", member.Principal, ports.ProjectMember, false)
	revoked, err := f.app.TaskDeliveryFacts(ctx, member, root)
	projectCode(t, err, ports.ErrNotFound)
	if len(revoked.Reports) != 0 {
		t.Fatalf("revoked read returned reports: %+v", revoked)
	}
}
