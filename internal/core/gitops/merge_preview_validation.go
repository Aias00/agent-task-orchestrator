package gitops

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// DecodePreview checks required fields before decoding zero-valued Go fields.
// In particular a missing completeness flag must not mean "incomplete conflict".
func DecodePreview(data []byte) (MergePreviewResult, error) {
	var r MergePreviewResult
	var fields struct {
		Complete *bool `json:"complete"`
		Paths    *bool `json:"paths_complete"`
		Steps    []struct {
			Paths *bool `json:"paths_complete"`
		} `json:"steps"`
		Candidates []struct {
			Generation *ports.Generation `json:"generation"`
		} `json:"candidates"`
	}
	if json.Unmarshal(data, &fields) != nil || fields.Complete == nil || fields.Paths == nil ||
		json.Unmarshal(data, &r) != nil || !r.ValidEvidence() {
		return MergePreviewResult{}, errPreviewInput
	}
	for _, candidate := range fields.Candidates {
		if candidate.Generation == nil {
			return MergePreviewResult{}, errPreviewInput
		}
	}
	for _, step := range fields.Steps {
		if step.Paths == nil {
			return MergePreviewResult{}, errPreviewInput
		}
	}
	return r, nil
}

func (r MergePreviewResult) validCandidates() bool {
	if r.Repository == "" || !contract.ValidSHA(r.Policy) || r.Algorithm == "" || !contract.ValidSHA(r.Fingerprint) ||
		r.PreviewedAt.IsZero() || !contract.ValidOID(r.Base) {
		return false
	}
	switch r.Mode {
	case PreviewPair:
		if r.Integration != "" || r.Resolution != "" || len(r.Candidates) != 2 || len(r.Steps) != 1 {
			return false
		}
	case PreviewOrdered:
		if !contract.ValidID(string(r.Integration), "task") || len(r.Candidates) == 0 || len(r.Candidates) != len(r.Steps) ||
			r.Resolution != "" && !r.validObject(r.Resolution) {
			return false
		}
	default:
		return false
	}
	for _, c := range r.Candidates {
		if !r.validObject(c.Commit) {
			return false
		}
		switch c.Source {
		case "explicit":
			if r.Mode != PreviewPair || c.TaskID != "" || c.Child != "" || c.ProductID != "" || c.Generation != 0 || c.Tree != "" {
				return false
			}
		case "product":
			if !contract.ValidID(string(c.TaskID), "task") || c.Generation < 0 || !contract.ValidProduct(c.ProductID) || !r.validObject(c.Tree) || c.Child == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (r MergePreviewResult) validObject(oid ports.GitOID) bool {
	return len(oid) == len(r.Base) && contract.ValidOID(oid)
}

func (f PreviewFiles) validFiles(status PreviewStatus) bool {
	if f.Shared == nil || f.Conflicts == nil || status != PreviewConflict && (!f.PathsComplete || len(f.Conflicts) != 0) {
		return false
	}
	for _, group := range [][]string{f.Shared, f.Conflicts, f.Automatic} {
		seen := map[string]bool{}
		for _, path := range group {
			if path == "" || strings.ContainsRune(path, 0) || seen[path] {
				return false
			}
			seen[path] = true
		}
	}
	if !f.PathsComplete {
		return f.Automatic == nil
	}
	if f.Automatic == nil || status == PreviewConflict && len(f.Conflicts) == 0 {
		return false
	}
	conflicts := map[string]bool{}
	for _, path := range f.Conflicts {
		conflicts[path] = true
	}
	i := 0
	for _, path := range f.Shared {
		if !conflicts[path] {
			if i >= len(f.Automatic) || f.Automatic[i] != path {
				return false
			}
			i++
		}
	}
	return i == len(f.Automatic)
}

// ValidEvidence checks the report independently of its input fingerprint.
// Authorization and repository object checks still belong to the caller.
func (r MergePreviewResult) ValidEvidence() bool {
	if !r.validCandidates() {
		return false
	}
	head := r.Base
	if r.Resolution != "" {
		head = r.Resolution
	}
	status := PreviewClean
	stopped := false
	for i, step := range r.Steps {
		right := r.Candidates[i].Commit
		if r.Mode == PreviewPair {
			head, right = r.Candidates[0].Commit, r.Candidates[1].Commit
			if step.Base != r.Base || step.Commit != "" {
				return false
			}
		}
		if step.Right != right {
			return false
		}
		if stopped || step.Status == PreviewPending {
			if !stopped && (i != 0 || r.Status != PreviewUnavailable) ||
				!reflect.DeepEqual(step, PreviewStep{Status: PreviewPending, Right: right}) {
				return false
			}
			stopped = true
			continue
		}
		if step.Left != head {
			return false
		}
		switch step.Status {
		case PreviewCovered:
			if r.Mode != PreviewOrdered || !reflect.DeepEqual(step, PreviewStep{Status: PreviewCovered, Left: head, Right: right}) {
				return false
			}
			continue
		case PreviewUnavailable:
			if r.Status != PreviewUnavailable || step.Base != "" && !r.validObject(step.Base) ||
				step.Tree != "" || step.Commit != "" || !reflect.DeepEqual(step.PreviewFiles, PreviewFiles{}) {
				return false
			}
			stopped = true
			continue
		case PreviewConflict:
			if step.Tree != "" || step.Commit != "" {
				return false
			}
			status, stopped = PreviewConflict, true
		case PreviewClean, PreviewAutomatic:
			if !r.validObject(step.Tree) || (len(step.Shared) > 0) != (step.Status == PreviewAutomatic) {
				return false
			}
			if r.Mode == PreviewOrdered && !r.validObject(step.Commit) {
				return false
			}
			head = step.Commit
			if step.Status == PreviewAutomatic {
				status = PreviewAutomatic
			}
		default:
			return false
		}
		if !r.validObject(step.Base) || !step.PreviewFiles.validFiles(step.Status) {
			return false
		}
	}
	if r.Status == PreviewUnavailable {
		return !r.Complete && reflect.DeepEqual(r.PreviewFiles, PreviewFiles{})
	}
	if status != r.Status || r.Complete != (r.Steps[len(r.Steps)-1].Status != PreviewPending) || !r.PreviewFiles.validFiles(status) {
		return false
	}
	total := MergePreviewResult{Steps: r.Steps}
	total.collectFiles()
	return total.PathsComplete == r.PathsComplete && slices.Equal(total.Shared, r.Shared) &&
		slices.Equal(total.Conflicts, r.Conflicts) && slices.Equal(total.Automatic, r.Automatic)
}
