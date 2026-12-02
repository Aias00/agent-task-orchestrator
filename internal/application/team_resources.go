package application

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
)

func teamDecode[T any](raw []byte) (out T, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&out); err != nil {
		return out, api(ports.ErrUsage)
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return out, api(ports.ErrUsage)
	}
	return out, nil
}

func teamResource[T any](tx ports.ProjectReadTx, p ports.ProjectID, k ports.TeamKind, ref ports.TeamRef) (T, error) {
	var out T
	r, err := tx.TeamResource(p, k, ref)
	if err != nil {
		return out, err
	}
	return teamDecode[T](r.Body)
}

func validTeamKind(kind ports.TeamKind) bool {
	return slices.Contains([]ports.TeamKind{ports.TeamSkill, ports.TeamAgent, ports.TeamSquad, ports.TeamWorkflow}, kind)
}

func (a *Projects) SaveTeamResource(ctx context.Context, c ports.Caller, key ports.RequestKey, r ports.TeamResource) (out ports.TeamResource, err error) {
	if r.Kind == ports.TeamWorkflow && !a.LegacyBusiness {
		return out, api(ports.ErrUnsupportedCapability)
	}
	if !validTeamKind(r.Kind) || !contract.ValidToken(r.Name) || r.Actor != "" || r.Revision < 0 || len(r.Body) > 65536 {
		return out, api(ports.ErrUsage)
	}
	doc, err := (contract.Codec{}).StrictObject(r.Body, ports.ErrInvalidJSON)
	if err != nil {
		return out, err
	}
	r.Body, err = contract.CanonicalJSON(doc)
	if err != nil {
		return out, err
	}
	err = writeProject(ctx, a.Repository, r.Project, func(tx ports.ProjectWriteTx) error {
		p, err := a.principal(tx, c)
		if err != nil {
			return err
		}
		if p.Kind != ports.HumanPrincipal {
			return api(ports.ErrForbidden)
		}
		if err = a.projectRole(tx, c, r.Project, ports.IssueWrite); err != nil {
			return err
		}
		role, err := tx.ProjectRole(r.Project, c.Principal)
		if err != nil {
			return err
		}
		latest, err := tx.TeamResource(r.Project, r.Kind, ports.TeamRef{Name: r.Name})
		if err != nil && !isCode(err, ports.ErrNotFound) {
			return err
		}
		if role != ports.ProjectAdmin {
			if r.Kind != ports.TeamAgent || latest.Revision == 0 {
				return api(ports.ErrForbidden)
			}
			prior, err := teamDecode[ports.TeamAgentConfig](latest.Body)
			if err != nil {
				return err
			}
			if !slices.Contains(prior.Managers, c.Principal) {
				return api(ports.ErrForbidden)
			}
			next, err := teamDecode[ports.TeamAgentConfig](r.Body)
			if err != nil {
				return err
			}
			// Project admins own all grant and placement boundaries.
			if !slices.Equal(prior.Managers, next.Managers) || !slices.Equal(prior.Users, next.Users) ||
				!slices.Equal(prior.Repositories, next.Repositories) || !slices.Equal(prior.Nodes, next.Nodes) ||
				prior.Provider != next.Provider || prior.Role != next.Role || prior.Protocol != next.Protocol ||
				prior.Disabled != next.Disabled || !slices.Equal(prior.Capabilities, next.Capabilities) {
				return api(ports.ErrForbidden)
			}
		}
		out, err = projectRequest(tx, c, key, "team.resource", r, func() (ports.TeamResource, error) {
			if latest.Revision != r.Revision {
				return out, api(ports.ErrStaleRequest)
			}
			body, err := a.validateTeamResource(tx, r)
			if err != nil {
				return out, err
			}
			next := r
			next.Actor, next.Revision, next.Body = c.Principal, r.Revision+1, body
			return next, tx.InsertTeamResource(next)
		})
		return err
	})
	return out, err
}

func activeTeamMember(tx ports.ProjectReadTx, p ports.ProjectID, id ports.PrincipalID, human bool) (bool, error) {
	if id == "" {
		return false, nil
	}
	person, err := tx.Principal(id)
	if err != nil {
		return false, ignoreMissing(err)
	}
	role, err := tx.ProjectRole(p, id)
	if err != nil {
		return false, ignoreMissing(err)
	}
	return person.Active && (!human || person.Kind == ports.HumanPrincipal) && role != ports.ProjectGuest, nil
}

