package host

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

var _ ports.TaskGoalReader = (*LocalQueries)(nil)

type goalNode struct {
	binding  ports.TaskBinding
	row      ports.TaskRecord
	run      *ports.RunRecord
	workflow *ports.ParentSnapshot
	member   *ports.ChildSnapshot
}

func (n goalNode) spec() ports.FrozenSpec {
	if n.workflow != nil {
		return n.workflow.Definition.Spec
	}
	return n.row.Spec
}

type goalGraph struct {
	nodes  map[ports.TaskID]goalNode
	edges  []ports.TaskGoalEdge
	anchor ports.TaskID
	issues []string
}

func (g *goalGraph) issue(issue string) {
	if !slices.Contains(g.issues, issue) {
		g.issues = append(g.issues, issue)
	}
}

func (q *LocalQueries) goalNode(ctx context.Context, c ports.Caller, id ports.TaskID) (goalNode, error) {
	n := goalNode{}
	b, workflow, member, err := q.readTarget(ctx, c, ports.OpStatus, ports.TaskTarget{TaskID: id}, "")
	if err != nil {
		return n, err
	}
	if b.ID != id || b.Node != nil || b.LocalTaskID != nil {
		return n, contract.Error(ports.ErrNotFound, nil)
	}
	n.binding, n.workflow, n.member = b, workflow, member
	if workflow != nil {
		return n, nil
	}
	n.row, n.run, err = q.Store.WatchdogTarget(ctx, id)
	if err == nil && (n.row.Origin.Kind == "cluster" || n.row.Origin.Kind == "cluster_host_git") {
		return goalNode{}, contract.Error(ports.ErrNotFound, nil)
	}
	if err == nil && !repoMatches(n.row.Summary.Task.Repository, b.Repository) {
		return goalNode{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return n, err
}

func (q *LocalQueries) goalGraph(ctx context.Context, c ports.Caller, focus ports.TaskID) (goalGraph, error) {
	g := goalGraph{nodes: map[ports.TaskID]goalNode{}}
	if q.Store == nil || q.App != nil && q.App.NodeStore || c.Authority != ports.LocalAuthority {
		return g, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	focal, err := q.goalNode(ctx, c, focus)
	if err != nil {
		return g, err
	}
	pending := []goalNode{focal}
	probes := map[ports.TaskID]goalNode{focus: focal}
	queued := map[ports.TaskID]bool{focus: true}
	edges := map[ports.TaskGoalEdge]bool{}
	for len(pending) != 0 {
		n := pending[0]
		pending = pending[1:]
		id := n.binding.ID
		if len(g.nodes) == ports.TaskGoalTaskLimit {
			return g, contract.Error(ports.ErrInputLimit, nil)
		}
		g.nodes[id] = n
		relations := []ports.TaskGoalEdge{}
		switch {
		case n.member != nil:
			relations = append(relations, ports.TaskGoalEdge{From: n.workflow.Task.ID, To: id, Kind: "workflow_member"})
		default:
			relations, err = q.Store.TaskGoalRelations(ctx, id)
			if err != nil {
				return g, err
			}
			if n.workflow != nil {
				for _, ch := range n.workflow.Children {
					relations = append(relations, ports.TaskGoalEdge{From: id, To: ch.Task.ID, Kind: "workflow_member"})
				}
				relations = append(relations, ports.TaskGoalEdge{From: id, To: n.workflow.Final.Task.ID, Kind: "workflow_member"})
			}
		}
		for _, e := range relations {
			other := e.From
			if id == e.From {
				other = e.To
			}
			if id != e.From && id != e.To || !contract.ValidID(string(other), "task") ||
				e.Kind == "retry" && !contract.ValidID(string(e.Run), "run") {
				if c == auth.LocalCaller() {
					g.issue("broken_link")
				}
				continue
			}
			candidate, probed := probes[other]
			if !probed {
				if len(probes) == 512 {
					return g, contract.Error(ports.ErrInputLimit, nil)
				}
				candidate, err = q.goalNode(ctx, c, other)
				if err != nil {
					code := contract.PublicError(err).Code
					if code != ports.ErrNotFound && code != ports.ErrForbidden {
						return g, err
					}
					if c == auth.LocalCaller() && code == ports.ErrNotFound {
						g.issue("broken_link")
					}
					candidate = goalNode{}
				}
				probes[other] = candidate
			}
			if candidate.binding.ID == "" || candidate.member != nil && e.Kind != "workflow_member" {
				continue
			}
			if !queued[other] {
				queued[other] = true
				pending = append(pending, candidate)
			}
			edges[e] = true
		}
	}
	if len(edges) > 256 {
		return g, contract.Error(ports.ErrInputLimit, nil)
	}
	for edge := range edges {
		g.edges = append(g.edges, edge)
	}
	slices.SortFunc(g.edges, func(a, b ports.TaskGoalEdge) int {
		if a.From != b.From {
			return strings.Compare(string(a.From), string(b.From))
		}
		if a.To != b.To {
			return strings.Compare(string(a.To), string(b.To))
		}
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(string(a.Run), string(b.Run))
	})
	g.findAnchor()
	return g, nil
}

// A task belongs to a goal only when the visible relations have a single
// origin. A converging branch is allowed when both paths share that origin.
func (g *goalGraph) findAnchor() {
	incoming := map[ports.TaskID]int{}
	children := map[ports.TaskID][]ports.TaskID{}
	for _, e := range g.edges {
		incoming[e.To]++
		children[e.From] = append(children[e.From], e.To)
	}
	var roots []ports.TaskID
	for id := range g.nodes {
		if incoming[id] == 0 {
			roots = append(roots, id)
		}
	}
	if len(roots) == 1 {
		g.anchor = roots[0]
	} else if len(roots) > 1 {
		g.issue("multiple_origins")
	}
	queue := roots
	visited := 0
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		visited++
		for _, child := range children[id] {
			incoming[child]--
			if incoming[child] == 0 {
				queue = append(queue, child)
			}
		}
	}
	if visited != len(g.nodes) {
		g.anchor = ""
		g.issue("lineage_cycle")
	}
	if slices.Contains(g.issues, "broken_link") {
		g.anchor = ""
	}
}

func (q *LocalQueries) TaskGoal(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.TaskGoalView, error) {
	out := ports.TaskGoalView{Task: id, Tasks: []ports.TaskGoalProgress{}, Edges: []ports.TaskGoalEdge{},
		Criteria: []ports.TaskGoalCriterion{}, Issues: []string{}}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := q.authorize(ctx, c, ports.OpTaskGoal, &ports.TaskTarget{TaskID: id}, nil); err != nil {
		return out, err
	}
	g, err := q.goalGraph(ctx, c, id)
	if err != nil {
		return out, err
	}
	ids := make([]ports.TaskID, 0, len(g.nodes))
	for id := range g.nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out.Anchor = g.anchor
	out.Edges = append(out.Edges, g.edges...)
	out.Issues = append(out.Issues, g.issues...)
	for _, id := range ids {
		progress, err := q.goalProgress(ctx, c, g.nodes[id])
		if err != nil {
			return out, err
		}
		out.Tasks = append(out.Tasks, progress)
	}
	if out.Anchor == "" {
		return out, nil
	}
	anchor := g.nodes[out.Anchor]
	out.Objective = presentation.GoalText(anchor.spec().Contract.Objective, 512)
	out.Criteria, err = q.goalCoverage(ctx, c, g, ids)
	if err != nil {
		return out, err
	}
	out.Alignment = q.goalAlignment(ctx, c, g, out.Criteria, id)
	return out, nil
}

func (q *LocalQueries) goalAlignment(ctx context.Context, c ports.Caller, g goalGraph, criteria []ports.TaskGoalCriterion, queried ports.TaskID) *ports.TaskGoalAlignment {
	anchor := g.nodes[g.anchor]
	candidates := map[string][]string{}
	if anchor.workflow != nil {
		for _, child := range anchor.workflow.Definition.Children {
			for _, rule := range child.Spec.Contract.Acceptance {
				for _, parentID := range rule.CoversParent {
					candidates[parentID] = append(candidates[parentID], child.Name)
				}
			}
		}
	}
	var unmapped []ports.TaskGoalUnmappedItem
	if current, ok := g.nodes[queried]; ok && q.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: queried}, nil) == nil {
		if queried != g.anchor && current.binding.Kind == ports.StandaloneTask {
			mappedLocal := map[string]bool{}
			if link, err := q.Store.TaskGoalLink(ctx, queried); err == nil && link != nil {
				for _, m := range link.Covers {
					mappedLocal[m.Local] = true
				}
			}
			for _, rule := range current.spec().Contract.Acceptance {
				if !mappedLocal[rule.ID] {
					unmapped = append(unmapped, ports.TaskGoalUnmappedItem{
						Source:      "unmapped_criterion",
						TaskID:      queried,
						ID:          rule.ID,
						Description: presentation.GoalText(rule.Description, 192),
						Guidance:    "operator_scope_check",
					})
				}
			}
		}
		reviewTaskID := queried
		if current.workflow != nil && current.workflow.Final.Task.ID != "" {
			reviewTaskID = current.workflow.Final.Task.ID
		}
		limit := 10
		if reviews, err := q.Store.ReadReviews(ctx, reviewTaskID, ports.ReviewsRequest{Page: ports.InputPage{Limit: &limit}}); err == nil {
			for _, raw := range reviews.Items {
				var item struct {
					ReviewID string `json:"review_id"`
					Verdict  string `json:"verdict"`
					Summary  string `json:"summary"`
					Findings []struct {
						ID          string `json:"id"`
						Title       string `json:"title"`
						RequiredFix string `json:"required_fix"`
					} `json:"findings"`
				}
				if json.Unmarshal(raw, &item) != nil || item.Verdict != "request_changes" {
					continue
				}
				if len(item.Findings) == 0 {
					unmapped = append(unmapped, ports.TaskGoalUnmappedItem{
						Source:      "review_finding",
						TaskID:      reviewTaskID,
						ID:          item.ReviewID,
						Description: presentation.GoalText(item.Summary, 192),
						ReviewID:    item.ReviewID,
						Guidance:    "operator_scope_check",
					})
					continue
				}
				for _, finding := range item.Findings {
					id := finding.ID
					if id == "" {
						id = item.ReviewID
					}
					desc := finding.Title
					if desc == "" {
						desc = finding.RequiredFix
					}
					unmapped = append(unmapped, ports.TaskGoalUnmappedItem{
						Source:      "review_finding",
						TaskID:      reviewTaskID,
						ID:          id,
						Description: presentation.GoalText(desc, 192),
						ReviewID:    item.ReviewID,
						Guidance:    "operator_scope_check",
					})
				}
			}
		}
	}
	return task.BuildGoalAlignment(criteria, candidates, unmapped)
}

