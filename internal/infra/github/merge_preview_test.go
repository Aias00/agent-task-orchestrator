package github

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestPreviewCacheEvidence(t *testing.T) {
	cache := PreviewCache{Root: t.TempDir()}
	const id ports.TaskID = "task-00000000000000000000000000000001"
	oid := func(digit string) ports.GitOID { return ports.GitOID(strings.Repeat(digit, 40)) }
	base, left, right := oid("1"), oid("2"), oid("3")
	files := gitops.PreviewFiles{PathsComplete: true, Shared: []string{}, Conflicts: []string{}, Automatic: []string{}}
	input := gitops.MergePreviewInput{Algorithm: gitops.PreviewAlgorithm, Base: base, Repository: "fixture", Policy: contract.SHA256([]byte("policy")), Mode: gitops.PreviewPair,
		Candidates: []gitops.PreviewCandidate{{Source: "explicit", Commit: left}, {Source: "explicit", Commit: right}}}
	valid := gitops.MergePreviewResult{MergePreviewInput: input, Status: gitops.PreviewClean, Complete: true, PreviewedAt: time.Now().UTC(), Fingerprint: input.Fingerprint(),
		PreviewFiles: files, Steps: []gitops.PreviewStep{{PreviewFiles: files, Status: gitops.PreviewClean, Base: base, Left: left, Right: right, Tree: oid("4")}}}
	check := func(t *testing.T, report gitops.MergePreviewResult, want bool) {
		t.Helper()
		if err := cache.Save(id, report); err != nil {
			t.Fatal(err)
		}
		got, ok := cache.Load(id, report.Mode)
		if ok != want || !want && (got.Status != "" || got.Steps != nil) {
			t.Fatalf("exposed=%t want=%t, report=%+v", ok, want, got)
		}
	}
	t.Run("original", func(t *testing.T) { check(t, valid, true) })
	for name, mutate := range map[string]func(*gitops.MergePreviewResult){
		"missing_steps":        func(r *gitops.MergePreviewResult) { r.Steps = nil },
		"missing_time":         func(r *gitops.MergePreviewResult) { r.PreviewedAt = time.Time{} },
		"wrong_base":           func(r *gitops.MergePreviewResult) { r.Steps[0].Base = right },
		"wrong_left":           func(r *gitops.MergePreviewResult) { r.Steps[0].Left = right },
		"wrong_right":          func(r *gitops.MergePreviewResult) { r.Steps[0].Right = left },
		"contradictory_source": func(r *gitops.MergePreviewResult) { r.Candidates[0].Source = "product" },
		"conflict_in_clean": func(r *gitops.MergePreviewResult) {
			r.Steps[0].Status, r.Steps[0].Tree = gitops.PreviewConflict, ""
			r.Steps[0].Conflicts = []string{"conflict"}
		},
		"aggregate_files":  func(r *gitops.MergePreviewResult) { r.Conflicts = []string{"conflict"} },
		"incomplete_clean": func(r *gitops.MergePreviewResult) { r.Steps[0].PathsComplete = false },
		"incomplete_automatic": func(r *gitops.MergePreviewResult) {
			r.Status, r.Steps[0].Status = gitops.PreviewAutomatic, gitops.PreviewAutomatic
			r.Shared, r.Automatic = []string{"hit"}, []string{"hit"}
			r.Steps[0].PreviewFiles = r.PreviewFiles
			r.PathsComplete = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := valid
			r.Steps = append([]gitops.PreviewStep(nil), valid.Steps...)
			r.Candidates = append([]gitops.PreviewCandidate(nil), valid.Candidates...)
			mutate(&r)
			r.Fingerprint = r.MergePreviewInput.Fingerprint()
			check(t, r, false)
		})
	}
	for _, key := range []string{"complete", "paths_complete", "steps", "previewed_at"} {
		t.Run("missing_wire_"+key, func(t *testing.T) {
			if err := cache.Save(id, valid); err != nil {
				t.Fatal(err)
			}
			path := cache.path(id, valid.Mode)
			var raw map[string]json.RawMessage
			data, err := os.ReadFile(path)
			if err != nil || json.Unmarshal(data, &raw) != nil {
				t.Fatalf("cache fixture: %v", err)
			}
			delete(raw, key)
			data, err = json.Marshal(raw)
			if err != nil || os.WriteFile(path, data, 0600) != nil {
				t.Fatal("write invalid cache")
			}
			if _, ok := cache.Load(id, valid.Mode); ok {
				t.Fatal("accepted truncated wire data")
			}
		})
	}
	ordered := func() gitops.MergePreviewResult {
		r := valid
		r.Integration = id
		r.Candidates = []gitops.PreviewCandidate{
			{Source: "product", TaskID: "task-00000000000000000000000000000002", Child: "left", ProductID: ports.ProductID("product-" + strings.Repeat("a", 64)), Commit: left, Tree: oid("a")},
			{Source: "product", TaskID: "task-00000000000000000000000000000003", Child: "right", ProductID: ports.ProductID("product-" + strings.Repeat("b", 64)), Commit: right, Tree: oid("b")},
		}
		r.Mode = gitops.PreviewOrdered
		r.Steps = []gitops.PreviewStep{
			{Right: left, Left: base, Base: base, Tree: oid("4"), Commit: oid("5"), Status: gitops.PreviewClean, PreviewFiles: files},
			{Right: right, Left: oid("5"), Base: base, Tree: oid("6"), Commit: oid("7"), Status: gitops.PreviewClean, PreviewFiles: files},
		}
		return r
	}
	for name, mutate := range map[string]func(*gitops.MergePreviewResult){
		"empty":     func(r *gitops.MergePreviewResult) { r.Candidates = nil; r.Steps = nil },
		"short":     func(r *gitops.MergePreviewResult) { r.Steps = r.Steps[:1] },
		"reordered": func(r *gitops.MergePreviewResult) { r.Steps[0], r.Steps[1] = r.Steps[1], r.Steps[0] },
		"pending_success": func(r *gitops.MergePreviewResult) {
			r.Steps[1] = gitops.PreviewStep{Status: gitops.PreviewPending, Right: right}
		},
	} {
		t.Run("ordered_"+name, func(t *testing.T) {
			r := ordered()
			mutate(&r)
			r.Fingerprint = r.MergePreviewInput.Fingerprint()
			check(t, r, false)
		})
	}
	t.Run("first_conflict", func(t *testing.T) {
		r := ordered()
		r.Status, r.Complete = gitops.PreviewConflict, false
		r.Fingerprint = r.MergePreviewInput.Fingerprint()
		r.PreviewFiles = gitops.PreviewFiles{PathsComplete: false, Shared: []string{}, Conflicts: []string{"known"}}
		r.Steps[0] = gitops.PreviewStep{Right: left, Left: base, Base: base, Status: gitops.PreviewConflict, PreviewFiles: r.PreviewFiles}
		check(t, r, false)
		r.Steps[1] = gitops.PreviewStep{Right: right, Status: gitops.PreviewPending}
		check(t, r, true)
	})
}
