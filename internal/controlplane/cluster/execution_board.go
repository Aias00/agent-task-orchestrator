package cluster

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

var _ ports.ExecutionBoardReader = Service{}

type clusterBoardAuthority interface {
	ClusterBoardAuthority(context.Context, ports.ClusterBoardReadScope) (ports.ClusterBoardAuthorityView, error)
}

func (s Service) ReadExecutionBoard(ctx context.Context, caller ports.Caller, q ports.ExecutionBoardQuery) (out ports.ExecutionBoardSnapshot, err error) {
	if s.Auth == nil {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	if _, err = s.authorize(ctx, caller, ports.OpStatus, nil, nil, nil); err != nil {
		return out, err
	}
	grants, ok := s.Auth.(Grants)
	store, stored := s.Authority.(clusterBoardAuthority)
	if !ok || !stored {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	grant, err := grants.principalGrant(ctx, caller.Principal)
	if err != nil {
		return out, err
	}
	if principal, ok := auth.PrincipalFromContext(ctx); ok {
		// Apply the current HTTP principal's scopes before counting or paging.
		grant.Scopes = maps.Clone(grant.Scopes)
		for scope := range grant.Scopes {
			if !principal.Scopes[scope] {
				delete(grant.Scopes, scope)
			}
		}
	}
	if q.Limit < 0 || q.MemberLimit < 0 || q.RootTaskID == nil && q.MemberCursor != "" ||
		q.RootTaskID != nil && (q.Cursor != "" || !contract.ValidID(string(*q.RootTaskID), "task")) ||
		len(q.Search) > 512 || q.Sort != "" && !q.Sort.Temporal() {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	q.Search = strings.ToLower(strings.TrimSpace(q.Search))
	// Preserve the authenticated visibility of parent tasks. Only the
	// actions offered on visible cards are capped by the originating UI.
	humanViewer := grant.Scopes[ports.ScopeHuman]
	if access, ok := auth.BoardAccessFrom(ctx); ok {
		grant.Scopes = maps.Clone(grant.Scopes)
		if !access.Answer {
			delete(grant.Scopes, ports.ScopeHuman)
		}
		if !access.Control {
			delete(grant.Scopes, ports.ScopeControl)
		}
	}
	key := auth.ActionItemsCursorKey(ctx, caller, "ato-cluster-execution-board")
	cursors := newBoardCursors(key, caller, grant, q)
	// A human reader can see additional parents even when the local
	// workbench forbids answering. Bind that visibility to continuations.
	if humanViewer && !grant.Scopes[ports.ScopeHuman] {
		cursors = cursors.withOrder([]byte("human-viewer"))
	}
	var rootAfter, memberAfter ports.TaskID
	if !q.Sort.Temporal() {
		rootAfter, err = cursors.decode(q.Cursor, "")
		if err != nil {
			return out, err
		}
		if q.RootTaskID != nil {
			memberAfter, err = cursors.decode(q.MemberCursor, *q.RootTaskID)
			if err != nil {
				return out, err
			}
		}
	}
	v, err := store.ClusterBoardAuthority(ctx, ports.ClusterBoardReadScope{
		Principal: caller.Principal, Repositories: grant.Repositories, Human: humanViewer,
	})
	if err != nil {
		return out, err
	}
	view := boardView{authority: v, principal: caller.Principal, grant: grant, protected: s.protectedValues()}
	filter := boardFilter{
		query: q, projects: map[ports.ProjectID]bool{}, phases: map[ports.DisplayPhase]bool{},
		responsible: map[ports.ExecutionResponsible]bool{}, nodes: map[ports.NodeID]bool{},
		questions: map[string]bool{},
	}
	out.Sequence = v.Sequence
	groups := make([]ports.ExecutionBoardGroupSnapshot, 0, ports.BoardLimit(q.Limit)+1)
	// The source may prefilter for efficiency. These checks also keep the
	// task policy next to the projection of its per-occurrence permissions.
	for _, row := range v.Tasks {
		if !grant.Repositories[row.Placement.Node.Node][row.Placement.Repo] {
			continue
		}
		project, visible := view.project(row.Task.ID)
		if !visible {
			continue
		}
		group := view.standalone(row)
		group.ProjectID = project
		groups = filter.addGroup(groups, group)
	}
	for _, parent := range v.Parents {
		if parent.Task.Owner != caller.Principal && !humanViewer ||
			len(parent.Definition.NodeRepositories) == 0 {
			continue
		}
		project, visible := view.project(parent.Task.ID)
		if !visible || !view.canSeeParent(parent) {
			continue
		}
		group := view.parent(parent)
		group.ProjectID = project
		groups = filter.addGroup(groups, group)
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}

	slices.SortFunc(groups, func(a, b ports.ExecutionBoardGroupSnapshot) int {
		return execution.CompareBoardTasks(q.Sort, a.Root, b.Root)
	})
	rootFacts := func(g ports.ExecutionBoardGroupSnapshot) ports.ExecutionPhaseFacts { return g.Root }
	rootOrder := execution.BoardOrderDigest(q.Sort, groups, rootFacts)
	out.ViewDigest = execution.BoardViewDigest(cursors.key, rootOrder, groups, rootFacts)
	rootCursors := cursors.withOrder(rootOrder)
	if rootAfter != "" {
		offset, _ := slices.BinarySearchFunc(groups, rootAfter, func(g ports.ExecutionBoardGroupSnapshot, id ports.TaskID) int {
			return strings.Compare(string(g.Root.TaskID), string(id))
		})
		if offset < len(groups) && groups[offset].Root.TaskID == rootAfter {
			offset++
		}
		groups = groups[offset:]
	}
	if q.Sort.Temporal() && q.Cursor != "" {
		start, err := temporalBoardOffset(rootCursors, q.Cursor, "", groups, rootFacts)
		if err != nil {
			return out, err
		}
		groups = groups[start:]
	}
	limit := ports.BoardLimit(q.Limit)
	if len(groups) > limit {
		next := rootCursors.encode(groups[limit-1].Root.TaskID, "")
		out.NextCursor, groups = &next, groups[:limit]
	}
	if q.RootTaskID != nil && len(groups) == 0 {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	for i := range groups {
		group := &groups[i]
		slices.SortFunc(group.Members, func(a, b ports.ExecutionPhaseFacts) int {
			return execution.CompareBoardTasks(q.Sort, a, b)
		})
		memberFacts := func(f ports.ExecutionPhaseFacts) ports.ExecutionPhaseFacts { return f }
		memberCursors := cursors.withOrder(execution.BoardOrderDigest(q.Sort, group.Members, memberFacts))
		start := 0
		if q.Sort.Temporal() && q.MemberCursor != "" {
			start, err = temporalBoardOffset(memberCursors, q.MemberCursor, group.Root.TaskID, group.Members, memberFacts)
			if err != nil {
				return out, err
			}
		} else {
			for start < len(group.Members) && group.Members[start].TaskID <= memberAfter {
				start++
			}
		}
		end := min(start+ports.BoardLimit(q.MemberLimit), len(group.Members))
		if end < len(group.Members) {
			next := memberCursors.encode(group.Members[end-1].TaskID, group.Root.TaskID)
			group.NextMemberCursor = &next
		}
		group.Members = group.Members[start:end]
	}
	out.Groups, out.AssignedCount, out.MissingSources = groups, len(filter.questions), filter.gaps
	out.Insights = filter.insights.Result()
	out.Filters = ports.ExecutionBoardFilters{
		Projects: slices.Sorted(maps.Keys(filter.projects)), Phases: slices.Sorted(maps.Keys(filter.phases)),
		Responsible: slices.Sorted(maps.Keys(filter.responsible)), Nodes: slices.Sorted(maps.Keys(filter.nodes)),
	}
	slices.SortFunc(out.MissingSources, func(a, b ports.ActionItemGap) int {
		return strings.Compare(string(a.TaskID)+"\x00"+a.Source+"\x00"+a.Code, string(b.TaskID)+"\x00"+b.Source+"\x00"+b.Code)
	})
	out.MissingSources = slices.CompactFunc(out.MissingSources, func(a, b ports.ActionItemGap) bool {
		return a.TaskID == b.TaskID && a.Source == b.Source && a.SourceInstance == b.SourceInstance && a.Code == b.Code &&
			record.Equal(a.ObservedAt, b.ObservedAt)
	})
	return out, nil
}

type boardFilter struct {
	query       ports.ExecutionBoardQuery
	insights    execution.BoardInsights
	projects    map[ports.ProjectID]bool
	phases      map[ports.DisplayPhase]bool
	responsible map[ports.ExecutionResponsible]bool
	nodes       map[ports.NodeID]bool
	questions   map[string]bool
	gaps        []ports.ActionItemGap
}

func (f *boardFilter) match(root ports.TaskID, facts ports.ExecutionPhaseFacts) (ports.ExecutionCard, bool) {
	card := execution.ProjectExecutionPhase(root, facts)
	f.phases[card.DisplayPhase], f.responsible[card.Responsible] = true, true
	if card.Node != nil {
		f.nodes[*card.Node] = true
	}
	for _, q := range card.Questions {
		if q.OccurrenceID != "" {
			f.questions[string(card.TaskID)+"\x00"+q.OccurrenceID] = true
		}
	}
	if card.NeedsIntervention {
		f.questions[string(card.TaskID)+"\x00intervention"] = true
	}
	f.gaps = append(f.gaps, card.MissingSources...)
	return card, execution.MatchesExecutionBoardCard(f.query, card)
}

func (f *boardFilter) addGroup(groups []ports.ExecutionBoardGroupSnapshot, group ports.ExecutionBoardGroupSnapshot) []ports.ExecutionBoardGroupSnapshot {
	root := group.Root.TaskID
	if group.ProjectID != nil {
		f.projects[*group.ProjectID] = true
	}
	groupInScope := (!f.query.StandaloneOnly || group.Root.Kind == ports.StandaloneTask && group.ProjectID == nil) &&
		(f.query.ProjectID == nil || record.Equal(f.query.ProjectID, group.ProjectID)) &&
		(f.query.RootTaskID == nil || root == *f.query.RootTaskID)
	match := func(facts ports.ExecutionPhaseFacts) (ports.ExecutionCard, bool) {
		card, matched := f.match(root, facts)
		if matched && groupInScope {
			f.insights.Add(group.ProjectID, card)
		}
		return card, matched
	}
	before := len(f.gaps)
	_, rootMatch := match(group.Root)
	group.RootMatched = rootMatch
	members := group.Members[:0]
	for _, facts := range group.Members {
		card, matches := match(facts)
		if matches {
			members = append(members, facts)
		}
		if group.Summary.WaitingOn == nil && boardWaiting(card.DisplayPhase) {
			group.Summary.WaitingOn = &ports.ExecutionGroupWait{TaskID: card.TaskID, Phase: card.DisplayPhase,
				Responsible: card.Responsible, Reason: card.Reason}
		}
	}
	group.Summary.MatchedCount = len(members)
	if rootMatch {
		group.Summary.MatchedCount++
	}
	finalMatch := false
	if group.FinalAcceptance != nil {
		card, matched := match(*group.FinalAcceptance)
		finalMatch = matched
		if matched {
			group.Summary.MatchedCount++
		}
		if group.Summary.WaitingOn == nil && boardWaiting(card.DisplayPhase) {
			group.Summary.WaitingOn = &ports.ExecutionGroupWait{TaskID: card.TaskID, Phase: card.DisplayPhase,
				Responsible: card.Responsible, Reason: card.Reason}
		}
		if !matched {
			group.FinalAcceptance = nil
		}
	}
	if !groupInScope || !rootMatch && !finalMatch && len(members) == 0 && f.query.RootTaskID == nil {
		return groups
	}
	group.Members = members
	group.MissingSources = append(group.MissingSources, f.gaps[before:]...)
	return append(groups, group)
}

func boardWaiting(phase ports.DisplayPhase) bool {
	switch phase {
	case ports.PhaseNeedsInput, ports.PhaseBlocked, ports.PhaseAwaitingAcceptance,
		ports.PhaseAwaitingParentReceipt, ports.PhaseWaitingDependency, ports.PhaseReconciling:
		return true
	default:
		return false
	}
}

type boardCursors struct{ key []byte }

func (c boardCursors) withOrder(order []byte) boardCursors {
	if order == nil {
		return c
	}
	mac := hmac.New(sha256.New, c.key)
	_, _ = mac.Write(order)
	return boardCursors{key: mac.Sum(nil)}
}

func temporalBoardOffset[T any](c boardCursors, cursor string, root ports.TaskID, rows []T, facts func(T) ports.ExecutionPhaseFacts) (int, error) {
	after, err := c.decode(cursor, root)
	if err != nil {
		return 0, err
	}
	index := slices.IndexFunc(rows, func(row T) bool { return facts(row).TaskID == after })
	if index < 0 {
		return 0, contract.Error(ports.ErrStaleRequest, nil)
	}
	return index + 1, nil
}

func newBoardCursors(key string, caller ports.Caller, grant PrincipalGrant, q ports.ExecutionBoardQuery) boardCursors {
	q.Cursor, q.MemberCursor, q.RootTaskID = "", "", nil
	q.Limit, q.MemberLimit = 0, 0
	mac := hmac.New(sha256.New, []byte(key))
	_ = json.NewEncoder(mac).Encode([]any{"ato-cluster-execution-board-v1", caller, grant, q})
	return boardCursors{key: mac.Sum(nil)}
}

func (c boardCursors) encode(after, root ports.TaskID) string {
	mac := hmac.New(sha256.New, c.key)
	_ = json.NewEncoder(mac).Encode([]ports.TaskID{root, after})
	return base64.RawURLEncoding.EncodeToString(append(mac.Sum(nil), []byte(after)...))
}

func (c boardCursors) decode(value string, root ports.TaskID) (ports.TaskID, error) {
	if value == "" {
		return "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) <= sha256.Size {
		return "", contract.Error(ports.ErrStaleRequest, nil)
	}
	after := ports.TaskID(raw[sha256.Size:])
	if !contract.ValidID(string(after), "task") || !hmac.Equal([]byte(value), []byte(c.encode(after, root))) {
		return "", contract.Error(ports.ErrStaleRequest, nil)
	}
	return after, nil
}
