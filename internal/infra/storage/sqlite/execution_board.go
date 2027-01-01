package sqlite

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// ExecutionBoard adapts the local task, parent and optional project databases.
// Authorization is supplied by the host and uses the native task operations.
// CursorKey should be stable for the same authenticated view.
type ExecutionBoard struct {
	Tasks    *Local
	Parents  *Parents
	Projects *ProjectStore
	Auth     ports.Authorizer
	// AuthorizeBinding can check the existing policy against the supplied
	// persisted binding without reloading each target from storage.
	AuthorizeBinding func(context.Context, ports.Caller, ports.TaskBinding, ports.Operation) (bool, error)
	CursorKey        string
	// CursorKeyFor overrides CursorKey for a request with an authenticated view.
	CursorKeyFor     func(context.Context, ports.Caller) string
	PolicyGeneration func(context.Context) uint64
	ProtectTitle     func(context.Context, string) string
}

var _ ports.ExecutionBoardReader = ExecutionBoard{}

type boardCandidate struct {
	binding ports.TaskBinding
	facts   ports.ExecutionPhaseFacts
	runs    int
	updated *time.Time
}

type boardGroup struct {
	ports.ExecutionBoardGroupSnapshot
	matched []ports.ExecutionPhaseFacts
}

func (b ExecutionBoard) ReadExecutionBoard(ctx context.Context, caller ports.Caller, query ports.ExecutionBoardQuery) (out ports.ExecutionBoardSnapshot, err error) {
	if b.Tasks == nil || b.Auth == nil && b.AuthorizeBinding == nil {
		return out, record.Error(ports.ErrUnsupportedCapability)
	}
	if caller.Authority != ports.LocalAuthority || caller.Principal == "" {
		return out, record.Error(ports.ErrForbidden)
	}
	if query.Limit < 0 || query.MemberLimit < 0 || query.MemberCursor != "" && query.RootTaskID == nil ||
		query.Cursor != "" && query.RootTaskID != nil || query.Sort != "" && !query.Sort.Temporal() {
		return out, record.Error(ports.ErrUsage)
	}
	query.Limit, query.MemberLimit = ports.BoardLimit(query.Limit), ports.BoardLimit(query.MemberLimit)
	query.Search = strings.ToLower(strings.TrimSpace(query.Search))
	rows, err := b.Tasks.boardRows(ctx)
	if err != nil {
		return out, err
	}
	parents, err := b.boardParents(ctx)
	if err != nil {
		return out, err
	}
	projects, hidden, err := b.boardProjects(ctx, caller, rows, parents)
	if err != nil {
		return out, err
	}
	now := time.Now()
	var groups []boardGroup
	var insights execution.BoardInsights
	add := func(project *ports.ProjectID, root boardCandidate, members []boardCandidate, p *record.Parent) error {
		group, visible, err := b.boardGroup(ctx, caller, query, project, root, members, p, &out, &insights)
		if err == nil && visible {
			groups = append(groups, group)
		}
		return err
	}
	for id, row := range rows {
		if row.Origin.Kind == "child_task" || hidden[id] {
			continue
		}
		f := execution.StandaloneExecutionPhaseFacts(row.TaskRecord, row.active)
		f.TaskLifecycleTimes = row.times
		f.WorkerStarts = row.starts
		f.DependenciesReady = true
		row.apply(b.Tasks.instance, now, &f)
		if err := add(projects[id], boardCandidate{row.Summary.Task, f, row.runs, &row.updated}, nil, nil); err != nil {
			return out, err
		}
	}
	for i := range parents {
		p := &parents[i]
		if hidden[p.Task.ID] {
			continue
		}
		root := execution.ParentExecutionPhaseFacts(p.ParentSnapshot)
		root.Title = boardTitle(p.Definition.Spec.Contract.Objective)
		boardApplyParentPhase(p, &root)
		var members []boardCandidate
		definitions := boardDefinitions(p.Definition)
		for _, ch := range append(slices.Clone(p.Children), p.Final) {
			f := boardMemberFacts(p.ParentSnapshot, ch, definitions[ch.Task.ChildName])
			count := 0
			var updated *time.Time
			row, known := rows[ch.Task.ID]
			if known && row.belongsToMember(ch.Task) {
				count = row.runs
				f.WorkerStarts = row.starts
			} else if ch.RunID == nil && ch.Generation == 0 {
				f.WorkerStarts = new(int)
			}
			if known && row.matchesMember(ch) {
				updated = &row.updated
				row.apply(b.Tasks.instance, now, &f)
			} else if ch.RunID != nil {
				if known && row.belongsToMember(ch.Task) {
					f.LastObservedAt = boardTime(row.sample.sampled)
				}
				boardGap(&f, "", f.LastObservedAt, "execution_binding_unavailable")
			}
			members = append(members, boardCandidate{ch.Task, f, count, updated})
		}
		if err := add(projects[p.Task.ID], boardCandidate{binding: p.Task, facts: root}, members, p); err != nil {
			return out, err
		}
	}
	out.Insights = insights.Result()
	return b.boardPage(ctx, caller, query, out, groups)
}

