package application

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type VCSWriteRequest struct {
	Key     ports.RequestKey `json:"request_id"`
	Subject ports.VCSSubject `json:"subject"`
	Title   string           `json:"title"`
	Body    string           `json:"body,omitempty"`
}

func (a *Projects) BindVCS(ctx context.Context, c ports.Caller, key ports.RequestKey, s ports.VCSSubject, number int64) (out ports.VCSReceipt, err error) {
	return ports.VCSReceipt{}, api(ports.ErrUnsupportedCapability)
}

func (a *Projects) CreateVCS(ctx context.Context, c ports.Caller, q VCSWriteRequest) (out ports.VCSReceipt, err error) {
	return ports.VCSReceipt{}, api(ports.ErrUnsupportedCapability)
}

func (a *Projects) ReconcileVCS(ctx context.Context, c ports.Caller, id ports.RequestKey) (ports.VCSReceipt, error) {
	d, err := a.historicalVCS(ctx, c, id)
	if err != nil || !d.Issued || !unsettledDelivery(d.Receipt.State) {
		return d.Receipt, err
	}
	subject := d.Receipt.Subject
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		return a.projectRole(tx, c, subject.Project, ports.IssueAdmin)
	})
	if err == nil {
		_, err = a.Tasks.AuthorizeTask(ctx, c, ports.TaskTarget{TaskID: subject.Root, ChildTaskID: subject.Child}, ports.OpResume)
	}
	if err == nil {
		d.Receipt.Correlation = d.Marker
	} else if !accessDenied(err) {
		return ports.VCSReceipt{}, err
	}
	return d.Receipt, nil
}

func (a *Projects) RefreshVCS(ctx context.Context, c ports.Caller, id ports.RequestKey) (ports.VCSReceipt, error) {
	return ports.VCSReceipt{}, api(ports.ErrUnsupportedCapability)
}

func appendVCSEvent(tx ports.ProjectWriteTx, c ports.Caller, r ports.VCSReceipt) error {
	i, err := tx.IssueRecord(r.Subject.Issue)
	if err != nil {
		return err
	}
	return tx.AppendEvent(ports.IssueEvent{Issue: i.ID, Revision: i.Revision, Actor: c.Principal, Kind: "issue.vcs_observed",
		At: time.Now().UTC(), Reason: string(r.ID), VCS: r.Fact})
}

func (a *Projects) IssueVCS(ctx context.Context, c ports.Caller, issue ports.IssueID) (out []ports.VCSReceipt, err error) {
	out = []ports.VCSReceipt{}
	var candidates []ports.VCSReceipt
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueRead); err != nil {
			return err
		}
		candidates, err = tx.VCSReceipts(issue, 100)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, r := range candidates {
		d, err := a.historicalVCS(ctx, c, r.ID)
		if err == nil {
			out = append(out, d.Receipt)
		} else if !accessDenied(err) && !isCode(err, ports.ErrBindingChanged) {
			return nil, err
		}
	}
	return out, nil
}

// TaskVCS resolves a root through the issue's primary link before projecting
// external facts under the same task, repository, and issue ACLs.
func (a *Projects) TaskVCS(ctx context.Context, c ports.Caller, root ports.TaskID) ([]ports.VCSReceipt, error) {
	if !contract.ValidID(string(root), "task") {
		return nil, api(ports.ErrInvalidID)
	}
	var issue ports.IssueID
	err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		link, err := tx.PrimaryLink(a.Repository.Control(), root)
		if err != nil {
			return err
		}
		if link.Issue == "" {
			return api(ports.ErrNotFound)
		}
		issue = link.Issue
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := a.AuthorizeIssueTask(ctx, c, issue, ports.TaskTarget{TaskID: root}, ports.OpStatus); err != nil {
		return nil, err
	}
	rows, err := a.IssueVCS(ctx, c, issue)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(r ports.VCSReceipt) bool { return r.Subject.Root != root }), nil
}
