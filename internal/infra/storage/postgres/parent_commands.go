package postgres

import (
	"context"
	"encoding/json"

	"errors"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

const parentCommandFields = `id,workflow_id,seq,operation,principal,arguments,state,result`

func scanParentCommand(row pgx.Row) (out ports.ParentCommand, err error) {
	err = row.Scan(&out.ID, &out.ParentID, &out.Sequence, &out.Kind, &out.Principal, &out.Arguments, &out.State, &out.Result)
	if err != nil {
		return
	}
	m, err := record.Decode[record.Object](string(out.Arguments))
	if err != nil {
		return out, err
	}
	out.Target = ports.ParentFence{ParentID: out.ParentID, ChildName: record.Get[string](m, "node_id"),
		ControlEpoch: record.Get[ports.Epoch](m, "_control_epoch"), Generation: record.Get[ports.Generation](m, "_generation"),
		RunID: record.Get[*ports.RunID](m, "_run_id"), ManifestSHA: record.Get[*ports.SHA256](m, "_input_sha256")}
	return
}

func (s *Store) parentAdmission(ctx context.Context, tx pgx.Tx, data json.RawMessage) (out ports.AdmissionReceipt, err error) {
	out.Data = data
	var dto struct {
		Parent  ports.TaskID    `json:"parent_task_id"`
		Command ports.CommandID `json:"command_id"`
	}
	if json.Unmarshal(data, &dto) != nil || dto.Parent == "" || dto.Command == "" {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	p, e := s.parent(ctx, tx, dto.Parent, false)
	if e != nil {
		return out, e
	}
	c, e := scanParentCommand(tx.QueryRow(ctx, "SELECT "+parentCommandFields+" FROM ato_cluster.workflow_commands WHERE workflow_id=$1 AND id=$2", dto.Parent, dto.Command))
	if e != nil {
		return out, e
	}
	out.Task = p.Task
	if c.Target.ChildName != "" {
		child, e := p.Child(c.Target.ChildName)
		if e != nil {
			return out, e
		}
		out.Task = child.Task
	}
	out.Command = ports.CommandRecord{ID: c.ID, TaskID: out.Task.ID, Sequence: c.Sequence, Kind: c.Kind, Principal: c.Principal,
		Version: int64(c.Target.ControlEpoch), Payload: c.Arguments, State: c.State, Result: c.Result}
	return out, nil
}

func (s *Store) requireParentCommand(ctx context.Context, tx pgx.Tx, p clusterParent, actor ports.PrincipalID, kind ports.CommandKind) error {
	if !record.RequiresDecisionGrant(kind) {
		return nil
	}
	if len(p.Definition.NodeRepositories) == 0 || actor != p.Task.Owner && contract.CommandScope(kind) != ports.ScopeHuman {
		return record.Error(ports.ErrForbidden)
	}
	policy, err := currentPrincipal(ctx, tx, actor)
	if err != nil {
		return err
	}
	if err := policy.CheckCommand(kind); err != nil {
		return err
	}
	for site, repo := range p.Definition.NodeRepositories {
		if err := requireParentGrant(ctx, tx, actor, site, repo.Alias); err != nil {
			return err
		}
	}
	return nil
}

// checkParentEffect is called inside the same transaction as the host effect
// or graph checkpoint. Resolve the actor from the leased command, never from
// the owner or the RPC payload.
func (s *Store) checkParentEffect(ctx context.Context, tx pgx.Tx, p clusterParent, id ports.CommandID) error {
	if id == "" {
		return nil
	}
	cmd, err := scanParentCommand(tx.QueryRow(ctx, "SELECT "+parentCommandFields+" FROM ato_cluster.workflow_commands WHERE workflow_id=$1 AND id=$2", p.Task.ID, id))
	if err != nil {
		return err
	}
	if cmd.State != ports.CommandExecuting {
		return record.Error(ports.ErrStaleRequest)
	}
	return s.requireParentCommand(ctx, tx, p, cmd.Principal, cmd.Kind)
}

func (s *Store) EnqueueParentControl(ctx context.Context, a ports.ParentControlAdmission) (out ports.AdmissionReceipt, err error) {
	if ports.Operation(a.Kind) != a.Request.Operation || a.ParentID == "" {
		return out, record.Error(ports.ErrBindingChanged)
	}
	switch a.Kind {
	case ports.CommandResume, ports.CommandStop, ports.CommandAnswer, ports.CommandAccept, ports.CommandRecover, ports.CommandResolve, ports.CommandRecheck:
	default:
		return out, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if e := s.requestLock(ctx, tx, a.Request); e != nil {
			return e
		}
		doc, e := s.request(ctx, tx, a.Request)
		if e != nil {
			return e
		}
		if doc != nil {
			out, e = s.parentAdmission(ctx, tx, doc)
			out.Replay = true
			return e
		}
		if a.Kind == ports.CommandResume || a.Kind == ports.CommandRecheck {
			if e = requireAdmission(ctx, tx); e != nil {
				return e
			}
		}
		p, e := s.parent(ctx, tx, a.ParentID, true)
		if e != nil {
			return e
		}
		if e = s.requireParentCommand(ctx, tx, p, a.Request.Caller.Principal, a.Kind); e != nil {
			return e
		}
		if a.Kind == ports.CommandStop && !p.Stop && (p.Status == "completed" || p.Status == "notifying") {
			return record.Error(ports.ErrNotResumable)
		}
		args := record.Object{}
		if len(a.Arguments) > 0 && (json.Unmarshal(a.Arguments, &args) != nil || args == nil) {
			return record.Error(ports.ErrInvalidJSON)
		}
		for _, reserved := range []string{"_control_epoch", "_generation", "_run_id", "_input_sha256", "node_id"} {
			delete(args, reserved)
		}
		if a.Kind == ports.CommandResume && record.Get[bool](args, "automatic") {
			if p.Stop {
				return record.Error(ports.ErrStopped)
			}
			if p.Status != "blocked" {
				return record.Error(ports.ErrNotResumable)
			}
		}
		target := p.Task.ID
		var member *ports.ChildSnapshot
		if a.ChildName != nil {
			c, e := p.Child(*a.ChildName)
			if e != nil {
				return e
			}
			target = c.Task.ID
			if a.Kind == ports.CommandRecheck && (c.Task.Kind != ports.FinalTask || c.RunID == nil || c.Manifest == nil) {
				return record.Error(ports.ErrNotResumable)
			}
			member = &c
			if e = args.Set("node_id", *a.ChildName); e != nil {
				return e
			}
			if e = args.Set("_generation", c.Generation); e != nil {
				return e
			}
			switch a.Kind {
			case ports.CommandAnswer, ports.CommandResume, ports.CommandResolve, ports.CommandRecover, ports.CommandRecheck:
				if e = args.Set("_run_id", c.RunID); e != nil {
					return e
				}
				manifest := p.Nodes[*a.ChildName]["manifest"]
				if len(manifest) == 0 {
					manifest = json.RawMessage("null")
				}
				m, e := s.Codec.CanonicalJSON(manifest)
				if e != nil {
					return e
				}
				if e = args.Set("_input_sha256", record.Digest(m)); e != nil {
					return e
				}
			}
		} else if a.Kind != ports.CommandStop && a.Kind != ports.CommandResume {
			return record.Error(ports.ErrUsage)
		}
		if binding := args["expected_binding"]; a.Kind == ports.CommandResume && len(binding) != 0 {
			var expected ports.ResumeBinding
			if json.Unmarshal(binding, &expected) != nil || !parent.ResumeMatches(expected, p.ParentSnapshot, member) {
				return record.Error(ports.ErrStaleRequest)
			}
			delete(args, "expected_binding")
		}
		if a.Kind == ports.CommandStop {
			if a.ChildName != nil {
				return record.Error(ports.ErrUsage)
			}
			if e = fenceParentStop(ctx, tx, p); e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, `UPDATE ato_cluster.workflow_commands SET state='superseded' WHERE workflow_id=$1 AND operation='resume'
				AND state IN ('pending','executing','unknown')`, p.Task.ID); e != nil {
				return e
			}
			p.Epoch++
		}
		if a.Kind == ports.CommandAnswer || a.Kind == ports.CommandAccept {
			if e = args.Set("_decision_origin", a.Request.Caller.Origin); e != nil {
				return e
			}
		}
		if e = args.Set("_control_epoch", p.Epoch); e != nil {
			return e
		}
		d, e := record.JSON(args)
		if e != nil {
			return e
		}
		id, e := record.ID("command")
		if e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "INSERT INTO ato_cluster.workflow_commands(id,workflow_id,operation,principal,arguments) VALUES($1,$2,$3,$4,$5::jsonb)",
			id, p.Task.ID, a.Kind, a.Request.Caller.Principal, d); e != nil {
			return e
		}
		receipt, e := record.JSON(map[string]any{"task_id": target, "parent_task_id": p.Task.ID, "command_id": id, "dispatch": "pending", "operation": a.Kind})
		if e != nil {
			return e
		}
		if e = s.saveRequest(ctx, tx, a.Request, receipt); e != nil {
			return e
		}
		out, e = s.parentAdmission(ctx, tx, record.Document(receipt))
		if e == nil {
			if err := s.bindIngress(ctx, tx, out.Task, &out.Command.ID); err != nil {
				return err
			}
		}
		return e
	})
	if err != nil {
		return ports.AdmissionReceipt{}, err
	}
	return
}

