package host

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func (q *LocalQueries) goalCoverage(ctx context.Context, c ports.Caller, g goalGraph, ids []ports.TaskID) ([]ports.TaskGoalCriterion, error) {
	anchor := g.nodes[g.anchor]
	spec := anchor.spec()
	if len(spec.Contract.Acceptance) > ports.TaskGoalCriterionLimit {
		return nil, contract.Error(ports.ErrInputLimit, nil)
	}
	rows := make([]ports.TaskGoalCriterion, 0, len(spec.Contract.Acceptance))
	index := map[string]int{}
	for _, rule := range spec.Contract.Acceptance {
		if _, duplicate := index[rule.ID]; duplicate || !contract.ValidToken(rule.ID) ||
			rule.Kind != ports.CommandCriterion && rule.Kind != ports.ManualCriterion {
			return nil, contract.Error(ports.ErrInvalidEvidence, nil)
		}
		index[rule.ID] = len(rows)
		rows = append(rows, ports.TaskGoalCriterion{ID: rule.ID, Kind: rule.Kind,
			Description: presentation.GoalText(rule.Description, 192), Evidence: []ports.TaskGoalEvidence{}})
	}
	if len(rows) == 0 {
		return rows, nil
	}
	replaced := map[ports.TaskID]bool{}
	for _, e := range g.edges {
		if e.Kind != "workflow_member" && e.Kind != ports.GoalRelated {
			replaced[e.From] = true
		}
	}
	const evidenceLimit = 4096
	evidenceCount := 0
	if anchor.workflow != nil {
		reason, err := q.goalStaleReason(ctx, g.anchor, replaced[g.anchor])
		if err != nil {
			return nil, err
		}
		evidenceCount, err = q.goalWorkflowCoverage(ctx, c, g, *anchor.workflow, rows, index, reason, evidenceLimit)
		if err != nil {
			return nil, err
		}
	}
	for _, id := range ids {
		n := g.nodes[id]
		if n.binding.Kind != ports.StandaloneTask ||
			q.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: id}, nil) != nil {
			continue
		}
		var mappings []ports.TaskGoalMapping
		if id == g.anchor {
			for _, r := range rows {
				mappings = append(mappings, ports.TaskGoalMapping{Original: r.ID, Local: r.ID})
			}
		} else {
			link, err := q.Store.TaskGoalLink(ctx, id)
			if err != nil {
				return nil, err
			}
			if link == nil || link.Anchor != g.anchor || link.AnchorSpec != spec.Digest ||
				link.TaskSpec != n.spec().Digest || !slices.ContainsFunc(g.edges, func(e ports.TaskGoalEdge) bool {
				return e.Kind == link.Kind && e.From == link.Previous && e.To == id
			}) {
				continue
			}
			if err := task.ValidateGoalMappings(spec.Contract.Acceptance, n.spec().Contract.Acceptance, link.Covers); err != nil {
				return nil, contract.Error(ports.ErrInvalidEvidence, nil)
			}
			mappings = link.Covers
		}
		if len(mappings) == 0 {
			continue
		}
		evidenceCount += len(mappings)
		if evidenceCount > evidenceLimit {
			return nil, contract.Error(ports.ErrInputLimit, nil)
		}
		staleReason, err := q.goalStaleReason(ctx, id, replaced[id])
		if err != nil {
			return nil, err
		}
		evidence, err := q.goalStandaloneEvidence(ctx, n, mappings, staleReason)
		if err != nil {
			return nil, err
		}
		for i, e := range evidence {
			j := index[mappings[i].Original]
			rows[j].Evidence = append(rows[j].Evidence, e)
		}
	}
	for i := range rows {
		rows[i].State = task.GoalCoverageState(rows[i].Evidence)
	}
	return rows, ctx.Err()
}

func (q *LocalQueries) goalStaleReason(ctx context.Context, id ports.TaskID, replaced bool) (string, error) {
	if replaced {
		return "task_replaced", nil
	}
	history, err := q.Store.TaskHistorySummary(ctx, id, nil)
	if err == nil && history != nil && history.Intent != nil && history.Intent.Action == ports.HistoryWithdraw {
		return "task_withdrawn", nil
	}
	return "", err
}

