package sources

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func bindGroup(group document, id string) {
	group["task_source"] = id
	if root, ok := group["root"].(document); ok {
		if task, ok := root["task_id"].(string); ok {
			group["root_task_ref"] = id + ":" + task
			group["task_ref"] = group["root_task_ref"]
		}
	}
	card := func(value any) {
		row, ok := value.(document)
		if !ok {
			return
		}
		bind(row, id)
		if root := row["root_task_id"]; root != nil && root != row["task_id"] {
			row["parent_task_ref"] = row["root_task_ref"]
		}
		bindRows(row["missing_sources"], id)
		bindRows(row["planned_handoffs"], id)
		if project, ok := row["project_id"].(string); ok {
			row["project_ref"] = id + ":" + project
		}
	}
	card(group["root"])
	card(group["final_acceptance"])
	if summary, ok := group["summary"].(document); ok {
		card(summary["waiting_on"])
	}
	members, _ := group["members"].([]any)
	for _, member := range members {
		card(member)
	}
	bindRows(group["missing_sources"], id)
}

func bindRows(values any, id string) {
	rows, _ := values.([]any)
	for _, value := range rows {
		if row, ok := value.(document); ok {
			bindRef(row, id)
		}
	}
}

// The source registry can contain multiple controllers. Bound decoding
// before allocating, and enforce the same limit when issuing a continuation.
const maxBoardCursor = 512 << 10

type boardPosition struct {
	After map[string]string
	Scope ports.SHA256
	Views map[string]ports.SHA256
}

type boardRead struct {
	source   Source
	page     ports.ExecutionBoardPage
	consumed int
}

// Apply the workbench's local inbox grant after comparing the original
// controller pages. Native page equality must see the unmodified prefix.
func hideBoardAnswers(group *ports.ExecutionBoardGroup) {
	hide := func(card *ports.ExecutionCard) {
		card.Questions = nil
		card.CanResumeAfterAnswer = false
		card.AllowedActions = slices.DeleteFunc(card.AllowedActions, func(action string) bool { return action == "answer" })
		card.AssignedToMe = card.AssignedToMe && card.NeedsIntervention
	}
	hide(&group.Root)
	for i := range group.Members {
		hide(&group.Members[i])
	}
	if group.FinalAcceptance != nil {
		hide(group.FinalAcceptance)
	}
}

