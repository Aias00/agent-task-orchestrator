package gateway

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (g *Gateway) taskSurface(ctx context.Context, caller ports.Caller, args map[string]any) (presentation.TaskSurface, error) {
	queries := g.Backend.coreQueries()
	if queries == nil {
		return presentation.TaskSurface{}, missing("TaskQueries")
	}
	target := targetFromArgs(args)
	view, err := queries.Status(ctx, caller, ports.StatusRequest{Target: target, Surface: true})
	if err != nil {
		return presentation.TaskSurface{}, err
	}
	details := args["details"] == true
	var inbox *ports.Page[ports.Question]
	_, shared := ports.ProjectEvidence(ctx, caller)
	if !boardRequest(ctx) && !shared && (details || view.Task.State == "waiting_input" || view.Task.State == "stopped" ||
		view.Parent != nil && (slices.ContainsFunc(view.Parent.Children, waitsForQuestion) || waitsForQuestion(view.Parent.Final))) {
		if err := g.surfaceAuthority(ctx, caller, ports.OpInbox, target); err == nil {
			limit := 100
			page, err := queries.Inbox(ctx, caller, ports.InboxRequest{Target: &target, Page: ports.InputPage{Limit: &limit}})
			if err != nil {
				code, recoverable := surfaceReadIssue(err)
				if !recoverable {
					return presentation.TaskSurface{}, err
				}
				page.Unavailable = []ports.InboxUnavailable{{Task: view.Task.Task.ID, Code: code}}
			}
			inbox = &page
		}
	}
	allowed := g.parentAllowed(ctx, caller)
	var personal *presentation.ParentPersonalActions
	var summary *presentation.ParentSummary
	var visibleOnly bool
	if view.Parent != nil {
		p := presentation.VisibleParent(*view.Parent, allowed)
		visibleOnly = len(p.Children) != len(view.Parent.Children)
		page := g.parentActions(ctx, caller, p.Task.ID)
		personal = presentation.PersonalActions(p, page, allowed)
		overview, display := presentation.OverviewWithSourcesAt(p, page, allowed, time.Now())
		summary = overview.Summary
		view.Parent = &display
	}
	out := presentation.TaskSurfaceProjection(view, inbox, details)
	if view.Parent != nil {
		out.AcceptanceProgress.VisibleOnly = visibleOnly
		out.Summary = summary
		out.Personal = personal
		out.AcceptanceDetail = presentation.AcceptanceDetail(*view.Parent, allowed)
	}
	g.surfaceActions(ctx, caller, &out.Task)
	timeline := func(row *presentation.TaskSurfaceRow) {
		if !shared && row.Run != nil && allowed(ports.ActionHint{Operation: ports.OpTrace, Target: ports.TaskTarget{TaskID: row.ID}}) {
			row.TimelineRun = row.Run
		}
	}
	timeline(&out.Task)
	for i := range out.Members {
		g.surfaceActions(ctx, caller, &out.Members[i])
		timeline(&out.Members[i])
	}
	if !details {
		return out, nil
	}
	if err = g.surfaceAuthority(ctx, caller, ports.OpInputList, target); err != nil {
		return presentation.TaskSurface{}, err
	}
	limit := 100 // Task material is bounded at 64 revisions.
	inputs, err := queries.InputList(ctx, caller, ports.InputListRequest{Target: target, Page: ports.InputPage{Limit: &limit}})
	if err != nil {
		return presentation.TaskSurface{}, err
	}
	out.Details = &presentation.TaskDetails{
		Inputs:   make([]presentation.StoredInput, 0, len(inputs.Items)),
		Receipts: []presentation.TaskInputReceipt{},
	}
	for _, in := range inputs.Items {
		if in.TaskID != out.Task.ID {
			return presentation.TaskSurface{}, &ports.APIError{Code: ports.ErrBindingChanged}
		}
		out.Details.Inputs = append(out.Details.Inputs, presentation.StoredInput{
			ID: in.ID, Withdraws: in.Withdraws, Supersedes: in.Supersedes, Revision: in.Revision, Actor: in.Actor, At: in.At, Digest: in.Digest,
		})
	}
	if out.Task.Inputs != nil || inputs.StoredRevision > 0 {
		if out.Task.Inputs == nil {
			out.Task.Inputs = &presentation.TaskInputSummary{}
		}
		out.Task.Inputs.Stored = inputs.StoredRevision
		coverage := out.Task.Inputs.Covered
		out.Task.Inputs.Pending = inputs.StoredRevision > 0 && (coverage == nil || coverage.Revision < inputs.StoredRevision)
	}
	if out.Task.Kind == ports.ParentTask || inputs.StoredRevision == 0 {
		return out, nil
	}
	if err = g.surfaceAuthority(ctx, caller, ports.OpTrace, target); err != nil {
		return presentation.TaskSurface{}, err
	}
	cursor, _ := args["cursor"].(int64)
	pos := ports.EventID(cursor)
	// Bound the work for sparse histories, with a continuation even when
	// this group of pages contains no input events.
	for range 5 {
		trace, err := queries.Trace(ctx, caller, ports.TraceRequest{Target: target, Cursor: &pos, InputReceipts: true})
		if err != nil {
			if code, ok := surfaceReadIssue(err); ok {
				out.Details.HistoryIssue = code
				return out, nil
			}
			return presentation.TaskSurface{}, err
		}
		row := out.Task
		if !record.Equal(trace.RunID, row.Run) {
			// The task can resume between the status and trace reads. Keep
			// exact receipt bindings without claiming a current run.
			row.Run = nil
		}
		out.Details.Receipts = append(out.Details.Receipts, presentation.InputReceipts(row, trace.Events, inputs.StoredRevision)...)
		if !trace.HasMore {
			out.Details.NextCursor = nil
			break
		}
		if trace.NextCursor == nil || *trace.NextCursor <= pos {
			return presentation.TaskSurface{}, &ports.APIError{Code: ports.ErrStateCorrupt}
		}
		pos = *trace.NextCursor
		out.Details.NextCursor = trace.NextCursor
	}
	return out, nil
}