func (q *LocalQueries) goalWorkflowCoverage(ctx context.Context, c ports.Caller, g goalGraph, p ports.ParentSnapshot, rows []ports.TaskGoalCriterion, index map[string]int, staleReason string, limit int) (int, error) {
	if q.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: p.Task.ID}, nil) != nil {
		return 0, nil
	}
	members := map[string]bool{}
	allowed := map[ports.TaskID]bool{}
	for _, member := range append(slices.Clone(p.Children), p.Final) {
		ch := g.nodes[member.Task.ID].member
		if ch != nil && q.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: ch.Task.ID}, nil) == nil {
			members[ch.Task.ChildName] = true
			allowed[ch.Task.ID] = true
		}
	}
	// Keep dependency pins available to the native evaluator while limiting
	// its mappings to visible receipt owners before counting them.
	count := 0
	if allowed[p.Final.Task.ID] {
		count = len(rows)
	}
	for _, def := range p.Definition.Children {
		if !members[def.Name] {
			continue
		}
		for _, criterion := range def.Spec.Contract.Acceptance {
			count += len(criterion.CoversParent)
			if count > limit {
				return 0, contract.Error(ports.ErrInputLimit, nil)
			}
		}
	}
	memberAuth := goalWorkflowAuthorization{Authorizer: q.Auth, allowed: allowed}
	coverage := parent.ReadRequirementCoverage(ctx, p, q.Parent.Service.Authority, memberAuth, c, func(member ports.ChildSnapshot) *ports.StatusView {
		row, run, err := q.Store.WatchdogTarget(ctx, member.Task.ID)
		if err != nil || !record.Equal(runID(run), member.RunID) {
			return nil
		}
		checks, criteria, err := q.Store.GoalVerificationSnapshot(ctx, row, "")
		if err != nil {
			return nil
		}
		witness := q.requirementProduct(ctx, row, run)
		return &ports.StatusView{Task: row.Summary, Run: run, Checks: checks, Criteria: criteria, RequirementProduct: witness}
	})
	count = 0
	appendEvidence := func(row *ports.TaskGoalCriterion, item ports.RequirementEvidence, contribution bool) {
		if !allowed[item.TaskID] || !contract.ValidToken(item.CriterionID) {
			return
		}
		e := ports.TaskGoalEvidence{Task: item.TaskID, Criterion: item.CriterionID, State: item.Status, Source: item.Source,
			Receipt: item.ReceiptID, Run: item.RunID, Generation: item.Generation, Contribution: contribution}
		if staleReason != "" && (e.State == "passed" || e.State == "failed") {
			e.State, e.Reason = "stale", staleReason
		}
		row.Evidence = append(row.Evidence, safeGoalEvidence(e))
		count++
	}
	for _, item := range coverage {
		row := &rows[index[item.ID]]
		for _, e := range item.Contributions {
			appendEvidence(row, e, true)
		}
		if item.FinalEvidence != nil {
			appendEvidence(row, *item.FinalEvidence, false)
		}
	}
	return count, nil
}

