package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// ActivityAt reads the original activity-file protocol used by Observer.
// A missing or unfamiliar file provides no process or terminal evidence.
func ActivityAt(root string, task ports.TaskID, run ports.RunID) *time.Time {
	dir, err := runDirectory(root, task, run)
	if err != nil {
		return nil
	}
	info, err := os.Lstat(filepath.Join(dir, "last-activity"))
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	at := info.ModTime()
	return &at
}

// ReadExecutionEvidence projects durable material and handoff facts with no
// provider call. The presentation layer applies its own scope/redaction rules.
func ReadExecutionEvidence(ctx context.Context, rows ports.TaskRows, material ports.TaskMaterialTx,
	task ports.TaskRecord, run ports.RunRecord) (ports.InputProgress, *ports.Handoff, error) {
	return readExecutionEvidence(ctx, rows, material, task, run, nil)
}

// ReadExecutionView includes the run environment from the same event scan.
func ReadExecutionView(ctx context.Context, rows ports.TaskRows, material ports.TaskMaterialTx,
	task ports.TaskRecord, run ports.RunRecord) (ports.InputProgress, *ports.Handoff, *ports.RunEnvironment, error) {
	environment := newEnvironment(task, run)
	inputs, handoff, err := readExecutionEvidence(ctx, rows, material, task, run, environment)
	if err != nil {
		return inputs, handoff, nil, err
	}
	if environment.snapshotError != nil {
		// A bad environment receipt cannot authenticate an environment,
		// but the independently bound run and input state remain readable.
		return inputs, handoff, nil, nil
	}
	return inputs, handoff, environment.finish(run), nil
}

