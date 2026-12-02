package application

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// LegacyVCS is the adapter used by historical provider compatibility tests.
// The Go control plane stores and reads delivery results without supplying one.
type LegacyVCS interface {
	Alias() ports.RepoAlias
	Binding() ports.SHA256
	CanRead(ports.PrincipalID) bool
	CanWrite(ports.PrincipalID, string) bool
	ValidBranch(string) bool
	VerifyHead(context.Context, ports.VCSSubject) error
	Inspect(context.Context, ports.VCSSubject, int64) (ports.VCSFact, error)
	Find(context.Context, ports.VCSSubject, string) (*ports.VCSFact, error)
	Create(context.Context, ports.VCSSubject, string, string, string) (ports.VCSFact, error)
	Rejected(error) bool
	CreateValidationRejected(error) bool
	WriteDenied(error) bool
}

type VCSWriteRequest struct {
	Key     ports.RequestKey `json:"request_id"`
	Subject ports.VCSSubject `json:"subject"`
	Title   string           `json:"title"`
	Body    string           `json:"body,omitempty"`
}

func (a *Projects) vcsRemote(c ports.Caller, s ports.VCSSubject, write bool) (LegacyVCS, error) {
	r := a.Remotes[s.Remote]
	if r == nil {
		return nil, api(ports.ErrForbidden)
	}
	if !contract.ValidID(string(s.Root), "task") || s.Child != nil && !contract.ValidID(string(*s.Child), "task") ||
		!r.ValidBranch(s.Head) || !r.ValidBranch(s.Base) || s.Head == s.Base || !contract.ValidOID(s.Commit) {
		return nil, api(ports.ErrUsage)
	}
	if !r.CanRead(c.Principal) || write && !r.CanWrite(c.Principal, s.Base) {
		return nil, api(ports.ErrForbidden)
	}
	return r, nil
}

func (a *Projects) vcsAllowed(tx ports.ProjectReadTx, c ports.Caller, s ports.VCSSubject, r LegacyVCS, write bool) error {
	access := ports.IssueRead
	if write {
		access = ports.IssueWrite
	}
	i, err := a.AuthorizeIssueIn(tx, c, s.Issue, access)
	if err != nil {
		return err
	}
	if i.Issue.Project != s.Project {
		return api(ports.ErrNotFound)
	}
	if write && i.Issue.Stage == ports.IssueArchived {
		return api(ports.ErrForbidden)
	}
	p, err := tx.Project(s.Project)
	if err != nil {
		return err
	}
	if !slices.Contains(p.Repositories, r.Alias()) {
		return api(ports.ErrForbidden)
	}
	link, err := tx.PrimaryLink(a.Repository.Control(), s.Root)
	if err == nil && link.Issue != s.Issue {
		err = api(ports.ErrNotFound)
	}
	return err
}

func (a *Projects) vcsAuthorize(ctx context.Context, c ports.Caller, s ports.VCSSubject, r LegacyVCS, write bool) error {
	if a.Tasks == nil {
		return api(ports.ErrUnsupportedCapability)
	}
	run := func(tx ports.ProjectReadTx) error { return a.vcsAllowed(tx, c, s, r, write) }
	if err := a.Repository.Read(ctx, run); err != nil {
		return err
	}
	target := ports.TaskTarget{TaskID: s.Root, ChildTaskID: s.Child}
	op := ports.OpStatus
	if write {
		// A write grant is independent of task read access and requires the
		// task controller's control scope on this exact binding.
		op = ports.OpResume
	}
	b, err := a.Tasks.AuthorizeTask(ctx, c, target, op)
	if err != nil {
		return err
	}
	if repos, ok := a.Tasks.(interface {
		CheckProjectTaskRepo(context.Context, ports.Caller, ports.TaskBinding, ports.Operation, ports.RepoAlias) error
	}); ok {
		if err := repos.CheckProjectTaskRepo(ctx, c, b, op, r.Alias()); err != nil {
			return err
		}
	} else if b.Repository.Alias != r.Alias() {
		return api(ports.ErrBindingChanged)
	}
	return a.Repository.Read(ctx, run)
}

