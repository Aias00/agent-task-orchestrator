package application

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type DraftConflict struct {
	Current ports.Draft
	Fields  []string
}

func (e *DraftConflict) Error() string { return string(ports.ErrStaleRequest) }
func (e *DraftConflict) Unwrap() error { return api(ports.ErrStaleRequest) }

func validateDraftSpec(repo ports.RepoAlias, node *ports.NodeID, spec ports.JSONDocument) (ports.JSONDocument, error) {
	if repo != "" && !contract.ValidAlias(string(repo)) || len(spec) > 1<<20 ||
		node != nil && !contract.ValidToken(string(*node)) {
		return nil, api(ports.ErrUsage)
	}
	if len(spec) == 0 {
		return nil, nil
	}
	doc, err := (contract.Codec{}).StrictObject(spec, ports.ErrInvalidSpec)
	if err != nil {
		return nil, err
	}
	return contract.CanonicalJSON(doc)
}

func checkProjectRepo(tx ports.ProjectReadTx, project ports.ProjectID, alias ports.RepoAlias) error {
	if alias == "" {
		return nil
	}
	p, err := tx.Project(project)
	if err != nil {
		return err
	}
	if !slices.Contains(p.Repositories, alias) {
		return api(ports.ErrForbidden)
	}
	return nil
}

func (a *Projects) SaveTemplate(ctx context.Context, c ports.Caller, key ports.RequestKey, v ports.IssueTemplate) (out ports.IssueTemplate, err error) {
	if !validText(v.Name, 256, true) || !validText(v.Objective, 65536, true) || len(v.Spec) == 0 ||
		v.Repository == "" && (c.Authority != ports.LocalAuthority || v.Node != nil) {
		return out, api(ports.ErrUsage)
	}
	if v.Spec, err = validateDraftSpec(v.Repository, v.Node, v.Spec); err != nil {
		return out, err
	}
	if v.Repository == "" {
		if _, _, err := contract.NormalizeWorkspace(ports.SpecSource{RawSpec: v.Spec}, ports.Repository{}); err != nil {
			return out, err
		}
	}
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, c, v.Project, ports.IssueAdmin); err != nil {
			return err
		}
		if err := checkProjectRepo(tx, v.Project, v.Repository); err != nil {
			return err
		}
		out, err = projectRequest(tx, c, key, "template.save", v, func() (ports.IssueTemplate, error) {
			if v.ID == "" {
				if v.Version != 0 {
					return out, api(ports.ErrUsage)
				}
				v.ID, err = contract.NewID("template")
			} else if !contract.ValidID(v.ID, "template") || v.Version < 1 {
				return out, api(ports.ErrUsage)
			}
			if err != nil {
				return out, err
			}
			v.Version++
			return v, putWorkbench(tx, "template", string(v.Project), v.ID, v.Version-1, v)
		})
		return err
	})
	return out, err
}

func (a *Projects) Templates(ctx context.Context, c ports.Caller, project ports.ProjectID, after string, limit int) (out ports.ProjectPage[ports.IssueTemplate], err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, c, project, ports.IssueRead); err != nil {
			return err
		}
		out, err = listWorkbench[ports.IssueTemplate](tx, "template", string(project), after, limit, nil)
		return err
	})
	return out, err
}

func (a *Projects) SaveDraft(ctx context.Context, c ports.Caller, key ports.RequestKey, d ports.Draft) (out ports.Draft, err error) {
	if d.Published != "" || !validText(d.Title, 512, false) || !validText(d.Objective, 65536, false) ||
		!validText(d.Source, 65536, false) || len(d.Messages) > 64 ||
		(d.Template == "") != (d.Version == 0) || d.Version < 0 {
		return out, api(ports.ErrUsage)
	}
	seen := map[string]bool{}
	for _, message := range d.Messages {
		if !contract.ValidRequestKey(message.ID) || !validText(message.Text, 8192, true) || seen[message.ID] {
			return out, api(ports.ErrUsage)
		}
		seen[message.ID] = true
	}
	if d.Spec, err = validateDraftSpec(d.Repository, d.Node, d.Spec); err != nil {
		return out, err
	}
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, c, d.Project, ports.IssueWrite); err != nil {
			return err
		}
		out, err = projectRequest(tx, c, key, "draft.save", d, func() (ports.Draft, error) {
			if d.ID == "" {
				if d.Revision != 0 {
					return out, api(ports.ErrUsage)
				}
				d.ID, err = contract.NewID("draft")
				if err != nil {
					return out, err
				}
				if d.Template != "" {
					t, err := getWorkbench[ports.IssueTemplate](tx, "template", string(d.Project), d.Template, d.Version)
					if err != nil {
						return out, err
					}
					if d.Title == "" {
						d.Title = t.Name
					}
					if d.Objective == "" {
						d.Objective = t.Objective
					}
					if d.Repository == "" {
						d.Repository = t.Repository
					}
					if d.Node == nil {
						d.Node = t.Node
					}
					if len(d.Spec) == 0 {
						d.Spec = t.Spec
					}
				}
			} else {
				prior, err := privateDraft(tx, c, d.ID)
				if err != nil {
					return out, err
				}
				if err := checkDraftRevision(tx, c, prior, d.Revision); err != nil {
					return out, err
				}
				if prior.Published != "" || prior.Project != d.Project || prior.Template != d.Template || prior.Version != d.Version {
					return out, api(ports.ErrRequestConflict)
				}
			}
			if err := checkProjectRepo(tx, d.Project, d.Repository); err != nil {
				return out, err
			}
			d.Revision++
			return d, putWorkbench(tx, "draft", string(c.Principal), d.ID, d.Revision-1, d)
		})
		return err
	})
	return out, err
}

