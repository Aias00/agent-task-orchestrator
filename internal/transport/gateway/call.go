package gateway

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// Call executes one catalog operation for a caller with shallow-validated arguments.
func (g *Gateway) Call(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) envelope.Result {
	meta, ok := catalog.LocalOperations[op]
	if !ok {
		return envelope.Fail(ports.ErrNotFound, "", nil)
	}
	validateArgs := validate.Arguments
	if caller == auth.LocalCaller() {
		validateArgs = validate.LocalCLIArguments
	} else if caller.Authority == ports.ClusterAuthority {
		validateArgs = validate.ClusterArguments
	}
	normalized, err := validateArgs(op, args)
	if err != nil {
		return envelope.FromError(err)
	}
	if caller.Origin != ports.OriginCLI {
		if p, ok := auth.PrincipalFromContext(ctx); ok && !p.HasScope(op) {
			return envelope.Fail(ports.ErrForbidden, "", nil)
		}
	}
	if g.Backend.Authorizer != nil {
		req := ports.AuthorityRequest{Caller: caller, Operation: op}
		if tid, ok := normalized["task_id"].(string); ok {
			t := ports.TaskID(tid)
			req.Task = &ports.TaskTarget{TaskID: t}
			if child, ok := normalized["child_task_id"].(string); ok {
				c := ports.TaskID(child)
				req.Task.ChildTaskID = &c
			}
		}
		if repo, ok := normalized["repo"].(string); ok {
			r := ports.RepoAlias(repo)
			req.Repo = &r
		}
		if _, err := g.Backend.Authorizer.Authorize(ctx, req); err != nil {
			return envelope.FromError(err)
		}
	}
	if catalog.Mutations[op] && caller.Origin != ports.OriginCLI {
		if _, ok := normalized["request_id"]; !ok {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
	}
	data, err := g.dispatch(ctx, caller, op, meta, normalized)
	if err != nil {
		return envelope.FromError(err)
	}
	return marshalData(data)
}

func marshalData(data any) envelope.Result {
	if data == nil {
		return envelope.OK(map[string]any{})
	}
	switch v := data.(type) {
	case json.RawMessage:
		return envelope.OKBytes(v)
	default:
		return envelope.OK(data)
	}
}

func (g *Gateway) dispatch(ctx context.Context, caller ports.Caller, op ports.Operation, meta catalog.OperationMeta, args map[string]any) (any, error) {
	switch op {
	case ports.OpRuntimeStatus:
		if g.Backend.Queries == nil {
			return nil, missing("TaskQueries")
		}
		return g.Backend.Queries.RuntimeStatus(ctx, caller)
	case ports.OpRuntimeDrain:
		if g.Backend.Commands == nil {
			return nil, missing("TaskCommands")
		}
		mode := ports.Drain
		if args["mode"] == "open" {
			mode = ports.Open
		}
		var key *ports.RequestKey
		if k, ok := args["request_id"].(string); ok {
			kk := ports.RequestKey(k)
			key = &kk
		}
		return g.Backend.Commands.SetDrain(ctx, caller, ports.DrainRequest{Key: key, Mode: mode})
	case ports.OpRepositories:
		if g.Backend.Queries == nil {
			return nil, missing("TaskQueries")
		}
		repos, err := g.Backend.Queries.Repositories(ctx, caller)
		if err != nil {
			return nil, err
		}
		aliases := make([]map[string]string, 0, len(repos))
		for _, a := range repos {
			aliases = append(aliases, map[string]string{"alias": string(a)})
		}
		return map[string]any{"repositories": aliases}, nil
	case ports.OpValidate:
		if g.Backend.Queries == nil || g.Backend.Codec == nil {
			return nil, missing("TaskQueries/ContractCodec")
		}
		repo := ports.RepoAlias(args["repo"].(string))
		spec, _ := json.Marshal(args["spec"])
		receipt, err := g.Backend.Queries.Validate(ctx, caller, sourceFromArgs(repo, spec, args))
		return receipt.Preview, err
	case ports.OpSubmit:
		if g.Backend.Commands == nil {
			return nil, missing("TaskCommands")
		}
		repo := ports.RepoAlias(args["repo"].(string))
		spec, _ := json.Marshal(args["spec"])
		key := ports.RequestKey(args["request_id"].(string))
		req := ports.SubmitRequest{SpecSource: sourceFromArgs(repo, spec, args), Key: &key}
		if caller.Origin == ports.OriginCLI {
			if fg, ok := args["foreground"].(bool); ok {
				req.Foreground = fg
			}
		}
		receipt, err := g.Backend.Commands.Submit(ctx, caller, req)
		return presentation.Submission(receipt), err
	case ports.OpList:
		if g.Backend.Queries == nil {
			return nil, missing("TaskQueries")
		}
		req := ports.ListRequest{}
		if v, ok := args["repo"].(string); ok {
			r := ports.RepoAlias(v)
			req.Repo = &r
		}
		if v, ok := args["local_repo_path"].(string); ok {
			req.LocalRepoPath = &v
		}
		if v, ok := args["parent_task_id"].(string); ok {
			t := ports.TaskID(v)
			req.ParentTaskID = &t
		}
		if v, ok := args["cursor"].(string); ok {
			t := ports.TaskID(v)
			req.Cursor = &t
		}
		if v, ok := args["limit"].(int64); ok {
			n := int(v)
			req.Limit = &n
		}
		list, err := g.Backend.Queries.List(ctx, caller, req)
		if err != nil {
			return nil, err
		}
		return g.presentList(list), nil
	case ports.OpStatus:
		return g.queryStatus(ctx, caller, args)
	case ports.OpDiff:
		return g.queryDiff(ctx, caller, args)
	case ports.OpTrace:
		return g.queryTrace(ctx, caller, args)
	case ports.OpReviews:
		return g.queryReviews(ctx, caller, args)
	case ports.OpEvidence:
		return g.queryEvidence(ctx, caller, args)
	case ports.OpInputList:
		return g.queryInputList(ctx, caller, args)
	case ports.OpReceipts:
		return g.queryReceipts(ctx, caller, args)
	case ports.OpInbox:
		return g.queryInbox(ctx, caller, args)
	case ports.OpNodes:
		if g.Backend.Queries == nil {
			return nil, missing("TaskQueries")
		}
		nodes, err := g.Backend.Queries.Nodes(ctx, caller)
		if err != nil {
			return nil, err
		}
		return g.presentNodes(nodes), nil
	case ports.OpBinding:
		if g.Backend.Queries == nil {
			return nil, missing("TaskQueries")
		}
		b, err := g.Backend.Queries.Binding(ctx, caller, ports.TaskID(args["task_id"].(string)))
		if err != nil {
			return nil, err
		}
		return g.presentBinding(b), nil
	case ports.OpArtifact:
		if g.Backend.Queries == nil {
			return nil, missing("TaskQueries")
		}
		return g.Backend.Queries.Artifact(ctx, caller, ports.TaskID(args["task_id"].(string)))
	case ports.OpArtifactRead:
		if g.Backend.Queries == nil {
			return nil, missing("TaskQueries")
		}
		aid, _ := args["artifact_id"].(string)
		return g.Backend.Queries.ArtifactRead(ctx, caller, ports.ArtifactReadRequest{
			TaskID:     ports.TaskID(args["task_id"].(string)),
			ArtifactID: ports.SHA256(aid),
			Offset:     offsetFromArgs(args),
		})
	case ports.OpStop:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			return c.Stop(ctx, caller, mutationFromArgs(args))
		})
	case ports.OpResume:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			req := ports.ResumeRequest{Mutation: mutationFromArgs(args)}
			if v, ok := args["foreground"].(bool); ok {
				req.Foreground = v
			}
			if v, ok := args["timeout_seconds"].(int64); ok {
				req.LegacyTimeoutSeconds = &v
			}
			return c.Resume(ctx, caller, req)
		})
	case ports.OpRecover:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			return c.Recover(ctx, caller, ports.RecoverRequest{
				Mutation:       mutationFromArgs(args),
				RunID:          ports.RunID(args["run_id"].(string)),
				RecoveryToken:  ports.SHA256(args["recovery_token"].(string)),
				EvidenceSHA256: ports.SHA256(args["evidence_sha256"].(string)),
			})
		})
	case ports.OpInputAdd:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			req := ports.InputAddRequest{
				Mutation: mutationFromArgs(args),
				Text:     args["text"].(string),
			}
			if raw, ok := args["materials"]; ok {
				refs, err := materialRefs(raw)
				if err != nil {
					return nil, err
				}
				req.Materials = refs
			}
			if raw, ok := args["source_ref"]; ok {
				doc, err := contract.Encode(raw)
				if err != nil {
					return nil, err
				}
				req.SourceRef, err = contract.ValidateSourceReference(doc)
				if err != nil {
					return nil, err
				}
			}
			return c.InputAdd(ctx, caller, req)
		})
	case ports.OpReceiptAck:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			cursor := args["cursor"].(int64)
			return c.ReceiptAck(ctx, caller, ports.ReceiptAckRequest{
				ParentID:  ports.TaskID(args["task_id"].(string)),
				Key:       ports.RequestKey(args["request_id"].(string)),
				Consumer:  args["consumer"].(string),
				Cursor:    cursor,
				ReceiptID: args["receipt_id"].(string),
			})
		})
	case ports.OpAnswer:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			return c.Answer(ctx, caller, ports.AnswerRequest{
				Mutation:   mutationFromArgs(args),
				QuestionID: ports.RequestID(args["question_id"].(string)),
				Answer:     args["answer"].(string),
			})
		})
	case ports.OpAccept:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			req := ports.AcceptRequest{Mutation: mutationFromArgs(args)}
			if product, ok := args["product_id"].(string); ok {
				req.Binding = &ports.AcceptanceBinding{ProductID: ports.ProductID(product), RunID: ports.RunID(args["run_id"].(string)),
					Generation: ports.Generation(args["generation"].(int64)), InputSHA256: ports.SHA256(args["input_sha256"].(string))}
				if note, ok := args["evidence"].(string); ok {
					req.Note = []byte(note)
				}
			}
			return c.Accept(ctx, caller, req)
		})
	case ports.OpResolve:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			return c.Resolve(ctx, caller, ports.ResolveRequest{
				Mutation: mutationFromArgs(args),
				Commit:   ports.GitOID(args["commit"].(string)),
			})
		})
	default:
		_ = meta
		return nil, &ports.APIError{Code: ports.ErrNotFound}
	}
}

