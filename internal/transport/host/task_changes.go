package host

import (
	"context"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

var _ ports.TaskBriefReader = (*LocalQueries)(nil)

type taskEventID struct {
	source string
	owner  ports.TaskID
	seq    int64
}

func parseTaskEventID(raw string) (id taskEventID, ok bool) {
	if len(raw) == 0 || len(raw) > 64 {
		return id, false
	}
	if source, rest, bound := strings.Cut(raw, ":"); bound {
		owner, sequence, found := strings.Cut(rest, ":")
		if !found || !contract.ValidID(owner, "task") || (source != "sqlite" && source != "dag" && source != "ctl") {
			return id, false
		}
		id.source, id.owner, raw = source, ports.TaskID(owner), sequence
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != raw {
		return id, false
	}
	id.seq = n
	return id, true
}

func (q *LocalQueries) taskReadsAvailable(c ports.Caller) bool {
	return q.Store != nil && q.Auth != nil && c.Authority == ports.LocalAuthority && (q.App == nil || !q.App.NodeStore)
}

func (q *LocalQueries) TaskChanges(ctx context.Context, c ports.Caller, req ports.TaskChangesRequest) (ports.TaskChanges, error) {
	out := ports.TaskChanges{Task: req.Task, Events: []ports.LifecycleEntry{}, NextCursor: req.Since}
	limit := req.Limit
	if limit == 0 {
		limit = 50
	}
	cursor, ok := parseTaskEventID(req.Since)
	if !ok || !contract.ValidID(string(req.Task), "task") || limit < 1 || limit > ports.TaskChangesMaxRows {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	batch, err := q.taskEventBatch(ctx, c, ports.OpStatus, req.Task, cursor, limit, false)
	if err != nil {
		return out, err
	}
	if batch.Gap != "" {
		out.NextCursor = ""
		out.Gap, out.ResyncRequired = &ports.TimelineGap{Reason: batch.Gap}, true
		out.Next = "ato status " + string(req.Task) + " --since 0"
		if batch.Gap == "history_unavailable" {
			out.Next = "ato status " + string(req.Task)
		}
		return out, nil
	}
	out.Events, out.HasMore = batch.Entries, batch.HasMore
	if n := len(out.Events); n != 0 {
		out.NextCursor = out.Events[n-1].EventID
	}
	return out, nil
}

func (q *LocalQueries) TaskEvent(ctx context.Context, c ports.Caller, req ports.TaskEventRequest) (ports.LifecycleEntry, error) {
	cursor, ok := parseTaskEventID(req.Event)
	if !ok || cursor.seq == 0 {
		return ports.LifecycleEntry{}, contract.Error(ports.ErrUsage, nil)
	}
	id := req.Task
	if id == "" {
		id = cursor.owner
	}
	if !contract.ValidID(string(id), "task") {
		return ports.LifecycleEntry{}, contract.Error(ports.ErrUsage, nil)
	}
	batch, err := q.taskEventBatch(ctx, c, ports.OpEvidence, id, cursor, 1, true)
	if err != nil {
		return ports.LifecycleEntry{}, err
	}
	if len(batch.Entries) == 0 {
		return ports.LifecycleEntry{}, contract.Error(ports.ErrNotFound, nil)
	}
	return batch.Entries[0], nil
}

func (q *LocalQueries) taskEventBatch(ctx context.Context, c ports.Caller, op ports.Operation, id ports.TaskID, cursor taskEventID, limit int, exact bool) (sqlite.TaskEventBatch, error) {
	if !q.taskReadsAvailable(c) {
		return sqlite.TaskEventBatch{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if cursor.source == "ctl" {
		return sqlite.TaskEventBatch{}, contract.Error(ports.ErrUsage, nil)
	}
	target := ports.TaskTarget{TaskID: id}
	b, p, member, err := q.readTarget(ctx, c, op, target, "")
	if err != nil {
		return sqlite.TaskEventBatch{}, err
	}
	if b.ID != id || b.Node != nil || b.LocalTaskID != nil {
		return sqlite.TaskEventBatch{}, contract.Error(ports.ErrNotFound, nil)
	}
	if b.Kind == ports.StandaloneTask {
		row, err := q.Store.Task(ctx, id)
		if err != nil {
			return sqlite.TaskEventBatch{}, err
		}
		if row.Origin.Kind == "cluster" || row.Origin.Kind == "cluster_host_git" || !repoMatches(row.Summary.Task.Repository, b.Repository) {
			return sqlite.TaskEventBatch{}, contract.Error(ports.ErrNotFound, nil)
		}
	}
	source, owner := "sqlite", id
	if b.Kind == ports.ParentTask || exact && cursor.source == "dag" && p != nil {
		source, owner = "dag", p.Task.ID
	}
	if cursor.source != "" && (cursor.source != source || cursor.owner != owner) {
		return sqlite.TaskEventBatch{Gap: "cursor_scope_mismatch"}, nil
	}
	selection := sqlite.TaskEventSelection{Owner: owner, Questions: q.authorize(ctx, c, ports.OpInbox, &target, nil) == nil,
		Decisions: q.authorize(ctx, c, ports.OpDecisionReceipt, &target, nil) == nil}
	var out sqlite.TaskEventBatch
	if source == "sqlite" {
		out, err = q.Store.TaskEventBatch(ctx, selection, cursor.seq, limit, exact)
	} else {
		parents, ok := q.Parent.Service.Authority.(*sqlite.Parents)
		if !ok {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		selection.Subjects = []ports.TaskID{id}
		if member == nil {
			add := func(ch ports.ChildSnapshot) {
				if q.taskReadBindingAllowed(ctx, c, op, ch.Task, nil) {
					selection.Subjects = append(selection.Subjects, ch.Task.ID)
				}
			}
			for _, ch := range p.Children {
				add(ch)
			}
			add(p.Final)
		}
		out, err = parents.TaskEventBatch(ctx, selection, cursor.seq, limit, exact)
	}
	for i := range out.Entries {
		entry := &out.Entries[i]
		if entry.RunID != nil && !contract.ValidID(string(*entry.RunID), "run") {
			entry.RunID = nil
		}
		if entry.State != "" {
			entry.State = presentation.BriefState(entry.State)
		}
		if !exact {
			entry.Facts = nil
		}
	}
	return out, err
}
