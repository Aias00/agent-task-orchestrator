package application

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type TriggerTasks interface {
	TriggerStatus(context.Context, ports.Caller, ports.TaskTarget) (ports.StatusView, error)
	TriggerResume(context.Context, ports.Caller, ports.ResumeRequest) (ports.ControlReceipt, error)
}

type TriggerAdminRequest struct {
	Key      ports.RequestKey  `json:"request_id"`
	Expected int64             `json:"expected_version"`
	Rule     ports.TriggerRule `json:"rule"`
	RunAs    ports.PrincipalID `json:"run_as,omitempty"`
}

func (a *Projects) PutTriggerRule(ctx context.Context, caller ports.Caller, q TriggerAdminRequest, binding ports.SHA256) (out ports.TriggerRule, err error) {
	if !a.LegacyBusiness {
		return out, api(ports.ErrUnsupportedCapability)
	}
	r := &q.Rule
	if !contract.ValidAlias(r.ID) || r.Version != 0 || r.TemplateSHA != "" || r.Publisher != "" || r.Executor != "" || q.Expected < 0 ||
		!slices.Contains([]string{"active", "paused", "revoked"}, r.State) {
		return out, api(ports.ErrUsage)
	}
	if r.State == "active" {
		if err := validateTriggerRule(r, caller.Authority, binding); err != nil {
			return out, err
		}
	}
	err = writeProject(ctx, a.Repository, r.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, r.Project, ports.IssueAdmin); err != nil {
			return err
		}
		input := []any{q, binding}
		actor := caller
		if r.State == "active" {
			if err := a.triggerRepo(ctx, tx, caller, *r, ports.ScopeControl); err != nil {
				return err
			}
			if q.RunAs != "" && q.RunAs != caller.Principal {
				actor = ports.Caller{Principal: q.RunAs, Origin: ports.OriginREST, Authority: caller.Authority}
				p, err := a.principal(tx, actor)
				if err != nil || p.Kind != ports.ServicePrincipal || !a.triggerDelegated(caller, actor, *r) {
					return api(ports.ErrForbidden)
				}
				if err := a.triggerRepo(ctx, tx, actor, *r, ports.ScopeControl); err != nil {
					return err
				}
			}
		} else {
			retained, _, err := readProjectRequest[ports.TriggerRule](tx, caller, q.Key, "trigger.rule", input)
			if err != nil {
				return err
			}
			if retained != nil {
				if err := a.triggerRepo(ctx, tx, caller, *retained, ports.ScopeControl); err != nil {
					return err
				}
				out = *retained
				return nil
			}
			prior, err := tx.TriggerVersion(r.Project, r.ID, 0)
			if err != nil {
				if isCode(err, ports.ErrNotFound) && q.Expected == 0 {
					return api(ports.ErrUsage)
				}
				return err
			}
			if err := a.triggerRepo(ctx, tx, caller, prior.Rule, ports.ScopeControl); err != nil {
				return err
			}
		}
		out, err = projectRequest(tx, caller, q.Key, "trigger.rule", input, func() (ports.TriggerRule, error) {
			prior, err := tx.TriggerVersion(r.Project, r.ID, 0)
			if err != nil && !isCode(err, ports.ErrNotFound) {
				return out, err
			}
			if prior.Rule.Version != q.Expected {
				return out, api(ports.ErrStaleRequest)
			}
			if r.State != "active" {
				if prior.Rule.Version == 0 || q.RunAs != "" || !triggerStateOnly(*r) {
					return out, api(ports.ErrUsage)
				}
				state := r.State
				*r = prior.Rule
				r.State = state
				r.Version++
				prior.Rule = *r
				return *r, tx.InsertTriggerVersion(prior)
			}
			if r.Issue != "" {
				if _, err := a.triggerIssue(tx, actor, *r); err != nil {
					return out, err
				}
			}
			r.Version = q.Expected + 1
			r.Publisher, r.Executor = caller.Principal, actor.Principal
			return *r, tx.InsertTriggerVersion(ports.TriggerVersion{Rule: *r, Caller: actor, Publisher: caller, SourceBinding: binding})
		})
		return err
	})
	return out, err
}