// BindVCS associates an observed pull request with a task. RefreshVCS updates
// the observation as the platform reports new CI and merge evidence.
func (a *Projects) BindVCS(ctx context.Context, c ports.Caller, key ports.RequestKey, s ports.VCSSubject, number int64) (out ports.VCSReceipt, err error) {
	if !a.LegacyBusiness {
		return ports.VCSReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	if !contract.ValidRequestKey(string(key)) {
		return out, api(ports.ErrUsage)
	}
	r, err := a.vcsRemote(c, s, false)
	if err != nil {
		return out, err
	}
	if err := a.vcsAuthorize(ctx, c, s, r, true); err != nil {
		return out, err
	}
	var replayed bool
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.vcsAllowed(tx, c, s, r, true); err != nil {
			return err
		}
		out, replayed, err = projectReplay[ports.VCSReceipt](tx, c, key, "vcs.bind", []any{s, number, r.Binding()})
		return err
	})
	if err != nil || replayed {
		return out, err
	}
	f, err := r.Inspect(ctx, s, number)
	if err != nil {
		return out, err
	}
	if err := a.vcsAuthorize(ctx, c, s, r, true); err != nil {
		return out, err
	}
	err = writeProject(ctx, a.Repository, s.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.vcsAllowed(tx, c, s, r, true); err != nil {
			return err
		}
		out, err = projectRequest(tx, c, key, "vcs.bind", []any{s, number, r.Binding()}, func() (ports.VCSReceipt, error) {
			id, err := contract.NewID("request")
			if err != nil {
				return ports.VCSReceipt{}, err
			}
			receipt := ports.VCSReceipt{ID: ports.RequestKey(id), Subject: s, State: "accepted", Fact: &f}
			if err := tx.InsertVCSIntent(ports.VCSIntent{Receipt: receipt, Caller: c, Binding: r.Binding()}); err != nil {
				return ports.VCSReceipt{}, err
			}
			return receipt, appendVCSEvent(tx, c, receipt)
		})
		return err
	})
	return out, err
}

func (a *Projects) CreateVCS(ctx context.Context, c ports.Caller, q VCSWriteRequest) (out ports.VCSReceipt, err error) {
	if !a.LegacyBusiness {
		return ports.VCSReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	if !contract.ValidRequestKey(string(q.Key)) || !validText(q.Title, 256, true) || !validText(q.Body, 65536, false) ||
		strings.Contains(q.Body, "<!-- ato-vcs:") {
		return out, api(ports.ErrUsage)
	}
	r, err := a.vcsRemote(c, q.Subject, true)
	if err != nil {
		return out, err
	}
	if err := a.vcsAuthorize(ctx, c, q.Subject, r, true); err != nil {
		return out, err
	}
	idSHA, err := projectDigest([]any{"vcs.create", c.Principal, q.Key})
	if err != nil {
		return out, err
	}
	id := ports.RequestKey("vcs-" + string(idSHA))
	digest, err := projectDigest([]any{q, r.Binding()})
	if err != nil {
		return out, err
	}
	effect, err := projectDigest([]any{"vcs.effect", r.Binding(), q.Subject.Head, q.Subject.Base})
	if err != nil {
		return out, err
	}
	err = writeProject(ctx, a.Repository, q.Subject.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.vcsAllowed(tx, c, q.Subject, r, true); err != nil {
			return err
		}
		existing, err := tx.VCSIntent(id)
		if err == nil {
			if existing.Digest != digest {
				return api(ports.ErrRequestConflict)
			}
			out = existing.Receipt
			return nil
		}
		if !isCode(err, ports.ErrNotFound) {
			return err
		}
		prior, err := tx.VCSEffect(effect)
		if err != nil {
			return err
		}
		if prior != "" {
			return api(ports.ErrRequestConflict)
		}
		marker, err := contract.NewID("request")
		if err != nil {
			return err
		}
		out = ports.VCSReceipt{ID: id, Subject: q.Subject, State: "pending"}
		return tx.InsertVCSIntent(ports.VCSIntent{Receipt: out, Caller: c, Digest: digest, Binding: r.Binding(), Title: q.Title, Body: q.Body, Marker: marker, EffectKey: effect})
	})
	if err != nil || out.State == "accepted" || out.State == "failed" {
		return out, err
	}
	return a.advanceVCS(ctx, c, id, false)
}