func privateDraft(tx ports.ProjectReadTx, c ports.Caller, id string) (ports.Draft, error) {
	return getWorkbench[ports.Draft](tx, "draft", string(c.Principal), id, 0)
}

func checkDraftRevision(tx ports.ProjectReadTx, c ports.Caller, d ports.Draft, expected ports.Revision) error {
	if expected < 1 {
		return api(ports.ErrUsage)
	}
	if expected == d.Revision {
		return nil
	}
	difference := &DraftConflict{Current: d, Fields: []string{}}
	prior, err := tx.WorkbenchRecord("draft", string(c.Principal), d.ID, expected)
	if isCode(err, ports.ErrNotFound) {
		return difference
	}
	if err != nil {
		return err
	}
	var before, after map[string]json.RawMessage
	current, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if json.Unmarshal(prior.Document, &before) != nil || json.Unmarshal(current, &after) != nil {
		return api(ports.ErrStateCorrupt)
	}
	for _, key := range []string{"title", "objective", "source", "repo", "node", "spec", "messages", "published_issue"} {
		if !bytes.Equal(before[key], after[key]) {
			difference.Fields = append(difference.Fields, key)
		}
	}
	return difference
}

func (a *Projects) Drafts(ctx context.Context, c ports.Caller, after string, limit int) (out ports.ProjectPage[ports.Draft], err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.principal(tx, c); err != nil {
			return err
		}
		out, err = listWorkbench[ports.Draft](tx, "draft", string(c.Principal), after, limit, nil)
		return err
	})
	return out, err
}

type PublishDraftResult struct {
	Issue    ports.Issue            `json:"issue"`
	Dispatch *ports.DispatchReceipt `json:"dispatch,omitempty"`
}

func (a *Projects) PublishDraft(ctx context.Context, c ports.Caller, key ports.RequestKey, id string, expected ports.Revision, selected []string, dispatch bool) (out PublishDraftResult, err error) {
	if len(selected) > 64 {
		return out, api(ports.ErrUsage)
	}
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if _, err := a.principal(tx, c); err != nil {
			return err
		}
		d, err := privateDraft(tx, c, id)
		if err != nil {
			return err
		}
		if err := a.projectRole(tx, c, d.Project, ports.IssueWrite); err != nil {
			return err
		}
		out, err = projectRequest(tx, c, key, "draft.publish", []any{id, expected, selected, dispatch}, func() (PublishDraftResult, error) {
			if err := checkDraftRevision(tx, c, d, expected); err != nil {
				return out, err
			}
			if d.Published != "" {
				return out, api(ports.ErrRequestConflict)
			}
			remaining := slices.Clone(selected)
			var objective strings.Builder
			objective.WriteString(d.Objective)
			for _, message := range d.Messages {
				at := slices.Index(remaining, message.ID)
				if at >= 0 {
					objective.WriteString("\n\n")
					objective.WriteString(message.Text)
					remaining = slices.Delete(remaining, at, at+1)
				}
			}
			if len(remaining) != 0 || !validText(d.Title, 512, true) || !validText(objective.String(), 65536, true) {
				return out, api(ports.ErrUsage)
			}
			var result PublishDraftResult
			result.Issue, err = insertProjectIssue(tx, c.Principal, ports.CreateIssue{Project: d.Project, Title: d.Title, Objective: objective.String()})
			if err != nil {
				return out, err
			}
			if dispatch {
				q := ports.QueueIssueDispatch{Repository: d.Repository, Node: d.Node, Spec: d.Spec, Purpose: "draft"}
				q, err := normalizeIssueDispatch(c, q)
				if err != nil {
					return out, err
				}
				event := ports.IssueEvent{Issue: result.Issue.ID, Revision: 1, Actor: c.Principal, Kind: "issue.dispatch_queued"}
				planned, err := a.planIssueDispatch(ctx, tx, c, result.Issue, q, nil)
				if err != nil {
					return out, err
				}
				if err := insertPlannedDispatch(tx, &event, planned); err != nil {
					return out, err
				}
				event.At, err = tx.Now()
				if err != nil {
					return out, err
				}
				if err := tx.AppendEvent(event); err != nil {
					return out, err
				}
				result.Dispatch = &planned.Receipt
			}
			d.Published, d.Revision = result.Issue.ID, d.Revision+1
			return result, putWorkbench(tx, "draft", string(c.Principal), d.ID, d.Revision-1, d)
		})
		return err
	})
	return out, err
}
