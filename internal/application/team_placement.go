package application

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func agentInstructions(tx ports.ProjectReadTx, p ports.ProjectID, agent ports.TeamAgentConfig) ([]string, error) {
	out := []string{}
	if agent.Instructions != "" {
		out = append(out, agent.Instructions)
	}
	seen := map[string]bool{}
	for _, ref := range agent.Skills {
		if ref.Revision < 1 || !contract.ValidToken(ref.Name) || seen[ref.Name] {
			return nil, api(ports.ErrUsage)
		}
		seen[ref.Name] = true
		skill, err := teamResource[ports.SkillRevision](tx, p, ports.TeamSkill, ref)
		if err != nil {
			return nil, err
		}
		if contract.SHA256([]byte(skill.Text)) != skill.Digest {
			return nil, api(ports.ErrStateCorrupt)
		}
		out = append(out, "Skill "+ref.Name+" (SHA-256 "+string(skill.Digest)+")\n"+skill.Text)
	}
	return out, nil
}

func usableAgent(tx ports.ProjectReadTx, p ports.ProjectID, c ports.Caller, ref ports.TeamRef, repo ports.RepoAlias) (ports.TeamAgentConfig, error) {
	var out ports.TeamAgentConfig
	if ref.Revision < 1 || !contract.ValidToken(ref.Name) {
		return out, api(ports.ErrUsage)
	}
	latest, err := teamResource[ports.TeamAgentConfig](tx, p, ports.TeamAgent, ports.TeamRef{Name: ref.Name})
	if err != nil {
		return out, err
	}
	role, err := tx.ProjectRole(p, c.Principal)
	if err != nil {
		return out, err
	}
	if latest.Disabled || !slices.Contains(latest.Repositories, repo) || role != ports.ProjectAdmin && !slices.Contains(latest.Users, c.Principal) {
		return out, api(ports.ErrForbidden)
	}
	out, err = teamResource[ports.TeamAgentConfig](tx, p, ports.TeamAgent, ref)
	if err != nil {
		return out, err
	}
	if out.Disabled || !slices.Contains(out.Repositories, repo) {
		return out, api(ports.ErrForbidden)
	}
	// A newer grant can remove allowed sites, including from older snapshots.
	if len(latest.Nodes) > 0 {
		if len(out.Nodes) == 0 {
			out.Nodes = slices.Clone(latest.Nodes)
		} else {
			out.Nodes = slices.DeleteFunc(out.Nodes, func(n ports.NodeID) bool { return !slices.Contains(latest.Nodes, n) })
			if len(out.Nodes) == 0 {
				return out, api(ports.ErrForbidden)
			}
		}
	}
	return out, nil
}

func (a *Projects) teamCandidates(ctx context.Context, c ports.Caller, repo ports.RepoAlias, agent ports.TeamAgentConfig) ([]ports.TeamCandidate, error) {
	if a.TeamNodes == nil || a.TeamAuthorization == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	nodes, err := a.TeamNodes(ctx, c)
	if err != nil {
		return nil, err
	}
	out := []ports.TeamCandidate{}
	for _, n := range nodes {
		var node *ports.NodeID
		if c.Authority == ports.ClusterAuthority {
			node = &n.Binding.Node
		}
		if !slices.Contains(n.Repositories, repo) || len(agent.Nodes) > 0 && (node == nil || !slices.Contains(agent.Nodes, *node)) {
			continue
		}
		if _, err = a.TeamAuthorization.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpSubmit, Node: node, Repo: &repo}); err != nil {
			if accessDenied(err) {
				continue
			}
			return nil, err
		}
		candidate := ports.TeamCandidate{Node: node, Instance: n.Binding.Instance, Capacity: n.Capacity, Reservations: n.Reservations, Capabilities: []ports.CapabilityName{}}
		switch {
		case !n.Ready || !n.Current:
			candidate.Reason = ports.ErrNodeUnavailable
		default:
			candidate.Capabilities = provider.TeamCapabilities(n.Capabilities, agent)
			switch {
			case !slices.Contains(candidate.Capabilities, ports.CapabilityName("start")) || !hasCapabilities(candidate.Capabilities, agent.Capabilities):
				candidate.Reason = ports.ErrUnsupportedCapability
			case node != nil && n.Reservations >= n.Capacity:
				candidate.Reason = ports.ErrNodeCapacity
			}
		}
		out = append(out, candidate)
	}
	slices.SortStableFunc(out, func(a, b ports.TeamCandidate) int {
		if (a.Reason == "") != (b.Reason == "") {
			if a.Reason == "" {
				return -1
			}
			return 1
		}
		if a.Node == nil || b.Node == nil {
			return 0
		}
		if a.Capacity-a.Reservations != b.Capacity-b.Reservations {
			return (b.Capacity - b.Reservations) - (a.Capacity - a.Reservations)
		}
		return strings.Compare(string(*a.Node), string(*b.Node))
	})
	return out, nil
}

func hasCapabilities(available, required []ports.CapabilityName) bool {
	for _, name := range required {
		if !slices.Contains(available, name) {
			return false
		}
	}
	return true
}