func readExecutionEvidence(ctx context.Context, rows ports.TaskRows, material ports.TaskMaterialTx,
	task ports.TaskRecord, run ports.RunRecord, environment *environmentEvidence) (ports.InputProgress, *ports.Handoff, error) {
	var progress ports.InputProgress
	call, cancel := short(ctx)
	inputs, err := material.StoredInputs(call, task.Summary.Task.ID)
	cancel()
	if err != nil {
		return progress, nil, err
	}
	progress.Stored = ports.Revision(len(inputs))
	if task.Product != nil {
		progress.Covered = task.Product.InputRevision
	}
	agent := task.Spec.Contract.Agent
	if run.Kind == ports.RunRecheck || run.Kind == ports.RunHostGit ||
		run.Preparation != nil && run.Preparation.VerificationOnly {
		progress.DeliveryMode = "verification"
	} else if agent.Transport == ports.WorkerAppServer {
		progress.DeliveryMode = "native"
	} else if agent.Kind == "" || agent.Kind == ports.ProviderCodex {
		progress.DeliveryMode = "batch_next_run"
	} else {
		progress.DeliveryMode = "live_unsupported"
	}
	progress.Pending = progress.Stored > 0 && (progress.Covered == nil || progress.Stored > *progress.Covered)
	var handoff *ports.Handoff

	var evidenceErr error
	err = readEvents(ctx, rows, task.Summary.Task.ID, func(e ports.Event) {
		if evidenceErr != nil || e.Ref.RunID == nil || *e.Ref.RunID != run.Binding.RunID {
			return
		}
		if environment != nil {
			environment.observe(e)
		}
		switch e.Kind {
		case "task_input_snapshot", "task_input_offer", "native_input_offered", "native_input_ack", "native_input_rejected", "native_input_reconciled":
			var d struct {
				Revision  *ports.Revision `json:"revision"`
				Rejection string          `json:"rejection"`
			}
			if json.Unmarshal(e.Detail, &d) != nil || d.Revision == nil || *d.Revision < 0 || *d.Revision > progress.Stored {
				evidenceErr = invalid(ports.ErrStateCorrupt)
				return
			}
			switch e.Kind {
			case "task_input_snapshot":
				progress.Selected = d.Revision
			case "task_input_offer":
				progress.Prepared = d.Revision
			case "native_input_offered":
				progress.NativeOffered, progress.NativeDelivery = d.Revision, "delivery_unknown"
			case "native_input_rejected":
				progress.NativeDelivery = "native_rejected"
				switch d.Rejection {
				case "live_unsupported", "turn_not_steerable":
					progress.NativeDelivery = d.Rejection
				}
			case "native_input_reconciled":
				progress.NativeDelivery = "operator_reconciled"
			case "native_input_ack":
				progress.NativeDelivery = "runtime_acknowledged"
				if progress.NativeAck == nil || *d.Revision > *progress.NativeAck {
					progress.NativeAck = d.Revision
				}
			}
		case "worker_dispatch_open":
			ref := e.Ref
			var d struct {
				Attempt  ports.Attempt   `json:"attempt"`
				Revision ports.Revision  `json:"revision"`
				InputSHA ports.SHA256    `json:"input_sha256"`
				Handoff  *ports.EventRef `json:"handoff"`
			}
			if json.Unmarshal(e.Detail, &d) != nil || d.Attempt < 1 || !contract.ValidSHA(d.InputSHA) || d.Revision < 0 || d.Revision > progress.Stored {
				return // Historical worker dispatch precedes the additive fields.
			}
			if d.Handoff == nil {
				if d.Attempt == 1 && run.Kind == ports.RunInitial {
					binding := run.Binding
					binding.Attempt = d.Attempt
					handoff = &ports.Handoff{Version: 1, Producer: "runtime", Subtype: "worker_attempt", Status: "not_applicable",
						Binding: binding, Dispatch: &ref, Inputs: ports.InputSnapshot{Revision: d.Revision, Digest: d.InputSHA}}
				}
			} else {
				if handoff == nil || len(handoff.Evidence) == 0 || !sameEvidenceRef(*d.Handoff, handoff.Evidence[0]) ||
					handoff.Binding.Attempt != d.Attempt || handoff.Inputs.Revision != d.Revision || handoff.Inputs.Digest != d.InputSHA {
					evidenceErr = invalid(ports.ErrInvalidEvidence)
					return
				}
				handoff.Dispatch = &ref
			}
		case "worker_handoff":
			var d struct {
				Version  int             `json:"version"`
				Producer string          `json:"producer"`
				Subtype  string          `json:"subtype"`
				FactsSHA ports.SHA256    `json:"facts_sha256"`
				Facts    json.RawMessage `json:"facts"`
			}
			if json.Unmarshal(e.Detail, &d) != nil || d.Version != 1 || d.Producer != "runtime" || d.Subtype != "worker_attempt" {
				return
			}
			canonical, err := contract.CanonicalJSON(d.Facts)
			if err != nil || contract.SHA256(canonical) != d.FactsSHA {
				evidenceErr = invalid(ports.ErrInvalidEvidence)
				return
			}
			var f struct {
				Binding struct {
					Task    ports.TaskID  `json:"task_id"`
					Run     ports.RunID   `json:"run_id"`
					Attempt ports.Attempt `json:"attempt"`
				} `json:"binding"`
				Revision ports.Revision  `json:"selected_revision"`
				Inputs   ports.SHA256    `json:"input_sha256"`
				Covered  *ports.Revision `json:"covered_revision"`
			}
			if json.Unmarshal(d.Facts, &f) != nil || f.Binding.Task != task.Summary.Task.ID || f.Binding.Run != run.Binding.RunID ||
				f.Binding.Attempt < 1 || f.Revision < 0 || f.Revision > progress.Stored || !contract.ValidSHA(f.Inputs) {
				evidenceErr = invalid(ports.ErrBindingChanged)
				return
			}
			binding := run.Binding
			binding.Attempt = f.Binding.Attempt
			handoff = &ports.Handoff{Version: d.Version, Producer: d.Producer, Subtype: d.Subtype, Status: "prepared", Binding: binding,
				Inputs: ports.InputSnapshot{Revision: f.Revision, Digest: f.Inputs}, Covered: f.Covered, Evidence: []ports.EventRef{e.Ref},
				Facts: d.Facts, FactsSHA: &d.FactsSHA}
		}
	})
	if err != nil {
		return progress, nil, err
	}
	if evidenceErr != nil {
		return progress, nil, evidenceErr
	}
	return progress, handoff, nil
}

func sameEvidenceRef(a, b ports.EventRef) bool {
	return a.ID == b.ID && a.TaskID == b.TaskID && a.SourceInstance == b.SourceInstance && record.Equal(a.RunID, b.RunID)
}