func (set Set) board(ctx context.Context, args document, hideAnswers bool) envelope.Result {
	// Only the aggregate cursor has a larger bound. The owner still
	// validates each native continuation under its original 1024-byte cap.
	cursor, supplied := args["cursor"].(string)
	if _, given := args["cursor"]; given && (!supplied || cursor == "" || len(cursor) > maxBoardCursor) {
		return failure(ports.ErrUsage)
	}
	delete(args, "cursor")
	if cursor != "" && args["root_task_id"] != nil {
		return failure(ports.ErrUsage)
	}
	q, err := validate.ExecutionBoardQuery(args)
	if err != nil {
		return envelope.FromError(err)
	}
	if len(set) > 1 && (q.MemberCursor != "" || q.ProjectID != nil) {
		return failure(ports.ErrUsage)
	}
	bindings := map[string]ports.SHA256{}
	for _, src := range set {
		bindings[src.ID] = src.binding()
	}
	position := boardPosition{After: map[string]string{}, Views: map[string]ports.SHA256{}}
	sign := func() ports.SHA256 {
		raw, _ := json.Marshal([]any{"task-board-v1", q, bindings, position.Views, position.After})
		return contract.SHA256(raw)
	}
	if cursor != "" {
		raw, e := base64.RawURLEncoding.DecodeString(cursor)
		if e != nil || json.Unmarshal(raw, &position) != nil || len(position.After) != len(set) || len(position.Views) != len(set) || position.Scope != sign() {
			return failure(ports.ErrStaleRequest)
		}
	}
	var reads []boardRead
	var problems []problem
	for _, src := range set {
		native := maps.Clone(args)
		after, listed := position.After[src.ID]
		if cursor != "" && !listed {
			return failure(ports.ErrStaleRequest)
		}
		if after != "" && after != "done" {
			native["cursor"] = after
		}
		r := src.Reader.Read(ctx, ports.OpExecutionBoard, native)
		if !r.OK {
			if cursor != "" {
				return failure(ports.ErrStaleRequest)
			}
			if code(r) == ports.ErrNotFound && len(set) > 1 && q.RootTaskID != nil {
				continue
			}
			problems = append(problems, problem{src.ID, code(r)})
			continue
		}
		var page ports.ExecutionBoardPage
		if decode(r.Data, &page) != nil || page.Groups == nil || len(page.Groups) > q.Limit ||
			page.NextCursor != nil && (*page.NextCursor == "" || len(page.Groups) == 0) {
			return failure(ports.ErrStateCorrupt)
		}
		for _, group := range page.Groups {
			if !contract.ValidID(string(group.Root.TaskID), "task") || group.Root.RootTaskID != group.Root.TaskID {
				return failure(ports.ErrStateCorrupt)
			}
			for _, member := range group.Members {
				if !contract.ValidID(string(member.TaskID), "task") || member.RootTaskID != group.Root.TaskID {
					return failure(ports.ErrStateCorrupt)
				}
			}
			if final := group.FinalAcceptance; final != nil && (!contract.ValidID(string(final.TaskID), "task") || final.RootTaskID != group.Root.TaskID) {
				return failure(ports.ErrStateCorrupt)
			}
		}
		if q.RootTaskID != nil && (len(page.Groups) != 1 || page.Groups[0].Root.TaskID != *q.RootTaskID) {
			return failure(ports.ErrStateCorrupt)
		}
		if !contract.ValidSHA(page.ViewDigest) {
			return failure(ports.ErrUnsupportedCapability)
		}
		view, _ := contract.Digest([]any{src.boardView(), page.ViewDigest})
		if cursor != "" && position.Views[src.ID] != view {
			return failure(ports.ErrStaleRequest)
		}
		position.Views[src.ID] = view
		if cursor == "" {
			position.After[src.ID] = ""
		}
		if after == "done" {
			page.Groups = nil
			page.NextCursor = nil
		}
		reads = append(reads, boardRead{source: src, page: page})
	}
	if len(problems) > 0 && (len(reads) == 0 || q.RootTaskID != nil) {
		return failure(problems[0].Code)
	}
	if len(reads) == 0 {
		return failure(ports.ErrNotFound)
	}
	if q.RootTaskID != nil && len(reads) > 1 {
		ids := []string{}
		for _, read := range reads {
			ids = append(ids, read.source.ID)
		}
		return collision(ids)
	}

	// Merge bounded, sorted native prefixes. A native continuation must only
	// advance past groups actually consumed by this page.
	page := ports.ExecutionBoardPage{Groups: []ports.ExecutionBoardGroup{}, MissingSources: []ports.ActionItemGap{}}
	owners := []string{}
	for len(owners) < q.Limit {
		var best *boardRead
		for i := range reads {
			cur := &reads[i]
			if cur.consumed == len(cur.page.Groups) {
				continue
			}
			if best == nil || compareRoots(q.Sort, cur, best) < 0 {
				best = cur
			}
		}
		if best == nil {
			break
		}
		page.Groups = append(page.Groups, best.page.Groups[best.consumed])
		owners = append(owners, best.source.ID)
		best.consumed++
	}
	gaps := []document{}
	more := false
	for _, r := range reads {
		mergeSummary(&page, r.page)
		for _, gap := range r.page.MissingSources {
			raw, _ := json.Marshal(gap)
			var row document
			_ = decode(raw, &row)
			bindRef(row, r.source.ID)
			gaps = append(gaps, row)
		}
		more = more || r.page.NextCursor != nil || r.consumed < len(r.page.Groups)
		if r.consumed == 0 || len(problems) > 0 {
			continue
		}
		if r.consumed < len(r.page.Groups) {
			// Ask the owner to sign the shorter prefix, checking for a race
			// between the two reads. Native cursors are opaque to the join.
			prefix := maps.Clone(args)
			prefix["limit"] = int64(r.consumed)
			if after := position.After[r.source.ID]; after != "" {
				prefix["cursor"] = after
			}
			again := r.source.Reader.Read(ctx, ports.OpExecutionBoard, prefix)
			var check ports.ExecutionBoardPage
			if !again.OK || decode(again.Data, &check) != nil || check.ViewDigest != r.page.ViewDigest || len(check.Groups) != r.consumed || check.NextCursor == nil {
				return failure(ports.ErrStaleRequest)
			}
			for i, g := range check.Groups {
				if !reflect.DeepEqual(g, r.page.Groups[i]) {
					return failure(ports.ErrStaleRequest)
				}
			}
			r.page.NextCursor = check.NextCursor
		}
		if r.page.NextCursor != nil {
			position.After[r.source.ID] = *r.page.NextCursor
		} else {
			position.After[r.source.ID] = "done"
		}
	}
	if more && len(problems) == 0 {
		position.Scope = sign()
		raw, _ := json.Marshal(position)
		next := base64.RawURLEncoding.EncodeToString(raw)
		if len(next) > maxBoardCursor {
			return failure(ports.ErrUnsupportedCapability)
		}
		page.NextCursor = &next
	}
	if hideAnswers {
		for i := range page.Groups {
			hideBoardAnswers(&page.Groups[i])
		}
	}
	raw, err := json.Marshal(page)
	var out document
	if err != nil || decode(raw, &out) != nil {
		return failure(ports.ErrInternal)
	}
	groups := out["groups"].([]any)
	for i, group := range groups {
		bindGroup(group.(document), owners[i])
	}
	out["partial"], out["source_errors"], out["missing_sources"] = len(problems) != 0 || len(gaps) != 0, problems, gaps
	// The validator also changes on grant, registry and endpoint changes
	// that happen to leave the rendered card set identical.
	viewBytes, _ := json.Marshal([]any{bindings, position.Views})
	out["view_digest"] = contract.SHA256(viewBytes)
	out["sources"] = slices.Sorted(maps.Keys(bindings))
	nodes := map[string][]string{}
	for _, read := range reads {
		for _, node := range read.page.Filters.Nodes {
			nodes[string(node)] = append(nodes[string(node)], read.source.ID)
		}
	}
	out["node_sources"] = nodes
	if len(set) == 1 {
		out["task_source"] = set[0].ID
	}
	return envelope.OK(out)
}

