package application

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func putWorkbench(tx ports.ProjectWriteTx, kind, scope, id string, previous ports.Revision, value any) error {
	doc, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return tx.PutWorkbenchRecord(ports.WorkbenchRecord{
		Kind: kind, Scope: scope, ID: id, Revision: previous + 1, Document: doc,
	}, previous)
}

func decodeWorkbench[T any](record ports.WorkbenchRecord) (out T, err error) {
	if json.Unmarshal(record.Document, &out) != nil {
		err = api(ports.ErrStateCorrupt)
	}
	return out, err
}

func getWorkbench[T any](tx ports.ProjectReadTx, kind, scope, id string, revision ports.Revision) (out T, err error) {
	record, err := tx.WorkbenchRecord(kind, scope, id, revision)
	if err != nil {
		return out, err
	}
	return decodeWorkbench[T](record)
}

func listWorkbench[T any](tx ports.ProjectReadTx, kind, scope, after string, size int, allowed func(T) bool) (out ports.ProjectPage[T], err error) {
	limit, err := pageLimit(size)
	if err != nil {
		return out, err
	}
	out.Items = []T{}
	for {
		records, err := tx.WorkbenchRecords(kind, scope, after, limit+1)
		if err != nil {
			return out, err
		}
		for _, record := range records {
			item, err := decodeWorkbench[T](record)
			if err != nil {
				return out, err
			}
			if allowed == nil || allowed(item) {
				if len(out.Items) == limit {
					out.HasMore = true
					return out, nil
				}
				out.Items = append(out.Items, item)
			}
			after, out.NextCursor = record.ID, record.ID
		}
		if len(records) <= limit {
			return out, nil
		}
	}
}

type storedAttachment struct {
	ports.Attachment
	Source *ports.GitAttachmentSource `json:"git_source,omitempty"`
}

func (a *Projects) Comment(ctx context.Context, c ports.Caller, q ports.IssueMutation, comment ports.IssueComment) (out ports.IssueEvent, err error) {
	if !validText(comment.Text, 32768, true) || len(comment.Mentions) > 32 || len(comment.Attachments) > 8 {
		return out, api(ports.ErrUsage)
	}
	for _, file := range comment.Attachments {
		if file.ID != "" || file.Digest != "" || !validText(file.Name, 240, true) ||
			file.Git == nil && !validText(file.Text, 65536, true) ||
			file.Git != nil && (file.Text != "" || !contract.ValidOID(file.Git.Commit) ||
				!contract.ValidAlias(string(file.Git.Repository)) || !validText(file.Git.Path, 4096, false)) {
			return out, api(ports.ErrUsage)
		}
	}
	resolved := make([]ports.GitAttachmentData, len(comment.Attachments))
	if slices.ContainsFunc(comment.Attachments, func(file ports.Attachment) bool { return file.Git != nil }) {
		var prior *ports.IssueEvent
		err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			visible, err := a.AuthorizeIssueIn(tx, c, q.Issue, ports.IssueWrite)
			if err != nil {
				return err
			}
			for _, file := range comment.Attachments {
				if file.Git != nil {
					if err := checkProjectRepo(tx, visible.Issue.Project, file.Git.Repository); err != nil {
						return err
					}
				}
			}
			prior, _, err = readProjectRequest[ports.IssueEvent](tx, c, q.Key, "issue.commented", []any{q.Issue, q.Expected, comment})
			if err != nil || prior != nil || q.Expected == visible.Issue.Revision {
				return err
			}
			if q.Expected < 1 {
				return api(ports.ErrUsage)
			}
			fields, err := tx.ChangedFields(q.Issue, q.Expected)
			if err != nil {
				return err
			}
			return &ports.IssueConflict{Current: visible.Issue, Fields: fields, Cause: contract.Error(ports.ErrStaleRequest, nil)}
		})
		if err != nil {
			return out, err
		}
		if prior != nil {
			return *prior, nil
		}
		if a.ResolveAttachment == nil {
			return out, api(ports.ErrUnsupportedCapability)
		}
		for n, file := range comment.Attachments {
			if file.Git == nil {
				continue
			}
			resolved[n], err = a.ResolveAttachment(ctx, c, *file.Git, nil)
			if err != nil {
				return out, err
			}
			if !validText(resolved[n].Text, 65536, false) {
				return out, api(ports.ErrInvalidEvidence)
			}
		}
	}
	write := a.issueWriter(q.Issue, c.Principal)
	err = write(ctx, false, func(tx ports.ProjectWriteTx) error {
		out, err = changeIssue(a, tx, c, q, ports.IssueWrite, "issue.commented", comment, func(i *ports.Issue, e *ports.IssueEvent) (ports.IssueEvent, error) {
			seen := make(map[ports.PrincipalID]bool, len(comment.Mentions))
			for _, recipient := range comment.Mentions {
				if seen[recipient] {
					return out, api(ports.ErrUsage)
				}
				seen[recipient] = true
				// Check recipient activity and issue visibility without using the
				// author's origin, which can be the local operator's CLI.
				p, err := tx.Principal(recipient)
				if err != nil || !p.Active {
					return out, api(ports.ErrNotFound)
				}
				if _, err := tx.Issue(i.ID, recipient); err != nil {
					return out, err
				}
				prior, err := tx.WorkbenchRecord("mention", string(recipient), string(i.ID), 0)
				if err != nil && !isCode(err, ports.ErrNotFound) {
					return out, err
				}
				if err := putWorkbench(tx, "mention", string(recipient), string(i.ID), prior.Revision, e.Revision); err != nil {
					return out, err
				}
			}
			public := comment
			public.Attachments = slices.Clone(comment.Attachments)
			for n, file := range comment.Attachments {
				var source *ports.GitAttachmentSource
				if file.Git != nil {
					if err := checkProjectRepo(tx, i.Project, file.Git.Repository); err != nil {
						return out, err
					}
					file.Text, source = resolved[n].Text, &resolved[n].Source
				}
				file.ID, err = contract.NewID("attachment")
				if err != nil {
					return out, err
				}
				file.Digest = contract.SHA256([]byte(file.Text))
				if source != nil {
					file.Text = ""
				}
				if err := putWorkbench(tx, "attachment", string(i.ID), file.ID, 0, storedAttachment{Attachment: file, Source: source}); err != nil {
					return out, err
				}
				file.Text = ""
				public.Attachments[n] = file
			}
			e.Fields, e.Comment = []string{"comments"}, &public
			return *e, nil
		})
		return err
	})
	return out, err
}

