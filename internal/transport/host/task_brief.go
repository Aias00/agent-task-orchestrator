package host

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

const briefDiscoveryLimit = 512

type briefCandidate struct {
	row      ports.TaskBriefRow
	updated  time.Time
	subjects []ports.TaskID
}

func (q *LocalQueries) taskReadBindingAllowed(ctx context.Context, c ports.Caller, op ports.Operation, b ports.TaskBinding, repo *ports.RepoAlias) bool {
	if !contract.ValidID(string(b.ID), "task") {
		return false
	}
	if local, ok := q.Auth.(LocalTrust); ok {
		allowed, err := local.authorizeExecutionBoardBinding(ctx, c, b, op)
		return err == nil && allowed
	}
	scope, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Repo: repo, Task: &ports.TaskTarget{TaskID: b.ID}})
	return err == nil && scope.Task != nil && scope.Task.ID == b.ID && repoMatches(scope.Task.Repository, b.Repository)
}

func (q *LocalQueries) briefScope(ctx context.Context, c ports.Caller, req ports.TaskBriefRequest) (sqlite.TaskBriefScope, error) {
	search := sqlite.TaskBriefScope{}
	if req.Repo != nil && req.LocalRepoPath != nil {
		return search, contract.Error(ports.ErrUsage, nil)
	}
	grant, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpList, Repo: req.Repo})
	if err != nil {
		return search, err
	}
	if req.Repo != nil {
		if grant.Repo == nil {
			return search, contract.Error(ports.ErrNotFound, nil)
		}
		search.Repos = []ports.Repository{*grant.Repo}
		return search, nil
	}
	if req.LocalRepoPath != nil {
		if c != auth.LocalCaller() || q.App == nil || q.App.ResolveRepository == nil {
			return search, contract.Error(ports.ErrForbidden, nil)
		}
		repo, err := q.App.ResolveRepository(ctx, *req.LocalRepoPath)
		search.Repos = []ports.Repository{repo}
		return search, err
	}
	if c == auth.LocalCaller() {
		search.All = true
		return search, nil
	}
	p, _ := auth.PrincipalFromContext(ctx)
	repos := q.Repos
	local, ok := q.Auth.(LocalTrust)
	if ok {
		repos = local.Repos
	}
	for alias, repo := range repos {
		if p.Repos[alias] && (!ok || !contract.IsWorkspace(local.WorkspaceDir, repo)) {
			search.Repos = append(search.Repos, repo)
		}
	}
	if ok && local.WorkspaceDir != "" {
		add := func(owner ports.PrincipalID) {
			root := contract.WorkspaceRepository(local.WorkspaceDir, owner, "").Root
			search.WorkspaceDirs = append(search.WorkspaceDirs, filepath.Clean(root))
		}
		if p.TaskWorkspaces {
			add(p.Name)
		}
		for owner, enabled := range p.WorkspaceOwners {
			if enabled {
				add(owner)
			}
		}
	}
	return search, nil
}

func briefParameters(req ports.TaskBriefRequest) (ports.TaskBrief, int, error) {
	out := ports.TaskBrief{Scope: "global", Tasks: []ports.TaskBriefRow{}, Next: "ato brief --expand"}
	if req.Repo != nil || req.LocalRepoPath != nil {
		out.Scope, out.Next = "repository", "ato brief --repo . --expand"
	}
	if req.Expand {
		out.Next = "ato list"
		if out.Scope == "repository" {
			out.Next = "ato list --repo ."
		}
	}
	limit := req.Limit
	if limit == 0 {
		limit = 12
		if req.Expand {
			limit = ports.TaskBriefMaxRows
		}
	}
	if limit < 1 || limit > ports.TaskBriefMaxRows {
		return out, 0, contract.Error(ports.ErrUsage, nil)
	}
	return out, limit, nil
}