func waitsForQuestion(member ports.ChildSnapshot) bool {
	return member.State == "waiting_input" || member.State == "stopped"
}

func (g *Gateway) surfaceActions(ctx context.Context, caller ports.Caller, row *presentation.TaskSurfaceRow) {
	row.Actions = slices.DeleteFunc(row.Actions, func(action presentation.TaskSurfaceAction) bool {
		var op ports.Operation
		switch action.Name {
		case "answer":
			if len(row.Questions) == 0 {
				return true
			}
			op = ports.OpAnswer
		case "inspect_inbox":
			op = ports.OpInbox
		case "inspect_evidence":
			op = ports.OpEvidence
		case "inspect_node":
			return false
		default:
			op = ports.Operation(action.Name)
		}
		return g.surfaceAuthority(ctx, caller, op, ports.TaskTarget{TaskID: action.Task}) != nil
	})
}

func (g *Gateway) surfaceAuthority(ctx context.Context, caller ports.Caller, operation ports.Operation, target ports.TaskTarget) error {
	if p, ok := auth.PrincipalFromContext(ctx); ok && !p.HasScope(operation) {
		return &ports.APIError{Code: ports.ErrForbidden}
	}
	if g.Backend.Authorizer == nil {
		return missing("Authorizer")
	}
	_, err := g.Backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: operation, Task: &target})
	return err
}

func surfaceReadIssue(err error) (ports.ErrorCode, bool) {
	var api *ports.APIError
	if errors.As(err, &api) {
		switch api.Code {
		case ports.ErrNodeUnavailable, ports.ErrNodeTimeout, ports.ErrNodeProtocolError, ports.ErrNodeIdentityMismatch,
			ports.ErrNodeAuthRequired, ports.ErrUnsupportedVersion, ports.ErrClusterUnavailable, ports.ErrNotFound,
			ports.ErrBindingChanged, ports.ErrTaskControlUnsupported:
			return api.Code, true
		}
	}
	return "", false
}
