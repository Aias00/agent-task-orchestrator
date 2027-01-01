package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// ResponseCurrent checks both independent revocation boundaries. The controller
// reads committed membership in a fresh transaction after node I/O and release.
// Keep this separate from the listener check inside write transactions.
func (g *Gateway) ResponseCurrent(ctx context.Context) bool {
	if check := g.Backend.CheckTaskSession; check != nil && check(ctx) != nil {
		return false
	}
	return auth.PolicyCurrent(ctx)
}

func protectedEvidence(op ports.Operation, args map[string]any) bool {
	observational := (op == ports.OpEvidence || op == catalog.IssueTaskRead) && (args["section"] == string(ports.EvidenceStallDiagnosis) || args["section"] == string(ports.EvidenceMergePreview))
	return op == ports.OpGithubPREvidence || op == ports.OpGithubPRRefresh || observational
}

// RevokedResponse keeps the access-denied contract for protected evidence
// reads. Other operations report a stale policy so a caller can refresh.
func RevokedResponse(op ports.Operation, args map[string]any) envelope.Result {
	if protectedEvidence(op, args) {
		return envelope.Fail(ports.ErrForbidden, "", nil)
	}
	return envelope.Fail(ports.ErrStaleRequest, "", nil)
}

// Call executes one catalog operation for a caller with shallow-validated arguments.
func (g *Gateway) Call(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (result envelope.Result) {
	// A conditional MCP refresh must enter the control operation before ingress and authorization.
	if op == ports.OpGithubPREvidence && caller.Origin == ports.OriginMCP && args["refresh"] == true {
		op = ports.OpGithubPRRefresh
	}
	ctx = ingress.WithEvidenceSection(ctx, op, args["section"])
	// Pin every authenticated operation, including native calls and replays.
	// The same generation travels through normalization to the write owner.
	if caller != auth.LocalCaller() {
		ctx = contract.WithWritePolicy(ctx, auth.PolicyCurrent)
		defer func() {
			if !g.ResponseCurrent(ctx) {
				result = RevokedResponse(op, args)
			}
		}()
		if !auth.PolicyCurrent(ctx) {
			return envelope.Fail(ports.ErrStaleRequest, "", nil)
		}
	} else if protectedEvidence(op, args) {
		// Local issue reads can carry a live policy too. Discard a
		// protected response if its grants changed during the read.
		defer func() {
			if result.OK && !auth.PolicyCurrent(ctx) {
				result = RevokedResponse(op, args)
			}
		}()
	}
	ctx, attempt := ingress.Start(ctx, g.Backend.Ingress, caller, ingress.Transport(ctx, string(caller.Origin)), op)
	defer func() { result = g.FinishResponse(ctx, attempt, op, result) }()
	if native, err := g.MigratedTaskLink(ctx, args); err != nil {
		return envelope.FromError(err)
	} else if native != nil {
		if err := sources.CheckControlBinding(op, native); err != nil {
			return envelope.FromError(err)
		}
		return g.callNative(ctx, caller, op, native)
	}
	if res, used := g.sourceControl(ctx, caller, op, args); used {
		return res
	}
	if res, used := g.sourceQuery(ctx, caller, op, args); used {
		return res
	}
	return g.callNative(ctx, caller, op, args)
}

func (g *Gateway) callNative(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (result envelope.Result) {
	switch op {
	case ports.OpFeishuAccess:
		return g.feishuAccess(ctx, caller, args)
	case ports.OpBoardNotificationRead, ports.OpBoardNotificationRoute, ports.OpBoardNotificationSend:
		return g.boardNotifications(ctx, caller, op, args)
	}
	if _, historical := catalog.HistoricalOperations[op]; historical {
		return g.callAutomation(ctx, caller, op, args)
	}
	if fields, ok := catalog.WorkbenchFields[op]; ok {
		return g.workbench(ctx, caller, op, fields, args)
	}
	meta, ok := catalog.LocalOperations[op]
	if ports.CommandKind(op).StandaloneMaintenance() && caller.Authority != ports.ClusterAuthority && !(caller == auth.LocalCaller() && g.Backend.OpenTasks != nil) {
		p, verified := auth.PrincipalFromContext(ctx)
		if caller.Origin != ports.OriginREST || caller.Authority != ports.LocalAuthority || !verified || !p.LocalMaintenance || p.Name != caller.Principal || p.Authority != caller.Authority {
			return envelope.Fail(ports.ErrNotFound, "", nil)
		}
	}
	if !ok {
		return envelope.Fail(ports.ErrNotFound, "", nil)
	}
	if catalog.Collaboration(op) {
		return g.callCollaboration(ctx, caller, op, args)
	}
	if caller.Origin == ports.OriginCLI && (g.Backend.OpenTasks != nil || caller.Authority == ports.ClusterAuthority) && catalog.RequiresRequestKey(op) {
		if _, supplied := args["request_id"]; !supplied {
			key, err := contract.NewID("request")
			if err != nil {
				return envelope.FromError(err)
			}
			args = maps.Clone(args)
			if args == nil {
				args = map[string]any{}
			}
			args["request_id"] = key
		}
	}
	validateArgs := validate.Arguments
	if g.Backend.OpenTasks != nil {
		validateArgs = func(op ports.Operation, args map[string]any) (map[string]any, error) {
			return validate.DeploymentArguments(op, args, caller == auth.LocalCaller(), caller.Origin == ports.OriginMCP)
		}
	} else if caller == auth.LocalCaller() {
		validateArgs = validate.LocalCLIArguments
	} else if caller.Origin == ports.OriginMCP {
		validateArgs = func(op ports.Operation, args map[string]any) (map[string]any, error) {
			return validate.MCPArguments(op, args, caller.Authority == ports.ClusterAuthority)
		}
	} else if caller.Authority == ports.ClusterAuthority {
		validateArgs = validate.ClusterArguments
	}
	normalized, err := validateArgs(op, args)
	if err != nil {
		return envelope.FromError(err)
	}
	authorityOp := op
	if boardRequest(ctx) && op == ports.OpInbox {
		authorityOp = ports.OpAnswer
	}
	if !allowsPrincipal(ctx, caller, false, op, authorityOp) {
		return envelope.Fail(ports.ErrForbidden, "", nil)
	}
	if g.Backend.OpenTasks != nil && !catalog.IsResourceOperation(op) {
		backend, release, err := g.Backend.OpenTasks(ctx, caller, authorityOp, normalized)
		if err != nil {
			return envelope.FromError(err)
		}
		if release != nil {
			defer release()
			caller.Authority = ports.ClusterAuthority
			g = &Gateway{Backend: backend}
		}
	}
	if g.Backend.Authorizer != nil {
		req := ports.AuthorityRequest{Caller: caller, Operation: authorityOp}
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
		scope, err := g.Backend.Authorizer.Authorize(ctx, req)
		if err != nil {
			return envelope.FromError(err)
		}
		if boardRequest(ctx) && (op == ports.OpInbox || op == ports.OpDecisionReceipt) && (req.Task == nil || scope.Task == nil ||
			scope.Task.Kind == ports.ParentTask && req.Task.ChildTaskID == nil) {
			return envelope.Fail(ports.ErrParentTaskControl, "", nil)
		}
		if attempt := ports.Ingress(ctx); attempt != nil && scope.Repo != nil {
			attempt.Repository = scope.Repo.Alias
		}
		if scope.Task != nil {
			ports.BindIngress(ctx, *scope.Task, nil, nil)
		}
	}
	if catalog.RequiresRequestKey(op) && caller.Origin != ports.OriginCLI {
		if _, ok := normalized["request_id"]; !ok {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
	}
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return envelope.FromError(err)
	}
	if meta.Mutation && ingress.Unavailable(ctx) {
		return envelope.Fail(ports.ErrBusy, "", nil)
	}
	data, err := g.dispatch(ctx, caller, op, meta, normalized)
	switch receipt := data.(type) {
	case ports.ControlReceipt:
		ports.BindIngress(ctx, receipt.Task, receipt.RunID, receipt.Command)
	case ports.InputRecord:
		ports.BindIngress(ctx, ports.TaskBinding{ID: receipt.TaskID}, nil, nil)
	}
	if err != nil {
		result := envelope.FromError(err)
		if view, ok := data.(ports.ResourceEnvironment); op == ports.OpProjectResourceAction && ok {
			switch {
			case view.Rejection != "":
				result.Data, _ = json.Marshal(map[string]any{"rejection": view.Rejection})
			case view.State == "unknown":
				failure := result.Error.Code
				result = envelope.Fail(ports.ErrRequestUnresolved, "", nil)
				result.Data, _ = json.Marshal(map[string]any{"state": view.State, "failure": failure})
			}
		}
		return result
	}
	return marshalData(data)
}

func allowsPrincipal(ctx context.Context, caller ports.Caller, required bool, ops ...ports.Operation) bool {
	if caller == auth.LocalCaller() || !required && caller.Origin == ports.OriginCLI {
		return true
	}
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		// Missing verified principals fail closed even when required is false.
		return false
	}
	if required && (p.Name != caller.Principal || p.Authority != caller.Authority) {
		return false
	}
	for _, op := range ops {
		if !p.HasScope(op) {
			return false
		}
	}
	return true
}

// FinishResponse closes the ingress attempt and applies the final public policy.
func (g *Gateway) FinishResponse(ctx context.Context, attempt *ports.IngressAttempt, op ports.Operation, result envelope.Result) envelope.Result {
	result = ingress.Finish(ctx, g.Backend.Ingress, attempt, result)
	g.protectPublicWorkerBlockers(op, &result)
	return result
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

func requiresTaskQueries(op ports.Operation) bool {
	switch op {
	case ports.OpRuntimeStatus, ports.OpRepositories, ports.OpList, ports.OpStatus, ports.OpDiff, ports.OpTrace,
		ports.OpReviews, ports.OpEvidence, ports.OpInputList, ports.OpReceipts, ports.OpInbox, ports.OpNodes,
		ports.OpBinding, ports.OpArtifact, ports.OpArtifactRead, ports.OpDecisionReceipt:
		return true
	}
	return false
}

func (g *Gateway) dispatch(ctx context.Context, caller ports.Caller, op ports.Operation, meta catalog.OperationMeta, args map[string]any) (any, error) {
	if catalog.IsResourceOperation(op) {
		return g.projectResources(ctx, caller, op, args)
	}
	if g.Backend.coreQueries() == nil && requiresTaskQueries(op) {
		return nil, missing("TaskQueries")
	}
	switch op {
	case ports.OpGithubPREvidence, ports.OpGithubPRRefresh, ports.OpGithubBoard, ports.OpGithubSync, ports.OpGithubRepoAdd, ports.OpGithubRepoUpdate, ports.OpGithubRepoRemove:
		return g.github(ctx, caller, op, args)
	}
	switch op {
	case ports.OpExecutionBoard:
		board := g.Backend.executionBoardService()
		if board == nil {
			return nil, missing("ExecutionBoard")
		}
		q, err := validate.ExecutionBoardQuery(args)
		if err != nil {
			return nil, err
		}
		page, err := board.Page(ctx, caller, q)
		if ctx.Value(sourceViewKey{}) != true {
			page.ViewDigest = ""
		}
		return page, err
	case ports.OpRuntimeStatus:
		return g.Backend.coreQueries().RuntimeStatus(ctx, caller)
	case ports.OpRuntimeDrain:
		if g.Backend.coreCommands() == nil {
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
		return g.Backend.coreCommands().SetDrain(ctx, caller, ports.DrainRequest{Key: key, Mode: mode})
	case ports.OpWorkerVersions, ports.OpWorkerVersionPreview, ports.OpWorkerVersionUpgrade, ports.OpWorkerVersionStatus:
		service, ok := g.Backend.Health.(interface {
			WorkerVersions(context.Context, ports.Caller, ports.NodeID, bool) ([]ports.WorkerVersionInventory, error)
			ManageWorkerVersion(context.Context, ports.Caller, ports.Operation, ports.NodeID, ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error)
		})
		if !ok {
			return nil, missing("WorkerVersions")
		}
		node, _ := args["node"].(string)
		if op == ports.OpWorkerVersions {
			return service.WorkerVersions(ctx, caller, ports.NodeID(node), args["refresh"] == true)
		}
		return service.ManageWorkerVersion(ctx, caller, op, ports.NodeID(node), validate.WorkerVersionRequest(args))
	case ports.OpRepositoryProvision:
		provisioner, ok := g.Backend.coreCommands().(interface {
			ProvisionRepository(context.Context, ports.Caller, ports.RepositoryProvision) (ports.RepositoryRegistration, error)
		})
		if !ok {
			return nil, missing("RepositoryProvision")
		}
		q := ports.RepositoryProvision{Node: ports.NodeID(args["node"].(string)), Remote: args["remote"].(string), Key: ports.RequestKey(args["request_id"].(string))}
		return provisioner.ProvisionRepository(ctx, caller, q)
	case ports.OpRepositories:
		repos, err := g.Backend.coreQueries().Repositories(ctx, caller)
		if err != nil {
			return nil, err
		}
		aliases := make([]map[string]string, 0, len(repos))
		for _, a := range repos {
			aliases = append(aliases, map[string]string{"alias": string(a)})
		}
		result := map[string]any{"repositories": aliases}
		if p, ok := auth.PrincipalFromContext(ctx); ok && (p.TaskWorkspaces || len(p.WorkspaceOwners) > 0) {
			result["task_workspaces"] = true
		}
		return result, nil
	case ports.OpWorktreeFacts:
		reader, ok := g.Backend.coreQueries().(interface {
			WorktreeFacts(context.Context, ports.Caller, ports.RepoAlias) (any, error)
		})
		if !ok {
			return nil, &ports.APIError{Code: ports.ErrUnsupportedCapability}
		}
		return reader.WorktreeFacts(ctx, caller, ports.RepoAlias(args["repo"].(string)))
	case ports.OpValidate:
		if g.Backend.coreQueries() == nil || g.Backend.Codec == nil {
			return nil, missing("TaskQueries/ContractCodec")
		}
		repo, _ := args["repo"].(string)
		spec, _ := json.Marshal(args["spec"])
		receipt, err := g.Backend.coreQueries().Validate(ctx, caller, sourceFromArgs(ports.RepoAlias(repo), spec, args))
		if err != nil {
			return nil, err
		}
		return g.PresentValidation(ctx, caller, receipt), nil
	case ports.OpSubmit:
		if g.Backend.coreCommands() == nil {
			return nil, missing("TaskCommands")
		}
		repo, _ := args["repo"].(string)
		spec, _ := json.Marshal(args["spec"])
		req := ports.SubmitRequest{SpecSource: sourceFromArgs(ports.RepoAlias(repo), spec, args)}
		if value, ok := args["request_id"].(string); ok {
			key := ports.RequestKey(value)
			req.Key = &key
		}
		if caller.Origin == ports.OriginCLI {
			if fg, ok := args["foreground"].(bool); ok {
				req.Foreground = fg
			}
		}
		receipt, err := g.Backend.coreCommands().Submit(ctx, caller, req)
		ports.BindIngress(ctx, receipt.Task, receipt.RunID, receipt.Command)
		if err != nil {
			return nil, err
		}
		return g.presentSubmission(ctx, caller, receipt, caller != auth.LocalCaller() && repo == ""), nil
	case ports.OpList:
		req := ports.ListRequest{}
		if ctx.Value(sourceViewKey{}) == true {
			key := auth.ActionItemsCursorKey(ctx, caller, "ato-local-list")
			req.ViewBinding = contract.SHA256([]byte("ato-list-view-v1\x00" + key))
		}
		if v, ok := args["node"].(string); ok {
			node := ports.NodeID(v)
			req.Node = &node
		}
		if v, ok := args["history_view"].(string); ok {
			req.HistoryView = ports.TaskHistoryView(v)
		}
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
		list, err := g.Backend.coreQueries().List(ctx, caller, req)
		if err != nil {
			return nil, err
		}
		return project(g.Backend.Projector, list, (*presentation.Projector).TaskList), nil
	case ports.OpActivity:
		return g.queryActivity(ctx, caller, args)
	case ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent:
		reader, ok := g.Backend.coreQueries().(ports.TaskBriefReader)
		if !ok {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		limit, _ := args["limit"].(int64)
		switch op {
		case ports.OpTaskBrief:
			req := ports.TaskBriefRequest{Expand: args["expand"] == true, Limit: int(limit)}
			if repo, ok := args["repo"].(string); ok {
				alias := ports.RepoAlias(repo)
				req.Repo = &alias
			}
			return reader.TaskBrief(ctx, caller, req)
		case ports.OpTaskChanges:
			return reader.TaskChanges(ctx, caller, ports.TaskChangesRequest{Task: targetFromArgs(args).TaskID,
				Since: args["since"].(string), Limit: int(limit)})
		default:
			return reader.TaskEvent(ctx, caller, ports.TaskEventRequest{Task: targetFromArgs(args).TaskID, Event: args["event_id"].(string)})
		}
	case ports.OpTaskGoal:
		reader, ok := g.Backend.coreQueries().(ports.TaskGoalReader)
		if !ok {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return reader.TaskGoal(ctx, caller, targetFromArgs(args).TaskID)
	case ports.OpStatus:
		return g.queryStatus(ctx, caller, args)
	case ports.OpTaskSurface:
		surface, err := g.taskSurface(ctx, caller, args)
		if err != nil || !boardRequest(ctx) {
			return surface, err
		}
		return presentation.BoardInputReceiptFields(surface), nil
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
	case ports.OpActionItems:
		return g.queryActionItems(ctx, caller, args)
	case ports.OpNodes:
		nodes, err := g.Backend.coreQueries().Nodes(ctx, caller)
		if err != nil {
			return nil, err
		}
		if boardRequest(ctx) {
			return presentation.BoardWorkerNodes(nodes), nil
		}
		if p := g.Backend.Projector; p != nil {
			return p.Nodes(nodes), nil
		}
		return map[string]any{"nodes": nodes}, nil
	case ports.OpBinding:
		b, err := g.Backend.coreQueries().Binding(ctx, caller, ports.TaskID(args["task_id"].(string)))
		if err != nil {
			return nil, err
		}
		return project(g.Backend.Projector, b, (*presentation.Projector).Binding), nil
	case ports.OpArtifact:
		return g.Backend.coreQueries().Artifact(ctx, caller, ports.TaskID(args["task_id"].(string)))
	case ports.OpArtifactRead:
		aid, _ := args["artifact_id"].(string)
		return g.Backend.coreQueries().ArtifactRead(ctx, caller, ports.ArtifactReadRequest{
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
			req.Force, _ = args["force"].(bool)
			if v, ok := args["expected_binding"]; ok {
				b, err := parseResumeBinding(v)
				if err != nil {
					return nil, err
				}
				req.Expected = &b
			}
			if v, ok := args["foreground"].(bool); ok {
				req.Foreground = v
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
			req, err := inputAddFromArgs(args)
			if err != nil {
				return nil, err
			}
			return c.InputAdd(ctx, caller, req)
		})
	case ports.OpReceiptAck:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			if action, ok := args["follow_through"].(string); ok {
				return c.ReceiptAck(ctx, caller, ports.ReceiptAckRequest{
					ParentID: ports.TaskID(args["task_id"].(string)), Key: ports.RequestKey(args["request_id"].(string)),
					FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowThroughAction(action), Occurrence: args["occurrence_id"].(string)},
				})
			}
			cursor := args["cursor"].(int64)
			return c.ReceiptAck(ctx, caller, ports.ReceiptAckRequest{
				ParentID:  ports.TaskID(args["task_id"].(string)),
				Key:       ports.RequestKey(args["request_id"].(string)),
				Consumer:  args["consumer"].(string),
				Cursor:    cursor,
				ReceiptID: args["receipt_id"].(string),
			})
		})
	case ports.OpDecisionReceipt:
		receipt, err := g.Backend.coreQueries().DecisionReceipt(ctx, caller, ports.DecisionRequest{Target: targetFromArgs(args), OccurrenceID: args["occurrence_id"].(string)})
		if err == nil && boardRequest(ctx) && receipt.Occurrence.Kind != ports.CommandAnswer {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
		return receipt, err
	case ports.OpAnswer:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			return c.Answer(ctx, caller, ports.AnswerRequest{
				Mutation:     mutationFromArgs(args),
				QuestionID:   ports.RequestID(args["question_id"].(string)),
				Answer:       args["answer"].(string),
				OccurrenceID: decisionOccurrenceArg(args),
			})
		})
	case ports.OpAccept:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			note, _ := args["evidence"].(string)
			req := ports.AcceptRequest{Mutation: mutationFromArgs(args), OccurrenceID: decisionOccurrenceArg(args)}
			if product, ok := args["product_id"].(string); ok {
				generation, _ := args["generation"].(int64)
				input, _ := args["input_sha256"].(string)
				req.Binding = &ports.AcceptanceBinding{ProductID: ports.ProductID(product), RunID: ports.RunID(args["run_id"].(string)),
					Generation: ports.Generation(generation), InputSHA256: ports.SHA256(input)}
			}
			// The unbound network form predates acceptance attachments.
			if req.Binding != nil || req.OccurrenceID != "" || caller == auth.LocalCaller() ||
				caller.Origin == ports.OriginCLI && caller.Authority == ports.ClusterAuthority {
				req.Note = []byte(note)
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
	case ports.OpLand, ports.OpRecheck, ports.OpCleanup, ports.OpAsk, ports.OpSetReviewer:
		return g.controlMutation(ctx, caller, func(c ports.TaskCommands) (any, error) {
			m := mutationFromArgs(args)
			id := m.Target.TaskID
			switch op {
			case ports.OpLand:
				return c.Land(ctx, caller, ports.LandRequest{TaskID: id, Key: m.Key, Push: args["push"] == true, ForceReview: args["force_review"] == true})
			case ports.OpRecheck:
				checksOnly, _ := args["checks_only"].(bool)
				return c.Recheck(ctx, caller, ports.RecheckRequest{TaskID: id, Key: m.Key, ChecksOnly: checksOnly})
			case ports.OpCleanup:
				return c.Cleanup(ctx, caller, ports.CleanupRequest{TaskID: id, Key: m.Key, Confirm: args["confirm"] == true})
			case ports.OpSetReviewer:
				return c.SetReviewer(ctx, caller, ports.ReviewerRequest{TaskID: id, Key: m.Key, MemberID: argString(args, "member_id"),
					Evidence: argString(args, "evidence"), Agent: ports.AgentSelection{
						Kind: ports.ProviderKind(args["kind"].(string)), Model: argString(args, "model"), Effort: argString(args, "effort")}})
			default:
				reason, _ := args["reason"].(string)
				q, err := c.Ask(ctx, caller, ports.AskRequest{TaskID: id, Key: m.Key, Kind: args["kind"].(string),
					Question: args["question"].(string), Reason: reason, Continuation: argString(args, "continuation"), PurposeRef: argString(args, "purpose_ref")})
				return map[string]any{"request_id": q.ID, "task_id": q.TaskID, "state": q.State, "command_id": q.Command, "run_id": q.RunID}, err
			}
		})
	default:
		_ = meta
		return nil, &ports.APIError{Code: ports.ErrNotFound}
	}
}

func argString(args map[string]any, k string) *string {
	if value, ok := args[k].(string); ok {
		return &value
	}
	return nil
}

func inputAddFromArgs(args map[string]any) (ports.InputAddRequest, error) {
	req := ports.InputAddRequest{Mutation: mutationFromArgs(args)}
	req.Text, _ = args["text"].(string)
	req.Withdraws, _ = args["withdraw_input_id"].(string)
	req.Supersedes, _ = args["supersedes_input_id"].(string)
	if raw, ok := args["materials"]; ok {
		refs, err := materialRefs(raw)
		if err != nil {
			return req, err
		}
		req.Materials = refs
	}
	if raw, ok := args["source_ref"]; ok {
		fields, _ := raw.(map[string]any)
		ref, err := contract.ParseSourceReference(fields)
		if err != nil {
			return req, err
		}
		req.SourceRef = ref
	}
	return req, nil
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
	if g.Backend.coreCommands() == nil {
		return nil, missing("TaskCommands")
	}
	return fn(g.Backend.coreCommands())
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
	req := ports.StatusRequest{Target: targetFromArgs(args)}
	if caller.Origin == ports.OriginMCP {
		req.Activity = &ports.ActivityQuery{}
	}
	if v, ok := args["check_history"].(bool); ok {
		req.CheckHistory = v
	}
	if caller.Origin == ports.OriginREST && caller.Authority == ports.LocalAuthority {
		key, _ := args["result_key"].(string)
		req.ResultBinding = contract.FeishuResultBinding(caller.Principal, key)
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
		return nil, contract.ErrorDetail(ports.ErrUsage, nil, "Overview requires a root task ID.")
	}
	if access, board := auth.BoardAccessFrom(ctx); board && !req.Overview {
		req.HideAnswers = !access.Answer || g.surfaceAuthority(ctx, caller, ports.OpAnswer, req.Target) != nil
		req.HideRecovery = !access.Recover
	}
	view, err := g.Backend.coreQueries().Status(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	var active *ports.RunID
	if view.Run != nil {
		active = &view.Run.Binding.RunID
	}
	ports.BindIngress(ctx, view.Task.Task, active, nil)
	if req.Overview {
		return g.statusOverview(ctx, caller, view, req.Target.TaskID)
	}
	view.Intervention = g.projectIntervention(ctx, caller, view)
	render := (*presentation.Projector).Status
	if req.HideAnswers {
		if g.Backend.Projector == nil {
			return nil, missing("Projector")
		}
		render = (*presentation.Projector).StatusWithoutAnswers
	}
	result := project(g.Backend.Projector, view, render)
	if doc, ok := result.(map[string]any); ok && caller.Origin == ports.OriginMCP {
		doc["live_activity"] = presentation.ActivityPage(view, time.Now()).Summary
	}
	checkpoint := view.Parent
	if checkpoint == nil {
		checkpoint = view.SummaryParent
	}
	if doc, ok := result.(map[string]any); ok && checkpoint != nil {
		allowed := g.parentAllowed(ctx, caller)
		p := presentation.VisibleParent(*checkpoint, allowed)
		doc["summary"] = presentation.OverviewAt(p, allowed, time.Now()).Summary
		if detail := presentation.AcceptanceDetail(p, allowed); detail != nil {
			doc["acceptance_detail"] = detail
		}
	}
	return result, nil
}

func (g *Gateway) queryDiff(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	req := ports.DiffRequest{Target: targetFromArgs(args), Attempt: attemptSelector(args)}
	if v, ok := args["stat"].(bool); ok {
		req.Stat = v
	}
	view, err := g.Backend.coreQueries().Diff(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return project(g.Backend.Projector, view, func(p *presentation.Projector, v ports.DiffView) map[string]any {
		return p.Diff(v, req.Target.TaskID)
	}), nil
}

func pageFromArgs(args map[string]any) ports.InputPage {
	var page ports.InputPage
	if v, ok := args["cursor"].(int64); ok {
		page.Cursor = &v
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		page.Limit = &n
	}
	return page
}

func (g *Gateway) queryTrace(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	req := ports.TraceRequest{Target: targetFromArgs(args), Timeline: validate.TimelineQuery(args)}
	if v, ok := args["cursor"].(int64); ok {
		c := ports.EventID(v)
		req.Cursor = &c
	}
	if v, ok := args["limit"].(int64); ok {
		n := int(v)
		req.Limit = &n
	}
	view, err := g.Backend.coreQueries().Trace(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return project(g.Backend.Projector, view, (*presentation.Projector).Trace), nil
}

func (g *Gateway) queryReviews(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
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
	req.Page = pageFromArgs(args)
	page, err := g.Backend.coreQueries().Reviews(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	id := req.Target.TaskID
	if req.Target.ChildTaskID != nil {
		id = *req.Target.ChildTaskID
	}
	view := presentation.ReviewDetails(page, req, id)
	view["has_more"] = page.HasMore
	return view, nil
}

func attemptSelector(args map[string]any) *ports.AttemptSelector {
	if n, ok := args["attempt"].(int64); ok {
		return &ports.AttemptSelector{Run: ports.RunID(args["run_id"].(string)), Attempt: ports.Attempt(n)}
	}
	return nil
}

func (g *Gateway) queryEvidence(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	req := ports.EvidenceRequest{Target: targetFromArgs(args), Attempt: attemptSelector(args)}
	if args["section"] == string(ports.EvidenceMergePreview) {
		preview := &ports.MergePreviewQuery{Cached: args["preview_cache"] == "only"}
		preview.Mode, _ = args["preview_mode"].(string)
		preview.Left, _ = args["left"].(string)
		preview.Right, _ = args["right"].(string)
		base, _ := args["base_oid"].(string)
		preview.Base = ports.GitOID(base)
		req.Preview = preview
	} else if args["section"] == string(ports.EvidenceStallDiagnosis) {
		if raw, ok := args["run_id"].(string); ok {
			run := ports.RunID(raw)
			req.Run = &run
		}
	} else if req.Attempt == nil {
		req.Timeline = validate.TimelineQuery(args)
	}
	req.CheckID, _ = args["check_id"].(string)
	if v, ok := args["wait_seconds"].(int64); ok {
		req.CheckWaitSeconds = int(v)
	}
	if v, ok := args["section"].(string); ok {
		s := ports.EvidenceSection(v)
		req.Section = &s
		req.ParentSpecOnly = boardRequest(ctx) && s == ports.EvidenceSpec && req.Target.ChildTaskID == nil
		if (s == ports.EvidenceRunUsage || s == ports.EvidenceDelivery) && req.Timeline != nil {
			req.Run, req.Timeline = req.Timeline.RunID, nil
		}
		if s == ports.EvidenceExecution && req.Timeline != nil && req.Timeline.RunID != nil {
			req.RunEnvironment = &ports.RunEnvironmentSelector{RunID: *req.Timeline.RunID, SourceInstance: req.Timeline.SourceInstance}
			req.Timeline = nil
		}
	}
	page := pageFromArgs(args)
	req.Cursor, req.Limit = page.Cursor, page.Limit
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
	view, err := g.Backend.coreQueries().Evidence(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	if boardRequest(ctx) && view.Section == ports.EvidenceDelivery && g.Backend.Projector != nil {
		doc := g.Backend.Projector.Evidence(view)
		if reader, ok := g.Backend.Ingress.(interface {
			LatestCleanup(context.Context, ports.TaskID, ports.Caller) (*ports.IngressAttempt, error)
		}); ok && view.Target.ID == req.Target.TaskID && view.Target.Kind == ports.StandaloneTask {
			if a, err := reader.LatestCleanup(ctx, view.Target.ID, caller); err == nil {
				doc["cleanup"] = nil
				if a != nil {
					doc["cleanup"] = map[string]any{"ingress_id": a.ID, "outcome": a.Outcome,
						"reason": a.Reason, "started_at": a.Started, "finished_at": a.Finished}
				}
			}
		}
		return doc, nil
	}
	if boardRequest(ctx) && view.Section == ports.EvidenceRunUsage && g.Backend.Projector != nil {
		var page ports.RunUsagePage
		if err := json.Unmarshal(view.Document, &page); err != nil {
			return nil, contract.Error(ports.ErrInvalidEvidence, nil)
		}
		estimates := make(map[ports.RunID]*insightEstimate)
		for _, run := range page.Runs {
			if estimate := estimateRun(run, g.Backend.Pricing); estimate != nil {
				estimates[run.Run] = estimate
			}
		}
		doc := g.Backend.Projector.Evidence(view)
		doc["price_estimates"] = estimates
		return doc, nil
	}
	return project(g.Backend.Projector, view, (*presentation.Projector).Evidence), nil
}

func (g *Gateway) queryInputList(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	req := ports.InputListRequest{Target: targetFromArgs(args)}
	req.Page = pageFromArgs(args)
	view, err := g.Backend.coreQueries().InputList(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return project(g.Backend.Projector, view, (*presentation.Projector).InputList), nil
}

func (g *Gateway) queryReceipts(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	req := ports.ReceiptsRequest{
		ParentID: ports.TaskID(args["task_id"].(string)),
		Consumer: args["consumer"].(string),
	}
	req.ReceiptID, _ = args["receipt_id"].(string)
	req.Page = pageFromArgs(args)
	view, err := g.Backend.coreQueries().Receipts(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	if view.Detail != nil {
		return presentation.ReceiptDetail(view), nil
	}
	return project(g.Backend.Projector, view, (*presentation.Projector).ReceiptsPage), nil
}

func (g *Gateway) queryInbox(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	req := ports.InboxRequest{CurrentOnly: boardRequest(ctx)}
	if id, ok := args["task_id"].(string); ok {
		req.Target = &ports.TaskTarget{TaskID: ports.TaskID(id)}
		if child, ok := args["child_task_id"].(string); ok {
			c := ports.TaskID(child)
			req.Target.ChildTaskID = &c
		}
	}
	req.Page = pageFromArgs(args)
	page, err := g.Backend.coreQueries().Inbox(ctx, caller, req)
	if err != nil {
		return nil, err
	}
	return project(g.Backend.Projector, page, (*presentation.Projector).InboxPage), nil
}

func project[T any](p *presentation.Projector, view T, render func(*presentation.Projector, T) map[string]any) any {
	if p == nil {
		return view
	}
	return render(p, view)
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

func decisionOccurrenceArg(args map[string]any) string {
	id, _ := args["occurrence_id"].(string)
	return id
}
