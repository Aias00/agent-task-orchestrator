package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// The current fence authorizes inspection and settlement only. Reconstruct
// the original digest even when STOP has advanced the command version.
func (n *Node) memberLaunchEntry(ctx context.Context, ex ports.ChildExecution, kind ports.RunKind, fields record.Object) (*ports.JournalEntry, error) {
	version := record.Get[int64](fields, "launch_version")
	current := int64(ex.Control.ControlEpoch) + 1
	if version == 0 {
		version = current
		if ex.Authority != nil && ex.Authority.Stop && current > 1 {
			version-- // legacy in-flight checkpoint preceding STOP
		}
	}
	if version < 1 || version > current {
		return nil, contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	original := ex
	original.Control.ControlEpoch = ports.Epoch(version - 1)
	cmd, nf, err := launchCommand(original, kind)
	if err != nil {
		return nil, err
	}
	if version != current {
		cmd.State = ports.CommandUnknown
		nf.Version = current
	}
	return n.Journal.ReadCommand(ctx, nf, cmd)
}

func unknownDispatch(r ports.ChildReport) (ports.ChildReport, error) {
	r.State = "unknown"
	var err error
	r.Document, err = contract.Encode(map[string]any{"state": r.State, "error": ports.ErrExecutionUnknown})
	return r, err
}

func (n *Node) finishMemberLaunch(ctx context.Context, j ports.JournalEntry, applied bool) error {
	fields := map[string]any{}
	if applied {
		fields["run_id"] = j.RunID
	} else {
		fields["dispatch_not_issued"] = true
	}
	var err error
	j.Receipt, err = contract.Encode(fields)
	if err != nil {
		return err
	}
	return n.Journal.FinishCommand(ctx, j)
}

// Called with the member lock held. Only the preparation event committed
// with this exact command can bridge a crash before RecordPrepared.
func (n *Node) reconcileMemberLaunch(ctx context.Context, ex ports.ChildExecution, j ports.JournalEntry, report ports.ChildReport) (ports.ChildReport, error) {
	if report.Run == nil {
		return unknownDispatch(report)
	}
	id := report.Run.Binding.RunID
	if j.State == ports.EffectApplied {
		// Once a retry has settled, the checkpoint drops resume_from and
		// subsequent reads can identify an earlier initial command.
		if !record.Equal(j.RunID, &id) {
			return report, nil
		}
		var fields struct {
			NotIssued bool `json:"dispatch_not_issued"`
		}
		if err := json.Unmarshal(j.Receipt, &fields); err != nil {
			return ports.ChildReport{}, err
		}
		if !fields.NotIssued {
			return report, nil
		}
	}
	run, err := n.Parent.Backend.Store.Run(ctx, id)
	if err != nil {
		return ports.ChildReport{}, err
	}
	if run.Binding.Task.ID != ex.Child.Task.ID || run.Binding.RunID != id || run.State != report.Run.State || run.Preparation == nil {
		return unknownDispatch(report)
	}
	if j.RunID == nil {
		if run.Preparation.CommandID != j.Command.ID || run.Launch != nil || run.Executor != nil {
			return unknownDispatch(report)
		}
	} else if *j.RunID != id || (run.Preparation.CommandID != "" && run.Preparation.CommandID != j.Command.ID) {
		return unknownDispatch(report)
	}
	state := ports.EffectUnknown
	switch {
	case run.Launch != nil && run.Launch.Claimed:
		state = ports.EffectApplied
	case run.Launch != nil:
		state = run.Launch.Receipt.State
	case run.Executor != nil && (run.State == ports.RunSettled || report.State == "running"):
		state = ports.EffectApplied
	case run.Executor == nil && run.Child == nil && (run.State == ports.RunLaunching || run.State == ports.RunSettled):
		state = ports.EffectNotIssued
	}
	if state == ports.EffectNotIssued || state == ports.EffectRejected {
		if run.State != ports.RunSettled {
			if run.Launch != nil || run.Executor != nil || run.Child != nil {
				return unknownDispatch(report)
			}
			if err := n.Parent.Backend.Runtime.Stop(ctx, ex.Child.Task, &id); err != nil {
				return ports.ChildReport{}, err
			}
			report, err = n.Parent.Backend.QueryChild(ctx, ex)
			if err != nil {
				return ports.ChildReport{}, err
			}
			if report.Run == nil || report.Run.Binding.RunID != id || report.Run.State != ports.RunSettled || report.State == "unknown" {
				return unknownDispatch(report)
			}
		}
	} else if state != ports.EffectApplied {
		return unknownDispatch(report)
	}
	if j.State != ports.EffectApplied {
		if j.RunID == nil && j.Fence.Version == j.Command.Version {
			if err := n.Journal.RecordPrepared(ctx, j, id); err != nil {
				return ports.ChildReport{}, err
			}
			j.RunID = &id
		}
		if err := n.finishMemberLaunch(ctx, j, state == ports.EffectApplied); err != nil {
			return ports.ChildReport{}, err
		}
	}
	return report, nil
}