func materialRefs(raw any) ([]ports.MaterialRef, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	items, ok := raw.([]any)
	if !ok || len(items) > 8 {
		return nil, bad
	}
	refs := make([]ports.MaterialRef, 0, len(items))
	for _, item := range items {
		fields, ok := item.(map[string]any)
		if !ok || len(fields) == 0 {
			return nil, bad
		}
		var ref ports.MaterialRef
		for key, value := range fields {
			text, ok := value.(string)
			if !ok {
				return nil, bad
			}
			switch key {
			case "path":
				ref.Path = &text
			case "commit":
				oid := ports.GitOID(text)
				ref.Commit = &oid
			default:
				return nil, bad
			}
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func missing(name string) error {
	return &ports.APIError{Code: ports.ErrInternal, Message: "Backend " + name + " is not wired."}
}

func mutationFromArgs(args map[string]any) ports.Mutation {
	m := ports.Mutation{Target: targetFromArgs(args)}
	if rid, ok := args["request_id"].(string); ok {
		k := ports.RequestKey(rid)
		m.Key = &k
	}
	return m
}

type commandFunc func(ports.TaskCommands) (any, error)

func (g *Gateway) controlMutation(ctx context.Context, caller ports.Caller, fn commandFunc) (any, error) {
	if g.Backend.Commands == nil {
		return nil, missing("TaskCommands")
	}
	return fn(g.Backend.Commands)
}

func targetFromArgs(args map[string]any) ports.TaskTarget {
	id, _ := args["task_id"].(string)
	t := ports.TaskTarget{TaskID: ports.TaskID(id)}
	if child, ok := args["child_task_id"].(string); ok {
		c := ports.TaskID(child)
		t.ChildTaskID = &c
	}
	return t
}

func (g *Gateway) queryStatus(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	req := ports.StatusRequest{Target: targetFromArgs(args)}
	if v, ok := args["check_history"].(bool); ok {
		req.CheckHistory = v
	}
	req.Overview, _ = args["overview"].(bool)
	if v, ok := args["command_cursor"].(int64); ok {
		req.Commands.Cursor = &v
	}
	if v, ok := args["command_limit"].(int64); ok {
		n := int(v)
		req.Commands.Limit = &n
	}
	if req.Overview && req.Target.ChildTaskID != nil {
		return nil, contract.ErrorDetail(ports.ErrUsage, nil, "Overview requires a parent task ID.")
	}
	view, err := g.Backend.Queries.Status(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	if req.Overview {
		if view.Parent == nil || view.Parent.Task.ID != req.Target.TaskID {
			return nil, contract.ErrorDetail(ports.ErrUsage, nil, "Overview requires a parent task ID.")
		}
		allowed := func(action ports.ActionHint) bool {
			if principal, ok := auth.PrincipalFromContext(ctx); ok && !principal.HasScope(action.Operation) {
				return false
			}
			if g.Backend.Authorizer == nil {
				return caller == auth.LocalCaller()
			}
			_, err := g.Backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{
				Caller: caller, Operation: action.Operation, Task: &action.Target,
			})
			return err == nil
		}
		return presentation.Overview(*view.Parent, allowed), nil
	}
	return g.presentStatus(view), nil
}

func (g *Gateway) queryDiff(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	req := ports.DiffRequest{Target: targetFromArgs(args)}
	if v, ok := args["stat"].(bool); ok {
		req.Stat = v
	}
	view, err := g.Backend.Queries.Diff(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return g.presentDiff(view, req.Target.TaskID), nil
}

func (g *Gateway) queryTrace(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	req := ports.TraceRequest{Target: targetFromArgs(args)}
	if v, ok := args["cursor"].(int64); ok {
		c := ports.EventID(v)
		req.Cursor = &c
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		req.Limit = &n
	}
	view, err := g.Backend.Queries.Trace(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return g.presentTrace(view), nil
}

func (g *Gateway) queryReviews(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	req := ports.ReviewsRequest{Target: targetFromArgs(args)}
	if v, ok := args["group_id"].(int64); ok {
		req.GroupID = &v
	}
	if v, ok := args["review_id"].(int64); ok {
		req.ReviewID = &v
	}
	if v, ok := args["member_id"].(string); ok {
		req.MemberID = &v
	}
	if v, ok := args["section"].(string); ok {
		s := ports.ReviewSection(v)
		req.Section = &s
	}
	if v, ok := args["cursor"].(int64); ok {
		req.Page.Cursor = &v
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		req.Page.Limit = &n
	}
	page, err := g.Backend.Queries.Reviews(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return g.presentReviews(page, req), nil
}

func (g *Gateway) queryEvidence(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	req := ports.EvidenceRequest{Target: targetFromArgs(args)}
	if v, ok := args["section"].(string); ok {
		s := ports.EvidenceSection(v)
		req.Section = &s
	}
	if v, ok := args["cursor"].(int64); ok {
		req.Cursor = &v
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		req.Limit = &n
	}
	if v, ok := args["stat"].(bool); ok {
		req.Stat = v
	}
	if v, ok := args["check_history"].(bool); ok {
		req.CheckHistory = v
	}
	if v, ok := args["group_id"].(int64); ok {
		req.GroupID = &v
	}
	if v, ok := args["review_id"].(int64); ok {
		req.ReviewID = &v
	}
	if v, ok := args["member_id"].(string); ok {
		req.MemberID = &v
	}
	if v, ok := args["review_section"].(string); ok {
		section := ports.ReviewSection(v)
		req.ReviewSection = &section
	}
	view, err := g.Backend.Queries.Evidence(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return g.presentEvidence(view), nil
}

func (g *Gateway) queryInputList(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	req := ports.InputListRequest{Target: targetFromArgs(args)}
	if v, ok := args["cursor"].(int64); ok {
		req.Page.Cursor = &v
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		req.Page.Limit = &n
	}
	view, err := g.Backend.Queries.InputList(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return g.presentInputList(view), nil
}

func (g *Gateway) queryReceipts(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	req := ports.ReceiptsRequest{
		ParentID: ports.TaskID(args["task_id"].(string)),
		Consumer: args["consumer"].(string),
	}
	if v, ok := args["cursor"].(int64); ok {
		req.Page.Cursor = &v
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		req.Page.Limit = &n
	}
	view, err := g.Backend.Queries.Receipts(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return g.presentReceipts(view), nil
}

func (g *Gateway) queryInbox(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.Queries == nil {
		return nil, missing("TaskQueries")
	}
	var req ports.InboxRequest
	if id, ok := args["task_id"].(string); ok {
		req.Target = &ports.TaskTarget{TaskID: ports.TaskID(id)}
		if child, ok := args["child_task_id"].(string); ok {
			c := ports.TaskID(child)
			req.Target.ChildTaskID = &c
		}
	}
	if v, ok := args["cursor"].(int64); ok {
		req.Page.Cursor = &v
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		req.Page.Limit = &n
	}
	page, err := g.Backend.Queries.Inbox(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return g.presentInbox(page), nil
}

func offsetFromArgs(args map[string]any) int64 {
	offset, _ := args["offset"].(int64)
	return offset
}

func sourceFromArgs(repo ports.RepoAlias, raw ports.JSONDocument, args map[string]any) ports.SpecSource {
	source := ports.SpecSource{RepoAlias: repo, RawSpec: raw}
	if node, ok := args["node"].(string); ok {
		id := ports.NodeID(node)
		source.Node = &id
	}
	return source
}
