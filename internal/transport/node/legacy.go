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
		// The v1 scheduler relies on the node to persist the fenced
		// observation. The typed v2 scheduler settles its own observation.
		if h.ReconcileLegacy == nil {
			return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
		}
		v, err := h.ReconcileLegacy(ctx, b, lease)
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
			Execution *struct {
				State         string       `json:"state"`
				RunID         *ports.RunID `json:"run_id"`
				Verified      bool         `json:"verified"`
				StopRequested bool         `json:"stop_requested"`
			} `json:"execution"`
		}
		if json.Unmarshal(view.Document, &wire) == nil && wire.Execution != nil {
			state := wire.Execution.State
			if state == "running" {
				state = "active"
			}
			doc["execution"] = map[string]any{
				"state": state, "run_id": wire.Execution.RunID, "verified": wire.Execution.Verified,
				"stop_requested": wire.Execution.StopRequested, "execution_policy": ports.ObserverOnly,
				"execution_deadline": nil,
			}
			doc["local_task_id"] = view.Task.Task.ID
			doc["execution_deadline"] = nil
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
		req.Status = &ports.StatusRequest{Target: target, CheckHistory: history, IncludeRecovery: true}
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
		return p.TraceForTask(*out.Trace, target.TaskID), nil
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
			"data_base64": out.Chunk.Data, "next_offset": out.Chunk.NextOffset, "chunk_sha256": out.Chunk.ChunkSHA,
			"manifest": out.Chunk.Manifest.Document, "manifest_sha256": out.Chunk.Manifest.ID}, nil
	}
	return nil, contract.Error(ports.ErrNodeProtocolError, nil)
}

func (h *Handler) legacyParent(ctx context.Context, args map[string]any, op string) (any, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	id, idOK := args["workflow_id"].(string)
	name, nameOK := args["name"].(string)
	if !idOK || !contract.ValidID(id, "task") || !nameOK || (name != "__final__" && !contract.ValidToken(name)) {
		return nil, bad
	}
	read := op == "workflow_query" || op == "workflow_bundle_read" || op == "workflow_bundle_status" || op == "workflow_evidence"
	var payload map[string]any
	for k, v := range args {
		switch k {
		case "workflow_id", "name":
		case "payload":
			var ok bool
			payload, ok = v.(map[string]any)
			if !ok {
				return nil, bad
			}
		case "owner_id", "fence", "control_epoch":
			if read {
				return nil, bad
			}
		default:
			return nil, bad
		}
	}
	var control *ports.ParentFence
	if !read {
		owner, ownerOK := args["owner_id"].(string)
		fence, fenceOK := legacyCounter(args["fence"])
		epoch, epochOK := legacyCounter(args["control_epoch"])
		if !ownerOK || owner == "" || len(owner) > 128 || !fenceOK || fence < 1 || !epochOK {
			return nil, bad
		}
		control = &ports.ParentFence{ParentID: ports.TaskID(id), ChildName: name, Owner: ports.OwnerID(owner), Fence: ports.Epoch(fence), ControlEpoch: ports.Epoch(epoch)}
	}
	if h.LegacyParent == nil || h.Binding.Instance == "" {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	return h.LegacyParent(ctx, h.Binding, ports.TaskID(id), name, control, op, payload)
}

func legacyCounter(value any) (int64, bool) {
	num, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	n, err := num.Int64()
	return n, err == nil && n >= 0
}

func (h *Handler) legacyValidateParent(ctx context.Context, binding ports.NodeBinding, args map[string]any) (any, error) {
	repo, repoOK := args["repo"].(string)
	raw, specOK := args["spec"].(map[string]any)
	if len(args) != 2 || !repoOK || !specOK {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	base, _ := raw["base_ref"].(string)
	if !contract.ValidOID(ports.GitOID(base)) {
		return nil, contract.Error(ports.ErrInvalidSpec, nil)
	}
	doc, err := json.Marshal(raw)
	if err != nil {
		return nil, contract.Error(ports.ErrInvalidJSON, nil)
	}
	out, err := h.Node.ValidateParent(ctx, binding, ports.SpecSource{RepoAlias: ports.RepoAlias(repo), RawSpec: doc})
	if err != nil {
		return nil, err
	}
	if out.Definition.Spec.Base != ports.GitOID(base) || out.Runtime.Declaration.Policy != ports.ObserverOnly {
		return nil, contract.Error(ports.ErrRuntimeHandoverIncompatible, nil)
	}
	return map[string]any{
		"document": out.Definition.Document,
		"binding":  map[string]any{"root": out.Repository.Root, "key": out.Repository.Key},
		"capabilities": map[string]any{
			"protocol": ProtocolVersion,
			"runtime":  map[string]any{"execution_policy": out.Runtime.Declaration.Policy},
			"parent_tasks": map[string]any{"schema_version": 1, "bundle_format": "ato-parent-task-bundle-v1",
				"max_bundle_bytes": 32 << 20, "chunk_bytes": 192 << 10, "explicit_placement": true, "final_verifier": true},
		},
	}, nil
}
