package presentation

import (
	"fmt"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ParentParallelism explains the authorized checkpoint. Candidate counts
// exclude final acceptance, while occupied slots include its reservation.
type ParentParallelism struct {
	Mode                 string   `json:"mode"`
	Source               string   `json:"source"`
	Width                int      `json:"width"`
	Recommended          int      `json:"recommended"`
	GraphLimit           int      `json:"graph_limit"`
	Occupied             int      `json:"occupied"`
	WaitingDependencies  int      `json:"waiting_dependencies"`
	DependencyUnknown    int      `json:"dependency_unknown"`
	Ready                int      `json:"ready"`
	CapacityLimited      int      `json:"capacity_limited"`
	AdditionalUpperBound int      `json:"additional_upper_bound"`
	ResourceStatus       string   `json:"resource_status"`
	UnknownSignals       []string `json:"unknown_signals,omitempty"`
	LastNodeCapacity     int      `json:"last_node_capacity,omitempty"`
	LastNodeUnavailable  int      `json:"last_node_unavailable,omitempty"`
	FinalGate            string   `json:"final_gate,omitempty"`
}

func parentParallelism(p ports.ParentSnapshot, allowed func(ports.ActionHint) bool, now time.Time) *ParentParallelism {
	if !p.Definition.AutoParallel || allowed == nil {
		return nil
	}
	// VisibleParent retains the frozen definitions and checkpoint document.
	// Even an aggregate width or a slot bound could identify a hidden peer.
	if _, complete := parent.CheckpointSlots(p); !complete {
		return nil
	}
	for _, m := range parentMembers(p) {
		if m.Task.ID == "" || !allowed(ports.ActionHint{Operation: ports.OpStatus, Target: ports.TaskTarget{TaskID: m.Task.ID}}) {
			return nil
		}
	}
	// Status has neither this round's product rechecks nor a trusted sample
	// from the scheduling authority. In particular, a CLI's runtime limit
	// or the checkpoint's saved pins cannot supply those observations.
	decision, err := parent.DecideParallelDispatch(p, nil, parent.ParallelResources{}, now)
	if err != nil {
		return nil
	}
	plan, err := contract.AnalyzeParallelPlan(p.Definition.Children)
	if err != nil {
		return nil
	}
	out := &ParentParallelism{
		Mode: ports.ParentParallelAuto, Source: "checkpoint_estimate",
		Width: plan.Width, Recommended: plan.Recommended,
		Occupied: decision.Occupied, GraphLimit: decision.GraphLimit, ResourceStatus: "unknown",
	}
	ready := make(map[string]bool, len(decision.Ready))
	for _, candidate := range decision.Ready {
		if candidate.Name == parent.Final {
			continue
		}
		ready[candidate.Name] = true
		if candidate.Resources.Additional == 0 {
			out.CapacityLimited++
		}
		for _, reason := range candidate.Resources.Unknown {
			// Keep only signal classes. Placement names and diagnostic
			// payloads have separate authority and freshness requirements.
			if !slices.Contains(out.UnknownSignals, reason.Signal) {
				out.UnknownSignals = append(out.UnknownSignals, reason.Signal)
			}
		}
	}
	slices.Sort(out.UnknownSignals)
	for _, child := range p.Children {
		if ready[child.Task.ChildName] {
			out.Ready++
			switch ports.ErrorCode(stringField(child.Document, "error")) {
			case ports.ErrNodeCapacity:
				out.LastNodeCapacity++
			case ports.ErrNodeUnavailable:
				out.LastNodeUnavailable++
			}
			continue
		}
		switch parallelGate(p, child) {
		case "waiting_dependencies":
			out.WaitingDependencies++
		case "dependency_unknown":
			out.DependencyUnknown++
		}
	}
	out.FinalGate = parallelGate(p, p.Final)
	// Placement bounds can refer to the same slots. Never sum them or
	// publish the simulated Next candidate as an admission.
	out.AdditionalUpperBound = min(out.Ready-out.CapacityLimited, max(0, out.GraphLimit-out.Occupied))
	return out
}

func parallelGate(p ports.ParentSnapshot, child ports.ChildSnapshot) string {
	if p.Stop || (child.State != "pending" && child.State != "retry_pending") {
		return ""
	}
	gate := ""
	for _, dep := range parent.DependencyEvidence(p, child) {
		if dep.Reason == "dependency_not_passed" && dep.State != "unknown" {
			return "waiting_dependencies"
		}
		if dep.Reason != "" {
			gate = "dependency_unknown"
		}
	}
	return gate
}

func (v *ParentParallelism) text() string {
	label := fmt.Sprintf("auto checkpoint estimate · width %d · recommended %d · %d/%d slots occupied",
		v.Width, v.Recommended, v.Occupied, v.GraphLimit)
	label += fmt.Sprintf(" · %d waiting for dependencies · %d dependency checks unknown · %d ready before capacity checks",
		v.WaitingDependencies, v.DependencyUnknown, v.Ready)
	label += fmt.Sprintf(" · %d capacity limited · at most %d from this ready set · resources unknown",
		v.CapacityLimited, v.AdditionalUpperBound)
	if v.FinalGate == "dependency_unknown" {
		label += " · final dependency checks unknown"
	}
	if v.LastNodeCapacity > 0 || v.LastNodeUnavailable > 0 {
		label += fmt.Sprintf(" · last placement errors: %d node capacity, %d node unavailable", v.LastNodeCapacity, v.LastNodeUnavailable)
	}
	return label
}