func (a *Projects) checkFrozenTeamRequirements(ctx context.Context, d ports.ProjectDispatchIntent) error {
	if len(d.Agents) == 0 {
		return nil
	}
	var agents []ports.TeamAgentConfig
	err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, d.Caller, d.Receipt.Issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		for _, pick := range d.Agents {
			agent, err := usableAgent(tx, visible.Issue.Project, d.Caller, pick.Agent, d.Request.RepoAlias)
			if err != nil {
				return err
			}
			for _, capability := range pick.Required {
				if !slices.Contains(agent.Capabilities, capability) {
					agent.Capabilities = append(agent.Capabilities, capability)
				}
			}
			agents = append(agents, agent)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if native, ok := a.Tasks.(interface {
		taskContext(context.Context, ports.Caller) (context.Context, error)
	}); ok {
		if ctx, err = native.taskContext(ctx, d.Caller); err != nil {
			return err
		}
	}
	for i, agent := range agents {
		pick := d.Agents[i]
		candidates, err := a.teamCandidates(ctx, d.Caller, d.Request.RepoAlias, agent)
		if err != nil {
			return err
		}
		matched := false
		for _, candidate := range candidates {
			if !record.Equal(candidate.Node, pick.Node) {
				continue
			}
			if candidate.Instance != pick.Instance {
				return api(ports.ErrBindingChanged)
			}
			if candidate.Reason != "" {
				return api(candidate.Reason)
			}
			matched = true
			break
		}
		if !matched {
			return api(ports.ErrNodeUnavailable)
		}
	}
	return nil
}

func (a *Projects) PreviewTeamAgent(ctx context.Context, c ports.Caller, p ports.ProjectID, ref ports.TeamRef, repo ports.RepoAlias) (out ports.TeamPreview, err error) {
	var agent ports.TeamAgentConfig
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, c, p, ports.IssueRead); err != nil {
			return err
		}
		cfg, err := usableAgent(tx, p, c, ref, repo)
		if err != nil {
			return err
		}
		agent = cfg
		role, err := tx.ProjectRole(p, c.Principal)
		if err != nil {
			return err
		}
		if role == ports.ProjectAdmin {
			instructions, err := agentInstructions(tx, p, agent)
			if err != nil {
				return err
			}
			out.Instructions = strings.Join(instructions, "\n\n")
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	out.Agent = ref
	out.Candidates, err = a.teamCandidates(ctx, c, repo, agent)
	return out, err
}

func applyTeamAgent(doc map[string]any, agent ports.TeamAgentConfig, instructions []string, member string) error {
	selection := map[string]any{"kind": agent.Provider}
	if agent.Model != "" {
		selection["model"] = agent.Model
	}
	if agent.Role == ports.ProcessWorker {
		worker, ok := doc["worker_contract"].(map[string]any)
		if !ok {
			return api(ports.ErrInvalidSpec)
		}
		if agent.Protocol == "app_server" {
			selection["transport"] = agent.Protocol
		}
		worker["agent"] = selection
		if len(instructions) > 0 {
			scope, ok := worker["scope"].(string)
			if !ok {
				return api(ports.ErrInvalidSpec)
			}
			worker["scope"] = scope + "\n\nRole instructions bounded by the task's authorization:\n" + strings.Join(instructions, "\n\n")
		}
		return nil
	}
	reviewer, ok := doc["reviewer"].(map[string]any)
	if !ok {
		return api(ports.ErrUnsupportedCapability)
	}
	if list, ok := reviewer["members"].([]any); ok {
		if member == "" {
			return api(ports.ErrUsage)
		}
		reviewer = nil
		for _, item := range list {
			r, _ := item.(map[string]any)
			if r["id"] == member {
				reviewer = r
				break
			}
		}
		if reviewer == nil {
			return api(ports.ErrInvalidSpec)
		}
	} else if member != "" || reviewer["members"] != nil {
		return api(ports.ErrInvalidSpec)
	}
	reviewer["agent"] = selection
	if len(instructions) > 0 {
		checks, _ := reviewer["checklist"].([]any)
		if reviewer["checklist"] != nil && checks == nil {
			return api(ports.ErrInvalidSpec)
		}
		for _, instruction := range instructions {
			checks = append(checks, instruction)
		}
		reviewer["checklist"] = checks
	}
	return nil
}

// pickTeamAgent resolves the role constraint against current immutable Agent
// revisions. An explicit reference still goes through the same grant checks.
func (a *Projects) pickTeamAgent(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, project ports.ProjectID,
	repo ports.RepoAlias, pick ports.TeamPlacement, node *ports.NodeID) (ports.TeamRef, ports.TeamAgentConfig, ports.TeamCandidate, error) {
	ref := pick.Agent
	refs := []ports.TeamRef{ref}
	if ref == (ports.TeamRef{}) {
		pool, err := tx.TeamResources(project, ports.TeamAgent)
		if err != nil {
			return ref, ports.TeamAgentConfig{}, ports.TeamCandidate{}, err
		}
		refs = nil
		for _, resource := range pool {
			refs = append(refs, resource.TeamRef)
		}
		slices.SortFunc(refs, func(a, b ports.TeamRef) int { return strings.Compare(a.Name, b.Name) })
	}
	failure := ports.ErrUnsupportedCapability
	for _, ref := range refs {
		agent, err := usableAgent(tx, project, c, ref, repo)
		if err != nil {
			if pick.Agent == (ports.TeamRef{}) && accessDenied(err) {
				continue
			}
			return ref, agent, ports.TeamCandidate{}, err
		}
		if pick.Role != "" && pick.Role != agent.Role {
			continue
		}
		for _, capability := range pick.Required {
			if !slices.Contains(agent.Capabilities, capability) {
				agent.Capabilities = append(agent.Capabilities, capability)
			}
		}
		candidates, err := a.teamCandidates(ctx, c, repo, agent)
		if err != nil {
			return ref, agent, ports.TeamCandidate{}, err
		}
		failure = ports.ErrNodeUnavailable
		for _, candidate := range candidates {
			if node != nil && (candidate.Node == nil || *node != *candidate.Node) {
				continue
			}
			if candidate.Reason == "" {
				return ref, agent, candidate, nil
			}
			failure = candidate.Reason
		}
	}
	return ref, ports.TeamAgentConfig{}, ports.TeamCandidate{}, api(failure)
}

func (a *Projects) freezeTeamPlacement(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, i ports.Issue, q ports.QueueIssueDispatch, parent bool) (ports.SpecSource, []ports.BoundTeamAgent, error) {
	src := ports.SpecSource{RepoAlias: q.Repository, Node: q.Node, RawSpec: q.Spec}
	if len(q.Agents) == 0 {
		return src, nil, nil
	}
	if len(q.Agents) > 130 {
		return src, nil, api(ports.ErrUsage)
	}
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(q.Spec))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return src, nil, api(ports.ErrInvalidSpec)
	}
	bound := []ports.BoundTeamAgent{}
	seen := map[string]bool{}
	for _, pick := range q.Agents {
		if pick.Agent == (ports.TeamRef{}) && pick.Role == "" || pick.Role != "" && pick.Role != ports.ProcessWorker && pick.Role != ports.ProcessReviewer ||
			!parent && pick.Child != "" || pick.Reviewer != "" && !contract.ValidToken(pick.Reviewer) ||
			!validText(pick.Deliverable, 2048, false) || len(pick.Required) > 5 {
			return src, nil, api(ports.ErrUsage)
		}
		for _, capability := range pick.Required {
			if !slices.Contains([]ports.CapabilityName{"start", "resume", "stop", "read_only_review", "live_input"}, capability) {
				return src, nil, api(ports.ErrUsage)
			}
		}
		target := doc
		node := src.Node
		if parent {
			nodeKey := "final_node_id"
			if pick.Child != "" {
				target = nil
				list, _ := doc["children"].([]any)
				for _, item := range list {
					child, _ := item.(map[string]any)
					if child["child_key"] == pick.Child {
						target = child
						break
					}
				}
				if target == nil {
					return src, nil, api(ports.ErrInvalidSpec)
				}
				nodeKey = "execution_node_id"
			}
			node = nil
			if raw, ok := target[nodeKey].(string); ok && raw != "" {
				value := ports.NodeID(raw)
				node = &value
			}
		}
		ref, agent, candidate, err := a.pickTeamAgent(ctx, tx, c, i.Project, q.Repository, pick, node)
		if err != nil {
			return src, nil, err
		}
		key := pick.Child + "/" + string(agent.Role) + "/" + pick.Reviewer
		if seen[key] || pick.Reviewer != "" && agent.Role != ports.ProcessReviewer {
			return src, nil, api(ports.ErrUsage)
		}
		seen[key] = true
		chosen := candidate.Node
		if parent && chosen != nil {
			key := "final_node_id"
			if pick.Child != "" {
				key = "execution_node_id"
			}
			target[key] = string(*chosen)
		} else if !parent {
			src.Node = chosen
		}
		instructions, err := agentInstructions(tx, i.Project, agent)
		if err != nil {
			return src, nil, err
		}
		if pick.Deliverable != "" {
			instructions = append(instructions, "Deliverable for this assignment:\n"+pick.Deliverable)
		}
		if err = applyTeamAgent(target, agent, instructions, pick.Reviewer); err != nil {
			return src, nil, err
		}
		reason := "Requested revision meets repository, role and node requirements"
		if pick.Agent == (ports.TeamRef{}) {
			reason = "Selected an authorized revision with the required role and available node capabilities"
		}
		bound = append(bound, ports.BoundTeamAgent{Agent: ref, Child: pick.Child, Reviewer: pick.Reviewer, Node: chosen,
			Instance: candidate.Instance, Role: agent.Role, Provider: agent.Provider, Model: agent.Model,
			Deliverable: pick.Deliverable, Required: agent.Capabilities, Reason: reason})
	}
	encoded, err := contract.Encode(doc)
	src.RawSpec = encoded
	return src, bound, err
}
