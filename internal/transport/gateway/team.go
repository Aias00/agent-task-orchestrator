package gateway

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func collabArgs[T any](args map[string]any) (out T, err error) {
	if !decodeArguments(args, &out) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	return out, nil
}

func (g *Gateway) callCollaboration(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) envelope.Result {
	a := g.Backend.Workbench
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
	if catalog.LocalOperations[op].Mutation && ingress.Unavailable(ctx) {
		return envelope.Fail(ports.ErrBusy, "", nil)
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
	a := g.Backend.Workbench
	switch op {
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
		flow, err := a.ReadIssueWorkflow(ctx, c, q.Issue)
		if err == nil && boardRequest(ctx) && (flow == nil || !flow.Repair.Targeted()) {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
		return flow, err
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
			Impact   ports.SHA256          `json:"impact_sha256"`
		}](args)
		if err != nil {
			return nil, err
		}
		if boardRequest(ctx) {
			switch q.Action {
			case "propose_repair":
				if q.Repair == nil || q.Repair.Final == nil || q.Repair.Target.ChildTaskID == nil ||
					q.Repair.RepairChild != "" || q.Repair.Review != nil {
					return nil, contract.Error(ports.ErrUsage, nil)
				}
			case "apply_repair":
				if !contract.ValidSHA(q.Impact) {
					return nil, contract.Error(ports.ErrStaleRequest, nil)
				}
			case "cancel_repair":
			default:
				return nil, contract.Error(ports.ErrUsage, nil)
			}
		}
		return a.IssueTeamAction(ctx, c, ports.IssueTeamAction{IssueMutation: q.mutation(), TargetedOnly: boardRequest(ctx),
			Action: q.Action, Template: q.Template, To: q.To, Reason: q.Reason, Target: q.Target,
			Product: q.Product, Repair: q.Repair, Impact: q.Impact})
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