func (a *Projects) ReconcileVCS(ctx context.Context, c ports.Caller, id ports.RequestKey) (ports.VCSReceipt, error) {
	if !a.LegacyBusiness {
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
	return a.advanceVCS(ctx, c, id, true)
}

func (a *Projects) readVCS(ctx context.Context, c ports.Caller, id ports.RequestKey) (d ports.VCSIntent, remote LegacyVCS, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		var err error
		d, err = tx.VCSIntent(id)
		if err != nil {
			return err
		}
		remote, err = a.vcsRemote(c, d.Receipt.Subject, false)
		if err != nil {
			return err
		}
		if remote.Binding() != d.Binding {
			return api(ports.ErrBindingChanged)
		}
		return a.vcsAllowed(tx, c, d.Receipt.Subject, remote, false)
	})
	if err == nil {
		err = a.vcsAuthorize(ctx, c, d.Receipt.Subject, remote, false)
	}
	return
}

func (a *Projects) advanceVCS(ctx context.Context, c ports.Caller, id ports.RequestKey, lookupOnly bool) (ports.VCSReceipt, error) {
	initial, r, err := a.readVCS(ctx, c, id)
	if err != nil {
		return ports.VCSReceipt{}, err
	}
	if initial.Receipt.State == "accepted" || initial.Receipt.State == "failed" || lookupOnly && !initial.Issued {
		return initial.Receipt, nil
	}
	if !initial.Issued && (c.Principal != initial.Caller.Principal || !r.CanWrite(c.Principal, initial.Receipt.Subject.Base)) {
		return ports.VCSReceipt{}, api(ports.ErrForbidden)
	}
	var d ports.VCSIntent
	err = dispatchWriteProject(ctx, a.Repository, initial.Receipt.Subject.Project, func(tx ports.ProjectWriteTx) error {
		var err error
		d, err = tx.VCSIntent(id)
		if err != nil {
			return err
		}
		if d.Receipt.Subject.Project != initial.Receipt.Subject.Project {
			return api(ports.ErrBindingChanged)
		}
		if d.Receipt.State == "accepted" || d.Receipt.State == "failed" || lookupOnly && !d.Issued {
			return nil
		}
		if err := a.vcsAllowed(tx, c, d.Receipt.Subject, r, !d.Issued); err != nil {
			return err
		}
		now, err := tx.Now()
		if err != nil {
			return err
		}
		if d.LeaseUntil.After(now) {
			return api(ports.ErrBusy)
		}
		d.Attempt++
		d.Receipt.State = "in_flight"
		d.LeaseUntil = now.Add(dispatchLease)
		return tx.UpdateVCSIntent(d)
	})
	if isCode(err, ports.ErrBusy) {
		current, _, readErr := a.readVCS(ctx, c, id)
		return current.Receipt, readErr
	}
	if err != nil {
		return ports.VCSReceipt{}, err
	}
	if d.Receipt.State != "in_flight" {
		return d.Receipt, nil
	}
	call, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	s := d.Receipt.Subject
	marker := "<!-- ato-vcs:" + d.Marker + " -->"
	state, reason := "unknown", "awaiting_external_receipt"
	var fact *ports.VCSFact
	if d.Issued {
		// Existing receipts may be reconciled with read rights even when
		// the original writer's ACL or credential was revoked.
		observed, err := r.Find(call, s, marker)
		if err == nil && observed != nil {
			state, reason, fact = "accepted", "", observed
		}
	} else {
		state, reason, fact = a.sendVCS(call, c, r, d, marker)
	}
	settle, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	var out ports.VCSReceipt
	err = dispatchWriteProject(settle, a.Repository, d.Receipt.Subject.Project, func(tx ports.ProjectWriteTx) error {
		current, err := tx.VCSIntent(id)
		if err != nil {
			return err
		}
		if current.Receipt.Subject.Project != d.Receipt.Subject.Project {
			return api(ports.ErrBindingChanged)
		}
		if current.Attempt != d.Attempt || current.Receipt.State != "in_flight" {
			return api(ports.ErrLeaseLost)
		}
		out = current.Receipt
		out.State, out.Reason, out.Fact = state, reason, fact
		current.Receipt, current.LeaseUntil = out, time.Time{}
		if state == "failed" {
			current.EffectKey = ""
		}
		if err := tx.UpdateVCSIntent(current); err != nil {
			return err
		}
		if state == "accepted" {
			return appendVCSEvent(tx, c, out)
		}
		return nil
	})
	if err == nil {
		err = a.vcsAuthorize(settle, c, s, r, false)
	}
	if err != nil {
		return ports.VCSReceipt{}, err
	}
	return out, nil
}