func (a *Projects) Attachment(ctx context.Context, c ports.Caller, issue ports.IssueID, id string) (out ports.Attachment, err error) {
	var stored storedAttachment
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueRead)
		if err != nil {
			return err
		}
		stored, err = getWorkbench[storedAttachment](tx, "attachment", string(issue), id, 0)
		if err == nil && stored.Git != nil {
			err = checkProjectRepo(tx, visible.Issue.Project, stored.Git.Repository)
		}
		return err
	})
	if err != nil {
		return out, err
	}
	if stored.Git == nil {
		return stored.Attachment, nil
	}
	if a.ResolveAttachment == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	data, err := a.ResolveAttachment(ctx, c, *stored.Git, stored.Source)
	if err != nil {
		return out, err
	}
	if stored.Source != nil && *stored.Source != data.Source || contract.SHA256([]byte(data.Text)) != stored.Digest {
		return out, api(ports.ErrBindingChanged)
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueRead)
		if err != nil {
			return err
		}
		return checkProjectRepo(tx, visible.Issue.Project, stored.Git.Repository)
	})
	if err != nil {
		return out, err
	}
	stored.Text = data.Text
	return stored.Attachment, nil
}

func (a *Projects) RelateIssue(ctx context.Context, c ports.Caller, q ports.IssueMutation, related ports.IssueID) (out ports.IssueEvent, err error) {
	if q.Issue == related {
		return out, api(ports.ErrUsage)
	}
	var issueProject, relatedProject ports.ProjectID
	if _, ok := a.Repository.(ports.ScopedProjectRepository); ok {
		if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			if v, err := tx.Issue(q.Issue, c.Principal); err == nil {
				issueProject = v.Issue.Project
			} else if !accessDenied(err) {
				return err
			}
			if v, err := tx.Issue(related, c.Principal); err == nil {
				relatedProject = v.Issue.Project
			} else if !accessDenied(err) {
				return err
			}
			return nil
		}); err != nil {
			return out, err
		}
	}
	err = writeProjects(ctx, a.Repository, []ports.ProjectID{issueProject, relatedProject}, false, func(tx ports.ProjectWriteTx) error {
		if err := verifyIssueProject(tx, q.Issue, issueProject); err != nil {
			return err
		}
		if err := verifyIssueProject(tx, related, relatedProject); err != nil {
			return err
		}
		if _, err := a.AuthorizeIssueIn(tx, c, related, ports.IssueRead); err != nil {
			return err
		}
		out, err = changeIssue(a, tx, c, q, ports.IssueWrite, "issue.related", related, func(_ *ports.Issue, e *ports.IssueEvent) (ports.IssueEvent, error) {
			e.Fields, e.Related = []string{"relationships"}, related
			return *e, nil
		})
		return err
	})
	return out, err
}

