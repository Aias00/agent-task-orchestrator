package runtime

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ReadContextManifest projects the stored per-attempt context assembly
// manifests, byte accounting, over-budget rejections, and input delivery
// stages without modifying prompt assembly or exposing raw prompts.
func ReadContextManifest(
	ctx context.Context,
	rows ports.TaskRows,
	material ports.TaskMaterialTx,
	task ports.TaskRecord,
	run *ports.RunRecord,
) (ports.ContextManifestView, error) {
	out := ports.ContextManifestView{
		TaskID:     task.Summary.Task.ID,
		Generation: task.Summary.Task.Generation,
		LimitBytes: promptLimit,
		Attempts:   []ports.ContextAttemptManifest{},
	}
	if run == nil {
		return out, nil
	}
	runID := run.Binding.RunID
	out.RunID = &runID

	if material != nil {
		progress, _, err := ReadExecutionEvidence(ctx, rows, material, task, *run)
		if err != nil {
			return out, err
		}
		out.DeliveryStages = &progress
	}

	var events []ports.Event
	// A nil cursor returns the newest page; start forward pagination at zero.
	zero := ports.EventID(0)
	after := &zero
	for {
		call, cancel := short(ctx)
		page, err := rows.Events(call, task.Summary.Task.ID, after, 200)
		cancel()
		if err != nil {
			return out, err
		}
		events = append(events, page...)
		if len(page) < 200 {
			break
		}
		last := page[len(page)-1].Ref.ID
		after = &last
	}

	out.Attempts, out.Rejections = buildContextManifestFromEvents(runID, events)
	return out, nil
}

func buildContextManifestFromEvents(runID ports.RunID, events []ports.Event) ([]ports.ContextAttemptManifest, []ports.ContextRejectionRecord) {
	attempts := []ports.ContextAttemptManifest{}
	var rejections []ports.ContextRejectionRecord
	byDispatch := map[ports.EventID]int{}
	for _, e := range events {
		if e.Ref.RunID == nil || *e.Ref.RunID != runID {
			continue
		}
		switch e.Kind {
		case "worker_dispatch_open":
			manifest, ok := decodeDispatchManifest(e)
			if !ok {
				continue
			}
			byDispatch[e.Ref.ID] = len(attempts)
			attempts = append(attempts, manifest)
		case "worker_dispatch_resolved":
			var d struct {
				DispatchID ports.EventID `json:"dispatch_id"`
				State      string        `json:"state"`
				Reason     string        `json:"reason"`
			}
			if json.Unmarshal(e.Detail, &d) == nil {
				if idx, ok := byDispatch[d.DispatchID]; ok {
					if d.State != "" {
						attempts[idx].DispatchState = d.State
					}
					attempts[idx].DispatchReason = d.Reason
				}
			}
		case "worker_context_rejected":
			var d struct {
				Attempt    ports.Attempt `json:"attempt"`
				Reason     string        `json:"reason"`
				Bytes      int           `json:"bytes"`
				LimitBytes int           `json:"limit_bytes"`
			}
			if json.Unmarshal(e.Detail, &d) == nil {
				limit := d.LimitBytes
				if limit <= 0 {
					limit = promptLimit
				}
				rejections = append(rejections, ports.ContextRejectionRecord{
					EventID:    e.Ref.ID,
					Attempt:    d.Attempt,
					Code:       ports.ErrorCode("WORKER_CONTEXT_TOO_LARGE"),
					Reason:     d.Reason,
					Bytes:      d.Bytes,
					LimitBytes: limit,
				})
			}
		}
	}
	for i := 1; i < len(attempts); i++ {
		attempts[i].Diff = diffContextAttempts(attempts[i-1], attempts[i])
	}
	return attempts, rejections
}

