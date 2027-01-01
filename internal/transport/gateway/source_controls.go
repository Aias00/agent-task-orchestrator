package gateway

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

type cliSourcesKey struct{}
type submissionWarningKey struct{}

// WithSubmissionWarning carries a submitter-side diagnostic only as far as
// the local response. The controller never receives a CLI session ID.
func WithSubmissionWarning(ctx context.Context, origin ports.SubmissionOrigin) context.Context {
	if origin.Kind != "codex" {
		return ctx
	}
	reason := ports.ErrorCode("ORIGIN_SESSION_UNVERIFIED")
	if origin.SessionID != nil {
		reason = "ORIGIN_ON_SUBMITTING_HOST"
	}
	return context.WithValue(ctx, submissionWarningKey{}, reason)
}

type cliSources struct {
	registry *auth.TaskSources
	guard    func([]byte) bool
}

// WithCLISources attaches the OS operator's private registry for CLI controls.
func WithCLISources(ctx context.Context, registry *auth.TaskSources, guard func([]byte) bool) context.Context {
	return context.WithValue(ctx, cliSourcesKey{}, cliSources{registry, guard})
}

func (g *Gateway) sourceControl(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (envelope.Result, bool) {
	if caller.Authority != ports.LocalAuthority || (!catalog.SourceControl(op) && op != ports.OpNodes) {
		return envelope.Result{}, false
	}
	p, verified := auth.PrincipalFromContext(ctx)
	registry := p.TaskSources
	var cli cliSources
	if caller == auth.LocalCaller() {
		cli, _ = ctx.Value(cliSourcesKey{}).(cliSources)
		registry = cli.registry
	}
	_, sourceGiven := args["source"]
	_, nodeGiven := args["node"]
	node, _ := args["node"].(string)
	qualified := sourceGiven || strings.Contains(node, ":")
	for _, field := range []string{"task_id", "child_task_id", "parent_task_id"} {
		value, _ := args[field].(string)
		qualified = qualified || strings.Contains(value, ":")
	}
	// An unqualified node is a placement in this deployment, even if
	// the principal still has a registry for historical links.
	if g.Backend.OpenTasks != nil && !qualified {
		return envelope.Result{}, false
	}
	explicit := qualified || nodeGiven
	if !explicit && (registry == nil || !catalog.SourceControlNeedsSelector(op)) {
		return envelope.Result{}, false
	}
	fail := func(code ports.ErrorCode) (envelope.Result, bool) { return envelope.Fail(code, "", nil), true }
	if caller != auth.LocalCaller() && (!verified || p.Name != caller.Principal || p.Authority != caller.Authority || !p.HasScope(op)) {
		return fail(ports.ErrForbidden)
	}
	if !auth.PolicyCurrent(ctx) {
		return fail(ports.ErrStaleRequest)
	}
	if op == ports.OpNodes {
		selected, ok := args["source"].(string)
		if !ok || len(args) != 1 || selected == "" {
			return fail(ports.ErrUsage)
		}
		return sources.Inventory(ctx, registry, selected, p.Name, boardRequest(ctx)), true
	}
	selection, err := sources.SelectControl(registry, op, args)
	if err != nil {
		return envelope.FromError(err), true
	}
	if explicit {
		if err = sources.CheckControlBinding(op, selection.Args); err != nil {
			return envelope.FromError(err), true
		}
	}
	if catalog.RequiresRequestKey(op) && ingress.Unavailable(ctx) {
		return fail(ports.ErrBusy)
	}
	if selection.Cluster == nil {
		if g.Backend.OpenTasks != nil {
			return g.callNative(auth.WithSourceControl(ctx), caller, op, selection.Args), true
		}
		local, ok := g.Backend.coreQueries().(interface {
			SourceContext(context.Context) (context.Context, error)
		})
		if !ok {
			return fail(ports.ErrUnsupportedCapability)
		}
		ctx, err = local.SourceContext(ctx)
		if err != nil {
			return envelope.FromError(err), true
		}
		return g.callNative(auth.WithSourceControl(ctx), caller, op, selection.Args), true
	}
	if op == ports.OpInputAdd {
		req, err := inputAddFromArgs(selection.Args)
		if err != nil {
			return envelope.FromError(err), true
		}
		payload, err := task.InputPayload(req, nil)
		if err != nil {
			return envelope.FromError(err), true
		}
		var guard func([]byte) bool
		if local, ok := g.Backend.coreQueries().(interface{ MaterialGuard() func([]byte) bool }); ok {
			guard = local.MaterialGuard()
		}
		if guard == nil && cli.guard == nil {
			return fail(ports.ErrUnsupportedCapability)
		}
		if guard != nil && guard(payload) || cli.guard != nil && cli.guard(payload) {
			return fail(ports.ErrInvalidEvidence)
		}
	}
	peer := selection.Cluster
	if caller == auth.LocalCaller() {
		p.Name = ""
	}
	client := sources.ClusterReader{ID: ports.ClusterID(peer.ID), Origin: peer.Origin, Token: peer.Token, Client: peer.Client,
		Principal: p.Name, MCP: caller.Origin == ports.OriginMCP, Board: boardRequest(ctx), DSH: caller.DSHSession}
	result := client.Control(ctx, op, selection.Args)
	if result.OK && (op == ports.OpSubmit || op == ports.OpValidate) {
		reason, _ := ctx.Value(submissionWarningKey{}).(ports.ErrorCode)
		var doc map[string]json.RawMessage
		if json.Unmarshal(result.Data, &doc) == nil && doc != nil {
			var delivery ports.InterventionDelivery
			_ = json.Unmarshal(doc["intervention_destination"], &delivery)
			if delivery.State == "" || delivery.Reason == "NO_ORIGIN_DESTINATION" && reason != "" {
				if reason == "" {
					reason = "NO_ORIGIN_DESTINATION"
				}
				doc["intervention_destination"], _ = json.Marshal(ports.InterventionDelivery{Destination: "workbench", State: ports.NoticeUnsupported, Reason: reason})
				doc["intervention_next_step"], _ = json.Marshal(interventionNextStep)
				result.Data, _ = json.Marshal(doc)
			} else if reason != "" && delivery.State == ports.NoticeAvailable {
				doc["intervention_submitter_warning"], _ = json.Marshal(reason)
				doc["intervention_next_step"], _ = json.Marshal(interventionNextStep)
				result.Data, _ = json.Marshal(doc)
			}
		}
	}
	return result, true
}