func (q *LocalQueries) goalProgress(ctx context.Context, c ports.Caller, n goalNode) (ports.TaskGoalProgress, error) {
	id := n.binding.ID
	p := ports.TaskGoalProgress{Task: id, Status: n.row.Summary.State, Run: runID(n.run), Generation: n.binding.Generation,
		Next: ports.TaskGoalEntry{Task: id, Operation: ports.OpStatus}}
	switch {
	case n.member != nil:
		p.Status, p.Run = ports.TaskState(n.member.State), n.member.RunID
		if n.member.Approval != nil {
			p.Decisions = append(p.Decisions, ports.TaskGoalDecision{Kind: "workflow_acceptance", Run: n.member.Approval.RunID})
		}
	case n.workflow != nil:
		p.Status = n.workflow.Status
	}
	h, err := q.historySummary(ctx, c, n.binding)
	if err != nil {
		return p, err
	}
	if h != nil {
		p.Archived = h.Archived
		for _, r := range []*ports.TaskHistoryReceipt{h.Intent, h.Visibility, h.Retirement} {
			if r != nil {
				p.Decisions = append(p.Decisions, ports.TaskGoalDecision{Kind: string(r.Action), HistoryID: r.ID})
			}
		}
	}
	if p.Status == "waiting_input" && n.binding.Kind != ports.ParentTask &&
		q.authorize(ctx, c, ports.OpInbox, &ports.TaskTarget{TaskID: id}, nil) == nil {
		p.Next.Operation = ports.OpInbox
	}
	if q.authorize(ctx, c, ports.OpDecisionReceipt, &ports.TaskTarget{TaskID: id}, nil) == nil {
		decisions, err := q.Store.GoalDecisions(ctx, id)
		if err != nil {
			return p, err
		}
		for _, d := range decisions {
			if d.Run == "" || contract.ValidID(string(d.Run), "run") {
				p.Decisions = append(p.Decisions, d)
			}
		}
	}
	return p, nil
}