func (a *Projects) sendVCS(ctx context.Context, c ports.Caller, r LegacyVCS, d ports.VCSIntent, marker string) (string, string, *ports.VCSFact) {
	s := d.Receipt.Subject
	if err := r.VerifyHead(ctx, s); err != nil {
		if isCode(err, ports.ErrBindingChanged) || r.Rejected(err) {
			return "failed", "remote_head_unavailable", nil
		}
		return "pending", "remote_read_unavailable", nil
	}
	if err := a.vcsAuthorize(ctx, c, s, r, true); err != nil {
		if accessDenied(err) || isCode(err, ports.ErrBindingChanged) {
			return "failed", "write_authorization_denied", nil
		}
		return "pending", "write_authorization_unavailable", nil
	}
	err := writeProject(ctx, a.Repository, s.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.vcsAllowed(tx, c, s, r, true); err != nil {
			return err
		}
		current, err := tx.VCSIntent(d.Receipt.ID)
		if err != nil {
			return err
		}
		if current.Receipt.Subject.Project != s.Project {
			return api(ports.ErrBindingChanged)
		}
		now, err := tx.Now()
		if err != nil {
			return err
		}
		if current.Attempt != d.Attempt || current.Receipt.State != "in_flight" || current.Issued || !current.LeaseUntil.After(now) {
			return api(ports.ErrLeaseLost)
		}
		current.Issued = true
		return tx.UpdateVCSIntent(current)
	})
	if err != nil {
		if accessDenied(err) || isCode(err, ports.ErrBindingChanged) {
			return "failed", "write_authorization_denied", nil
		}
		return "pending", "write_authorization_unavailable", nil
	}
	f, err := r.Create(ctx, s, d.Title, d.Body, marker)
	if err != nil {
		if r.CreateValidationRejected(err) {
			return "failed", "external_validation_rejected", nil
		}
		if r.WriteDenied(err) {
			return "failed", "external_write_denied", nil
		}
		// A duplicate or a proxy error can race the original accepted POST.
		// A retained marker is the only positive proof we use for recovery.
		return "unknown", "awaiting_external_receipt", nil
	}
	return "accepted", "", &f
}

func (a *Projects) RefreshVCS(ctx context.Context, c ports.Caller, id ports.RequestKey) (ports.VCSReceipt, error) {
	if !a.LegacyBusiness {
		return ports.VCSReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	d, r, err := a.readVCS(ctx, c, id)
	if err != nil {
		return ports.VCSReceipt{}, err
	}
	if d.Receipt.Fact == nil {
		return d.Receipt, nil
	}
	s := d.Receipt.Subject
	f, err := r.Inspect(ctx, s, d.Receipt.Fact.Number)
	if err != nil {
		return ports.VCSReceipt{}, err
	}
	if err := a.vcsAuthorize(ctx, c, s, r, false); err != nil {
		return ports.VCSReceipt{}, err
	}
	out := d.Receipt
	err = writeProject(ctx, a.Repository, s.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.vcsAllowed(tx, c, s, r, false); err != nil {
			return err
		}
		current, err := tx.VCSIntent(id)
		if err != nil {
			return err
		}
		if current.Receipt.Subject.Project != s.Project {
			return api(ports.ErrBindingChanged)
		}
		out = current.Receipt
		if current.Receipt.Fact.ObservedAt.After(f.ObservedAt) {
			return nil
		}
		prior := *current.Receipt.Fact
		out.Fact, current.Receipt.Fact = &f, &f
		if err := tx.UpdateVCSIntent(current); err != nil {
			return err
		}
		if prior.State != f.State || prior.MergeCommit != f.MergeCommit || prior.CIState != f.CIState || !slices.Equal(prior.CI, f.CI) {
			return appendVCSEvent(tx, c, out)
		}
		return nil
	})
	return out, err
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
		var d ports.VCSIntent
		var err error
		if a.LegacyBusiness {
			d, _, err = a.readVCS(ctx, c, r.ID)
		} else {
			d, err = a.historicalVCS(ctx, c, r.ID)
		}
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
