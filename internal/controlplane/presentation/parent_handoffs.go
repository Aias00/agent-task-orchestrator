package presentation

import (
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type GraphCapacity struct {
	Occupied int `json:"occupied"`
	Limit    int `json:"max_parallel"`
}

// MemberHandoff describes the checkpoint, never a prediction of dispatch.
// The enclosing MemberOverview supplies the current task, run and generation.
type MemberHandoff struct {
	Wait         string               `json:"wait,omitempty"`
	Stage        string               `json:"stage,omitempty"`
	Process      string               `json:"child_process,omitempty"`
	ObservedAt   *time.Time           `json:"observed_at,omitempty"`
	Base         ports.GitOID         `json:"base_commit,omitempty"`
	InputTree    *ports.GitOID        `json:"input_tree,omitempty"`
	Tree         ports.GitOID         `json:"tree,omitempty"`
	Manifest     ports.SHA256         `json:"manifest_sha256,omitempty"`
	Pins         []HandoffPin         `json:"pins,omitempty"`
	PinState     string               `json:"pin_state,omitempty"`
	Input        *HandoffInput        `json:"inputs,omitempty"`
	Registration *HandoffRegistration `json:"registration,omitempty"`
	Checks       []HandoffCheck       `json:"checks,omitempty"`
}

type HandoffPin struct {
	TaskID     ports.TaskID      `json:"task_id"`
	Key        string            `json:"child_key"`
	State      string            `json:"state"`
	Generation *ports.Generation `json:"generation,omitempty"`
	RunID      ports.RunID       `json:"run_id,omitempty"`
	ProductID  ports.ProductID   `json:"product_id,omitempty"`
	Commit     ports.GitOID      `json:"commit,omitempty"`
	Tree       ports.GitOID      `json:"tree,omitempty"`
}

type HandoffInput struct {
	Stored   ports.Revision  `json:"stored_revision"`
	Selected *ports.Revision `json:"selected_revision"`
	Prepared *ports.Revision `json:"prepared_revision"`
	Covered  *ports.Revision `json:"covered_revision"`
	Pending  bool            `json:"pending"`
}

type HandoffRegistration struct {
	ID            string          `json:"receipt_id"`
	At            *int64          `json:"at,omitempty"`
	Manifest      *ports.SHA256   `json:"input_sha256,omitempty"`
	ManifestState string          `json:"manifest_state"`
	Revision      *ports.Revision `json:"input_revision,omitempty"`
	Material      *ports.SHA256   `json:"input_material_sha256,omitempty"`
}

type HandoffCheck struct {
	Criterion       string          `json:"criterion_id"`
	Status          string          `json:"status"`
	Receipt         string          `json:"receipt_id"`
	Event           ports.EventID   `json:"event_id"`
	Attempt         ports.Attempt   `json:"attempt"`
	Product         ports.ProductID `json:"product_id"`
	Base            ports.GitOID    `json:"base_commit"`
	Revision        *ports.Revision `json:"input_revision,omitempty"`
	Material        ports.SHA256    `json:"input_sha256,omitempty"`
	ProductMaterial *ports.SHA256   `json:"product_input_sha256,omitempty"`
	MaterialState   string          `json:"material_state,omitempty"`
}

// ApplyHandoffs joins only the visible snapshot, its own receipts and the
// already authorized coverage read. No additional worker reads or writes.
func (o *ParentOverview) ApplyHandoffs(p ports.ParentSnapshot, allowed func(ports.ActionHint) bool) {
	if allowed == nil || p.Task.ID == "" || o.TaskID != p.Task.ID {
		return
	}
	can := func(op ports.Operation, id ports.TaskID) bool {
		return id != "" && allowed(ports.ActionHint{Operation: op, Target: ports.TaskTarget{TaskID: id}})
	}
	if p.Definition.AutoParallel {
		if o.Summary != nil && o.Summary.Parallelism != nil {
			v := o.Summary.Parallelism
			o.Capacity = &GraphCapacity{Occupied: v.Occupied, Limit: v.GraphLimit}
		}
	} else if count, complete := parent.CheckpointSlots(p); complete {
		o.Capacity = &GraphCapacity{Occupied: count, Limit: p.Definition.MaxParallel}
	}
	rows := make(map[ports.TaskID]*MemberOverview, len(o.Children)+1)
	for i := range o.Children {
		rows[o.Children[i].TaskID] = &o.Children[i]
	}
	if o.FinalAcceptance != nil {
		rows[o.FinalAcceptance.TaskID] = o.FinalAcceptance
	}
	// The existing checkpoint counts are independent of authorized runtime
	// samples. If visibility changed after collection, retire the sample batch
	// including its overlap counts without dropping the parent summary.
	if a := o.Activity; a != nil && (slices.ContainsFunc(a.Members, func(m ports.MemberActivitySummary) bool {
		return rows[m.TaskID] == nil
	}) || slices.ContainsFunc(a.Duplicate, func(id ports.TaskID) bool { return rows[id] == nil })) {
		summary := *a
		summary.Members, summary.Duplicate = nil, nil
		summary.Observed, summary.FullRace, summary.Focused = 0, 0, 0
		o.Activity = &summary
	}
	stages := make(map[ports.TaskID]ports.MemberActivitySummary)
	if o.Activity != nil {
		for _, sample := range o.Activity.Members {
			stages[sample.TaskID] = sample
		}
	}
	visible := make(map[string]ports.ChildSnapshot)
	var authorized []ports.ChildSnapshot
	for _, child := range append(slices.Clone(p.Children), p.Final) {
		id := child.Task.ID
		row := rows[id]
		if row == nil || row.ChildKey != child.Task.ChildName || row.Generation != child.Generation ||
			!ports.Equal(row.RunID, child.RunID) || !can(ports.OpStatus, id) || !can(ports.OpEvidence, id) {
			continue
		}
		if row.Status != child.State {
			row.Handoff = &MemberHandoff{Wait: "observation_unknown"}
			continue
		}
		visible[child.Task.ChildName] = child
		authorized = append(authorized, child)
	}
	var registered map[ports.TaskID]*ports.ParentReceiptDetail
	if len(authorized) > 0 && can(ports.OpReceipts, p.Task.ID) {
		registered = record.RegisteredProductReceipts(p, authorized)
	}
	deps := make(map[string][]string)
	for _, def := range p.Definition.Children {
		deps[def.Name] = def.DependsOn
		deps[contract.FinalChild] = append(deps[contract.FinalChild], def.Name)
	}
	for _, child := range authorized {
		id := child.Task.ID
		row := rows[id]
		h := &MemberHandoff{}
		row.Handoff = h
		if sample, ok := stages[id]; ok && child.RunID != nil && sample.Run == *child.RunID && sample.Generation == child.Generation {
			h.Stage, h.Process, h.ObservedAt = sample.Stage, sample.ChildProcess, &sample.ObservedAt
		}
		h.Wait = o.handoffWait(*row, child, p)
		if product := checkpointProduct(child); product != nil && contract.ValidOID(product.Tree) {
			h.Tree = product.Tree
		}
		h.readPins(child.Manifest, deps[child.Task.ChildName], visible)
		if can(ports.OpInputList, id) {
			input := child.Input
			h.Input = &HandoffInput{Stored: input.Stored, Selected: input.Selected, Prepared: input.Prepared,
				Covered: input.Covered, Pending: input.Pending}
		}
		if receipt := registered[id]; receipt != nil {
			r := &HandoffRegistration{ID: receipt.ID, At: receipt.At, Manifest: receipt.InputSHA256, ManifestState: "unknown"}
			if contract.ValidSHA(h.Manifest) && r.Manifest != nil {
				r.ManifestState = "changed"
				if h.Manifest == *r.Manifest {
					r.ManifestState = "matched"
				}
			}
			if h.Input != nil {
				r.Revision, r.Material = receipt.InputRevision, receipt.InputMaterialSHA256
			}
			h.Registration = r
		}
	}
	for _, item := range o.RequirementCoverage {
		for _, proof := range item.Contributions {
			addHandoffCheck(rows[proof.TaskID], proof, p.RequirementChecks[proof.ReceiptID])
		}
		if proof := item.FinalEvidence; proof != nil {
			addHandoffCheck(rows[proof.TaskID], *proof, p.RequirementChecks[proof.ReceiptID])
		}
	}
}

func (o *ParentOverview) handoffWait(row MemberOverview, child ports.ChildSnapshot, p ports.ParentSnapshot) string {
	switch {
	case o.StopRequested:
		return "stopped"
	case row.Status == "unknown":
		return "observation_unknown"
	case inputGap(child):
		return "input_pending"
	case row.RegistrationGap != "" || row.DisplayPhase == ports.PhaseAwaitingParentReceipt:
		return waitingParentRegistration
	case row.Status == "running" && row.Handoff.Stage == "review":
		return "review"
	case row.Status == "running" && row.Handoff.Process != "running":
		return "observation_unknown"
	case o.Summary != nil && o.Summary.Parallelism != nil && parallelGate(p, child) == "dependency_unknown":
		return "dependency_unknown"
	case row.Category == "waiting_dependencies":
		return "dependencies"
	case row.Reason == string(ports.ErrNodeCapacity):
		return "node_capacity"
	case row.Reason == string(ports.ErrNodeUnavailable):
		return "node_unavailable"
	case (row.Status == "pending" || row.Status == "retry_pending") && o.Capacity != nil && o.Capacity.Occupied >= o.Capacity.Limit:
		return "graph_capacity"
	case row.Category == "queued":
		return "scheduler"
	}
	return ""
}

// Preserve the actual integration order. Do not expose bundle metadata,
// historical identifiers, counts of hidden members or a speculative edge.
func (h *MemberHandoff) readPins(manifest *ports.IntegrationManifest, expected []string, visible map[string]ports.ChildSnapshot) {
	if manifest == nil {
		return
	}
	h.Manifest, h.Base, h.InputTree = manifest.Digest, manifest.Base, manifest.InputTree
	h.PinState = "matched"
	if len(manifest.Dependencies) != len(expected) || !contract.ValidSHA(h.Manifest) || !contract.ValidOID(h.Base) {
		h.PinState = "unknown"
	}
	seen := make(map[string]bool)
	matches := parent.CheckpointPinMatcher(manifest)
	for _, pin := range manifest.Dependencies {
		up, ok := visible[pin.ChildName]
		if !ok || up.Task.ID != pin.TaskID || !slices.Contains(expected, pin.ChildName) || seen[pin.ChildName] {
			h.PinState = "unknown"
			continue
		}
		seen[pin.ChildName] = true
		item := HandoffPin{Key: pin.ChildName, TaskID: pin.TaskID, State: "unknown"}
		switch {
		case up.State == "unknown" || up.Artifact == nil:
			h.PinState = "unknown"
		case inputGap(up) || !matches(up):
			item.State = "changed"
			if h.PinState == "matched" {
				h.PinState = "changed"
			}
		default:
			item.State, item.Generation, item.RunID, item.ProductID = "matched", &up.Generation, pin.RunID, pin.ProductID
			item.Commit, item.Tree = pin.Commit, pin.Tree
		}
		h.Pins = append(h.Pins, item)
	}
}

func addHandoffCheck(row *MemberOverview, proof ports.RequirementEvidence, v ports.RequirementVerification) {
	if row == nil || row.Handoff == nil || v.TaskID != proof.TaskID || v.CriterionID != proof.CriterionID || row.RunID == nil ||
		!ports.Equal(row.RunID, proof.RunID) || !ports.Equal(&row.Generation, proof.Generation) ||
		row.ProductID != nil && *row.ProductID != v.ProductID ||
		proof.Source != ports.ProofHostCheck || !contract.ValidSHA(ports.SHA256(proof.ReceiptID)) ||
		row.Handoff.PinState != "matched" || slices.ContainsFunc(row.Handoff.Checks, func(c HandoffCheck) bool {
		return c.Criterion == proof.CriterionID
	}) {
		return
	}
	h := row.Handoff
	check := HandoffCheck{Criterion: proof.CriterionID, Status: proof.Status, Receipt: proof.ReceiptID,
		Event: v.Event, Attempt: v.Attempt, Product: v.ProductID, Base: v.Base}
	if h.Input != nil {
		if v.Selected != nil && *v.Selected >= 0 && *v.Selected <= h.Input.Stored {
			h.Input.Selected = v.Selected
		}
		if v.Prepared != nil && *v.Prepared >= 0 && *v.Prepared <= h.Input.Stored {
			h.Input.Prepared = v.Prepared
		}
		check.Revision, check.Material = &v.InputRevision, v.InputSHA256
		check.ProductMaterial = v.ProductInputSHA256
		check.MaterialState = "unknown"
		if r := h.Registration; r != nil && r.Revision != nil && r.Material != nil &&
			v.ProductInputSHA256 != nil && contract.ValidSHA(*v.ProductInputSHA256) {
			check.MaterialState = "changed"
			if v.InputRevision == h.Input.Stored && v.InputRevision == *r.Revision &&
				v.InputSHA256 == *v.ProductInputSHA256 && v.InputSHA256 == *r.Material {
				check.MaterialState = "matched"
			}
		}
	}
	h.Checks = append(h.Checks, check)
}
