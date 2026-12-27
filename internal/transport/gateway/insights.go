package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type insightEstimate struct {
	Amount       float64 `json:"amount"`
	Currency     string  `json:"currency"`
	PriceVersion string  `json:"price_version"`
}

type insightRun struct {
	ports.RunUsage
	Issue       ports.IssueID    `json:"issue_id"`
	Task        ports.TaskID     `json:"task_id"`
	Agent       string           `json:"agent,omitempty"`
	AgentConfig *ports.TeamRef   `json:"agent_config,omitempty"`
	Estimate    *insightEstimate `json:"estimate"`
}

type insightTask struct {
	Issue   ports.IssueID   `json:"issue_id"`
	Root    ports.TaskID    `json:"root_task_id"`
	Task    ports.TaskID    `json:"task_id"`
	State   ports.TaskState `json:"state"`
	Problem ports.ErrorCode `json:"evidence_unavailable,omitempty"`
	Next    *int64          `json:"next_run_cursor,omitempty"`
}

type insightCapacity struct {
	Node      ports.NodeID `json:"node_id"`
	Slots     int          `json:"slots"`
	Reserved  *int         `json:"reserved"`
	Available *int         `json:"available"`
	Observed  *time.Time   `json:"observed_at"`
	Ready     bool         `json:"ready"`
	Current   bool         `json:"current"`
}

type insightSummary struct {
	Runs          int                `json:"runs"`
	Input         int64              `json:"observed_input_tokens"`
	Output        int64              `json:"observed_output_tokens"`
	UnknownUsage  int                `json:"unknown_usage_runs"`
	UnknownCost   int                `json:"unknown_cost_runs"`
	Failures      int                `json:"failed_runs"`
	Incidents     int                `json:"incident_events"`
	NativeCost    map[string]float64 `json:"observed_native_cost"`
	EstimatedCost map[string]float64 `json:"estimated_cost"`
}

type insightReport struct {
	Runs         []insightRun               `json:"runs"`
	Tasks        []insightTask              `json:"tasks"`
	Queue        map[ports.TaskState]int    `json:"visible_task_states"`
	Capacity     []insightCapacity          `json:"node_capacity"`
	Summary      *insightSummary            `json:"summary"`
	Agents       map[string]*insightSummary `json:"agents"`
	PriceVersion string                     `json:"price_version,omitempty"`
	HasMore      bool                       `json:"has_more"`
	NextCursor   string                     `json:"next_cursor,omitempty"`
	Incomplete   bool                       `json:"incomplete"`
}

func (g *Gateway) insights(ctx context.Context, c ports.Caller, q workbenchArgs) (insightReport, error) {
	out := insightReport{Runs: []insightRun{}, Tasks: []insightTask{}, Queue: map[ports.TaskState]int{},
		Summary: &insightSummary{}, Agents: map[string]*insightSummary{}, PriceVersion: g.Backend.Pricing.Version}
	workbench := g.Backend.Workbench
	queriesProject := g.Backend.ProjectQueries
	if workbench == nil || queriesProject == nil {
		return out, missing("ProjectQueries or ProjectWorkbenchService")
	}
	if q.Run != "" && !contract.ValidID(string(q.Run), "run") || q.Agent != "" && !contract.ValidModel(q.Agent) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	var issues []ports.Issue
	var project ports.Project
	var err error
	if q.ID != "" {
		visible, err := queriesProject.AuthorizeIssue(ctx, c, q.ID, ports.IssueRead)
		if err != nil {
			return out, err
		}
		issues = []ports.Issue{visible}
	} else {
		project, err = workbench.ProjectForInsights(ctx, c, q.Project)
		if err != nil {
			return out, err
		}
		limit := q.Limit
		if limit == 0 {
			limit = 10
		}
		page, err := queriesProject.FindIssues(ctx, c, ports.FindIssues{Project: q.Project, Cursor: q.Cursor, Limit: min(limit, 50)})
		if err != nil {
			return out, err
		}
		issues, out.HasMore, out.NextCursor = page.Items, page.HasMore, page.NextCursor
	}
	queries := g.Backend.coreQueries()
	if queries == nil {
		return out, missing("TaskQueries")
	}
	seen := map[ports.RunID]bool{}
	for _, issue := range issues {
		links, err := queriesProject.IssueTaskLinks(ctx, c, issue.ID)
		if err != nil {
			if q.ID == "" && insightDenied(err) {
				continue
			}
			return out, err
		}
		for _, link := range links {
			if q.ID == "" && !link.Primary {
				continue
			}
			target := ports.TaskTarget{TaskID: link.Root}
			granted, err := workbench.IssueTaskContext(ctx, c, issue.ID, target, ports.OpStatus)
			if insightDenied(err) {
				continue
			}
			if err != nil {
				return out, err
			}
			view, err := queries.Status(granted, c, ports.StatusRequest{Target: target, Surface: true})
			if insightDenied(err) {
				continue
			}
			if err != nil {
				if code, ok := surfaceReadIssue(err); ok {
					out.Tasks = append(out.Tasks, insightTask{Issue: issue.ID, Root: link.Root, Task: link.Root, Problem: code})
					out.Incomplete = true
					continue
				}
				return out, err
			}
			if view.Task.Task.ID != link.Root {
				return out, contract.Error(ports.ErrBindingChanged, nil)
			}
			if view.Parent == nil {
				if err := g.addInsightTask(ctx, c, q, &out, seen, issue.ID, target, "", view.Task.State); err != nil {
					return out, err
				}
				continue
			}
			for _, member := range append(slices.Clone(view.Parent.Children), view.Parent.Final) {
				id := member.Task.ID
				target.ChildTaskID = &id
				if err := g.addInsightTask(ctx, c, q, &out, seen, issue.ID, target, member.Task.ChildName, ports.TaskState(member.State)); err != nil {
					return out, err
				}
			}
		}
	}
	if project.ID != "" {
		out.Capacity, err = g.insightCapacity(ctx, c, project.Repositories)
		if err != nil {
			return out, err
		}
		_, err = workbench.ProjectForInsights(ctx, c, q.Project)
	} else {
		_, err = queriesProject.AuthorizeIssue(ctx, c, q.ID, ports.IssueRead)
	}
	return out, err
}

