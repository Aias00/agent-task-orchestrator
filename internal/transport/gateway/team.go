package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func collabArgs[T any](args map[string]any) (out T, err error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return out, contract.Error(ports.ErrInvalidJSON, nil)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	return out, nil
}

func (g *Gateway) callCollaboration(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) envelope.Result {
	a := g.Backend.Projects
	if a == nil {
		return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
	}
	if c != auth.LocalCaller() {
		p, ok := auth.PrincipalFromContext(ctx)
		if !ok || p.Name != c.Principal || p.Authority != c.Authority || !p.HasScope(op) {
			return envelope.Fail(ports.ErrForbidden, "", nil)
		}
	}
	if g.Backend.Authorizer != nil {
		if _, err := g.Backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op}); err != nil {
			return envelope.FromError(err)
		}
	}
	out, err := g.collaboration(ctx, c, op, args)
	if err != nil {
		return envelope.FromError(err)
	}
	return marshalData(out)
}

type issueInput struct {
	Issue ports.IssueID `json:"issue_id"`
}
type projectInput struct {
	Project ports.ProjectID `json:"project_id"`
}
type requestInput struct {
	Key ports.RequestKey `json:"request_id"`
}

type issueMutationInput struct {
	Issue    ports.IssueID    `json:"issue_id"`
	Key      ports.RequestKey `json:"request_id"`
	Expected ports.Revision   `json:"expected_revision"`
}

func (i issueMutationInput) mutation() ports.IssueMutation {
	return ports.IssueMutation{Issue: i.Issue, Key: i.Key, Expected: i.Expected}
}