func (h *TaskHistoryHost) LinkTaskGoal(ctx context.Context, c ports.Caller, id, previous ports.TaskID, kind string, covers []ports.TaskGoalMapping) (ports.TaskGoalLink, error) {
	out := ports.TaskGoalLink{}
	if c != auth.LocalCaller() {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	if !contract.ValidID(string(id), "task") || !contract.ValidID(string(previous), "task") ||
		id == previous || (kind != ports.GoalContinues && kind != ports.GoalRelated) || len(covers) > ports.TaskGoalMappingLimit {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	n, err := h.queries.goalNode(ctx, c, id)
	if err != nil {
		return out, err
	}
	p, err := h.queries.goalNode(ctx, c, previous)
	if err != nil {
		return out, err
	}
	if n.binding.Kind != ports.StandaloneTask || p.member != nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	covers = slices.Clone(covers)
	slices.SortFunc(covers, func(a, b ports.TaskGoalMapping) int { return strings.Compare(a.Original, b.Original) })
	if existing, err := h.store.TaskGoalLink(ctx, id); err != nil {
		return out, err
	} else if existing != nil {
		if existing.Previous == previous && existing.Kind == kind && slices.Equal(existing.Covers, covers) {
			return *existing, nil
		}
		return out, contract.Error(ports.ErrBindingChanged, nil)
	}
	g, err := h.queries.goalGraph(ctx, c, previous)
	if err != nil {
		return out, err
	}
	if g.anchor == "" {
		return out, contract.Error(ports.ErrBindingChanged, nil)
	}
	if _, included := g.nodes[id]; !included {
		next, err := h.queries.goalGraph(ctx, c, id)
		if err != nil {
			return out, err
		}
		if next.anchor != id {
			return out, contract.Error(ports.ErrBindingChanged, nil)
		}
		if len(g.nodes)+len(next.nodes) > ports.TaskGoalTaskLimit {
			return out, contract.Error(ports.ErrInputLimit, nil)
		}
	}
	original := g.nodes[g.anchor].spec()
	if len(original.Contract.Acceptance) > ports.TaskGoalCriterionLimit || len(n.spec().Contract.Acceptance) > ports.TaskGoalCriterionLimit {
		return out, contract.Error(ports.ErrInputLimit, nil)
	}
	if err := task.ValidateGoalMappings(original.Contract.Acceptance, n.spec().Contract.Acceptance, covers); err != nil {
		return out, err
	}
	out = ports.TaskGoalLink{Kind: kind, Previous: previous, Task: id, Anchor: g.anchor,
		AnchorSpec: original.Digest, TaskSpec: n.spec().Digest, Covers: append([]ports.TaskGoalMapping{}, covers...)}
	return h.store.RecordTaskGoalLink(ctx, out)
}
