package application

import (
	"context"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// AuthorizeIssueIn lets collaborating application handlers apply the same ACL
// within their repository transaction before reading or changing issue data.
func (a *Projects) AuthorizeIssueIn(tx ports.ProjectReadTx, caller ports.Caller, id ports.IssueID, access ports.ProjectAccess) (ports.VisibleIssue, error) {
	var out ports.VisibleIssue
	if access != ports.IssueRead && access != ports.IssueWrite && access != ports.IssueAdmin {
		return out, api(ports.ErrUsage)
	}
	if _, err := a.principal(tx, caller); err != nil {
		return out, err
	}
	out, err := tx.Issue(id, caller.Principal)
	if err != nil {
		return out, err
	}
	if access != ports.IssueRead && out.Role == ports.ProjectGuest || access == ports.IssueAdmin && out.Role != ports.ProjectAdmin {
		return ports.VisibleIssue{}, api(ports.ErrForbidden)
	}
	return out, nil
}

func (a *Projects) AuthorizeIssue(ctx context.Context, caller ports.Caller, id ports.IssueID, access ports.ProjectAccess) (out ports.Issue, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		x, err := a.AuthorizeIssueIn(tx, caller, id, access)
		out = x.Issue
		return err
	})
	return out, err
}

func verifyIssueProject(tx ports.ProjectWriteTx, id ports.IssueID, project ports.ProjectID) error {
	if project == "" {
		return nil
	}
	issue, err := tx.IssueRecord(id)
	if isCode(err, ports.ErrNotFound) || err == nil && issue.Project != project {
		return api(ports.ErrBindingChanged)
	}
	return err
}

// issueWriter keeps the same project binding across the phases of one command.
func (a *Projects) issueWriter(id ports.IssueID, actor ports.PrincipalID) func(context.Context, bool, func(ports.ProjectWriteTx) error) error {
	var project ports.ProjectID
	resolved := false
	return func(ctx context.Context, dispatch bool, fn func(ports.ProjectWriteTx) error) error {
		if !resolved {
			if _, ok := a.Repository.(ports.ScopedProjectRepository); ok {
				if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
					visible, err := tx.Issue(id, actor)
					if accessDenied(err) {
						return nil
					}
					project = visible.Issue.Project
					return err
				}); err != nil {
					return err
				}
			}
			resolved = true
		}
		return writeProjects(ctx, a.Repository, []ports.ProjectID{project}, dispatch, func(tx ports.ProjectWriteTx) error {
			if err := verifyIssueProject(tx, id, project); err != nil {
				return err
			}
			return fn(tx)
		})
	}
}

func (a *Projects) CreateIssue(ctx context.Context, caller ports.Caller, q ports.CreateIssue) (out ports.Issue, err error) {
	if !validText(q.Title, 512, true) || !validText(q.Objective, 65536, true) {
		return out, api(ports.ErrUsage)
	}
	err = writeProject(ctx, a.Repository, q.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, q.Project, ports.IssueWrite); err != nil {
			return err
		}
		out, err = projectRequest(tx, caller, q.Key, "issue.create", q, func() (ports.Issue, error) {
			return insertProjectIssue(tx, caller.Principal, q)
		})
		return err
	})
	return out, err
}

func insertProjectIssue(tx ports.ProjectWriteTx, actor ports.PrincipalID, q ports.CreateIssue) (ports.Issue, error) {
	id, err := contract.NewID("issue")
	if err != nil {
		return ports.Issue{}, err
	}
	i := ports.Issue{ID: ports.IssueID(id), Project: q.Project, Title: q.Title, Objective: q.Objective,
		Stage: ports.IssueTriage, CreatedBy: actor, Revision: 1, Labels: []string{}}
	if err := tx.InsertIssue(i); err != nil {
		return ports.Issue{}, err
	}
	return i, tx.AppendEvent(ports.IssueEvent{Issue: i.ID, Revision: i.Revision,
		Actor: actor, Kind: "issue.created", At: time.Now().UTC(), Fields: []string{"objective", "stage", "title"}})
}