func compareRoots(order ports.ExecutionBoardSort, a, b *boardRead) int {
	facts := func(r *boardRead) ports.ExecutionPhaseFacts {
		c := r.page.Groups[r.consumed].Root
		return ports.ExecutionPhaseFacts{ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: c.ExecutionBinding}, TaskLifecycleTimes: c.TaskLifecycleTimes}
	}
	return cmp.Or(execution.CompareBoardTasks(order, facts(a), facts(b)), cmp.Compare(a.source.ID, b.source.ID))
}

func union[T cmp.Ordered](a, b []T) []T {
	out := append(a, b...)
	slices.Sort(out)
	return slices.Compact(out)
}

func mergeSummary(out *ports.ExecutionBoardPage, page ports.ExecutionBoardPage) {
	out.AssignedCount += page.AssignedCount
	out.Filters.Projects = union(out.Filters.Projects, page.Filters.Projects)
	out.Filters.Nodes = union(out.Filters.Nodes, page.Filters.Nodes)
	out.Filters.Phases = union(out.Filters.Phases, page.Filters.Phases)
	out.Filters.Responsible = union(out.Filters.Responsible, page.Filters.Responsible)
	if page.Insights == nil {
		return
	}
	if out.Insights == nil {
		out.Insights = &ports.ExecutionBoardInsights{Matching: []ports.ExecutionInsightsBucket{}, Standalone: []ports.ExecutionInsightsBucket{}, Inbox: []ports.ExecutionInsightsBucket{}}
	}
	merge := func(dst *[]ports.ExecutionInsightsBucket, items []ports.ExecutionInsightsBucket) {
		for _, item := range items {
			i := slices.IndexFunc(*dst, func(b ports.ExecutionInsightsBucket) bool {
				return b.DisplayPhase == item.DisplayPhase && b.Responsible == item.Responsible
			})
			if i < 0 {
				*dst = append(*dst, item)
			} else {
				(*dst)[i].Count += item.Count
			}
		}
	}
	merge(&out.Insights.Matching, page.Insights.Matching)
	merge(&out.Insights.Standalone, page.Insights.Standalone)
	merge(&out.Insights.Inbox, page.Insights.Inbox)
}