func (b ExecutionBoard) boardParents(ctx context.Context) (out []record.Parent, err error) {
	if b.Parents == nil {
		return nil, nil
	}
	err = b.Parents.read(ctx, func(tx *sql.Tx) error {
		out, err = readRows(ctx, tx, b.Parents.scanParent, "SELECT "+parentFields+` FROM workflows
			WHERE id LIKE 'task-%' AND COALESCE(json_extract(state_json,'$.cluster_mirror'),0)=0 AND json_extract(state_json,'$.backend')='local' ORDER BY id`)
		return err
	})
	return
}

func (b ExecutionBoard) boardProjects(ctx context.Context, caller ports.Caller, rows map[ports.TaskID]boardLocalRow, parents []record.Parent) (map[ports.TaskID]*ports.ProjectID, map[ports.TaskID]bool, error) {
	projects, hidden := map[ports.TaskID]*ports.ProjectID{}, map[ports.TaskID]bool{}
	if b.Projects == nil {
		return projects, hidden, nil
	}
	roots := make([]ports.TaskID, 0, len(rows)+len(parents))
	for id, row := range rows {
		if row.Origin.Kind != "child_task" {
			roots = append(roots, id)
		}
	}
	for _, p := range parents {
		roots = append(roots, p.Task.ID)
	}
	return b.Projects.boardProjects(ctx, caller.Principal, roots)
}

func (store *ProjectStore) boardProjects(ctx context.Context, actor ports.PrincipalID, roots []ports.TaskID) (map[ports.TaskID]*ports.ProjectID, map[ports.TaskID]bool, error) {
	projects, hidden := map[ports.TaskID]*ports.ProjectID{}, map[ports.TaskID]bool{}
	if len(roots) == 0 {
		return projects, hidden, nil
	}
	// Bind roots as one parameter to stay within SQLite's variable limit.
	ids, err := record.JSON(roots)
	if err != nil {
		return nil, nil, err
	}
	control := store.Control()
	err = store.db.read(ctx, func(tx *sql.Tx) error {
		if _, err := projectsql.Mode(ctx, projectsql.SQLiteTx{Tx: tx}, control); err != nil {
			return err
		}
		links, err := tx.QueryContext(ctx, `
			SELECT l.root,CASE WHEN a.active=1 AND (w.owner=?1 OR m.role IN ('admin','member')
				OR (m.role='guest' AND sh.active=1 AND l.shared=1)) THEN i.project ELSE '' END
			FROM collab_task_links l
			LEFT JOIN collab_issues i ON i.id=l.issue
			LEFT JOIN collab_projects p ON p.id=i.project
			LEFT JOIN collab_workspaces w ON w.id=p.workspace
			LEFT JOIN collab_principals a ON a.id=?1
			LEFT JOIN collab_members m ON m.project=p.id AND m.principal=?1 AND m.active=1
			LEFT JOIN collab_issue_shares sh ON sh.issue=i.id AND sh.principal=?1
			WHERE l.is_primary=1 AND l.authority=?2 AND l.control_id=?3
				AND l.root IN (SELECT value FROM json_each(?4))`, actor, control.Authority, control.ID, ids)
		if err != nil {
			return err
		}
		defer links.Close()
		for links.Next() {
			var id ports.TaskID
			var project ports.ProjectID
			if err := links.Scan(&id, &project); err != nil {
				return err
			}
			if project == "" {
				hidden[id] = true
			} else {
				projects[id] = &project
			}
		}
		return links.Err()
	})
	return projects, hidden, err
}