func (q *LocalQueries) goalStandaloneEvidence(ctx context.Context, n goalNode, mappings []ports.TaskGoalMapping, staleReason string) ([]ports.TaskGoalEvidence, error) {
	id := n.binding.ID
	var criteria []ports.CriterionEvidence
	row, run := n.row, n.run
	failedChecks := row.Summary.State == "blocked" && row.Summary.Blocker != nil && *row.Summary.Blocker == "CHECKS_FAILED"
	if staleReason == "" {
		switch {
		case run == nil || run.State != ports.RunSettled || run.Outcome == nil || row.Stop || run.Stop:
			staleReason = "run_not_current"
		case !failedChecks && (row.Summary.State != "completed" || *run.Outcome != "completed" ||
			row.Product == nil || row.Product.Run.RunID != run.Binding.RunID):
			staleReason = "product_not_current"
		default:
			observed := q.goalProduct(ctx, row)
			var failedProduct ports.ProductID
			if failedChecks {
				failedProduct = observed
			}
			if observed == "" || !failedChecks && (row.Product.Base != row.Spec.Base || observed != row.Product.ID) {
				staleReason = "product_unverified"
				break
			}
			var err error
			_, criteria, err = q.Store.GoalVerificationSnapshot(ctx, row, failedProduct)
			if contract.PublicError(err).Code == ports.ErrBindingChanged {
				staleReason = "binding_changed"
			} else if err != nil {
				return nil, err
			}
		}
	}
	result := make([]ports.TaskGoalEvidence, 0, len(mappings))
	for _, m := range mappings {
		e := ports.TaskGoalEvidence{Task: id, Criterion: m.Local, State: "pending", Reason: "no_evidence"}
		i := slices.IndexFunc(criteria, func(v ports.CriterionEvidence) bool { return v.Criterion.ID == m.Local })
		if i >= 0 && criteria[i].Source != nil {
			v := criteria[i]
			p := v.Source
			e.Run, e.Product, e.Receipt, e.Source = p.Binding.RunID, p.Binding.ProductID, p.ReceiptID, p.Source
			switch {
			case p.Event == nil || p.Event.ID <= 0 || !record.Equal(p.Binding.RunID, runID(run)) ||
				p.Source == ports.ProofHostCheck && (p.Binding.Input == nil || p.Binding.Attempt == nil || *p.Binding.Attempt < 1):
				e.State, e.Reason = "stale", "unbound_receipt"
			case failedChecks && v.State == "passed":
				e.State, e.Reason = "pending", "candidate_checks_failed"
			case v.State == "passed" || v.State == "failed":
				e.State, e.Reason = v.State, ""
			default:
				e.State, e.Reason = "stale", "binding_changed"
			}
		} else if past, err := q.Store.GoalHistoricalCheck(ctx, id, m.Local); err != nil {
			return nil, err
		} else if past != nil {
			e = *past
			e.State, e.Reason = "stale", "run_or_attempt_changed"
			if staleReason != "" {
				e.Reason = staleReason
			}
		} else if row.Acceptance != nil {
			d, _ := record.Decode[record.Object](string(row.Acceptance.Detail))
			if slices.Contains(record.Get[[]string](d, "criteria"), m.Local) {
				e.State, e.Reason, e.Source = "stale", "decision_binding_changed", ports.ProofHuman
				e.Run = record.Get[*ports.RunID](d, "run_id")
				e.Product = record.Get[*ports.ProductID](d, "product_id")
				e.Receipt = record.Get[string](d, "receipt_id")
			}
		}
		result = append(result, safeGoalEvidence(e))
	}
	return result, nil
}

func (q *LocalQueries) goalProduct(ctx context.Context, row ports.TaskRecord) ports.ProductID {
	if q.Git == nil || row.Worktree == nil {
		return ""
	}
	call, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	wt := record.BoundWorktree(row.Summary.Task, *row.Worktree)
	p, err := q.Git.Snapshot(call, wt)
	if err != nil || !contract.ValidProduct(p.ID) {
		return ""
	}
	if err := verification.RequireCheckFiles(call, q.Git, wt, row.Spec); err != nil {
		return ""
	}
	return p.ID
}

var goalReceiptID = regexp.MustCompile(`^(?:[a-f0-9]{64}|(?:decision|acceptance|accept)-[a-f0-9]{32,64})$`)

func safeGoalEvidence(e ports.TaskGoalEvidence) ports.TaskGoalEvidence {
	if !goalReceiptID.MatchString(e.Receipt) {
		e.Receipt = ""
	}
	if e.Run != nil && !contract.ValidID(string(*e.Run), "run") {
		e.Run = nil
	}
	if e.Product != nil && !contract.ValidProduct(*e.Product) {
		e.Product = nil
	}
	return e
}

type goalWorkflowAuthorization struct {
	ports.Authorizer
	allowed map[ports.TaskID]bool
}

func (a goalWorkflowAuthorization) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Task == nil || !a.allowed[r.Task.TaskID] {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.Authorizer.Authorize(ctx, r)
}
