package cli

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func controllerWakeFlag(args []string) bool {
	return boolFlagEnabled(args, "controller-wake")
}

func localControllerWake(ctx context.Context, opts Options, args map[string]any) int {
	// A writable deployment would run maintenance and refresh the worker's
	// heartbeat before we could inspect the original observation.
	if opts.Gateway.Backend.Queries == nil || opts.Gateway.Backend.OpenTasks != nil || opts.Gateway.Backend.Ingress != nil {
		local, err := host.BootstrapControllerReads(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer local.Close()
		opts.Host, opts.Gateway = local, local.Gateway
	}
	embedded := opts.Host != nil && opts.Host.Controller != nil
	return emitTaskStatus(opts, controllerWakeStatus(ctx, opts, auth.LocalCaller(), args), false, embedded)
}

// Only an explicit CLI preflight may sample the original route. Use the
// authorized public status identity, including any controller link resolution.
func controllerWakeStatus(ctx context.Context, opts Options, caller ports.Caller, args map[string]any) envelope.Result {
	// The enrolled read gateway uses cluster grants for the same local owner.
	// Retain the original caller for the host's independent route check.
	reader := caller
	enrolled := caller == auth.LocalCaller() && opts.Host != nil && opts.Host.Controller != nil
	if enrolled {
		reader.Authority = ports.ClusterAuthority
	}
	res := opts.Gateway.Call(ctx, reader, ports.OpStatus, args)
	if !res.OK {
		return res
	}
	var doc map[string]json.RawMessage
	var id ports.TaskID
	if json.Unmarshal(res.Data, &doc) != nil || json.Unmarshal(doc["task_id"], &id) != nil || id == "" {
		return envelope.Fail(ports.ErrInvalidEvidence, "", nil)
	}
	var notice ports.InterventionNotice
	if raw := doc["intervention_notice"]; enrolled && raw != nil && json.Unmarshal(raw, &notice) != nil {
		return envelope.Fail(ports.ErrInvalidEvidence, "", nil)
	}
	var diagnostic ports.ControllerWakeDiagnostic
	var err error
	switch {
	case caller.Authority == ports.ClusterAuthority:
		diagnostic, err = host.LayoutFromEnv().ClusterControllerWake(ctx, opts.Gateway, caller, id)
	case caller == auth.LocalCaller() && opts.Host != nil && opts.Host.Gateway == opts.Gateway:
		diagnostic, err = opts.Host.ControllerWake(ctx, id)
	default:
		return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
	}
	// Run history can also contain the projected receipt. Reject the whole
	// snapshot if its route was revoked while sampling the queue.
	if !opts.Gateway.ResponseCurrent(ctx) || enrolled && !opts.Host.DesktopOriginCurrent(ctx, id, notice) {
		return gateway.RevokedResponse(ports.OpStatus, nil)
	}
	if err != nil {
		return envelope.FromError(err)
	}
	doc["controller_wake"], err = json.Marshal(diagnostic)
	if err != nil {
		return envelope.FromError(err)
	}
	res.Data, err = json.Marshal(doc)
	if err != nil {
		return envelope.FromError(err)
	}
	return res
}
