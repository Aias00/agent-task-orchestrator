package cluster

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var workflowError = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,95}$`)

func (n *Node) legacyWorkflowQuery(ctx context.Context, ex ports.ChildExecution) (map[string]any, error) {
	ch := ex.Child
	id := ch.Task.ID
	if ex.Manifest.Base == "" {
		return map[string]any{"state": "absent"}, nil
	}
	report, err := n.Parent.Backend.QueryLegacyChild(ctx, ex)
	if err != nil {
		return nil, err
	}
	if report.Run == nil {
		if report.State == "unknown" {
			return map[string]any{"state": "unknown", "error": ports.ErrCleanupBlocked}, nil
		}
		if ch.RunID != nil || ch.State == "launching" || ch.State == "resuming" {
			run, err := n.Journal.LastRun(ctx, id)
			if err != nil {
				return nil, err
			}
			if run != nil || ch.RunID != nil {
				return map[string]any{"state": "unknown", "error": ports.ErrExecutionUnknown}, nil
			}
		}
		return map[string]any{"state": report.State}, nil
	}

	run := report.Run.Binding.RunID
	// A reply can be lost before the controller commits run_id. Bind the
	// status read to the observed local run under this same member lock.
	observed := ex
	observed.Child.RunID = &run
	status := ports.StatusRequest{Target: ports.TaskTarget{TaskID: id}, IncludeRecovery: true}
	view, err := n.Parent.Runtime.ReadMemberEvidence(ctx, observed, ports.NodeEvidenceRequest{
		TaskID: id, Operation: ports.OpStatus, Status: &status, LegacyWorkflow: true})
	if err != nil {
		return nil, err
	}
	if view.Status == nil || view.Status.Run == nil || view.Status.Run.Binding.RunID != run ||
		view.Status.Run.Binding.Task.ID != id || view.Status.Task.Task.ID != id ||
		!record.Equal(view.Status.Run.Binding.Task.Generation, &ch.Generation) ||
		view.Status.Run.State != report.Run.State || !record.Equal(view.Status.Run.Outcome, report.Run.Outcome) ||
		!record.Equal(view.Status.Run.Reason, report.Run.Reason) || view.Status.Run.Stop != report.Run.Stop {
		return nil, contract.Error(ports.ErrBindingChanged, &id)
	}
	var pending []map[string]any
	if view.Status.Task.State == "waiting_input" || view.Status.Task.State == "stopped" {
		open := "open"
		questions, err := n.Parent.Backend.Store.Questions(ctx, &id, &open)
		if err != nil {
			return nil, err
		}
		pending = make([]map[string]any, 0, len(questions))
		for _, question := range questions {
			if contract.ValidID(string(question.ID), "request") {
				pending = append(pending, map[string]any{"request_id": question.ID})
			}
		}
	}
	return legacyWorkflowReport(ex, report, *view.Status, pending, record.Now()), nil
}

func legacyWorkflowReport(ex ports.ChildExecution, report ports.ChildReport, status ports.StatusView, pending []map[string]any, now float64) map[string]any {
	run := status.Run
	id := ex.Child.Task.ID
	projected := presentation.New().Status(status)
	obs := status.LegacyWorkflow
	if obs == nil {
		obs = &ports.WorkflowRunObservation{}
	}
	out := map[string]any{"state": report.State, "execution_policy": ports.ObserverOnly, "execution_deadline": nil,
		"run_id": run.Binding.RunID, "task_status": status.Task.State, "run_outcome": run.Outcome, "run_error": legacyWorkflowError(run.Reason),
		"settled_at": nil, "observed_at": now, "elapsed_seconds": nil, "stage": projected["stage"],
		"watchdog": projected["watchdog"], "reviewer_configured": ex.Frozen.Reviewer != nil, "authentication_evidence": projected["authentication_evidence"],
		"timeout_seconds": run.LegacyTimeoutSeconds, "legacy_timeout_seconds": run.LegacyTimeoutSeconds, "timeout_source": nil,
		"owner_execution_policy": nil, "input": obs.Input, "input_revision": nil, "input_material_sha256": nil, "runtime_evidence": obs.RuntimeEvidence}
	end := now
	if run.FinishedAt != nil {
		end = float64(run.FinishedAt.UnixNano()) / 1e9
		out["settled_at"] = end
	}
	if history, ok := projected["run_history"]; ok {
		bits, _ := json.Marshal(history)
		var rows []record.Object
		if json.Unmarshal(bits, &rows) == nil {
			for _, row := range rows {
				if record.Get[ports.RunID](row, "run_id") != run.Binding.RunID {
					continue
				}
				if created := record.Get[*float64](row, "created_at"); created != nil {
					out["elapsed_seconds"] = max(0, end-*created)
				}
				out["timeout_seconds"] = record.Get[*int64](row, "timeout_seconds")
				out["legacy_timeout_seconds"] = out["timeout_seconds"]
				out["timeout_source"] = record.Get[*string](row, "timeout_source")
				break
			}
		}
	}
	if selected, ok := obs.Input["snapshot"].(map[string]any); ok {
		out["input_revision"], out["input_material_sha256"] = selected["revision"], selected["sha256"]
	}
	if run.Outcome != nil && *run.Outcome == "completed" {
		out["input_revision"] = obs.Input["covered_revision"]
	}
	if pending != nil {
		out["pending"] = pending
	}
	if run.State == ports.RunRunning {
		out["owner_execution_policy"] = "legacy_or_unknown"
		if obs.Owner != nil && obs.Owner.Declaration.Policy == ports.ObserverOnly {
			out["owner_execution_policy"] = ports.ObserverOnly
		}
	}
	if run.State != ports.RunSettled {
		if run.State == ports.RunLaunching && obs.LaunchPending {
			out["state"] = "launching"
			return out
		}
		out["state"], out["error"], out["runtime"], out["handover"] = "unknown", ports.ErrExecutionUnknown, nil, "unknown"
		if obs.ExecutorLive {
			out["state"], out["error"] = "running", nil
			if owner := obs.Owner; owner != nil {
				d := owner.Declaration
				out["runtime"] = map[string]any{"role": d.Role, "version": d.Version,
					"schema_version": d.Schema, "handover_protocol": d.Handover, "execution_policy": out["owner_execution_policy"],
					"execution_deadline": nil, "reported_at": publicLegacyRunTime(owner.ObservedAt),
					"capabilities": []string{"drain", "run_reconciliation", "stop_fencing"}}
				if d.Schema == ports.LocalSchemaVersion && d.Handover == ports.RuntimeHandoverVersion {
					out["handover"] = "compatible"
				}
			}
		}
		return out
	}
	if obs.ChildCleanupPending {
		out["state"], out["error"] = "unknown", ports.ErrCleanupBlocked
		return out
	}
	out["recovery"] = boundNodeRecovery(&status, id, run.Binding.RunID, &ex.Child.Generation)
	if report.State == "unknown" {
		out["error"] = ports.ErrExecutionUnknown
		if obs.Input["acknowledgement_unknown"] == true {
			out["error"] = ports.ErrInputDeliveryUnknown
		}
		return out
	}
	if run.Stop && status.Task.State != "completed" {
		out["state"], out["error"] = "stopped", ports.ErrStopped
		return out
	}
	if report.State == "verified" && report.Product != nil {
		var review any
		if ex.Frozen.Reviewer != nil {
			review = map[string]any{"approval_usable": true}
		}
		out["product_id"], out["criterion_evidence"], out["review"] = report.Product.ID, projected["criterion_evidence"], review
		return out
	}
	out["state"], out["error"] = "blocked", ports.ErrorCode("INCOMPLETE")
	if status.Task.State == "waiting_input" {
		out["state"] = "waiting_input"
	}
	fields := record.Get[record.Object](record.Object{"report": report.Document}, "report")
	if why := legacyWorkflowError(record.Get[*ports.ErrorCode](fields, "error")); why != nil {
		out["error"] = why
	} else if status.Task.State == "completed" && status.Task.Blocker == nil && run.Outcome != nil && *run.Outcome == "completed" {
		out["error"] = ports.ErrChecksRequired
	}
	return out
}

func legacyWorkflowError(code *ports.ErrorCode) any {
	if code != nil && workflowError.MatchString(string(*code)) {
		return *code
	}
	return nil
}

func publicLegacyRunTime(at *time.Time) any {
	if at == nil {
		return nil
	}
	return float64(at.UnixNano()) / 1e9
}