func (b ExecutionBoard) boardAllowed(ctx context.Context, c ports.Caller, binding ports.TaskBinding, op ports.Operation) (bool, error) {
	if b.AuthorizeBinding != nil {
		return b.AuthorizeBinding(ctx, c, binding, op)
	}
	// Native local authorization resolves a member using its public task ID.
	scope, err := b.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Task: &ports.TaskTarget{TaskID: binding.ID}})
	if err != nil {
		if record.Is(err, ports.ErrNotFound) || record.Is(err, ports.ErrForbidden) || record.Is(err, ports.ErrBindingChanged) {
			return false, nil
		}
		return false, err
	}
	target := scope.Task
	return target != nil && target.ID == binding.ID && target.Kind == binding.Kind &&
		target.Repository.Key == binding.Repository.Key && target.Repository.Root == binding.Repository.Root &&
		record.Equal(target.ParentID, binding.ParentID) && record.Equal(target.Generation, binding.Generation) &&
		record.Equal(target.Node, binding.Node), nil
}

func (b ExecutionBoard) boardGroup(ctx context.Context, c ports.Caller, q ports.ExecutionBoardQuery, project *ports.ProjectID,
	root boardCandidate, candidates []boardCandidate, p *record.Parent, out *ports.ExecutionBoardSnapshot,
	insights *execution.BoardInsights) (group boardGroup, visible bool, err error) {
	if visible, err = b.boardAllowed(ctx, c, root.binding, ports.OpStatus); err != nil || !visible {
		return
	}
	group.ProjectID, group.Root = project, root.facts
	groupInScope := (!q.StandaloneOnly || p == nil && project == nil) &&
		(q.RootTaskID == nil || *q.RootTaskID == root.binding.ID) &&
		(q.ProjectID == nil || record.Equal(q.ProjectID, project))
	match := func(card ports.ExecutionCard) bool {
		matched := execution.MatchesExecutionBoardCard(q, card)
		if matched {
			group.Summary.MatchedCount++
			if groupInScope {
				insights.Add(project, card)
			}
		}
		return matched
	}
	if project != nil {
		out.Filters.Projects = append(out.Filters.Projects, *project)
	}
	members := make(map[string]ports.ExecutionPhaseFacts, len(candidates))
	authority := make(map[string]ports.ExecutionPhaseFacts, len(candidates))
	for _, row := range candidates {
		authority[row.facts.ChildKey] = row.facts
		ok, err := b.boardAllowed(ctx, c, row.binding, ports.OpStatus)
		if err != nil {
			return group, false, err
		}
		if ok {
			members[row.facts.ChildKey] = row.facts
		}
	}
	if p != nil {
		group.Summary.MaxParallel = p.Definition.MaxParallel
		boardSequence(out, &p.Updated)
	}
	card := func(binding ports.TaskBinding, f *ports.ExecutionPhaseFacts, runs int) (ports.ExecutionCard, error) {
		if b.ProtectTitle != nil {
			f.Title = b.ProtectTitle(ctx, f.Title)
		}
		title := []rune(f.Title)
		f.Title = string(title[:min(len(title), 160)])
		f.AllowedActions = []string{"inspect"}
		if binding.ParentID == nil && (f.RawStatus == "running" || f.RawStatus == "queued" || f.RawStatus == "blocked" || f.RawStatus == "waiting_input") {
			canStop, err := b.boardAllowed(ctx, c, binding, ports.OpStop)
			if err != nil {
				return ports.ExecutionCard{}, err
			}
			if canStop {
				f.AllowedActions = append(f.AllowedActions, "stop")
			}
		}
		switch f.RawStatus {
		case "queued", "pending", "waiting_input", "blocked", "running":
			allowed, err := b.boardAllowed(ctx, c, binding, ports.OpInputAdd)
			if err != nil {
				return ports.ExecutionCard{}, err
			}
			if allowed {
				f.AllowedActions = append(f.AllowedActions, "input_add")
			}
		}
		if f.RawStatus == "blocked" || f.RawStatus == "stopped" || f.RawStatus == "waiting_input" {
			canResume, err := b.boardAllowed(ctx, c, binding, ports.OpResume)
			if err != nil {
				return ports.ExecutionCard{}, err
			}
			if canResume {
				f.AllowedActions = append(f.AllowedActions, "resume")
			}
		}
		if len(f.Questions) != 0 || f.RawStatus == "blocked" || f.RawStatus == "failed" {
			canAnswer, err := b.boardAllowed(ctx, c, binding, ports.OpAnswer)
			if err != nil {
				return ports.ExecutionCard{}, err
			}
			if canAnswer {
				f.AllowedActions = append(f.AllowedActions, "answer")
				for i := range f.Questions {
					f.Questions[i].CanAnswer = true
				}
			}
		}
		view := execution.ProjectExecutionPhase(root.binding.ID, *f)
		out.Filters.Phases = append(out.Filters.Phases, view.DisplayPhase)
		out.Filters.Responsible = append(out.Filters.Responsible, view.Responsible)
		if view.Node != nil {
			out.Filters.Nodes = append(out.Filters.Nodes, *view.Node)
		}
		for _, ref := range view.Questions {
			if ref.OccurrenceID != "" {
				out.AssignedCount++
			}
		}
		if view.NeedsIntervention {
			out.AssignedCount++
		}
		for _, at := range []*time.Time{f.UpdatedAt, f.PhaseSince, f.LastObservedAt, f.ChecksPassedAt} {
			boardSequence(out, at)
		}
		for _, gap := range view.MissingSources {
			if gap.Code == "observation_stale" && gap.ObservedAt != nil {
				expires := gap.ObservedAt.Add(task.ActionObservationTTL)
				boardSequence(out, &expires)
			}
		}
		group.MissingSources = append(group.MissingSources, view.MissingSources...)
		group.Summary.TotalCount++
		group.Summary.ExecutionCount += runs
		if view.ActiveWorker != nil {
			group.Summary.ObservedMembers++
			if group.Summary.ActiveWorkers == nil {
				group.Summary.ActiveWorkers = new(int)
			}
			if *view.ActiveWorker {
				*group.Summary.ActiveWorkers++
			}
		}
		return view, nil
	}
	boardSequence(out, root.updated)
	rootView, err := card(root.binding, &group.Root, root.runs)
	if err != nil {
		return group, false, err
	}
	group.RootMatched = match(rootView)
	var all []ports.ExecutionPhaseFacts
	var definitions map[string]ports.ChildDefinition
	visibleDeliverables := make(map[string][]string, len(members))
	if p != nil {
		definitions = boardDefinitions(p.Definition)
		for name := range members {
			visibleDeliverables[name] = definitions[name].Deliverables
		}
	}
	for _, row := range candidates {
		f, ok := members[row.facts.ChildKey]
		if !ok {
			continue
		}
		d := definitions[f.ChildKey]
		f.Deliverables = d.Deliverables
		f.PlannedHandoffs = contract.ChildPlannedHandoffs(d, visibleDeliverables)
		boardSequence(out, row.updated)
		boardDependencies(&f, d, authority, members)
		boardApplyParentPhase(p, &f)
		if f.Title == "" {
			f.Title = boardTitle(d.Spec.Contract.Objective)
		}
		view, err := card(row.binding, &f, row.runs)
		if err != nil {
			return group, false, err
		}
		all = append(all, f)
		matched := match(view)
		if f.Kind == ports.FinalTask {
			if matched {
				group.FinalAcceptance = &f
			}
		} else if matched {
			group.matched = append(group.matched, f)
		}
		if group.Summary.WaitingOn == nil && (view.DisplayPhase == ports.PhaseBlocked || view.DisplayPhase == ports.PhaseWaitingDependency ||
			view.DisplayPhase == ports.PhaseAwaitingAcceptance || view.DisplayPhase == ports.PhaseNeedsInput) {
			group.Summary.WaitingOn = &ports.ExecutionGroupWait{TaskID: f.TaskID, Phase: view.DisplayPhase, Responsible: view.Responsible, Reason: view.Reason}
		}
	}
	if p != nil {
		group.Summary.Passed, group.Summary.ChildCount = execution.ExecutionChildProgress(p.Definition, all)
		group.Summary.WorkerStarts = execution.ExecutionWorkerStarts(all)
	} else {
		group.Summary.WorkerStarts = rootView.WorkerStarts
	}
	out.MissingSources = append(out.MissingSources, group.MissingSources...)
	return group, (group.Summary.MatchedCount > 0 || q.RootTaskID != nil) && groupInScope, nil
}