func (q *LocalQueries) TaskBrief(ctx context.Context, c ports.Caller, req ports.TaskBriefRequest) (ports.TaskBrief, error) {
	out, limit, err := briefParameters(req)
	if err != nil {
		return out, err
	}
	if !q.taskReadsAvailable(c) {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	search, err := q.briefScope(ctx, c, req)
	if err != nil {
		return out, err
	}
	if err := q.authorize(ctx, c, ports.OpStatus, nil, req.Repo); err != nil {
		return out, err
	}
	rows, err := q.Store.TaskBriefCandidates(ctx, search, briefDiscoveryLimit+1)
	if err != nil {
		return out, err
	}
	var candidates []briefCandidate
	now := time.Now()
	allow := func(op ports.Operation, b ports.TaskBinding) bool {
		return q.taskReadBindingAllowed(ctx, c, op, b, req.Repo)
	}
	add := func(candidate briefCandidate) {
		out.Considered++
		if candidate.row.State == "unknown" || candidate.row.Activity == "unknown" || candidate.row.Progress["unknown"] > 0 {
			out.Unknown++
		}
		candidates = append(candidates, candidate)
	}
	for _, r := range rows {
		if !allow(ports.OpList, r.Binding) || !allow(ports.OpStatus, r.Binding) {
			continue
		}
		if len(candidates) == briefDiscoveryLimit {
			out.Partial = true
			break
		}
		inbox := allow(ports.OpInbox, r.Binding)
		row := briefRow(r.Binding.ID, r.State, r.Blocker, r.Stop, inbox)
		if r.ManualCandidate && inbox {
			taskRow, err := q.Store.Task(ctx, r.Binding.ID)
			if err != nil && contract.PublicError(err).Code != ports.ErrNotFound {
				return out, err
			}
			if err == nil && task.ManualActionPending(taskRow) && taskRow.Product.Run.RunID == r.Run &&
				contract.ValidProduct(taskRow.Product.ID) {
				row.Action = "acceptance"
			}
		}
		if contract.ValidID(string(r.Run), "run") {
			row.Run = r.Run
		}
		if row.Activity == "unknown" && (r.Phase == ports.RunRunning || r.Phase == ports.RunLaunching) &&
			!r.Stop && r.Witnessed && r.Observed != nil && !r.Observed.After(now) && now.Sub(*r.Observed) <= ports.WorkerActivityTTL {
			row.Activity = "running"
			if r.Quiet {
				row.Activity, row.Action = "quiet", "inspect"
			}
		}
		add(briefCandidate{row: row, updated: r.Updated})
	}
	var parents *sqlite.Parents
	if q.Parent != nil {
		var ok bool
		parents, ok = q.Parent.Service.Authority.(*sqlite.Parents)
		if !ok {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		roots, err := parents.TaskBriefParents(ctx, search, briefDiscoveryLimit+1)
		if err != nil {
			return out, err
		}
		for i, id := range roots {
			p, err := parents.Parent(ctx, id)
			if contract.PublicError(err).Code == ports.ErrNotFound {
				continue
			}
			if err != nil {
				return out, err
			}
			if !allow(ports.OpList, p.Task) || !allow(ports.OpStatus, p.Task) {
				continue
			}
			history, err := q.Store.TaskHistorySummary(ctx, id, nil)
			if err != nil {
				return out, err
			}
			if i == briefDiscoveryLimit {
				out.Partial = true
				break
			}
			if history != nil && history.Archived {
				continue
			}
			add(briefWorkflow(p, allow))
		}
	}
	return projectBrief(out, candidates, limit, req.Expand, func(candidate briefCandidate, row *ports.TaskBriefRow) error {
		return q.briefDetails(ctx, c, parents, candidate.subjects, row, req.Expand, out.Scope == "repository")
	})
}

func projectBrief(out ports.TaskBrief, candidates []briefCandidate, limit int, expand bool, expandRow func(briefCandidate, *ports.TaskBriefRow) error) (ports.TaskBrief, error) {
	slices.SortFunc(candidates, func(a, b briefCandidate) int {
		if order := cmp.Compare(briefPriority(a.row), briefPriority(b.row)); order != 0 {
			return order
		}
		if order := b.updated.Compare(a.updated); order != 0 {
			return order
		}
		return cmp.Compare(a.row.Task, b.row.Task)
	})
	for _, candidate := range candidates[:min(len(candidates), limit)] {
		row := candidate.row
		if expandRow != nil {
			if err := expandRow(candidate, &row); err != nil {
				return out, err
			}
		}
		out.Tasks = append(out.Tasks, row)
	}
	return presentation.BoundTaskBrief(out, limit, expand), nil
}

func briefRow(id ports.TaskID, state string, reason ports.ErrorCode, stop, inbox bool) ports.TaskBriefRow {
	row := ports.TaskBriefRow{Task: id, State: presentation.BriefState(state), Activity: "inactive", Next: "ato status " + string(id)}
	switch row.State {
	case "running", "launching", "implementing", "verifying", "checking", "reviewing", "stopping", "reconciling", "unknown", "dispatch_unknown",
		"preparing", "integrating", "resuming", "stop_requested":
		row.Activity = "unknown"
	}
	switch reason {
	case "CHECKS_FAILED", "MANUAL_REQUIRED", "AUTH_BLOCKED", "INPUT_PENDING", "DISPATCH_UNKNOWN", "DEPENDENCIES_PENDING":
		row.Blocker = reason
	case "":
	default:
		row.Blocker = contract.SafeErrorCode(reason)
		if row.Blocker == ports.ErrInternal && reason != ports.ErrInternal {
			row.Blocker = "unknown"
		}
	}
	switch {
	case !stop && inbox && (state == "waiting_input" || state == "needs_input"):
		row.Action, row.Next = "input", "ato inbox "+string(id)
	case !stop && inbox && task.NeedsManualAcceptance(state, &reason):
		row.Action = "acceptance"
	case !stop && task.UnknownActionState(state, &reason):
		row.Action = "inspect"
	case !stop && (state == "blocked" || state == "failed" || state == "integration_conflict" || state == "invalidated"):
		row.Action = "blocked"
	}
	return row
}

func briefPriority(row ports.TaskBriefRow) int {
	switch {
	case row.Action == "input" || row.Action == "acceptance":
		return 0
	case row.Action == "blocked" || row.Action == "inspect":
		return 1
	case row.Activity != "inactive" || row.State == "pending" || row.State == "queued":
		return 2
	default:
		return 3
	}
}

func briefWorkflow(p ports.ParentSnapshot, allow func(ports.Operation, ports.TaskBinding) bool) briefCandidate {
	row := briefRow(p.Task.ID, string(p.Status), "", p.Stop, allow(ports.OpInbox, p.Task))
	row.Progress = map[string]int{}
	selection := []ports.TaskID{p.Task.ID}
	best := 2
	add := func(ch ports.ChildSnapshot) {
		if !allow(ports.OpList, ch.Task) || !allow(ports.OpStatus, ch.Task) {
			return
		}
		if allow(ports.OpEvidence, ch.Task) {
			selection = append(selection, ch.Task.ID)
		}
		doc, _ := record.Decode[record.Object](string(ch.Document))
		reason := record.Get[ports.ErrorCode](doc, "error")
		member := briefRow(ch.Task.ID, ch.State, reason, p.Stop, allow(ports.OpInbox, ch.Task))
		row.Progress[member.State]++
		if priority := briefPriority(member); priority < best {
			best = priority
			row.Action, row.ActionTask, row.Next, row.Blocker = member.Action, ch.Task.ID, member.Next, member.Blocker
		}
	}
	for _, ch := range p.Children {
		add(ch)
	}
	add(p.Final)
	return briefCandidate{row: row, updated: p.Updated, subjects: selection}
}

func (q *LocalQueries) briefDetails(ctx context.Context, c ports.Caller, parents *sqlite.Parents, subjects []ports.TaskID, row *ports.TaskBriefRow, expand, repoScoped bool) error {
	node, err := q.goalNode(ctx, c, row.Task)
	if err != nil {
		if code := contract.PublicError(err).Code; code == ports.ErrNotFound || code == ports.ErrForbidden {
			return nil
		}
		return err
	}
	if node.run != nil && node.run.Binding.RunID == row.Run && node.run.State != ports.RunSettled {
		stage := parentactivity.ReadStage(node.run.Stage, row.Run)
		row.Stage, row.Attempt = stage.ID, stage.Attempt
	}
	objective := node.spec().Contract.Objective
	relations, err := q.Store.TaskGoalRelations(ctx, row.Task)
	if err != nil && contract.PublicError(err).Code != ports.ErrInputLimit {
		return err
	}
	switch {
	case err != nil:
		objective = ""
	case len(relations) != 0:
		graph, err := q.goalGraph(ctx, c, row.Task)
		if err != nil && contract.PublicError(err).Code != ports.ErrInputLimit {
			return err
		}
		objective = ""
		if endpoint, ok := graph.nodes[graph.anchor]; ok && len(graph.issues) == 0 &&
			(!repoScoped || repoMatches(node.binding.Repository, endpoint.binding.Repository)) {
			row.GoalTask, objective = graph.anchor, endpoint.spec().Contract.Objective
		}
	}
	excerpt := 120
	if expand {
		excerpt = 384
	}
	row.Goal = presentation.GoalText(objective, excerpt)
	if q.App != nil && q.App.RejectMaterial != nil && (q.App.RejectMaterial([]byte(row.Goal)) || q.App.RejectMaterial([]byte(objective))) {
		row.Goal = ""
	}
	target := ports.TaskTarget{TaskID: row.Task}
	if q.authorize(ctx, c, ports.OpEvidence, &target, nil) != nil {
		return nil
	}
	source := "sqlite"
	selection := sqlite.TaskEventSelection{Owner: row.Task, Subjects: subjects, Questions: q.authorize(ctx, c, ports.OpInbox, &target, nil) == nil,
		Decisions: q.authorize(ctx, c, ports.OpDecisionReceipt, &target, nil) == nil}
	var seq int64
	if parents != nil && len(subjects) != 0 {
		source = "dag"
		seq, err = parents.LatestTaskEvent(ctx, selection)
	} else {
		seq, err = q.Store.LatestTaskEvent(ctx, selection)
	}
	if seq > 0 {
		row.Event = fmt.Sprintf("%s:%s:%d", source, row.Task, seq)
	}
	if q.App != nil && !q.App.NodeStore && q.App.RemoteDeliveryJournal != nil &&
		node.binding.Kind == ports.StandaloneTask && !contract.IsWorkspace(q.App.WorkspaceDir, node.binding.Repository) {
		if receipts, rErr := q.App.RemoteDeliveryJournal.RemoteDeliveryReceipts(ctx, row.Task); rErr == nil && len(receipts) > 0 {
			row.DeliveryReminders = presentation.BuildDeliveryReminders(receipts, string(node.row.Summary.State), presentation.ManualAcceptanceState(node.row))
		}
	}
	return err
}

// ConfigureTaskReads installs the existing listener grants on a private,
// read-only CLI session. It does not initialize launchers or project state.
func (s *Services) ConfigureTaskReads(cfg auth.Config) {
	trust := LocalTrust{Rows: s.Local, Repos: cfg.Repositories, WorkspaceDir: s.App.WorkspaceDir}
	if s.Parents != nil {
		trust.Parents = s.Parents
		s.Queries.Parent.Service.Auth = trust
	}
	s.Queries.Auth, s.Queries.Repos = trust, cfg.Repositories
	s.App.RejectMaterial = materialGuard(cfg.CredentialNames, cfg.ProtectedTokens()...)
}
