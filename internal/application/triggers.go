package application

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type TriggerAdminRequest struct {
	Key      ports.RequestKey  `json:"request_id"`
	Expected int64             `json:"expected_version"`
	Rule     ports.TriggerRule `json:"rule"`
	RunAs    ports.PrincipalID `json:"run_as,omitempty"`
}

func (a *Projects) PutTriggerRule(ctx context.Context, caller ports.Caller, q TriggerAdminRequest, binding ports.SHA256) (out ports.TriggerRule, err error) {
	return out, api(ports.ErrUnsupportedCapability)
}

func (a *Projects) triggerDelegated(publisher, actor ports.Caller, r ports.TriggerRule) bool {
	return publisher.Principal == actor.Principal ||
		a.TriggerDelegationCurrent != nil && a.TriggerDelegationCurrent(publisher, actor, r.Repository, r.Action)
}

func (a *Projects) triggerGrant(ctx context.Context, caller ports.Caller, repo ports.RepoAlias, scope ports.Scope) bool {
	if a.TriggerGrantCurrentCtx != nil {
		return a.TriggerGrantCurrentCtx(ctx, caller, repo, scope)
	}
	return a.TriggerGrantCurrent != nil && a.TriggerGrantCurrent(caller, repo, scope)
}

func (a *Projects) triggerRepo(ctx context.Context, tx ports.ProjectReadTx, caller ports.Caller, r ports.TriggerRule, scope ports.Scope) error {
	if !a.triggerGrant(ctx, caller, r.Repository, scope) {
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

func (a *Projects) triggerIssue(tx ports.ProjectReadTx, actor ports.Caller, r ports.TriggerRule) (ports.Issue, error) {
	v, err := a.AuthorizeIssueIn(tx, actor, r.Issue, ports.IssueWrite)
	if err == nil && v.Issue.Project != r.Project {
		err = api(ports.ErrNotFound)
	}
	if err == nil && r.Root != "" {
		var link ports.IssueTaskLink
		link, err = tx.PrimaryLink(a.Repository.Control(), r.Root)
		if err == nil && link.Issue != r.Issue {
			err = api(ports.ErrNotFound)
		}
	}
	return v.Issue, err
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

func (a *Projects) FireTrigger(ctx context.Context, caller ports.Caller, project ports.ProjectID, rule string, d ports.TriggerDelivery) (ports.TriggerReceipt, error) {
	if (d.Source != "manual" && d.Source != "schedule") || d.Event != "" || d.Self || d.ObservedBody != "" || d.SourceBinding != "" {
		return ports.TriggerReceipt{}, api(ports.ErrUsage)
	}
	return ports.TriggerReceipt{}, api(ports.ErrUnsupportedCapability)
}

// ReceiveTrigger accepts only events verified and bound by the host ingress.
func (a *Projects) ReceiveTrigger(ctx context.Context, project ports.ProjectID, rule string, d ports.TriggerDelivery) (ports.TriggerReceipt, error) {
	if d.Source == "manual" || d.Source == "schedule" || !contract.ValidSHA(d.ObservedBody) ||
		!contract.ValidSHA(d.SourceBinding) || d.Version != 0 || d.Event == "" {
		return ports.TriggerReceipt{}, api(ports.ErrUsage)
	}
	return ports.TriggerReceipt{}, api(ports.ErrUnsupportedCapability)
}

func (a *Projects) triggerGate(ctx context.Context, tx ports.ProjectReadTx, v ports.TriggerVersion, r ports.TriggerReceipt) (string, error) {
	current, err := tx.TriggerVersion(r.Project, r.Rule, 0)
	if err != nil {
		return "", err
	}
	if current.Rule.State != "active" {
		return current.Rule.State, nil
	}
	if current.Rule.Version != v.Rule.Version {
		return "superseded", nil
	}
	if v.SourceBinding != "" && (a.TriggerSourceCurrent == nil ||
		a.TriggerSourceCurrent(r.Project, r.Rule, v.Rule.Source) != v.SourceBinding) {
		return "source_revoked", nil
	}
	now, err := tx.Now()
	if err != nil {
		return "", err
	}
	if !v.Rule.ExpiresAt.IsZero() && !now.Before(v.Rule.ExpiresAt) {
		return "expired", nil
	}
	if r.Delivery.Source == "schedule" && (r.Delivery.Occurrence.After(now) ||
		!now.Before(r.Delivery.Occurrence.Add(time.Duration(v.Rule.WindowSeconds)*time.Second))) {
		return "outside_window", nil
	}
	publisher := v.Publisher
	if publisher.Principal == "" {
		publisher = v.Caller
	}
	err = a.projectRole(tx, publisher, r.Project, ports.IssueAdmin)
	if err == nil {
		err = a.triggerRepo(ctx, tx, publisher, v.Rule, ports.ScopeControl)
	}
	if err == nil && !a.triggerDelegated(publisher, v.Caller, v.Rule) {
		err = api(ports.ErrForbidden)
	}
	if err == nil {
		err = a.triggerRepo(ctx, tx, v.Caller, v.Rule, ports.ScopeControl)
	}
	if accessDenied(err) {
		return "authorization_revoked", nil
	}
	if err == nil && v.Rule.Issue != "" {
		var issue ports.Issue
		issue, err = a.triggerIssue(tx, v.Caller, v.Rule)
		if accessDenied(err) {
			return "authorization_revoked", nil
		}
		if err == nil && issue.Stage == ports.IssueArchived {
			return "issue_archived", nil
		}
	}
	return "", err
}

func (a *Projects) currentTrigger(ctx context.Context, tx ports.ProjectReadTx, r ports.TriggerReceipt) (string, error) {
	v, err := tx.TriggerVersion(r.Project, r.Rule, r.Version)
	if err != nil {
		return "", err
	}
	return a.triggerGate(ctx, tx, v, r)
}

func (a *Projects) AdvanceTriggers(ctx context.Context) error {
	return api(ports.ErrUnsupportedCapability)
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
