package application

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (a *Projects) triggerRepo(ctx context.Context, tx ports.ProjectReadTx, caller ports.Caller, r ports.TriggerRule, scope ports.Scope) error {
	if a.RepositoryGrant == nil || !a.RepositoryGrant(ctx, caller, r.Repository, scope) {
		return api(ports.ErrForbidden)
	}
	if err := a.projectRole(tx, caller, r.Project, ports.IssueWrite); err != nil {
		return err
	}
	p, err := tx.Project(r.Project)
	if err == nil && !slices.Contains(p.Repositories, r.Repository) {
		return api(ports.ErrForbidden)
	}
	return err
}

func (a *Projects) GetTriggerRule(ctx context.Context, caller ports.Caller, project ports.ProjectID, id string, version int64) (out ports.TriggerRule, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueAdmin); err != nil {
			return err
		}
		v, err := tx.TriggerVersion(project, id, version)
		if err != nil {
			return err
		}
		if err := a.triggerRepo(ctx, tx, caller, v.Rule, ports.ScopeRead); err != nil {
			return err
		}
		out = v.Rule
		return nil
	})
	return
}

func (a *Projects) TriggerRules(ctx context.Context, caller ports.Caller, project ports.ProjectID, after string) (out ports.ProjectPage[ports.TriggerRule], err error) {
	if after != "" && !contract.ValidAlias(after) {
		return out, api(ports.ErrUsage)
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueAdmin); err != nil {
			return err
		}
		const limit = 50
		out.Items = []ports.TriggerRule{}
		for {
			rules, err := tx.TriggerRules(project, after, limit+1)
			if err != nil {
				return err
			}
			for _, r := range rules {
				after = r.ID
				if err := a.triggerRepo(ctx, tx, caller, r, ports.ScopeRead); accessDenied(err) {
					continue
				} else if err != nil {
					return err
				}
				if len(out.Items) == limit {
					out.HasMore, out.NextCursor = true, out.Items[limit-1].ID
					return nil
				}
				out.Items = append(out.Items, r)
			}
			if len(rules) <= limit {
				return nil
			}
		}
	})
	return
}

func (a *Projects) TriggerReceipts(ctx context.Context, caller ports.Caller, project ports.ProjectID, rule string) (out []ports.TriggerReceipt, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueAdmin); err != nil {
			return err
		}
		rows, err := tx.RecentTriggers(project, rule, 100)
		if err != nil {
			return err
		}
		out = []ports.TriggerReceipt{}
		for _, row := range rows {
			v, err := tx.TriggerVersion(project, rule, row.Version)
			if err != nil {
				return err
			}
			if err := a.triggerRepo(ctx, tx, caller, v.Rule, ports.ScopeRead); accessDenied(err) {
				continue
			} else if err != nil {
				return err
			}
			out = append(out, row)
		}
		return nil
	})
	return
}

func (a *Projects) lookupTriggerResume(ctx context.Context, d ports.TriggerRecord, v ports.TriggerVersion) (string, string) {
	lookup, ok := a.Tasks.(interface {
		TriggerResumeReceipt(context.Context, ports.Caller, ports.ResumeRequest) (*ports.ControlReceipt, error)
	})
	if !ok {
		return "unknown", "resume_outcome_unknown"
	}
	call, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := lookup.TriggerResumeReceipt(call, v.Caller, ports.ResumeRequest{
		Automatic: true, Expected: d.Resume, Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: v.Rule.Root}, Key: &d.Receipt.ID}})
	if err != nil || r == nil || r.Task.ID != v.Rule.Root {
		return "unknown", "resume_outcome_unknown"
	}
	switch r.State {
	case ports.EffectApplied, ports.EffectPrepared:
		return "accepted", ""
	case ports.EffectRejected, ports.EffectNotIssued:
		return "failed", "resume_not_launched"
	default:
		return "unknown", "resume_outcome_unknown"
	}
}

// WakeupInbox reads routed reminders under current issue and membership grants.
func (a *Projects) WakeupInbox(ctx context.Context, c ports.Caller) (out []ports.TriggerReceipt, err error) {
	out = []ports.TriggerReceipt{}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.principal(tx, c); err != nil {
			return err
		}
		rows, err := tx.WakeupReceipts(c.Principal, 100)
		if err != nil {
			return err
		}
		for _, row := range rows {
			v, err := a.AuthorizeIssueIn(tx, c, row.Issue, ports.IssueWrite)
			switch {
			case accessDenied(err):
			case err != nil:
				return err
			case v.Issue.Assignee == c.Principal && v.Issue.Stage != ports.IssueArchived:
				out = append(out, row)
			}
		}
		return nil
	})
	return
}
