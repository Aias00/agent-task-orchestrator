package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

// Native calls keep their original wire format. A source selector or a
// qualified deep link explicitly opts into the joined read.
func (g *Gateway) sourceQuery(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) (envelope.Result, bool) {
	if !catalog.SourceRead(op) {
		return envelope.Result{}, false
	}
	selected, given := args["source"]
	explicit := given
	for _, key := range []string{"task_id", "child_task_id", "parent_task_id", "root_task_id"} {
		raw, _ := args[key].(string)
		explicit = explicit || strings.Contains(raw, ":")
	}
	if !explicit {
		return envelope.Result{}, false
	}
	fail := func(code ports.ErrorCode) (envelope.Result, bool) { return envelope.Fail(code, "", nil), true }
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || c.Principal != p.Name || c.Authority != ports.LocalAuthority || c.Authority != p.Authority || !p.HasScope(op) {
		return fail(ports.ErrForbidden)
	}
	if boardRequest(ctx) && op == ports.OpInbox && !p.HasScope(ports.OpAnswer) {
		return fail(ports.ErrForbidden)
	}

	registry := p.TaskSources
	if registry == nil {
		return fail(ports.ErrUsage)
	}
	id, ok := selected.(string)
	if given && !ok || ok && !contract.ValidAlias(id) {
		return fail(ports.ErrUsage)
	}
	params := maps.Clone(args)
	delete(params, "source")
	if id == "all" {
		id = ""
	}
	q, err := sources.Select(op, params, id)
	if err != nil {
		return envelope.FromError(err), true
	}
	q.MCP = c.Origin == ports.OriginMCP
	q.HideAnswers = boardRequest(ctx) && (!p.HasScope(ports.OpInbox) || !p.HasScope(ports.OpAnswer))
	cfg, _ := auth.ConfigFromContext(ctx)
	encoded, _ := json.Marshal([]any{p.Name, p.Token, p.Repos, p.WorkspaceOwners, p.TaskWorkspaces, p.Scopes, p.ToolProfile, c.Origin, cfg.Generation(), boardRequest(ctx)})
	policy := contract.SHA256(encoded)
	var set sources.Set
	if q.Includes(registry.Local, ports.LocalAuthority) {
		local := sources.ReadFunc(func(ctx context.Context, operation ports.Operation, native map[string]any) envelope.Result {
			if scoped, ok := g.Backend.coreQueries().(interface {
				SourceContext(context.Context) (context.Context, error)
			}); ok && g.Backend.OpenTasks == nil {
				var err error
				ctx, err = scoped.SourceContext(ctx)
				if err != nil {
					return envelope.FromError(err)
				}
			}
			return g.callNative(WithSourceView(ctx), c, operation, native)
		})
		set = append(set, sources.Source{ID: registry.Local, Authority: ports.LocalAuthority, Reader: local}.BindPolicy(policy))
	}
	for _, remote := range registry.Clusters {
		if !q.Includes(remote.ID, ports.ClusterAuthority) {
			continue
		}
		binding, _ := contract.Digest([]any{policy, remote.Origin, remote.Token})
		reader := &sources.ClusterReader{ID: ports.ClusterID(remote.ID), Origin: remote.Origin, Token: remote.Token, Client: remote.Client, Principal: p.Name, Board: boardRequest(ctx), MCP: q.MCP, DSH: c.DSHSession}
		set = append(set, sources.Source{ID: remote.ID, Authority: ports.ClusterAuthority, Reader: reader}.BindPolicy(binding))
	}
	if len(set) == 0 {
		return fail(ports.ErrNotFound)
	}
	// Resolve and authorize the original principal on every read, including
	// conditional requests. No task data or authentication failures are cached.
	result := set.Query(ctx, q)
	if !auth.PolicyCurrent(ctx) {
		return fail(ports.ErrStaleRequest)
	}
	return result, true
}
