package application

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// TaskDeliveryReport is a task-level report. Even a merge SHA is not a
// binding to an accepted worktree or evidence of the current remote HEAD.
type TaskDeliveryReport struct {
	Source     string     `json:"source"`
	Ref        string     `json:"ref"`
	Actor      string     `json:"actor,omitempty"`
	At         *time.Time `json:"at,omitempty"`
	URL        string     `json:"url,omitempty"`
	Error      string     `json:"error,omitempty"`
	Provider   string     `json:"provider,omitempty"`
	Repository string     `json:"repository,omitempty"`
	Base       string     `json:"base,omitempty"`
	Commit     string     `json:"commit,omitempty"`
	State      string     `json:"state,omitempty"`
}

type TaskDeliveryFacts struct {
	TaskID  ports.TaskID         `json:"task_id"`
	Reports []TaskDeliveryReport `json:"reports"`
}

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
		return TaskDeliveryFacts{TaskID: root, Reports: []TaskDeliveryReport{}}, nil
	}
	if err := a.AuthorizeIssueTask(ctx, c, issue, target, ports.OpEvidence); err != nil {
		return empty, err
	}

	reports := []TaskDeliveryReport{}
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
			r := TaskDeliveryReport{Source: e.Kind, Ref: fmt.Sprintf("%s@%d", e.Issue, e.Revision),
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
			r := TaskDeliveryReport{Source: "historical_vcs", Ref: string(row.ID), Provider: f.Provider,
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
			reports = append(reports, TaskDeliveryReport{Source: "historical_settlement", Ref: string(row.ID),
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
	return TaskDeliveryFacts{TaskID: root, Reports: reports}, nil
}