func (s *Store) ParentCommand(ctx context.Context, parent ports.TaskID, id ports.CommandID) (out ports.ParentCommand, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var err error
		out, err = scanParentCommand(tx.QueryRow(ctx, "SELECT "+parentCommandFields+
			" FROM ato_cluster.workflow_commands WHERE workflow_id=$1 AND id=$2", parent, id))
		return err
	})
	return
}

func (s *Store) ParentCommandHistory(ctx context.Context, id ports.TaskID, p ports.InputPage) (out ports.Page[ports.ParentCommand], err error) {
	cursor, limit, e := pageArgs(p)
	if e != nil {
		return out, e
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "SELECT "+parentCommandFields+" FROM ato_cluster.workflow_commands WHERE workflow_id=$1 AND seq>$2 ORDER BY seq LIMIT $3", id, cursor, limit+1)
		if e != nil {
			return e
		}
		out.Items, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.ParentCommand, error) { return scanParentCommand(row) })
		if e != nil {
			return e
		}
		if len(out.Items) > limit {
			out.Items = out.Items[:limit]
			out.HasMore = true
			out.NextCursor = &out.Items[limit-1].Sequence
		}
		return nil
	})
	return
}

func (s *Store) BeginParentCommand(ctx context.Context, f ports.ParentFence) (out *ports.ParentCommand, err error) {
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, e := s.parentFence(ctx, tx, f, true)
		if e != nil {
			return e
		}
		cmd, e := scanParentCommand(tx.QueryRow(ctx, "SELECT "+parentCommandFields+` FROM ato_cluster.workflow_commands
			WHERE workflow_id=$1 AND state IN ('pending','executing','unknown')
			ORDER BY (operation='recover') DESC,(operation='stop') DESC,seq LIMIT 1 FOR UPDATE`, p.Task.ID))
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		// A retry may already have a durable graph marker or member
		// receipt. Let it reconcile and fence only fresh writes below.
		if cmd.State == ports.CommandPending {
			if e = s.requireParentCommand(ctx, tx, p, cmd.Principal, cmd.Kind); record.Is(e, ports.ErrForbidden) {
				result, err := record.DeniedCommandResult()
				if err != nil {
					return err
				}
				if e = changed(ctx, tx, ports.ErrLeaseLost, "UPDATE ato_cluster.workflow_commands SET state=$1,result=$2::jsonb WHERE id=$3 AND state=$4", ports.CommandFailed, string(result), cmd.ID, cmd.State); e != nil {
					return e
				}
				cmd.Result = result
				return s.traceParentCommand(ctx, tx, p, cmd, ports.CommandFailed, f.Fence)
			} else if e != nil {
				return e
			}
		}
		if e = changed(ctx, tx, ports.ErrLeaseLost, `UPDATE ato_cluster.workflow_commands SET state='executing' WHERE id=$1 AND workflow_id=$2 AND state=$3`,
			cmd.ID, p.Task.ID, cmd.State); e != nil {
			return e
		}
		if cmd.State != ports.CommandExecuting {
			if err := s.traceParentCommand(ctx, tx, p, cmd, ports.CommandExecuting, f.Fence); err != nil {
				return err
			}
		}
		cmd.Target.Owner, cmd.Target.Fence = f.Owner, f.Fence
		out = &cmd
		return nil
	})
	if err != nil {
		return nil, err
	}
	return
}