func ignoreMissing(err error) error {
	if isCode(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func membersAllowed(tx ports.ProjectReadTx, p ports.ProjectID, ids []ports.PrincipalID, human bool) error {
	if len(ids) > 128 {
		return api(ports.ErrUsage)
	}
	seen := map[ports.PrincipalID]bool{}
	for _, id := range ids {
		if seen[id] {
			return api(ports.ErrUsage)
		}
		seen[id] = true
		yes, err := activeTeamMember(tx, p, id, human)
		if err != nil {
			return err
		}
		if !yes {
			return api(ports.ErrForbidden)
		}
	}
	return nil
}

func (a *Projects) validateTeamResource(tx ports.ProjectReadTx, r ports.TeamResource) (json.RawMessage, error) {
	switch r.Kind {
	case ports.TeamSkill:
		skill, err := teamDecode[ports.SkillRevision](r.Body)
		if err != nil {
			return nil, err
		}
		if !validText(skill.Source, 1024, true) || !validText(skill.SourceRevision, 256, true) || !validText(skill.Text, 3500, true) {
			return nil, api(ports.ErrUsage)
		}
		digest := contract.SHA256([]byte(skill.Text))
		if skill.Digest != "" && skill.Digest != digest {
			return nil, api(ports.ErrBindingChanged)
		}
		skill.Digest = digest
		return json.Marshal(skill)
	case ports.TeamAgent:
		agent, err := teamDecode[ports.TeamAgentConfig](r.Body)
		if err != nil {
			return nil, err
		}
		if !provider.TeamAgentSupported(agent.Provider, agent.Role, agent.Protocol) || agent.Model != "" && !contract.ValidModel(agent.Model) ||
			!validText(agent.Instructions, 3500, false) || len(agent.Nodes) > 128 || len(agent.Repositories) == 0 || len(agent.Repositories) > 128 || len(agent.Skills) > 8 || len(agent.Capabilities) > 5 {
			return nil, api(ports.ErrUsage)
		}
		project, err := tx.Project(r.Project)
		if err != nil {
			return nil, err
		}
		for _, repo := range agent.Repositories {
			if !slices.Contains(project.Repositories, repo) {
				return nil, api(ports.ErrForbidden)
			}
		}
		for _, node := range agent.Nodes {
			if !contract.ValidToken(string(node)) {
				return nil, api(ports.ErrUsage)
			}
		}
		for _, cap := range agent.Capabilities {
			if !provider.TeamCapabilityDeclared(agent.Provider, agent.Role, agent.Protocol, cap) {
				return nil, api(ports.ErrUnsupportedCapability)
			}
		}
		if err = membersAllowed(tx, r.Project, agent.Users, false); err != nil {
			return nil, err
		}
		if err = membersAllowed(tx, r.Project, agent.Managers, true); err != nil {
			return nil, err
		}
		_, err = agentInstructions(tx, r.Project, agent)
		if err != nil {
			return nil, err
		}
		return json.Marshal(agent)
	case ports.TeamSquad:
		squad, err := teamDecode[ports.SquadConfig](r.Body)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(squad.Members, squad.Leader) {
			return nil, api(ports.ErrUsage)
		}
		if err = membersAllowed(tx, r.Project, squad.Members, true); err != nil {
			return nil, err
		}
		return json.Marshal(squad)
	default:
		template, err := teamDecode[ports.TeamTemplate](r.Body)
		if err != nil {
			return nil, err
		}
		if err = validateTeamTemplate(tx, r.Project, template); err != nil {
			return nil, err
		}
		return json.Marshal(template)
	}
}

func (a *Projects) TeamResources(ctx context.Context, c ports.Caller, p ports.ProjectID, k ports.TeamKind, ref *ports.TeamRef) (out []ports.TeamResource, err error) {
	if !validTeamKind(k) || ref != nil && (!contract.ValidToken(ref.Name) || ref.Revision < 0) {
		return nil, api(ports.ErrUsage)
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, c, p, ports.IssueRead); err != nil {
			return err
		}
		role, err := tx.ProjectRole(p, c.Principal)
		if err != nil {
			return err
		}
		if ref != nil {
			r, err := tx.TeamResource(p, k, *ref)
			if err != nil {
				return err
			}
			out = []ports.TeamResource{r}
		} else {
			out, err = tx.TeamResources(p, k)
			if err != nil {
				return err
			}
		}
		if k == ports.TeamAgent && role != ports.ProjectAdmin {
			visible := []ports.TeamResource{}
			for _, r := range out {
				current, err := teamResource[ports.TeamAgentConfig](tx, p, k, ports.TeamRef{Name: r.Name})
				if err != nil {
					return err
				}
				if slices.Contains(current.Managers, c.Principal) {
					visible = append(visible, r)
					continue
				}
				if !slices.Contains(current.Users, c.Principal) {
					continue
				}
				cfg, err := teamDecode[ports.TeamAgentConfig](r.Body)
				if err != nil {
					return err
				}
				cfg.Instructions, cfg.Users, cfg.Managers = "", nil, nil
				r.Body, err = json.Marshal(cfg)
				if err != nil {
					return err
				}
				visible = append(visible, r)
			}
			out = visible
			if ref != nil && len(out) == 0 {
				return api(ports.ErrNotFound)
			}
		}
		return nil
	})
	return out, err
}