func triggerStateOnly(r ports.TriggerRule) bool {
	return r.Action == "" && r.Repository == "" && r.Node == nil && len(r.Template) == 0 && r.Title == "" && r.Objective == "" && r.Issue == "" && r.Root == "" && r.Source == "" && r.Event == "" && r.TimeZone == "" && r.WindowSeconds == 0 && r.ExpiresAt.IsZero() && r.MergeSeconds == 0
}

func validateTriggerRule(r *ports.TriggerRule, authority ports.Authority, binding ports.SHA256) error {
	if !contract.ValidAlias(string(r.Repository)) || !contract.ValidAlias(r.Source) ||
		!validText(r.Event, 128, false) || r.Source == "manual" && (r.Event != "" || r.WindowSeconds != 0) ||
		r.Source == "schedule" && (r.Event != "" || r.WindowSeconds < 1 || r.WindowSeconds > 86400 || r.ExpiresAt.IsZero()) ||
		r.Source != "schedule" && r.WindowSeconds != 0 ||
		(r.Source != "manual" && r.Source != "schedule") != contract.ValidSHA(binding) ||
		binding != "" && r.Event == "" || r.MergeSeconds < 0 || r.MergeSeconds > 86400 {
		return api(ports.ErrUsage)
	}
	if r.TimeZone == "" && r.Source != "schedule" {
		r.TimeZone = "UTC"
	}
	if r.TimeZone == "" || r.TimeZone == "Local" || len(r.TimeZone) > 128 {
		return api(ports.ErrUsage)
	}
	if _, err := time.LoadLocation(r.TimeZone); err != nil {
		return api(ports.ErrUsage)
	}
	if r.Action == "create" {
		if r.Issue != "" || r.Root != "" || r.MergeSeconds != 0 || len(r.Template) > 1024*1024 ||
			!validText(r.Title, 512, true) || !validText(r.Objective, 65536, true) ||
			r.Node != nil && !contract.ValidToken(string(*r.Node)) {
			return api(ports.ErrUsage)
		}
		doc, err := contract.CanonicalJSON(r.Template)
		if err != nil {
			return err
		}
		parent, err := contract.IsParentSpec(doc)
		if err != nil {
			return err
		}
		if authority == ports.LocalAuthority && r.Node != nil || authority == ports.ClusterAuthority && (r.Node == nil) != parent {
			return api(ports.ErrUsage)
		}
		r.Template, r.TemplateSHA = doc, contract.SHA256(doc)
		return nil
	}
	if !slices.Contains([]string{"remind", "resume"}, r.Action) || !contract.ValidID(string(r.Issue), "issue") ||
		r.Action == "resume" && !contract.ValidID(string(r.Root), "task") || r.Action == "remind" && r.Root != "" ||
		r.Node != nil || len(r.Template) != 0 || r.Title != "" || r.Objective != "" {
		return api(ports.ErrUsage)
	}
	return nil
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
	return a.admitTrigger(ctx, &caller, project, rule, d)
}

// ReceiveTrigger accepts only events verified and bound by the host ingress.
func (a *Projects) ReceiveTrigger(ctx context.Context, project ports.ProjectID, rule string, d ports.TriggerDelivery) (ports.TriggerReceipt, error) {
	if d.Source == "manual" || d.Source == "schedule" || !contract.ValidSHA(d.ObservedBody) ||
		!contract.ValidSHA(d.SourceBinding) || d.Version != 0 || d.Event == "" {
		return ports.TriggerReceipt{}, api(ports.ErrUsage)
	}
	return a.admitTrigger(ctx, nil, project, rule, d)
}

