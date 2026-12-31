package gitops

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (g previewGit) changed(base, tip ports.GitOID) ([]string, error) {
	data, _, err := gitLimit(g.ctx, g.root, g.env, nil, 8<<20, "diff", "--no-ext-diff", "--no-textconv", "--name-only", "-z", "--no-renames",
		"--ignore-submodules=none", string(base), string(tip), "--")
	if err != nil || len(data) > 0 && data[len(data)-1] != 0 {
		return nil, errPreviewInput
	}
	paths := nul(data)
	if slices.Contains(paths, "") {
		return nil, errPreviewInput
	}
	return paths, nil
}

func (g previewGit) files(step PreviewStep, result mergeTreeResult) (PreviewFiles, error) {
	left, err := g.changed(step.Base, step.Left)
	if err != nil {
		return PreviewFiles{}, err
	}
	right, err := g.changed(step.Base, step.Right)
	if err != nil {
		return PreviewFiles{}, err
	}
	files := PreviewFiles{PathsComplete: true, Shared: []string{}}
	changed := make(map[string]bool, len(left))
	for _, p := range left {
		changed[p] = true
	}
	for _, p := range right {
		if changed[p] {
			if !utf8.ValidString(p) {
				files.PathsComplete = false
				continue
			}
			files.Shared = append(files.Shared, p)
		}
	}
	conflicts := map[string]bool{}
	add := func(paths []string) {
		for _, p := range paths {
			if !utf8.ValidString(p) || p == "" {
				files.PathsComplete = false
				continue
			}
			conflicts[p] = true
		}
	}
	add(result.paths)
	for _, record := range result.messages {
		if strings.HasPrefix(record.kind, "CONFLICT") {
			add(record.paths)
			if len(record.paths) == 0 {
				files.PathsComplete = false
			}
		}
	}
	files.Conflicts = sortedKeys(conflicts)
	if result.conflict && len(conflicts) == 0 {
		files.PathsComplete = false
	}
	if !files.PathsComplete && !result.conflict {
		return PreviewFiles{}, errPreviewInput
	}
	if files.PathsComplete {
		files.Automatic = []string{}
		for _, p := range files.Shared {
			if !conflicts[p] {
				files.Automatic = append(files.Automatic, p)
			}
		}
	}
	return files, nil
}

// Aggregate executed evidence only. An incomplete conflict report cannot
// establish which shared files were automatically resolved.
func (r *MergePreviewResult) collectFiles() {
	r.PathsComplete = true
	shared, conflicts := map[string]bool{}, map[string]bool{}
	for _, step := range r.Steps {
		if step.Status == PreviewPending || step.Status == PreviewCovered {
			continue
		}
		r.PathsComplete = r.PathsComplete && step.PathsComplete
		for _, p := range step.Shared {
			shared[p] = true
		}
		for _, p := range step.Conflicts {
			conflicts[p] = true
		}
	}
	r.Conflicts = sortedKeys(conflicts)
	r.Shared = sortedKeys(shared)
	if r.PathsComplete {
		r.Automatic = []string{}
		for _, p := range r.Shared {
			if !conflicts[p] {
				r.Automatic = append(r.Automatic, p)
			}
		}
	}
}