func decodeDispatchManifest(e ports.Event) (ports.ContextAttemptManifest, bool) {
	var d struct {
		Attempt         ports.Attempt         `json:"attempt"`
		SpecSHA         ports.SHA256          `json:"spec_sha256"`
		ContractViewSHA ports.SHA256          `json:"contract_view_sha256"`
		PromptSHA       ports.SHA256          `json:"prompt_sha256"`
		Revision        ports.Revision        `json:"revision"`
		InputSHA        ports.SHA256          `json:"input_sha256"`
		Assembly        ports.ContextAssembly `json:"assembly"`
	}
	if json.Unmarshal(e.Detail, &d) != nil || d.Attempt < 1 {
		return ports.ContextAttemptManifest{}, false
	}
	groups := ports.ContextManifestGroups{
		ContractAndInputs: []ports.ContextManifestItem{},
		CurrentStage:      []ports.ContextManifestItem{},
		HistoricalHandoff: []ports.ContextManifestItem{},
	}
	knownBytes := 0
	var missingBytes []string
	for _, item := range d.Assembly.Items {
		proj := ports.ContextManifestItem{
			Kind:     item.Kind,
			Required: item.Required,
			Included: item.Included,
			Digest:   item.Digest,
			Reason:   item.Reason,
			Bytes:    item.Bytes,
		}
		if item.Ref != nil {
			proj.EventID = item.Ref.ID
			proj.RunID = item.Ref.RunID
		}
		if item.Included {
			if item.Bytes != nil {
				knownBytes += *item.Bytes
			} else if !slices.Contains(missingBytes, item.Kind) {
				missingBytes = append(missingBytes, item.Kind)
			}
		}
		switch contextGroupFor(item.Kind) {
		case "contract_and_inputs":
			groups.ContractAndInputs = append(groups.ContractAndInputs, proj)
		case "current_stage":
			groups.CurrentStage = append(groups.CurrentStage, proj)
		default:
			groups.HistoricalHandoff = append(groups.HistoricalHandoff, proj)
		}
	}
	slices.Sort(missingBytes)
	out := ports.ContextAttemptManifest{
		Attempt:               d.Attempt,
		DispatchEventID:       e.Ref.ID,
		DispatchState:         "open",
		SelectedInputRevision: d.Revision,
		KnownBytes:            knownBytes,
		MissingBytesItems:     missingBytes,
		Groups:                groups,
	}
	if contract.ValidSHA(d.InputSHA) {
		out.InputSHA256 = d.InputSHA
	}
	if contract.ValidSHA(d.SpecSHA) {
		out.SpecSHA256 = d.SpecSHA
	}
	if contract.ValidSHA(d.ContractViewSHA) {
		out.ContractViewSHA256 = d.ContractViewSHA
	}
	if contract.ValidSHA(d.PromptSHA) {
		out.PromptSHA256 = d.PromptSHA
	}
	return out, true
}

func contextGroupFor(kind string) string {
	switch kind {
	case "worker_contract", "input_snapshot", "input_offer", "controller_profile":
		return "contract_and_inputs"
	case "dependency_manifest", "answered_questions", "host_check_receipt", "prior_feedback", "review_feedback":
		return "current_stage"
	default:
		return "historical_handoff"
	}
}

func flattenAttemptItems(a ports.ContextAttemptManifest) map[string]ports.ContextManifestItem {
	out := map[string]ports.ContextManifestItem{}
	for _, list := range [][]ports.ContextManifestItem{
		a.Groups.ContractAndInputs,
		a.Groups.CurrentStage,
		a.Groups.HistoricalHandoff,
	} {
		for _, item := range list {
			out[item.Kind] = item
		}
	}
	return out
}

func diffContextAttempts(prev, curr ports.ContextAttemptManifest) *ports.ContextManifestDiff {
	before := flattenAttemptItems(prev)
	after := flattenAttemptItems(curr)
	diff := &ports.ContextManifestDiff{ComparedToAttempt: prev.Attempt}

	kinds := make([]string, 0, len(before)+len(after))
	for k := range before {
		kinds = append(kinds, k)
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			kinds = append(kinds, k)
		}
	}
	slices.Sort(kinds)

	for _, kind := range kinds {
		b, had := before[kind]
		a, has := after[kind]
		switch {
		case !had && has && a.Included:
			diff.Added = append(diff.Added, kind)
		case had && b.Included && (!has || !a.Included):
			diff.Removed = append(diff.Removed, kind)
			if has && !a.Included {
				diff.Changed = append(diff.Changed, ports.ContextManifestChange{
					Kind:       kind,
					Change:     "omitted",
					FromDigest: shaString(b.Digest),
					Reason:     a.Reason,
				})
			}
		case had && has:
			if !b.Included && a.Included {
				diff.Added = append(diff.Added, kind)
				diff.Changed = append(diff.Changed, ports.ContextManifestChange{
					Kind:     kind,
					Change:   "included",
					ToDigest: shaString(a.Digest),
				})
			} else if shaString(b.Digest) != shaString(a.Digest) || b.EventID != a.EventID {
				diff.Changed = append(diff.Changed, ports.ContextManifestChange{
					Kind:       kind,
					Change:     "replaced",
					FromDigest: shaString(b.Digest),
					ToDigest:   shaString(a.Digest),
				})
			}
		}
	}
	if len(diff.Added) == 0 && len(diff.Removed) == 0 && len(diff.Changed) == 0 {
		return nil
	}
	return diff
}

func shaString(s *ports.SHA256) string {
	if s == nil {
		return ""
	}
	return string(*s)
}