func (g *Gateway) collaboration(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) (any, error) {
	a := g.Backend.Projects
	switch op {
	case catalog.WorkspaceCreate:
		q, err := collabArgs[struct {
			requestInput
			Name string `json:"name"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.CreateWorkspace(ctx, c, q.Key, q.Name)
	case catalog.ProjectCreate:
		q, err := collabArgs[struct {
			requestInput
			Workspace    ports.WorkspaceID `json:"workspace_id"`
			Name         string            `json:"name"`
			Repositories []ports.RepoAlias `json:"repositories"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.CreateProject(ctx, c, q.Key, q.Workspace, q.Name, q.Repositories)
	case catalog.ProjectMember:
		q, err := collabArgs[struct {
			requestInput
			ports.ProjectMembership
		}](args)
		if err != nil {
			return nil, err
		}
		return a.SetProjectMember(ctx, c, q.Key, q.ProjectMembership)
	case catalog.IssueCreate:
		q, err := collabArgs[struct {
			requestInput
			projectInput
			Title     string `json:"title"`
			Objective string `json:"objective"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.CreateIssue(ctx, c, ports.CreateIssue{Key: q.Key, Project: q.Project, Title: q.Title, Objective: q.Objective})
	case catalog.IssueGet:
		q, err := collabArgs[issueInput](args)
		if err != nil {
			return nil, err
		}
		return a.AuthorizeIssue(ctx, c, q.Issue, ports.IssueRead)
	case catalog.IssueLinks:
		q, err := collabArgs[issueInput](args)
		if err != nil {
			return nil, err
		}
		return a.IssueTaskLinks(ctx, c, q.Issue)
	case catalog.IssueLink:
		q, err := collabArgs[struct {
			issueMutationInput
			Root    ports.TaskID `json:"root_task_id"`
			Purpose string       `json:"purpose"`
			Primary bool         `json:"primary"`
			Share   bool         `json:"share"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.LinkIssueTask(ctx, c, ports.LinkIssueTask{IssueMutation: q.mutation(), Root: q.Root, Purpose: q.Purpose, Primary: q.Primary, Share: q.Share})
	case catalog.IssueTimeline:
		q, err := collabArgs[struct {
			issueInput
			Cursor string          `json:"cursor"`
			Limit  json.RawMessage `json:"limit"`
		}](args)
		if err != nil {
			return nil, err
		}
		limit, err := collabInt(q.Limit)
		if err != nil || limit > 100 {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		return a.IssueTimeline(ctx, c, q.Issue, q.Cursor, int(limit))
	case catalog.IssueDispatch:
		q, err := collabArgs[struct {
			issueMutationInput
			Agents     []ports.TeamPlacement `json:"agents"`
			Repository ports.RepoAlias       `json:"repo"`
			Node       *ports.NodeID         `json:"node"`
			Spec       json.RawMessage       `json:"spec"`
			Purpose    string                `json:"purpose"`
			Share      bool                  `json:"share"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.QueueIssueDispatch(ctx, c, ports.QueueIssueDispatch{IssueMutation: q.mutation(), Agents: q.Agents, Repository: q.Repository, Node: q.Node, Spec: q.Spec, Purpose: q.Purpose, Share: q.Share})
	case catalog.IssueDispatchGet:
		q, err := collabArgs[struct {
			issueInput
			Dispatch ports.DispatchID `json:"dispatch_id"`
		}](args)
		if err != nil {
			return nil, err
		}
		receipt, err := a.IssueDispatch(ctx, c, q.Issue, q.Dispatch)
		if err != nil {
			return nil, err
		}
		agents, err := a.IssueDispatchAgents(ctx, c, q.Issue, q.Dispatch)
		return struct {
			ports.DispatchReceipt
			Agents []ports.BoundTeamAgent `json:"agents,omitempty"`
		}{receipt, agents}, err
	case catalog.TeamResourceSave:
		q, err := collabArgs[struct {
			requestInput
			projectInput
			Kind     ports.TeamKind  `json:"kind"`
			Name     string          `json:"name"`
			Revision ports.Revision  `json:"expected_revision"`
			Body     json.RawMessage `json:"body"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.SaveTeamResource(ctx, c, q.Key, ports.TeamResource{Project: q.Project, Kind: q.Kind, TeamRef: ports.TeamRef{Name: q.Name, Revision: q.Revision}, Body: q.Body})
	case catalog.TeamResources:
		q, err := collabArgs[struct {
			projectInput
			Kind     ports.TeamKind  `json:"kind"`
			Name     string          `json:"name"`
			Revision json.RawMessage `json:"revision"`
		}](args)
		if err != nil {
			return nil, err
		}
		rev, err := collabInt(q.Revision)
		if err != nil || q.Name == "" && rev != 0 {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		var ref *ports.TeamRef
		if q.Name != "" {
			ref = &ports.TeamRef{Name: q.Name, Revision: ports.Revision(rev)}
		}
		return a.TeamResources(ctx, c, q.Project, q.Kind, ref)
	case catalog.TeamAgentPreview:
		q, err := collabArgs[struct {
			projectInput
			Agent ports.TeamRef   `json:"agent"`
			Repo  ports.RepoAlias `json:"repo"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.PreviewTeamAgent(ctx, c, q.Project, q.Agent, q.Repo)
	case catalog.TeamWorkflowGet:
		q, err := collabArgs[issueInput](args)
		if err != nil {
			return nil, err
		}
		return a.ReadIssueWorkflow(ctx, c, q.Issue)
	case catalog.TeamWorkflowAction:
		q, err := collabArgs[struct {
			issueMutationInput
			Action   string                `json:"action"`
			Template *ports.TeamRef        `json:"template"`
			To       ports.PrincipalID     `json:"to"`
			Reason   string                `json:"reason"`
			Target   *ports.TeamTaskTarget `json:"target"`
			Product  ports.ProductID       `json:"product_id"`
			Repair   *ports.GraphRepair    `json:"repair"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.IssueTeamAction(ctx, c, ports.IssueTeamAction{IssueMutation: q.mutation(), Action: q.Action, Template: q.Template, To: q.To, Reason: q.Reason, Target: q.Target, Product: q.Product, Repair: q.Repair})
	case catalog.TeamTaskFacts:
		q, err := collabArgs[struct {
			issueInput
			Target ports.TeamTaskTarget `json:"target"`
		}](args)
		if err != nil {
			return nil, err
		}
		return a.IssueTeamEvidence(ctx, c, q.Issue, q.Target)
	}
	return nil, contract.Error(ports.ErrNotFound, nil)
}

func collabInt(raw json.RawMessage) (int64, error) {
	if raw == nil {
		return 0, nil
	}
	s := string(raw)
	if len(s) >= 2 && s[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, err
		}
	}
	return strconv.ParseInt(s, 10, 64)
}