func (a *Projects) admitTrigger(ctx context.Context, caller *ports.Caller, project ports.ProjectID, rule string, d ports.TriggerDelivery) (out ports.TriggerReceipt, err error) {
	if !a.LegacyBusiness {
		return out, api(ports.ErrUnsupportedCapability)
	}
	if !contract.ValidAlias(rule) || !contract.ValidAlias(d.Source) {
		return out, api(ports.ErrUsage)
	}
	occurrence := d.ID
	if d.Source == "schedule" {
		if d.Occurrence.IsZero() || d.Version < 1 || d.ID != "" {
			return out, api(ports.ErrUsage)
		}
		d.Occurrence = d.Occurrence.UTC()
		occurrence = strconv.FormatInt(d.Version, 10) + ":" + d.Occurrence.Format(time.RFC3339Nano)
	} else if !contract.ValidRequestKey(d.ID) || !d.Occurrence.IsZero() || d.Version != 0 {
		return out, api(ports.ErrUsage)
	}
	id, err := contract.InboundKey("trigger-", "ato-trigger-delivery-v1", string(project), rule, d.Source, occurrence)
	if err != nil {
		return out, err
	}
	digest, err := projectDigest([]any{d, d.ObservedBody, d.SourceBinding})
	if err != nil {
		return out, err
	}
	err = writeProject(ctx, a.Repository, project, func(tx ports.ProjectWriteTx) error {
		if caller != nil {
			if err := a.projectRole(tx, *caller, project, ports.IssueWrite); err != nil {
				return err
			}
		}
		prior, err := tx.TriggerRecord(id)
		if err == nil {
			v, err := tx.TriggerVersion(project, rule, prior.Receipt.Version)
			if err != nil {
				return err
			}
			if caller != nil && v.Caller.Principal != caller.Principal {
				return api(ports.ErrForbidden)
			}
			if caller != nil {
				if err := a.triggerRepo(ctx, tx, *caller, v.Rule, ports.ScopeControl); err != nil {
					return err
				}
			}
			if prior.Digest != digest {
				return api(ports.ErrRequestConflict)
			}
			out = prior.Receipt
			return nil
		}
		if !isCode(err, ports.ErrNotFound) {
			return err
		}
		v, err := tx.TriggerVersion(project, rule, d.Version)
		if err != nil {
			return err
		}
		if v.Rule.Source != d.Source || v.SourceBinding != d.SourceBinding || caller != nil && v.Caller.Principal != caller.Principal {
			return api(ports.ErrForbidden)
		}
		if caller != nil {
			if err := a.triggerRepo(ctx, tx, *caller, v.Rule, ports.ScopeControl); err != nil {
				return err
			}
		}
		now, err := tx.Now()
		if err != nil {
			return err
		}
		out = ports.TriggerReceipt{ID: id, Project: project, Rule: rule, Version: v.Rule.Version, Delivery: d, State: "pending", Issue: v.Rule.Issue, At: now.UTC()}
		switch {
		case d.Self:
			out.State, out.Reason = "skipped", "self_event"
		case v.Rule.Event != d.Event:
			out.State, out.Reason = "skipped", "event_filtered"
		default:
			reason, err := a.triggerGate(ctx, tx, v, out)
			if err != nil {
				return err
			}
			if reason != "" {
				out.State, out.Reason = "skipped", reason
			}
		}
		if out.State == "pending" && v.Rule.Action == "create" {
			if err := a.queueTriggerIssue(tx, v, &out); err != nil {
				return err
			}
		}
		if out.State == "pending" && v.Rule.Action == "resume" && v.Rule.MergeSeconds > 0 {
			out.MergedInto, err = tx.MergeableTrigger(project, rule, v.Rule.Version,
				ports.TriggerMergeTarget{Issue: v.Rule.Issue, Root: v.Rule.Root},
				now.Add(-time.Duration(v.Rule.MergeSeconds)*time.Second), now)
			if err != nil {
				return err
			}
			if out.MergedInto != "" {
				out.State = "merged"
			}
		}
		return tx.InsertTriggerRecord(ports.TriggerRecord{Receipt: out, Digest: digest, MergeRoot: v.Rule.Root})
	})
	return out, err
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

func (a *Projects) queueTriggerIssue(tx ports.ProjectWriteTx, v ports.TriggerVersion, r *ports.TriggerReceipt) error {
	issue, err := insertProjectIssue(tx, v.Caller.Principal, ports.CreateIssue{Project: v.Rule.Project, Title: v.Rule.Title, Objective: v.Rule.Objective})
	if err != nil {
		return err
	}
	id, err := contract.NewID("dispatch")
	if err != nil {
		return err
	}
	r.Issue, r.Dispatch = issue.ID, ports.DispatchID(id)
	intent := ports.ProjectDispatchIntent{
		Receipt: ports.DispatchReceipt{ID: r.Dispatch, Issue: issue.ID, State: ports.DispatchPending},
		Caller:  v.Caller, Purpose: "automation " + v.Rule.ID, Trigger: r,
		Request: ports.SubmitRequest{Key: &r.ID, SpecSource: ports.SpecSource{RepoAlias: v.Rule.Repository, Node: v.Rule.Node, RawSpec: v.Rule.Template}},
	}
	return tx.InsertDispatch(intent)
}

// AdvanceTriggers processes durable admissions, including those left by a
// disconnected ingress. The task outbox remains the submission authority.
func (a *Projects) AdvanceTriggers(ctx context.Context) error {
	if !a.LegacyBusiness {
		return api(ports.ErrUnsupportedCapability)
	}
	var ids []ports.RequestKey
	if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		var err error
		ids, err = tx.ReadyTriggers(32)
		return err
	}); err != nil {
		return err
	}
	for _, id := range ids {
		if err := a.advanceTrigger(ctx, id); err != nil && !isCode(err, ports.ErrBusy) && !isCode(err, ports.ErrLeaseLost) {
			return err
		}
	}
	return nil
}