func changeIssue[T any](a *Projects, tx ports.ProjectWriteTx, caller ports.Caller, q ports.IssueMutation, access ports.ProjectAccess,
	kind string, args any, change func(*ports.Issue, *ports.IssueEvent) (T, error)) (T, error) {
	var zero T
	if q.Expected < 1 {
		return zero, api(ports.ErrUsage)
	}
	visible, err := a.AuthorizeIssueIn(tx, caller, q.Issue, access)
	if err != nil {
		return zero, err
	}
	return projectRequest(tx, caller, q.Key, kind, []any{q.Issue, q.Expected, args}, func() (T, error) {
		i := visible.Issue
		if i.Revision != q.Expected {
			fields, err := tx.ChangedFields(i.ID, q.Expected)
			if err != nil {
				return zero, err
			}
			return zero, &ports.IssueConflict{Current: i, Fields: fields, Cause: contract.Error(ports.ErrStaleRequest, nil)}
		}
		i.Revision++
		event := ports.IssueEvent{Issue: i.ID, Revision: i.Revision, Actor: caller.Principal, Kind: kind, At: time.Now().UTC()}
		out, err := change(&i, &event)
		if err != nil {
			return zero, err
		}
		if err := tx.UpdateIssue(i, q.Expected); err != nil {
			return zero, err
		}
		return out, tx.AppendEvent(event)
	})
}

func issueStageValid(s ports.IssueStage) bool {
	return slices.Contains([]ports.IssueStage{ports.IssueTriage, ports.IssueDevelop, ports.IssueReview, ports.IssueConfirm, ports.IssueArchived}, s)
}

func (a *Projects) UpdateIssue(ctx context.Context, caller ports.Caller, q ports.IssueMutation, patch ports.IssuePatch) (out ports.Issue, err error) {
	if patch.Title != nil && !validText(*patch.Title, 512, true) ||
		patch.Objective != nil && !validText(*patch.Objective, 65536, true) ||
		patch.Stage != nil && !issueStageValid(*patch.Stage) ||
		patch.Priority != nil && !validText(*patch.Priority, 64, false) {
		return out, api(ports.ErrUsage)
	}
	if patch.Due != nil && *patch.Due != "" {
		if _, err := time.Parse(time.DateOnly, *patch.Due); err != nil {
			return out, api(ports.ErrUsage)
		}
	}
	if patch.Labels != nil {
		if len(*patch.Labels) > 64 {
			return out, api(ports.ErrUsage)
		}
		labels := append([]string{}, (*patch.Labels)...)
		for _, label := range labels {
			if !validText(label, 64, true) {
				return out, api(ports.ErrUsage)
			}
		}
		slices.Sort(labels)
		labels = slices.Compact(labels)
		patch.Labels = &labels
	}
	err = a.issueWriter(q.Issue, caller.Principal)(ctx, false, func(tx ports.ProjectWriteTx) error {
		out, err = changeIssue(a, tx, caller, q, ports.IssueWrite, "issue.updated", patch,
			func(i *ports.Issue, e *ports.IssueEvent) (ports.Issue, error) {
				patchField(patch.Title, &i.Title, "title", e)
				patchField(patch.Objective, &i.Objective, "objective", e)
				if patch.Stage != nil && *patch.Stage != i.Stage {
					if a.LegacyBusiness {
						flow, err := tx.Workflow(i.ID)
						if err != nil {
							return ports.Issue{}, err
						}
						if flow != nil {
							return ports.Issue{}, api(ports.ErrForbidden)
						}
					}
					patchField(patch.Stage, &i.Stage, "stage", e)
				}
				patchField(patch.Priority, &i.Priority, "priority", e)
				patchField(patch.Due, &i.Due, "due", e)
				patchField(patch.Labels, &i.Labels, "labels", e)
				if len(e.Fields) == 0 {
					return ports.Issue{}, api(ports.ErrUsage)
				}
				return *i, nil
			})
		return err
	})
	return out, err
}

func patchField[T any](input *T, target *T, name string, event *ports.IssueEvent) {
	if input != nil {
		*target = *input
		event.Fields = append(event.Fields, name)
	}
}

func (a *Projects) AssignIssue(ctx context.Context, caller ports.Caller, q ports.IssueMutation, assignee ports.PrincipalID, reason string) (out ports.Issue, err error) {
	if !validText(reason, 4096, true) {
		return out, api(ports.ErrUsage)
	}
	err = a.issueWriter(q.Issue, caller.Principal)(ctx, false, func(tx ports.ProjectWriteTx) error {
		out, err = changeIssue(a, tx, caller, q, ports.IssueWrite, "issue.assigned", []any{assignee, reason},
			func(i *ports.Issue, e *ports.IssueEvent) (ports.Issue, error) {
				if a.LegacyBusiness {
					flow, err := tx.Workflow(i.ID)
					if err != nil {
						return ports.Issue{}, err
					}
					if flow != nil {
						return ports.Issue{}, api(ports.ErrForbidden)
					}
				}
				if assignee != "" {
					p, err := tx.Principal(assignee)
					if err != nil {
						return ports.Issue{}, err
					}
					role, err := tx.ProjectRole(i.Project, assignee)
					if err != nil {
						return ports.Issue{}, err
					}
					if !p.Active || role == ports.ProjectGuest {
						return ports.Issue{}, api(ports.ErrForbidden)
					}
				}
				e.From, e.To, e.Reason, e.Fields = i.Assignee, assignee, reason, []string{"assignee"}
				i.Assignee = assignee
				return *i, nil
			})
		return err
	})
	return out, err
}

