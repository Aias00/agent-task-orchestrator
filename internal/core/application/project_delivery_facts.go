package application

import (
	"context"
	"fmt"
	"sort"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type TaskDeliveryFacts = ports.TaskDeliveryFacts

func (a *Projects) TaskDeliveryFacts(ctx context.Context, c ports.Caller, root ports.TaskID) (TaskDeliveryFacts, error) {
	var empty TaskDeliveryFacts
	if !contract.ValidID(string(root), "task") {
		return empty, api(ports.ErrInvalidID)
	}
	var issue ports.IssueID
	err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		link, err := tx.PrimaryLink(a.Repository.Control(), root)
		if err != nil {
			return err
		}
		issue = link.Issue
		return nil
	})
	if err != nil {
		return empty, err
	}
	target := ports.TaskTarget{TaskID: root}
	if issue == "" {
		if a.Tasks == nil {
			return empty, api(ports.ErrNotFound)
		}
		binding, err := a.Tasks.AuthorizeTask(ctx, c, target, ports.OpEvidence)
		if err != nil {
			return empty, err
		}
		if !bindingForTarget(binding, target) {
			return empty, api(ports.ErrNotFound)
		}
		return TaskDeliveryFacts{TaskID: root, Reports: []ports.TaskDeliveryReport{}}, nil
	}
	if err := a.AuthorizeIssueTask(ctx, c, issue, target, ports.OpEvidence); err != nil {
		return empty, err
	}

	reports := []ports.TaskDeliveryReport{}
	cursor := ""
	for {
		page, err := a.IssueTimeline(ctx, c, issue, cursor, 100)
		if err != nil {
			return empty, err
		}
		for _, e := range page.Items {
			if e.Kind != "issue.delivery_recorded" || e.Issue != issue || e.DeliveryTask != root || e.Delivery == nil {
				continue
			}
			r := ports.TaskDeliveryReport{Source: e.Kind, Ref: fmt.Sprintf("%s@%d", e.Issue, e.Revision),
				Actor: string(e.Actor), URL: e.Delivery.URL, Error: e.Delivery.Error}
			if !e.At.IsZero() {
				r.At = &e.At
			}
			reports = append(reports, r)
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	rows, err := a.IssueVCS(ctx, c, issue)
	if err != nil {
		return empty, err
	}
	for _, row := range rows {
		if row.Subject.Root != root || row.Subject.Child != nil {
			continue
		}
		if f := row.Fact; f != nil {
			r := ports.TaskDeliveryReport{Source: "historical_vcs", Ref: string(row.ID), Provider: f.Provider,
				URL: f.URL, State: f.State, Repository: f.Repository, Base: f.Base}
			if f.State == "merged" {
				r.Commit = string(f.MergeCommit)
			}
			if !f.ObservedAt.IsZero() {
				r.At = &f.ObservedAt
			}
			reports = append(reports, r)
		}
		if ext := row.External; ext != nil {
			// The observation time on Fact belongs to the provider snapshot,
			// not to this separately reported external settlement.
			reports = append(reports, ports.TaskDeliveryReport{Source: "historical_settlement", Ref: string(row.ID),
				URL: ext.URL, Error: ext.Error})
		}
	}
	if err := a.AuthorizeIssueTask(ctx, c, issue, target, ports.OpEvidence); err != nil {
		return empty, err
	}
	sort.SliceStable(reports, func(i, j int) bool {
		a, b := reports[i].At, reports[j].At
		return a != nil && (b == nil || a.After(*b))
	})
	return TaskDeliveryFacts{TaskID: root, Reports: reports, Repair: a.repairLink(ctx, c, issue, target)}, nil
}

// A shared evidence grant is insufficient for a repair. A missing or
// inaccessible collaboration record must not hide unrelated delivery facts.
func (a *Projects) repairLink(ctx context.Context, c ports.Caller, issue ports.IssueID, target ports.TaskTarget) *ports.IssueRepairLink {
	if a.TeamTasks == nil || a.Tasks == nil {
		return nil
	}
	root, err := a.Tasks.AuthorizeTask(ctx, c, target, ports.OpStatus)
	if err != nil || root.Kind != ports.ParentTask || root.ID != target.TaskID {
		return nil
	}
	var result *ports.IssueRepairLink
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		v, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueWrite)
		if err != nil || v.Issue.Stage == ports.IssueArchived {
			return err
		}
		person, err := a.principal(tx, c)
		if err != nil || person.Kind != ports.HumanPrincipal {
			return err
		}
		link, err := tx.PrimaryLink(a.Repository.Control(), target.TaskID)
		if err != nil || link.Issue != issue {
			return err
		}
		flow, err := tx.Workflow(issue)
		if err != nil {
			return err
		}
		hint := &ports.IssueRepairLink{Issue: issue, Revision: v.Issue.Revision,
			Owner: root.Owner == c.Principal && link.Owner == c.Principal}
		if flow != nil && flow.Repair.Pending() {
			r := flow.Repair
			if r.Request.Target.TaskID != target.TaskID || !r.Targeted() {
				return nil
			}
			if err := a.authorizeRepairRead(ctx, c, r); err != nil {
				return err
			}
			hint.Pending = true
			hint.Cancel = r.ApplyKey == "" && (r.Actor == c.Principal || v.Role == ports.ProjectAdmin)
		}
		result = hint
		return nil
	})
	if err != nil {
		return nil
	}
	return result
}
