package application

import (
	"context"
	"net/url"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ReconcileTrigger settles a specific retained delivery from existing receipts.
// Issued operations with no witnessed outcome keep their original ambiguity.
func (a *Projects) ReconcileTrigger(ctx context.Context, c ports.Caller, project ports.ProjectID, rule string, id ports.RequestKey) (out ports.TriggerReceipt, err error) {
	var initial ports.TriggerRecord
	var version ports.TriggerVersion
	read := func(tx ports.ProjectReadTx) (ports.TriggerRecord, error) {
		var d ports.TriggerRecord
		if err := a.projectRole(tx, c, project, ports.IssueAdmin); err != nil {
			return d, err
		}
		d, err := tx.TriggerRecord(id)
		if err != nil {
			return d, err
		}
		if d.Receipt.Project != project || d.Receipt.Rule != rule {
			return d, api(ports.ErrNotFound)
		}
		v, err := tx.TriggerVersion(project, rule, d.Receipt.Version)
		if err != nil {
			return d, err
		}
		return d, a.triggerRepo(ctx, tx, c, v.Rule, ports.ScopeControl)
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		initial, err = read(tx)
		if err != nil {
			return err
		}
		version, err = tx.TriggerVersion(project, rule, initial.Receipt.Version)
		return err
	})
	if err != nil {
		return out, err
	}
	out = initial.Receipt
	if !unsettledDelivery(out.State) {
		return out, nil
	}
	if initial.LeaseUntil.After(time.Now()) {
		return out, api(ports.ErrBusy)
	}
	state, reason, root := "skipped", "external_handoff", ports.TaskID("")
	switch {
	case out.Dispatch != "":
		receipt, err := a.DispatchProjectIntent(ctx, out.Dispatch)
		if err != nil {
			return out, err
		}
		switch receipt.State {
		case ports.DispatchAccepted:
			state, reason, root = "accepted", "", receipt.Root
		case ports.DispatchDenied:
		default:
			state, reason = "unknown", "submit_outcome_unknown"
		}
	case initial.Issued:
		state, reason = a.lookupTriggerResume(ctx, initial, version)
		if state == "accepted" {
			root = version.Rule.Root
		}
	}
	err = dispatchWriteProject(ctx, a.Repository, project, func(tx ports.ProjectWriteTx) error {
		d, err := read(tx)
		if err != nil {
			return err
		}
		out = d.Receipt
		if !unsettledDelivery(out.State) {
			return nil
		}
		if d.Attempt != initial.Attempt || d.Issued != initial.Issued || d.Receipt.Dispatch != initial.Receipt.Dispatch {
			return api(ports.ErrStaleRequest)
		}
		out.State, out.Reason, out.Root = state, reason, root
		d.Receipt, d.LeaseUntil = out, time.Time{}
		return tx.UpdateTriggerRecord(d)
	})
	return out, err
}

func unsettledDelivery(state string) bool {
	return state == "pending" || state == "in_flight" || state == "unknown"
}

func (a *Projects) historicalVCS(ctx context.Context, c ports.Caller, id ports.RequestKey) (out ports.VCSIntent, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		out, err = tx.VCSIntent(id)
		if err != nil {
			return err
		}
		subject := out.Receipt.Subject
		issue, err := a.AuthorizeIssueIn(tx, c, subject.Issue, ports.IssueRead)
		if err == nil && issue.Issue.Project != subject.Project {
			return api(ports.ErrNotFound)
		}
		return err
	})
	if err == nil {
		s := out.Receipt.Subject
		err = a.AuthorizeIssueTask(ctx, c, s.Issue, ports.TaskTarget{TaskID: s.Root, ChildTaskID: s.Child}, ports.OpEvidence)
	}
	return
}

func validExternalDelivery(outcome ports.ExternalDelivery) bool {
	if (outcome.URL == "") == (outcome.Error == "") || !validText(outcome.Error, 4096, false) {
		return false
	}
	if outcome.URL == "" {
		return true
	}
	link, err := url.Parse(outcome.URL)
	return err == nil && len(outcome.URL) <= 4096 && (link.Scheme == "https" || link.Scheme == "http") &&
		link.Hostname() != "" && link.User == nil && link.Opaque == ""
}

// RecordIssueDelivery stores a caller-provided result under a linked task.
func (a *Projects) RecordIssueDelivery(ctx context.Context, c ports.Caller, q ports.IssueMutation, root ports.TaskID,
	outcome ports.ExternalDelivery) (out ports.IssueEvent, err error) {
	if !contract.ValidID(string(root), "task") || !validExternalDelivery(outcome) {
		return out, api(ports.ErrUsage)
	}
	if _, err := a.AuthorizeIssue(ctx, c, q.Issue, ports.IssueWrite); err != nil {
		return out, err
	}
	if a.Tasks == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	if _, err := a.Tasks.AuthorizeTask(ctx, c, ports.TaskTarget{TaskID: root}, ports.OpStatus); err != nil {
		return out, err
	}
	err = a.issueWriter(q.Issue, c.Principal)(ctx, false, func(tx ports.ProjectWriteTx) error {
		if err := a.requirePrimaryTeamLink(tx, q.Issue, root); err != nil {
			return err
		}
		out, err = changeIssue(a, tx, c, q, ports.IssueWrite, "issue.delivery_recorded", []any{root, outcome},
			func(_ *ports.Issue, event *ports.IssueEvent) (ports.IssueEvent, error) {
				event.DeliveryTask, event.Delivery = root, &outcome
				event.Fields = []string{"delivery"}
				return *event, nil
			})
		return err
	})
	return out, err
}

// SettleHistoricalVCS records an explicitly supplied external outcome. The
// original subject, correlation marker and issue link are retained.
func (a *Projects) SettleHistoricalVCS(ctx context.Context, c ports.Caller, id, key ports.RequestKey, outcome ports.ExternalDelivery) (out ports.VCSReceipt, err error) {
	if !contract.ValidRequestKey(string(id)) || !contract.ValidRequestKey(string(key)) || !validExternalDelivery(outcome) {
		return out, api(ports.ErrUsage)
	}
	d, err := a.historicalVCS(ctx, c, id)
	if err != nil {
		return out, err
	}
	subject := d.Receipt.Subject
	if a.Tasks == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	if _, err := a.Tasks.AuthorizeTask(ctx, c, ports.TaskTarget{TaskID: subject.Root, ChildTaskID: subject.Child}, ports.OpResume); err != nil {
		return out, err
	}
	err = dispatchWriteProject(ctx, a.Repository, subject.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, c, subject.Project, ports.IssueAdmin); err != nil {
			return err
		}
		out, err = projectRequest(tx, c, key, "vcs.external_settle", []any{id, outcome}, func() (ports.VCSReceipt, error) {
			current, err := tx.VCSIntent(id)
			if err != nil {
				return out, err
			}
			if current.Receipt.Subject.Project != subject.Project || current.Receipt.Subject.Issue != subject.Issue ||
				current.Receipt.Subject.Root != subject.Root {
				return out, api(ports.ErrBindingChanged)
			}
			if !unsettledDelivery(current.Receipt.State) || current.LeaseUntil.After(time.Now()) {
				return out, api(ports.ErrBusy)
			}
			current.Receipt.State, current.Receipt.Reason = "accepted", "external_result"
			if outcome.Error != "" {
				current.Receipt.State = "failed"
			}
			current.Receipt.External, current.LeaseUntil = &outcome, time.Time{}
			if err := tx.UpdateVCSIntent(current); err != nil {
				return out, err
			}
			return current.Receipt, appendVCSEvent(tx, c, current.Receipt)
		})
		return err
	})
	return
}