func (a *Projects) advanceTrigger(ctx context.Context, id ports.RequestKey) error {
	var d ports.TriggerRecord
	var v ports.TriggerVersion
	var issue ports.Issue
	var project ports.ProjectID
	if _, ok := a.Repository.(ports.ScopedProjectRepository); ok {
		if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			rec, err := tx.TriggerRecord(id)
			if err == nil {
				project = rec.Receipt.Project
			} else if !isCode(err, ports.ErrNotFound) {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	claimed := false
	err := dispatchWriteProject(ctx, a.Repository, project, func(tx ports.ProjectWriteTx) error {
		var err error
		d, err = tx.TriggerRecord(id)
		if err != nil {
			return err
		}
		if project != "" && d.Receipt.Project != project {
			return api(ports.ErrBindingChanged)
		}
		if d.Receipt.State != "pending" && d.Receipt.State != "in_flight" && d.Receipt.State != "unknown" {
			return nil
		}
		now, err := tx.Now()
		if err != nil || d.LeaseUntil.After(now) {
			return err
		}
		v, err = tx.TriggerVersion(d.Receipt.Project, d.Receipt.Rule, d.Receipt.Version)
		if err != nil {
			return err
		}
		reason, err := a.triggerGate(ctx, tx, v, d.Receipt)
		if err != nil {
			return err
		}
		// An issued dispatch must reconcile with the original authority even
		// when its rule was paused, expired, or revoked.
		if reason != "" && d.Receipt.Dispatch == "" && !d.Issued {
			d.Receipt.State, d.Receipt.Reason = "skipped", reason
			return tx.UpdateTriggerRecord(d)
		}
		if v.Rule.Action == "remind" {
			issue, err = a.triggerIssue(tx, v.Caller, v.Rule)
			if err != nil {
				return err
			}
			return a.recordWake(tx, v, &d, issue, now)
		}
		d.Attempt++
		d.LeaseUntil = now.Add(dispatchLease + 5*time.Second)
		d.Receipt.State = "in_flight"
		claimed = true
		return tx.UpdateTriggerRecord(d)
	})
	if err != nil || !claimed {
		return err
	}
	state, reason, root := "failed", "unsupported_capability", ports.TaskID("")
	delay := time.Duration(0)
	switch {
	case d.Receipt.Dispatch != "":
		receipt, err := a.DispatchProjectIntent(ctx, d.Receipt.Dispatch)
		switch {
		case err != nil:
			state, reason, delay = "pending", string(dispatchErrorCode(err)), dispatchRetry
		case receipt.State == ports.DispatchUnknown || receipt.State == ports.DispatchPending:
			state, reason, delay = "pending", string(receipt.Failure), dispatchRetry
			if receipt.State == ports.DispatchUnknown {
				state, reason = "unknown", "submit_outcome_unknown"
			}
		case receipt.State == ports.DispatchAccepted:
			state, reason, root = "accepted", "", receipt.Root
		default:
			state, reason = "failed", string(receipt.Failure)
			if receipt.State == ports.DispatchDenied {
				state = "skipped"
			}
		}
	case v.Rule.Action == "resume":
		if d.Issued {
			state, reason = a.lookupTriggerResume(ctx, d, v)
		} else {
			state, reason = a.resumeTrigger(ctx, d, v)
		}
		if state == "unknown" {
			delay = time.Minute
		}
		if state == "accepted" {
			root = v.Rule.Root
		}
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return dispatchWriteProject(settle, a.Repository, d.Receipt.Project, func(tx ports.ProjectWriteTx) error {
		current, err := tx.TriggerRecord(id)
		if err != nil {
			return err
		}
		if current.Receipt.Project != d.Receipt.Project {
			return api(ports.ErrBindingChanged)
		}
		if current.Attempt != d.Attempt || current.Receipt.State != "in_flight" {
			return api(ports.ErrLeaseLost)
		}
		if state == "skipped" && d.Receipt.Dispatch != "" {
			gate, err := a.triggerGate(settle, tx, v, d.Receipt)
			if err != nil {
				return err
			}
			if gate != "" {
				reason = gate
			}
		}
		current.Receipt.State, current.Receipt.Reason, current.Receipt.Root = state, reason, root
		current.LeaseUntil = time.Time{}
		if delay > 0 {
			now, err := tx.Now()
			if err != nil {
				return err
			}
			current.LeaseUntil = now.Add(delay)
		}
		if state == "accepted" && v.Rule.Action == "resume" {
			i, err := tx.IssueRecord(v.Rule.Issue)
			if err != nil {
				return err
			}
			if err := tx.AppendEvent(ports.IssueEvent{Issue: i.ID, Revision: i.Revision, Actor: v.Caller.Principal,
				Kind: "issue.automation_resumed", At: time.Now().UTC(), Reason: string(id)}); err != nil {
				return err
			}
		}
		return tx.UpdateTriggerRecord(current)
	})
}

func (a *Projects) recordWake(tx ports.ProjectWriteTx, v ports.TriggerVersion, d *ports.TriggerRecord, issue ports.Issue, now time.Time) error {
	d.Receipt.State, d.Receipt.Reason = "skipped", "no_active_assignee"
	if issue.Assignee != "" {
		actor := v.Caller
		actor.Principal = issue.Assignee
		if actor.Principal != "@local" {
			actor.Origin = ports.OriginREST
		} else {
			actor.Origin = ports.OriginCLI
		}
		err := a.projectRole(tx, actor, issue.Project, ports.IssueWrite)
		if err != nil && !accessDenied(err) {
			return err
		}
		if err == nil {
			if v.Rule.MergeSeconds > 0 {
				r := &d.Receipt
				r.MergedInto, err = tx.MergeableTrigger(r.Project, r.Rule, r.Version, ports.TriggerMergeTarget{Issue: issue.ID, Recipient: issue.Assignee},
					r.At.Add(-time.Duration(v.Rule.MergeSeconds)*time.Second), r.At)
				if err != nil {
					return err
				}
				if r.MergedInto != "" {
					r.State, r.Reason = "merged", ""
					return tx.UpdateTriggerRecord(*d)
				}
			}
			d.Receipt.State, d.Receipt.Reason, d.Receipt.Recipient = "accepted", "", issue.Assignee
			if err := tx.AppendEvent(ports.IssueEvent{Issue: issue.ID, Revision: issue.Revision, Actor: v.Caller.Principal,
				Kind: "issue.automation_wakeup", At: now.UTC(), To: issue.Assignee, Reason: string(d.Receipt.ID)}); err != nil {
				return err
			}
		}
	}
	return tx.UpdateTriggerRecord(*d)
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

func (a *Projects) resumeTrigger(ctx context.Context, d ports.TriggerRecord, v ports.TriggerVersion) (string, string) {
	native, ok := a.Tasks.(TriggerTasks)
	if !ok {
		return "failed", "unsupported_capability"
	}
	target := ports.TaskTarget{TaskID: v.Rule.Root}
	status, err := native.TriggerStatus(ctx, v.Caller, target)
	if err != nil {
		state, reason := triggerTaskError(err)
		if state == "unknown" {
			return "skipped", "execution_unknown"
		}
		return state, reason
	}
	if status.Task.Task.ID != target.TaskID || status.Task.Task.Repository.Alias != v.Rule.Repository {
		return "skipped", "repository_binding_changed"
	}
	if status.Parent != nil && status.Parent.Stop || status.Run != nil && status.Run.Stop ||
		slices.Contains([]ports.TaskState{"stopped", "stopping", "stop_requested"}, status.Task.State) {
		return "skipped", "durable_stop"
	}
	if status.Execution.Explanation.State == "unknown" || !status.Execution.Current && status.Parent == nil ||
		slices.Contains([]ports.TaskState{"unknown", "dispatch_unknown", "reconciling"}, status.Task.State) {
		return "skipped", "execution_unknown"
	}
	if status.Parent != nil {
		for _, member := range append(slices.Clone(status.Parent.Children), status.Parent.Final) {
			switch member.State {
			case "unknown", "resetting", "invalidating":
				return "skipped", "execution_unknown"
			case "waiting_input", "awaiting_acceptance":
				return "skipped", "waiting_human"
			}
		}
	}
	if status.Task.State == "waiting_input" || status.Task.State == "awaiting_acceptance" {
		return "skipped", "waiting_human"
	}
	if status.Task.State != "blocked" {
		return "skipped", "not_resumable"
	}
	expected := ports.ResumeBinding{Epoch: status.Task.Task.ControlEpoch, Generation: status.Task.Task.Generation}
	if status.Parent != nil {
		expected = ports.ResumeBinding{Epoch: &status.Parent.Epoch}
	} else if status.Run != nil && status.Run.Binding.RunID != "" {
		expected.Run = &status.Run.Binding.RunID
	}
	reason := ""
	err = dispatchWriteProject(ctx, a.Repository, d.Receipt.Project, func(tx ports.ProjectWriteTx) error {
		var err error
		reason, err = a.triggerGate(ctx, tx, v, d.Receipt)
		if err != nil || reason != "" {
			return err
		}
		current, err := tx.TriggerRecord(d.Receipt.ID)
		if err != nil {
			return err
		}
		if current.Receipt.Project != d.Receipt.Project {
			return api(ports.ErrBindingChanged)
		}
		now, err := tx.Now()
		if err != nil {
			return err
		}
		if current.Attempt != d.Attempt || current.Receipt.State != "in_flight" || !current.LeaseUntil.After(now) {
			return api(ports.ErrLeaseLost)
		}
		current.Issued, current.Resume = true, &expected
		return tx.UpdateTriggerRecord(current)
	})
	if err != nil {
		return "failed", string(dispatchErrorCode(err))
	}
	if reason != "" {
		return "skipped", reason
	}
	call, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	receipt, err := native.TriggerResume(call, v.Caller, ports.ResumeRequest{
		Mutation: ports.Mutation{Target: target, Key: &d.Receipt.ID}, Automatic: true, Expected: &expected})
	if err != nil {
		return triggerTaskError(err)
	}
	if receipt.State == ports.EffectRejected || receipt.State == ports.EffectNotIssued {
		return "failed", "resume_not_launched"
	}
	if receipt.State != ports.EffectApplied && receipt.State != ports.EffectPrepared {
		return "unknown", "resume_outcome_unknown"
	}
	return "accepted", ""
}

func triggerTaskError(err error) (string, string) {
	switch {
	case accessDenied(err):
		return "skipped", "authorization_revoked"
	case isCode(err, ports.ErrStopped):
		return "skipped", "durable_stop"
	case isCode(err, ports.ErrExecutionUnknown):
		return "skipped", "execution_unknown"
	case isCode(err, ports.ErrNotResumable):
		return "skipped", "not_resumable"
	case isCode(err, ports.ErrStaleRequest):
		return "skipped", "execution_changed"
	case isCode(err, ports.ErrUnsupportedCapability):
		return "failed", "unsupported_capability"
	default:
		return "unknown", string(dispatchErrorCode(err))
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