func (a *Projects) ShareIssue(ctx context.Context, caller ports.Caller, q ports.IssueMutation, guest ports.PrincipalID, active bool) (out ports.Issue, err error) {
	err = a.issueWriter(q.Issue, caller.Principal)(ctx, false, func(tx ports.ProjectWriteTx) error {
		out, err = changeIssue(a, tx, caller, q, ports.IssueAdmin, "issue.sharing_changed", []any{guest, active},
			func(i *ports.Issue, e *ports.IssueEvent) (ports.Issue, error) {
				if active {
					p, err := tx.Principal(guest)
					if err != nil {
						return ports.Issue{}, err
					}
					role, err := tx.ProjectRole(i.Project, guest)
					if err != nil {
						return ports.Issue{}, err
					}
					if role != ports.ProjectGuest || !p.Active {
						return ports.Issue{}, api(ports.ErrForbidden)
					}
				} else if _, err := tx.Principal(guest); err != nil {
					return ports.Issue{}, err
				}
				e.Fields = []string{"sharing"}
				return *i, tx.PutIssueShare(i.ID, guest, active)
			})
		return err
	})
	return out, err
}

func pageLimit(limit int) (int, error) {
	if limit == 0 {
		return 50, nil
	}
	if limit < 1 || limit > 200 {
		return 0, api(ports.ErrUsage)
	}
	return limit, nil
}

func readProjectCursor(cursor string, scope ports.SHA256) (int64, error) {
	if cursor == "" {
		return 0, nil
	}
	if len(cursor) > 128 {
		return 0, api(ports.ErrUsage)
	}
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, api(ports.ErrUsage)
	}
	position, ok := strings.CutPrefix(string(b), string(scope)+":")
	if !ok {
		return 0, api(ports.ErrUsage)
	}
	offset, err := strconv.ParseInt(position, 10, 64)
	if err != nil || offset < 0 {
		return 0, api(ports.ErrUsage)
	}
	return offset, nil
}

func projectCursor(position int64, scope ports.SHA256) string {
	return base64.RawURLEncoding.EncodeToString([]byte(string(scope) + ":" + strconv.FormatInt(position, 10)))
}

func (a *Projects) FindIssues(ctx context.Context, caller ports.Caller, q ports.FindIssues) (out ports.ProjectPage[ports.Issue], err error) {
	if !validText(q.Search, 512, false) || q.Stage != "" && !issueStageValid(q.Stage) {
		return out, api(ports.ErrUsage)
	}
	scope, err := projectDigest([]any{"issues.v1", a.Repository.Control(), caller.Principal, q.Project, q.Search, q.Stage, q.Assignee})
	if err != nil {
		return out, err
	}
	limit, err := pageLimit(q.Limit)
	if err != nil {
		return out, err
	}
	after, err := readProjectCursor(q.Cursor, scope)
	if err != nil {
		return out, err
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.principal(tx, caller); err != nil {
			return err
		}
		issues, err := tx.Issues(caller.Principal, q, after, limit+1)
		if err != nil {
			return err
		}
		out.Items = []ports.Issue{}
		out.HasMore = len(issues) > limit
		for _, issue := range issues[:min(len(issues), limit)] {
			out.Items = append(out.Items, issue.Issue)
			after = issue.Position
		}
		out.NextCursor = projectCursor(after, scope)
		return nil
	})
	return out, err
}

func (a *Projects) IssueTimeline(ctx context.Context, caller ports.Caller, issue ports.IssueID, cursor string, size int) (ports.ProjectPage[ports.IssueEvent], error) {
	return a.issueTimeline(ctx, caller, issue, cursor, size, false)
}

func (a *Projects) SubscribedIssueTimeline(ctx context.Context, caller ports.Caller, issue ports.IssueID, cursor string, size int) (ports.ProjectPage[ports.IssueEvent], error) {
	return a.issueTimeline(ctx, caller, issue, cursor, size, true)
}