func insightDenied(err error) bool {
	var api *ports.APIError
	return errors.As(err, &api) && (api.Code == ports.ErrForbidden || api.Code == ports.ErrNotFound || api.Code == ports.ErrAuthRequired)
}

func (g *Gateway) addInsightTask(ctx context.Context, c ports.Caller, q workbenchArgs, out *insightReport,
	seen map[ports.RunID]bool, issue ports.IssueID, target ports.TaskTarget, child string, state ports.TaskState) error {
	workbench := g.Backend.Workbench
	queriesProject := g.Backend.ProjectQueries
	if workbench == nil || queriesProject == nil {
		return missing("ProjectQueries or ProjectWorkbenchService")
	}
	granted, err := workbench.IssueTaskContext(ctx, c, issue, target, ports.OpEvidence)
	if insightDenied(err) {
		return nil
	}
	if err != nil {
		return err
	}
	row := insightTask{Issue: issue, Root: target.TaskID, Task: target.TaskID, State: state}
	if target.ChildTaskID != nil {
		row.Task = *target.ChildTaskID
	}
	section, limit := ports.EvidenceRunUsage, 100
	read := ports.EvidenceRequest{Target: target, Section: &section, Limit: &limit}
	if q.Run != "" {
		read.Run = &q.Run
	}
	evidence, err := g.Backend.coreQueries().Evidence(granted, c, read)
	if err != nil {
		code, recoverable := surfaceReadIssue(err)
		var api *ports.APIError
		if errors.As(err, &api) && api.Code == ports.ErrUnsupportedCapability {
			code, recoverable = api.Code, true
		}
		// A disappearance between reads can also mean revocation.
		if insightDenied(err) && code != ports.ErrNotFound {
			return nil
		}
		if !recoverable {
			return err
		}
		row.Problem = code
	}
	if err := queriesProject.AuthorizeIssueTask(ctx, c, issue, target, ports.OpEvidence); err != nil {
		if insightDenied(err) {
			return nil
		}
		return err
	}
	ref, err := workbench.IssueWorkerAgent(ctx, c, issue, target.TaskID, child)
	if insightDenied(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var runs ports.RunUsagePage
	if row.Problem == "" && (evidence.Target.ID != row.Task || evidence.Section != section ||
		json.Unmarshal(evidence.Document, &runs) != nil || runs.Runs == nil) {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	row.Next = runs.Next
	out.Tasks = append(out.Tasks, row)
	out.Queue[row.State]++
	out.Incomplete = out.Incomplete || row.Next != nil || row.Problem != ""
	for _, run := range runs.Runs {
		item := g.insightRun(run, issue, row.Task, ref)
		agent := item.Agent
		if !contract.ValidID(string(run.Run), "run") || seen[run.Run] ||
			q.Agent != "" && q.Agent != agent && q.Agent != runAgent(run) || q.Run != "" && q.Run != run.Run {
			continue
		}
		seen[run.Run] = true
		out.Runs = append(out.Runs, item)
		out.Summary.add(item)
		if out.Agents[agent] == nil {
			out.Agents[agent] = &insightSummary{}
		}
		out.Agents[agent].add(item)
	}
	return nil
}

func runAgent(run ports.RunUsage) string {
	agent := string(run.Provider)
	if run.Model != "" {
		agent += "/" + run.Model
	}
	return agent
}

func (g *Gateway) insightRun(run ports.RunUsage, issue ports.IssueID, task ports.TaskID, ref *ports.TeamRef) insightRun {
	agent := runAgent(run)
	if run.Kind != ports.RunInitial && run.Kind != ports.RunResume {
		ref = nil
	}
	if ref != nil {
		agent = fmt.Sprintf("%s/%d", ref.Name, ref.Revision)
	}
	return insightRun{RunUsage: run, Issue: issue, Task: task, Agent: agent, AgentConfig: ref, Estimate: estimateRun(run, g.Backend.Pricing)}
}

func (s *insightSummary) add(r insightRun) {
	s.Runs++
	if r.State == "failed" || r.State == "blocked" && r.Failure != "" {
		s.Failures++
	}
	s.Incidents += r.Incidents
	if r.Input == nil || r.Output == nil {
		s.UnknownUsage++
	}
	if r.Input != nil && *r.Input >= 0 && *r.Input <= math.MaxInt64-s.Input {
		s.Input += *r.Input
	}
	if r.Output != nil && *r.Output >= 0 && *r.Output <= math.MaxInt64-s.Output {
		s.Output += *r.Output
	}
	if r.NativeCost == nil && r.Estimate == nil {
		s.UnknownCost++
	}
	if r.NativeCost != nil && validCurrency(r.Currency) {
		if s.NativeCost == nil {
			s.NativeCost = map[string]float64{}
		}
		s.NativeCost[r.Currency] += *r.NativeCost
	}
	if r.Estimate != nil {
		if s.EstimatedCost == nil {
			s.EstimatedCost = map[string]float64{}
		}
		s.EstimatedCost[r.Estimate.Currency] += r.Estimate.Amount
	}
}

func validCurrency(value string) bool {
	return len(value) == 3 && strings.IndexFunc(value, func(r rune) bool { return r < 'A' || r > 'Z' }) == -1
}

func estimateRun(r ports.RunUsage, pricing ports.InsightPricing) *insightEstimate {
	if r.NativeCost != nil || r.Input == nil || r.Output == nil || pricing.Version == "" {
		return nil
	}
	for _, rate := range pricing.Rates {
		if rate.Provider == r.Provider && rate.Model == r.Model && rate.Input != nil && rate.Output != nil {
			amount := (float64(*r.Input)*(*rate.Input) + float64(*r.Output)*(*rate.Output)) / 1e6
			return &insightEstimate{Amount: amount, Currency: rate.Currency, PriceVersion: pricing.Version}
		}
	}
	return nil
}

func (g *Gateway) insightCapacity(ctx context.Context, c ports.Caller, repos []ports.RepoAlias) ([]insightCapacity, error) {
	if c.Authority == ports.LocalAuthority {
		return nil, nil
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok && !p.HasScope(ports.OpNodes) {
		return nil, nil
	}
	nodes, err := g.Backend.coreQueries().Nodes(ctx, c)
	if err != nil {
		if insightDenied(err) {
			return nil, nil
		}
		return nil, err
	}
	out := []insightCapacity{}
	for _, n := range nodes {
		if !slices.ContainsFunc(n.Repositories, func(repo ports.RepoAlias) bool { return slices.Contains(repos, repo) }) {
			continue
		}
		row := insightCapacity{Node: n.Binding.Node, Slots: n.Capacity, Reserved: &n.Reservations,
			Observed: n.ObservedAt, Ready: n.Ready, Current: n.Current}
		// Nodes already exposes shared, node-wide reservations to principals
		// with inventory access. A stale node cannot promise available slots.
		if n.Current && n.Ready {
			available := max(0, n.Capacity-n.Reservations)
			row.Available = &available
		}
		out = append(out, row)
	}
	return out, nil
}