func (a *Projects) SaveView(ctx context.Context, c ports.Caller, key ports.RequestKey, v ports.SavedIssueView) (out ports.SavedIssueView, err error) {
	if !validText(v.Name, 256, true) || !validText(v.Search, 512, false) || v.Stage != "" && !issueStageValid(v.Stage) ||
		!slices.Contains([]string{"list", "board", "dependencies"}, v.Layout) {
		return out, api(ports.ErrUsage)
	}
	if e := v.Execution; e != nil {
		if v.Layout == "dependencies" || !validText(e.Search, 512, false) ||
			!slices.Contains([]string{"board", "inbox", "standalone"}, e.View) ||
			!slices.Contains([]string{"parent", "none"}, e.GroupBy) ||
			!(slices.Contains([]string{"authority", "title", "recent"}, e.Sort) || ports.ExecutionBoardSort(e.Sort).Temporal()) ||
			e.DisplayPhase != "" && !contract.ValidToken(string(e.DisplayPhase)) ||
			e.Responsible != "" && !contract.ValidToken(string(e.Responsible)) ||
			e.Node != "" && !contract.ValidAlias(string(e.Node)) {
			return out, api(ports.ErrUsage)
		}
		seen := map[string]bool{}
		for _, property := range e.Properties {
			if seen[property] || !slices.Contains([]string{"id", "project", "node", "responsible"}, property) {
				return out, api(ports.ErrUsage)
			}
			seen[property] = true
		}
	}
	err = writeProject(ctx, a.Repository, v.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, c, v.Project, ports.IssueRead); err != nil {
			return err
		}
		out, err = projectRequest(tx, c, key, "view.save", v, func() (ports.SavedIssueView, error) {
			scope := string(c.Principal) + "/" + string(v.Project)
			if v.ID == "" {
				if v.Revision != 0 {
					return out, api(ports.ErrUsage)
				}
				v.ID, err = contract.NewID("view")
			} else if v.Revision < 1 {
				return out, api(ports.ErrUsage)
			}
			if err != nil {
				return out, err
			}
			v.Revision++
			return v, putWorkbench(tx, "view", scope, v.ID, v.Revision-1, v)
		})
		return err
	})
	return out, err
}

func (a *Projects) Views(ctx context.Context, c ports.Caller, project ports.ProjectID, after string, limit int) (out ports.ProjectPage[ports.SavedIssueView], err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, c, project, ports.IssueRead); err != nil {
			return err
		}
		out, err = listWorkbench[ports.SavedIssueView](tx, "view", string(c.Principal)+"/"+string(project), after, limit, nil)
		return err
	})
	return out, err
}

func (a *Projects) Snooze(ctx context.Context, c ports.Caller, key ports.RequestKey, issue ports.IssueID, until time.Time) (out time.Time, err error) {
	write := a.issueWriter(issue, c.Principal)
	err = write(ctx, false, func(tx ports.ProjectWriteTx) error {
		if _, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueRead); err != nil {
			return err
		}
		out, err = projectRequest(tx, c, key, "inbox.snooze", []any{issue, until}, func() (time.Time, error) {
			now, err := tx.Now()
			if err != nil {
				return out, err
			}
			if !until.IsZero() && (!until.After(now) || until.After(now.Add(365*24*time.Hour))) {
				return out, api(ports.ErrUsage)
			}
			prior, err := tx.WorkbenchRecord("snooze", string(c.Principal), string(issue), 0)
			if err != nil && !isCode(err, ports.ErrNotFound) {
				return out, err
			}
			return until, putWorkbench(tx, "snooze", string(c.Principal), string(issue), prior.Revision, until)
		})
		return err
	})
	return out, err
}

func (a *Projects) SnoozedUntil(ctx context.Context, c ports.Caller, issue ports.IssueID) (out *time.Time, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueRead); err != nil {
			return err
		}
		until, err := getWorkbench[time.Time](tx, "snooze", string(c.Principal), string(issue), 0)
		if isCode(err, ports.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if until.After(time.Now()) {
			out = &until
		}
		return nil
	})
	return out, err
}

