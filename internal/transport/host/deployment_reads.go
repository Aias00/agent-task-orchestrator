package host

import (
	"context"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// The brief is derived exclusively from authorized controller pages. An
// observation can report state, but it does not attest live worker activity.
func (q deploymentQueries) TaskBrief(ctx context.Context, c ports.Caller, req ports.TaskBriefRequest) (ports.TaskBrief, error) {
	out, limit, err := briefParameters(req)
	if err != nil {
		return out, err
	}
	page := ports.ListRequest{Repo: req.Repo}
	if req.LocalRepoPath != nil {
		if q.original != auth.LocalCaller() || req.Repo != nil {
			return out, contract.Error(ports.ErrUsage, nil)
		}
		r, err := q.local.App.ResolveRepository(ctx, *req.LocalRepoPath)
		if err != nil {
			return out, err
		}
		page.LocalRepository, page.Node = &r, new(q.LocalSite.Binding.Node)
	}
	var candidates []briefCandidate
	for {
		rows, err := q.Service.List(ctx, c, page)
		if err != nil {
			return out, err
		}
		for _, row := range rows.Tasks {
			if row.Task.ParentID != nil {
				continue
			}
			target := ports.TaskTarget{TaskID: row.Task.ID}
			if _, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpStatus, Task: &target}); err != nil {
				if ports.Is(err, ports.ErrNotFound) {
					continue
				}
				return out, err
			}
			_, inboxErr := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpInbox, Task: &target})
			var reason ports.ErrorCode
			if row.Blocker != nil {
				reason = *row.Blocker
			}
			item := briefRow(row.Task.ID, string(row.State), reason, false, inboxErr == nil)
			candidates = append(candidates, briefCandidate{row: item, updated: row.Updated})
		}
		if len(candidates) >= briefDiscoveryLimit || rows.NextCursor == nil {
			out.Partial = rows.HasMore || len(candidates) > briefDiscoveryLimit
			break
		}
		page.Cursor = rows.NextCursor
	}
	candidates = candidates[:min(briefDiscoveryLimit, len(candidates))]
	out.Considered = len(candidates)
	return projectBrief(out, candidates, limit, req.Expand, nil)
}

// Event cursors are scoped to the requested task. Local execution offsets and
// ambiguous legacy IDs must never be reinterpreted as controller offsets.
func (q deploymentQueries) TaskChanges(ctx context.Context, c ports.Caller, r ports.TaskChangesRequest) (ports.TaskChanges, error) {
	out := ports.TaskChanges{Task: r.Task, Events: []ports.LifecycleEntry{}, NextCursor: r.Since}
	limit := r.Limit
	if limit == 0 {
		limit = 50
	}
	from, ok := parseTaskEventID(r.Since)
	if !ok || !contract.ValidID(string(r.Task), "task") || limit < 1 || limit > ports.TaskChangesMaxRows {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if r.Since != "0" && (from.source != "ctl" || from.owner != r.Task) {
		if _, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: r.Task}}); err != nil {
			return out, err
		}
		out.Gap = &ports.TimelineGap{Reason: "cursor_scope_mismatch"}
		out.ResyncRequired = true
		out.NextCursor = ""
		out.Next = "ato status " + string(r.Task) + " --since 0"
		return out, nil
	}
	part, err := q.commandEvents(ctx, c, r.Task, from.seq, limit)
	if err != nil {
		return out, err
	}
	out.Events, out.HasMore = part.Entries, part.Next != nil
	if n := len(out.Events); n != 0 {
		out.NextCursor = out.Events[n-1].EventID
	}
	if part.Next != nil {
		out.NextCursor = commandCursor(r.Task, *part.Next)
	}
	for i := range out.Events {
		out.Events[i].Facts = nil
	}
	return out, nil
}

func commandCursor(id ports.TaskID, index int64) string {
	return "ctl:" + string(id) + ":" + strconv.FormatInt(index, 10)
}

func (q deploymentQueries) commandEvents(ctx context.Context, c ports.Caller, id ports.TaskID, start int64, limit int) (ports.LifecyclePage, error) {
	v, err := q.Service.Lifecycle(ctx, c, ports.LifecycleRequest{TaskID: id, Source: "commands", Cursor: start, Limit: limit})
	if err != nil {
		return ports.LifecyclePage{}, err
	}
	page := v.Sources["commands"]
	for i := range page.Entries {
		page.Entries[i].EventID = commandCursor(id, page.Entries[i].Cursor)
	}
	return page, nil
}

func (q deploymentQueries) TaskEvent(ctx context.Context, c ports.Caller, r ports.TaskEventRequest) (ports.LifecycleEntry, error) {
	var empty ports.LifecycleEntry
	event, ok := parseTaskEventID(r.Event)
	if !ok || event.seq == 0 || event.source != "ctl" || r.Task != "" && event.owner != r.Task {
		return empty, contract.Error(ports.ErrUsage, nil)
	}
	if _, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpEvidence, Task: &ports.TaskTarget{TaskID: event.owner}}); err != nil {
		return empty, err
	}
	page, err := q.commandEvents(ctx, c, event.owner, event.seq-1, 1)
	if err != nil {
		return empty, err
	}
	if len(page.Entries) != 1 || page.Entries[0].EventID != r.Event {
		return empty, contract.Error(ports.ErrNotFound, nil)
	}
	return page.Entries[0], nil
}