func (s *Store) SettleParentCommand(ctx context.Context, f ports.ParentFence, c ports.ParentCommand) error {
	if c.ParentID != f.ParentID || !json.Valid(c.Result) {
		return record.Error(ports.ErrBindingChanged)
	}
	switch c.State {
	case ports.CommandAcknowledged, ports.CommandFailed, ports.ParentCommandUnknown:
	default:
		return record.Error(ports.ErrUsage)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, e := s.parentFence(ctx, tx, f, true)
		if e != nil {
			return e
		}
		prior, e := scanParentCommand(tx.QueryRow(ctx, "SELECT "+parentCommandFields+" FROM ato_cluster.workflow_commands WHERE workflow_id=$1 AND id=$2 FOR UPDATE", p.Task.ID, c.ID))
		if e != nil {
			return e
		}
		if prior.Kind != c.Kind || prior.Sequence != c.Sequence || prior.Principal != c.Principal || prior.Target.ControlEpoch != c.Target.ControlEpoch ||
			prior.Target.Generation != c.Target.Generation || prior.Target.ChildName != c.Target.ChildName ||
			!record.Equal(prior.Target.RunID, c.Target.RunID) || !record.Equal(prior.Target.ManifestSHA, c.Target.ManifestSHA) {
			return record.Error(ports.ErrBindingChanged)
		}
		if prior.State != ports.CommandExecuting {
			if prior.State != c.State {
				return record.Error(ports.ErrBindingChanged)
			}
			var same bool
			if e = tx.QueryRow(ctx, "SELECT $1::jsonb IS NOT DISTINCT FROM $2::jsonb", string(c.Result), record.Value(prior.Result)).Scan(&same); e != nil {
				return e
			}
			if !same {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		if e = changed(ctx, tx, ports.ErrLeaseLost, "UPDATE ato_cluster.workflow_commands SET state=$1,result=$2::jsonb WHERE id=$3 AND state='executing'", c.State, string(c.Result), c.ID); e != nil {
			return e
		}
		if err := s.traceParentCommand(ctx, tx, p, c, c.State, f.Fence); err != nil {
			return err
		}
		return nil
	})
}

func (s *Store) traceParentCommand(ctx context.Context, tx pgx.Tx, p clusterParent, c ports.ParentCommand, state ports.CommandState, fence ports.Epoch) error {
	id := p.Task.ID
	if c.Target.ChildName != "" {
		if ch, err := p.Child(c.Target.ChildName); err == nil {
			id = ch.Task.ID
		}
	}
	return s.traceDAG(ctx, tx, p.Task.ID, []ports.LifecycleEntry{{TaskID: id, RunID: c.Target.RunID, CommandID: c.ID, Kind: "controller_command",
		State: string(state), Facts: map[string]any{"operation": c.Kind, "lease_epoch": fence,
			"control_epoch": c.Target.ControlEpoch, "generation": c.Target.Generation}}})
}

// FindParentControlRequest reads the frozen command admitted by the controller.
func (s *Store) FindParentControlRequest(ctx context.Context, i ports.RequestIntent) (out *ports.AdmissionReceipt, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		doc, err := s.request(ctx, tx, i)
		if err != nil || doc == nil {
			return err
		}
		r, err := s.parentAdmission(ctx, tx, doc)
		if err == nil {
			out = &r
		}
		return err
	})
	return
}