// AuthorizeIssueAction requires a primary collaboration link and independent
// authorization of the concrete root/member at the task authority.
func (a *Projects) AuthorizeIssueAction(ctx context.Context, c ports.Caller, issue ports.IssueID, target ports.TaskTarget, op ports.Operation) error {
	if _, err := a.AuthorizeIssue(ctx, c, issue, ports.IssueWrite); err != nil {
		return err
	}
	if op == ports.OpAnswer || op == ports.OpAccept {
		if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			p, err := a.principal(tx, c)
			if err == nil && p.Kind != ports.HumanPrincipal {
				return api(ports.ErrForbidden)
			}
			return err
		}); err != nil {
			return err
		}
	}
	if a.Tasks == nil {
		return api(ports.ErrUnsupportedCapability)
	}
	binding, err := a.Tasks.AuthorizeTask(ctx, c, target, op)
	if err != nil {
		return err
	}
	if !bindingForTarget(binding, target) {
		return api(ports.ErrNotFound)
	}
	return a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueWrite); err != nil {
			return err
		}
		link, err := tx.PrimaryLink(a.Repository.Control(), target.TaskID)
		if err == nil && link.Issue != issue {
			return api(ports.ErrNotFound)
		}
		return err
	})
}

// InboxIssue applies current visibility, mention ownership and assignee
// eligibility in one snapshot. A revoked assignee leaves an unassigned item.
func (a *Projects) InboxIssue(ctx context.Context, c ports.Caller, id ports.IssueID) (out ports.Issue, role ports.ProjectRole, mentioned bool, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, id, ports.IssueRead)
		if err != nil {
			return err
		}
		out, role = visible.Issue, visible.Role
		if out.Assignee != "" {
			p, err := tx.Principal(out.Assignee)
			if err != nil && !isCode(err, ports.ErrNotFound) {
				return err
			}
			r, err := tx.ProjectRole(out.Project, out.Assignee)
			if err != nil && !isCode(err, ports.ErrNotFound) {
				return err
			}
			if !p.Active || r == "" || r == ports.ProjectGuest {
				out.Assignee = ""
			}
		}
		_, err = tx.WorkbenchRecord("mention", string(c.Principal), string(id), 0)
		mentioned = err == nil
		if isCode(err, ports.ErrNotFound) {
			return nil
		}
		return err
	})
	return
}

func effectTarget(root, task ports.TaskID) ports.TaskTarget {
	target := ports.TaskTarget{TaskID: root}
	if task != root {
		target.ChildTaskID = &task
	}
	return target
}

func (a *Projects) issueEffectVisible(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, issue ports.IssueID, role ports.ProjectRole, effect ports.IssueTaskEffect) (bool, error) {
	links, err := tx.Links(issue)
	if err != nil {
		return false, err
	}
	// Older events only retained the effective task ID. Test that exact ID
	// against current primary links without assuming every receipt is a root.
	for _, link := range links {
		if !link.Primary || link.Control != a.Repository.Control() || role == ports.ProjectGuest && !link.Shared || effect.Root != "" && effect.Root != link.Root {
			continue
		}
		_, err := a.authorizeLink(ctx, c, link, effectTarget(link.Root, effect.Task), ports.OpEvidence)
		if err == nil {
			return true, nil
		}
		if !accessDenied(err) {
			return false, err
		}
	}
	return false, nil
}

type IssueEffectRequest struct {
	Issue     ports.IssueID
	Target    ports.TaskTarget
	Operation ports.Operation
	Arguments map[string]any
}

type issueEffectIntent struct {
	Issue     ports.IssueID
	Target    ports.TaskTarget
	Operation ports.Operation
	NativeKey ports.RequestKey
	Receipt   *ports.IssueTaskEffect `json:",omitempty"`
}

const issueEffectOperation = "issue.native_action"