func boardDependencies(f *ports.ExecutionPhaseFacts, d ports.ChildDefinition, authority, visible map[string]ports.ExecutionPhaseFacts) {
	f.DependenciesReady = d.Name != ""
	for _, edge := range d.DependsOn {
		upstream, ok := authority[edge]
		passed := ok && upstream.ParentCheckpoint != nil && upstream.ParentCheckpoint.Passed != nil
		if !passed {
			f.DependenciesReady, f.DependenciesPending = false, true
		}
		if _, allowed := visible[edge]; allowed {
			dependency := ports.ExecutionDependency{UpstreamTaskID: upstream.TaskID, UpstreamKey: edge}
			if passed {
				dependency.Product = upstream.ParentCheckpoint.Passed
			} else {
				f.WaitingFor = append(f.WaitingFor, dependency)
			}
			f.Dependencies = append(f.Dependencies, dependency)
		}
	}
}

func boardTitle(objective string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(objective), "\n")
	return strings.TrimSpace(line)
}

func boardSequence(out *ports.ExecutionBoardSnapshot, at *time.Time) {
	if at != nil && !at.IsZero() {
		out.Sequence = max(out.Sequence, ports.Revision(at.UnixMicro()))
	}
}

func uniqueBoardValues[T cmp.Ordered](values []T) []T {
	slices.Sort(values)
	return slices.Compact(values)
}