func (a *Projects) issueTimeline(ctx context.Context, caller ports.Caller, issue ports.IssueID, cursor string, size int, subscribed bool) (out ports.ProjectPage[ports.IssueEvent], err error) {
	scope, err := projectDigest([]any{"issue.timeline.v1", a.Repository.Control(), caller.Principal, issue})
	if err != nil {
		return out, err
	}
	limit, err := pageLimit(size)
	if err != nil {
		return out, err
	}
	after, err := readProjectCursor(cursor, scope)
	if err != nil {
		return out, err
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, caller, issue, ports.IssueRead)
		if err != nil {
			return err
		}
		if subscribed {
			subscription, _, err := issueSubscription(tx, caller, issue)
			if err != nil {
				return err
			}
			if !subscription.Active {
				return api(ports.ErrNotFound)
			}
		}
		events, err := tx.Events(issue, after, limit+1)
		if err != nil {
			return err
		}
		out.Items = []ports.IssueEvent{}
		out.HasMore = len(events) > limit
		for _, event := range events[:min(len(events), limit)] {
			item := event.Event
			if item.Related != "" {
				if _, err := a.AuthorizeIssueIn(tx, caller, item.Related, ports.IssueRead); err != nil {
					if !accessDenied(err) {
						return err
					}
					after = event.Position
					continue
				}
			}
			if item.Dispatch != "" {
				d, err := tx.Dispatch(item.Dispatch)
				if err != nil {
					return err
				}
				if d.Caller.Principal != caller.Principal {
					item.Dispatch = ""
				}
			}
			if item.Effect != nil {
				allowed, err := a.issueEffectVisible(ctx, tx, caller, issue, visible.Role, *item.Effect)
				if err != nil {
					return err
				}
				if !allowed {
					item.Effect = nil
				}
			}
			if item.Repair != nil {
				if visible.Role == ports.ProjectGuest {
					item.Repair, item.Reason = nil, ""
				} else if err := a.requirePrimaryTeamLink(tx, issue, item.Repair.Request.Target.TaskID); err != nil {
					if !accessDenied(err) {
						return err
					}
					item.Repair, item.Reason = nil, ""
				}
			}
			if item.Evidence != nil {
				if visible.Role == ports.ProjectGuest {
					item.Evidence, item.Reason = nil, ""
				} else if err := a.requirePrimaryTeamLink(tx, issue, item.Evidence.Target.TaskID); err != nil {
					if !accessDenied(err) {
						return err
					}
					item.Evidence, item.Reason = nil, ""
				}
			}
			out.Items = append(out.Items, item)
			after = event.Position
		}
		out.NextCursor = projectCursor(after, scope)
		return nil
	})
	if err != nil {
		return out, err
	}
	visible := out.Items[:0]
	for _, e := range out.Items {
		if e.Repair != nil {
			if a.Tasks == nil {
				e.Repair, e.Reason = nil, ""
			} else if _, err := a.Tasks.AuthorizeTask(ctx, caller, ports.TaskTarget(e.Repair.Request.Target), ports.OpStatus); err != nil {
				if !accessDenied(err) {
					return ports.ProjectPage[ports.IssueEvent]{}, err
				}
				e.Repair, e.Reason = nil, ""
			}
		}
		if e.Evidence != nil {
			if a.Tasks == nil {
				e.Evidence, e.Reason = nil, ""
			} else if _, err := a.Tasks.AuthorizeTask(ctx, caller, ports.TaskTarget(e.Evidence.Target), ports.OpStatus); err != nil {
				if !accessDenied(err) {
					return ports.ProjectPage[ports.IssueEvent]{}, err
				}
				e.Evidence, e.Reason = nil, ""
			}
		}
		if e.Delivery != nil {
			err := a.AuthorizeIssueTask(ctx, caller, issue, ports.TaskTarget{TaskID: e.DeliveryTask}, ports.OpEvidence)
			if accessDenied(err) {
				continue
			}
			if err != nil {
				return ports.ProjectPage[ports.IssueEvent]{}, err
			}
		}
		if e.Kind == "issue.vcs_observed" {
			var err error
			if a.LegacyBusiness {
				_, _, err = a.readVCS(ctx, caller, ports.RequestKey(e.Reason))
			} else {
				_, err = a.historicalVCS(ctx, caller, ports.RequestKey(e.Reason))
			}
			if accessDenied(err) || isCode(err, ports.ErrBindingChanged) {
				continue
			}
			if err != nil {
				return ports.ProjectPage[ports.IssueEvent]{}, err
			}
		}
		visible = append(visible, e)
	}
	out.Items = visible
	if subscribed {
		subscription, err := a.IssueSubscription(ctx, caller, issue)
		if err != nil {
			return ports.ProjectPage[ports.IssueEvent]{}, err
		}
		if !subscription.Active {
			return ports.ProjectPage[ports.IssueEvent]{}, api(ports.ErrNotFound)
		}
	}
	return out, nil
}