// BeginIssueEffect binds an explicit request to one native key before sending
// it. The digest binds the original arguments without copying human text into
// the issue ledger. Recovery resubmits those same arguments to the authority.
func (a *Projects) BeginIssueEffect(ctx context.Context, c ports.Caller, key ports.RequestKey, q IssueEffectRequest) (nativeKey ports.RequestKey, receipt *ports.IssueTaskEffect, err error) {
	if err := a.AuthorizeIssueAction(ctx, c, q.Issue, q.Target, q.Operation); err != nil {
		return "", nil, err
	}
	write := a.issueWriter(q.Issue, c.Principal)
	err = write(ctx, true, func(tx ports.ProjectWriteTx) error {
		_, err := a.AuthorizeIssueIn(tx, c, q.Issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		if err := a.requirePrimaryTeamLink(tx, q.Issue, q.Target.TaskID); err != nil {
			return err
		}
		prior, digest, err := readProjectRequest[issueEffectIntent](tx, c, key, issueEffectOperation, q)
		if err != nil {
			return err
		}
		if prior != nil && prior.Receipt != nil {
			nativeKey, receipt = prior.NativeKey, prior.Receipt
			return nil
		}
		if tx.Mode() != ports.ProjectsActive {
			return api(ports.ErrRuntimeDraining)
		}
		if prior != nil {
			nativeKey = prior.NativeKey
			return nil
		}
		// Keep the original key so requests made before this ledger was added
		// can still recover their native receipt.
		nativeKey = key
		intent := issueEffectIntent{Issue: q.Issue, Target: q.Target, Operation: q.Operation, NativeKey: nativeKey}
		doc, err := json.Marshal(intent)
		if err != nil {
			return err
		}
		return tx.SaveRequest(c.Principal, key, digest, doc)
	})
	return
}

// FinishIssueEffect retains the sanitized receipt even if access changed
// during the native call. Subsequent replies still check the current grants.
func (a *Projects) FinishIssueEffect(ctx context.Context, c ports.Caller, key ports.RequestKey, q IssueEffectRequest, effect ports.IssueTaskEffect) error {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	write := a.issueWriter(q.Issue, c.Principal)
	return write(settle, true, func(tx ports.ProjectWriteTx) error {
		prior, digest, err := readProjectRequest[issueEffectIntent](tx, c, key, issueEffectOperation, q)
		if err != nil {
			return err
		}
		if prior == nil || prior.NativeKey == "" || prior.Operation != effect.Action || prior.Target.TaskID != effect.Root {
			return api(ports.ErrBindingChanged)
		}
		if prior.Receipt != nil {
			return nil
		}
		issue := q.Issue
		i, err := tx.IssueRecord(issue)
		if err != nil {
			return err
		}
		id, err := projectDigest([]any{c.Principal, key, effect.Action, effect.Task})
		if err != nil {
			return err
		}
		prior.Receipt = &effect
		doc, err := json.Marshal(prior)
		if err != nil {
			return err
		}
		if err := tx.SettleRequest(c.Principal, key, digest, doc); err != nil {
			return err
		}
		_, err = tx.WorkbenchRecord("native_receipt", string(issue), string(id), 0)
		if !isCode(err, ports.ErrNotFound) {
			return err
		}
		now, err := tx.Now()
		if err != nil {
			return err
		}
		return tx.AppendEvent(ports.IssueEvent{Issue: issue, Revision: i.Revision, Actor: c.Principal,
			Kind: "issue.task_" + string(effect.Action), At: now, Effect: &effect})
	})
}

func issueSubscription(tx ports.ProjectReadTx, caller ports.Caller, issue ports.IssueID) (ports.IssueSubscription, ports.Revision, error) {
	rec, err := tx.WorkbenchRecord("subscription", string(caller.Principal), string(issue), 0)
	if isCode(err, ports.ErrNotFound) {
		return ports.IssueSubscription{Issue: issue}, 0, nil
	}
	if err != nil {
		return ports.IssueSubscription{}, 0, err
	}
	var out ports.IssueSubscription
	if json.Unmarshal(rec.Document, &out) != nil || out.Issue != issue {
		return out, 0, api(ports.ErrStateCorrupt)
	}
	return out, rec.Revision, nil
}

func (a *Projects) IssueSubscription(ctx context.Context, caller ports.Caller, issue ports.IssueID) (out ports.IssueSubscription, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.AuthorizeIssueIn(tx, caller, issue, ports.IssueRead); err != nil {
			return err
		}
		out, _, err = issueSubscription(tx, caller, issue)
		return err
	})
	return out, err
}

func (a *Projects) SetIssueSubscription(ctx context.Context, caller ports.Caller, issue ports.IssueID, key ports.RequestKey, active bool) (out ports.IssueSubscription, err error) {
	write := a.issueWriter(issue, caller.Principal)
	err = write(ctx, false, func(tx ports.ProjectWriteTx) error {
		if _, err := a.AuthorizeIssueIn(tx, caller, issue, ports.IssueRead); err != nil {
			return err
		}
		out, err = projectRequest(tx, caller, key, "issue.subscription", []any{issue, active}, func() (ports.IssueSubscription, error) {
			prior, revision, err := issueSubscription(tx, caller, issue)
			if err != nil || prior.Active == active {
				return prior, err
			}
			prior.Active = active
			return prior, putWorkbench(tx, "subscription", string(caller.Principal), string(issue), revision, prior)
		})
		return err
	})
	return out, err
}