// Boards built without a key share a random fallback for the lifetime of their
// task reader. Keeping it on the reader identity also supports value copies.
var boardReaderKeys sync.Map

func (b ExecutionBoard) cursorKey(ctx context.Context, c ports.Caller) string {
	if b.CursorKeyFor != nil {
		if key := b.CursorKeyFor(ctx, c); key != "" {
			return key
		}
	}
	if b.CursorKey != "" {
		return b.CursorKey
	}
	reader := weak.Make(b.Tasks)
	if key, ok := boardReaderKeys.Load(reader); ok {
		return key.(string)
	}
	var secret [32]byte
	rand.Read(secret[:])
	key, loaded := boardReaderKeys.LoadOrStore(reader, string(secret[:]))
	if !loaded {
		runtime.AddCleanup(b.Tasks, func(reader weak.Pointer[Local]) { boardReaderKeys.Delete(reader) }, reader)
	}
	return key.(string)
}

func (b ExecutionBoard) boardPage(ctx context.Context, c ports.Caller, q ports.ExecutionBoardQuery, out ports.ExecutionBoardSnapshot, groups []boardGroup) (ports.ExecutionBoardSnapshot, error) {
	out.Filters.Projects = uniqueBoardValues(out.Filters.Projects)
	out.Filters.Phases = uniqueBoardValues(out.Filters.Phases)
	out.Filters.Responsible = uniqueBoardValues(out.Filters.Responsible)
	out.Filters.Nodes = uniqueBoardValues(out.Filters.Nodes)
	slices.SortFunc(out.MissingSources, func(a, b ports.ActionItemGap) int {
		return cmp.Or(cmp.Compare(a.TaskID, b.TaskID), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Code, b.Code))
	})
	out.MissingSources = slices.CompactFunc(out.MissingSources, func(a, b ports.ActionItemGap) bool {
		return a.TaskID == b.TaskID && a.Source == b.Source && a.Code == b.Code
	})
	slices.SortFunc(groups, func(a, b boardGroup) int { return execution.CompareBoardTasks(q.Sort, a.Root, b.Root) })
	if q.RootTaskID != nil && len(groups) == 0 {
		return out, record.Error(ports.ErrNotFound)
	}
	cursor, memberCursor := q.Cursor, q.MemberCursor
	limit, memberLimit := q.Limit, q.MemberLimit
	q.Cursor, q.MemberCursor, q.RootTaskID = "", "", nil
	q.Limit, q.MemberLimit = 0, 0
	hash := hmac.New(sha256.New, []byte(b.cursorKey(ctx, c)))
	_ = json.NewEncoder(hash).Encode([]any{"ato-execution-board-v1", c, q})
	if b.PolicyGeneration != nil {
		_ = json.NewEncoder(hash).Encode(b.PolicyGeneration(ctx))
	}
	scope := hash.Sum(nil)
	cursorFor := func(kind string, root, id ports.TaskID, order []byte) string {
		mac := hmac.New(sha256.New, scope)
		_ = json.NewEncoder(mac).Encode([]any{kind, root, id})
		_, _ = mac.Write(order)
		return hex.EncodeToString(mac.Sum(nil))
	}
	rootFacts := func(g boardGroup) ports.ExecutionPhaseFacts { return g.Root }
	rootOrder := execution.BoardOrderDigest(q.Sort, groups, rootFacts)
	out.ViewDigest = execution.BoardViewDigest(scope, rootOrder, groups, rootFacts)
	start := 0
	if cursor != "" {
		index := slices.IndexFunc(groups, func(g boardGroup) bool {
			return hmac.Equal([]byte(cursor), []byte(cursorFor("root", "", g.Root.TaskID, rootOrder)))
		})
		if index < 0 {
			return out, record.Error(ports.ErrStaleRequest)
		}
		start = index + 1
	}
	end := min(start+limit, len(groups))
	if end < len(groups) {
		next := cursorFor("root", "", groups[end-1].Root.TaskID, rootOrder)
		out.NextCursor = &next
	}
	out.Groups = make([]ports.ExecutionBoardGroupSnapshot, 0, end-start)
	for _, g := range groups[start:end] {
		slices.SortFunc(g.matched, func(a, b ports.ExecutionPhaseFacts) int { return execution.CompareBoardTasks(q.Sort, a, b) })
		memberOrder := execution.BoardOrderDigest(q.Sort, g.matched, func(f ports.ExecutionPhaseFacts) ports.ExecutionPhaseFacts { return f })
		first := 0
		if memberCursor != "" {
			index := slices.IndexFunc(g.matched, func(f ports.ExecutionPhaseFacts) bool {
				return hmac.Equal([]byte(memberCursor), []byte(cursorFor("member", g.Root.TaskID, f.TaskID, memberOrder)))
			})
			if index < 0 {
				return out, record.Error(ports.ErrStaleRequest)
			}
			first = index + 1
		}
		last := min(first+memberLimit, len(g.matched))
		g.Members = g.matched[first:last]
		if g.Members == nil {
			g.Members = []ports.ExecutionPhaseFacts{}
		}
		if last < len(g.matched) {
			next := cursorFor("member", g.Root.TaskID, g.matched[last-1].TaskID, memberOrder)
			g.NextMemberCursor = &next
		}
		out.Groups = append(out.Groups, g.ExecutionBoardGroupSnapshot)
	}
	return out, nil
}
