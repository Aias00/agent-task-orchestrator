package node

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

type commandLookup func(context.Context, ports.TaskLease, ports.NodeBinding, ports.CommandID) (ports.CommandRecord, error)

func (h *Handler) legacyApply(ctx context.Context, args map[string]any, apply bool) (any, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	expected := 3
	if apply {
		expected++
	}
	if len(args) != expected {
		return nil, bad
	}
	task, ok := args["task_id"].(string)
	if !ok || !contract.ValidID(task, "task") {
		return nil, bad
	}
	owner, ok := args["owner_id"].(string)
	if !ok || len(owner) == 0 || len(owner) > 128 {
		return nil, bad
	}
	num, ok := args["epoch"].(json.Number)
	if !ok {
		return nil, bad
	}
	epoch, err := num.Int64()
	if err != nil || epoch < 1 {
		return nil, bad
	}
	b := h.Binding
	if b.Instance == "" {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	lease := ports.TaskLease{TaskID: ports.TaskID(task), Owner: ports.OwnerID(owner), Epoch: ports.Epoch(epoch)}
	if !apply {
		v, err := h.Node.Reconcile(ctx, b, lease)
		if err != nil {
			return nil, err
		}
		return legacyStatus(v, lease.TaskID), nil
	}
	id, ok := args["command_id"].(string)
	if !ok || !contract.ValidID(id, "command") {
		return nil, bad
	}
	if h.LookupCommand == nil {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	command, err := h.LookupCommand(ctx, lease, b, ports.CommandID(id))
	if err != nil {
		return nil, err
	}
	switch command.State {
	case ports.CommandAcknowledged, ports.CommandFailed, ports.CommandSuperseded:
	default:
		command, err = h.Node.Apply(ctx, b, ports.LeaseCommand{Lease: lease, Command: command.ID, Node: b, Version: command.Version})
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"command_id": command.ID, "state": command.State, "result": command.Result}, nil
}

func legacyStatus(view ports.StatusView, task ports.TaskID) map[string]any {
	doc := presentation.New().Status(view)
	doc["task_id"] = task
	// The old scheduler reads execution from the existing node snapshot.
	if len(view.Document) > 0 {
		var wire struct {
			Execution map[string]any `json:"execution"`
		}
		if json.Unmarshal(view.Document, &wire) == nil && wire.Execution != nil {
			doc["execution"] = wire.Execution
		}
	}
	return doc
}

func (h *Handler) legacyEvidence(ctx context.Context, args map[string]any) (any, error) {
	task, ok := args["task_id"].(string)
	op, opOK := args["operation"].(string)
	params, paramOK := args["arguments"].(map[string]any)
	if len(args) != 3 || !ok || !contract.ValidID(task, "task") || !opOK || !paramOK || h.Binding.Instance == "" {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	if _, exists := params["task_id"]; exists {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	params["task_id"] = task
	operation := ports.Operation(op)
	normalized, err := validate.Arguments(operation, params)
	if err != nil {
		return nil, err
	}
	target := ports.TaskTarget{TaskID: ports.TaskID(task)}
	req := ports.NodeEvidenceRequest{TaskID: target.TaskID, Operation: operation}
	if _, exists := normalized["child_task_id"]; exists {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	history, _ := normalized["check_history"].(bool)
	stat, _ := normalized["stat"].(bool)
	var page ports.InputPage
	if cursor, ok := normalized["cursor"].(int64); ok {
		page.Cursor = &cursor
	}
	if limit, ok := normalized["limit"].(int64); ok {
		value := int(limit)
		page.Limit = &value
	}
	switch operation {
	case ports.OpStatus:
		req.Status = &ports.StatusRequest{Target: target, CheckHistory: history}
	case ports.OpDiff:
		req.Diff = &ports.DiffRequest{Target: target, Stat: stat}
	case ports.OpTrace:
		r := ports.TraceRequest{Target: target, Limit: page.Limit}
		if page.Cursor != nil {
			c := ports.EventID(*page.Cursor)
			r.Cursor = &c
		}
		req.Trace = &r
	case ports.OpReviews:
		r := ports.ReviewsRequest{Target: target, Page: page}
		if id, ok := normalized["group_id"].(int64); ok {
			r.GroupID = &id
		}
		if id, ok := normalized["review_id"].(int64); ok {
			r.ReviewID = &id
		}
		if member, ok := normalized["member_id"].(string); ok {
			r.MemberID = &member
		}
		if section, ok := normalized["section"].(string); ok {
			v := ports.ReviewSection(section)
			r.Section = &v
		}
		req.Reviews = &r
	case ports.OpInbox:
		req.Inbox = &ports.InboxRequest{Target: &target, Page: page}
	case ports.OpEvidence:
		r := ports.EvidenceRequest{Target: target, Cursor: page.Cursor, Limit: page.Limit, Stat: stat, CheckHistory: history}
		if section, ok := normalized["section"].(string); ok {
			v := ports.EvidenceSection(section)
			r.Section = &v
		}
		req.Evidence = &r
	case ports.OpArtifact:
	case ports.OpArtifactRead:
		id, _ := normalized["artifact_id"].(string)
		offset, _ := normalized["offset"].(int64)
		req.Artifact = &ports.ArtifactReadRequest{TaskID: target.TaskID, ArtifactID: ports.SHA256(id), Offset: offset}
	default:
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	out, err := h.Node.Evidence(ctx, h.Binding, req)
	if err != nil {
		return nil, err
	}
	p := presentation.New()
	switch {
	case out.Status != nil:
		return legacyStatus(*out.Status, target.TaskID), nil
	case out.Diff != nil:
		doc := p.Diff(*out.Diff, target.TaskID)
		if !stat {
			doc["patch"] = string(out.Diff.Patch)
		}
		return doc, nil
	case out.Trace != nil:
		doc := p.Trace(*out.Trace)
		doc["task_id"] = target.TaskID
		return doc, nil
	case out.Reviews != nil:
		doc := p.Reviews(*out.Reviews)
		doc["task_id"] = target.TaskID
		return doc, nil
	case out.Inbox != nil:
		return p.InboxPage(*out.Inbox), nil
	case out.Evidence != nil:
		return p.Evidence(*out.Evidence), nil
	case out.Artifact != nil:
		return out.Artifact.Document, nil
	case out.Chunk != nil:
		return map[string]any{"artifact_id": out.Chunk.Manifest.ID, "offset": out.Chunk.Offset,
			"data_base64": out.Chunk.Data, "next_offset": out.Chunk.NextOffset, "chunk_sha256": out.Chunk.ChunkSHA}, nil
	}
	return nil, contract.Error(ports.ErrNodeProtocolError, nil)
}
