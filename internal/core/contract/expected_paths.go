package contract

import (
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func expectedPaths(value any) ([]string, bool) {
	items, ok := value.([]any)
	if !ok || len(items) > 128 {
		return nil, false
	}
	paths := make([]string, 0, len(items))
	for _, item := range items {
		name, ok := item.(string)
		if !ok || path.IsAbs(name) || strings.ContainsAny(name, "\x00\\") {
			return nil, false
		}
		for part := range strings.SplitSeq(name, "/") {
			if part == ".." || !validNonGitComponent(part) {
				return nil, false
			}
		}
		clean := path.Clean(name)
		if clean == "." {
			return nil, false
		}
		if strings.HasSuffix(name, "/") || strings.HasSuffix(name, "/.") {
			clean += "/"
		}
		paths = append(paths, clean)
	}
	slices.Sort(paths)
	return slices.Compact(paths), true
}

type PathOverlap struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Coarse bool   `json:"coarse_directory_overlap,omitempty"`
}

type ScopeComparison struct {
	Status           string        `json:"status,omitempty"`
	ReadScopeUnknown bool          `json:"read_scope_unknown"`
	Overlaps         []PathOverlap `json:"overlaps"`
}

// CompareScopes considers only declared sets. An empty status means there
// was no hit in the known sets. Missing read declarations remain explicit.
func CompareScopes(a, b ports.WorkerContract) ScopeComparison {
	const (
		writes = "potential_write_overlap"
		mixed  = "read_write_overlap"
		reads  = "read_only_overlap"
	)
	out := ScopeComparison{ReadScopeUnknown: a.ExpectedReadPaths == nil || b.ExpectedReadPaths == nil, Overlaps: []PathOverlap{}}
	if a.ExpectedWritePaths == nil || b.ExpectedWritePaths == nil {
		out.Status = "scope_unknown"
	}
	// A stronger directory hit covers every narrower declaration beneath it.
	seen := make(map[string]string)
	covered := func(p, kind string) bool {
		if seen[p] != "" {
			return true
		}
		for i := range p {
			if p[i] == '/' {
				if parent := seen[p[:i+1]]; parent != "" && parent != kind {
					return true
				}
			}
		}
		return false
	}
	match := func(left, right *[]string, kind string) {
		if left == nil || right == nil {
			return
		}
		for _, x := range *left {
			for _, y := range *right {
				p, q := x, y
				if len(q) > len(p) {
					p, q = q, p
				}
				if p != q && !(strings.HasSuffix(q, "/") && strings.HasPrefix(p, q)) {
					continue
				}
				if covered(p, kind) {
					continue
				}
				seen[p] = kind
				if out.Status == "" {
					out.Status = kind
				}
				out.Overlaps = append(out.Overlaps, PathOverlap{Path: p, Kind: kind,
					Coarse: kind == writes && strings.HasSuffix(p, "/") && strings.Count(p, "/") == 1})
			}
		}
	}
	match(a.ExpectedWritePaths, b.ExpectedWritePaths, writes)
	match(a.ExpectedWritePaths, b.ExpectedReadPaths, mixed)
	match(a.ExpectedReadPaths, b.ExpectedWritePaths, mixed)
	match(a.ExpectedReadPaths, b.ExpectedReadPaths, reads)
	return out
}

type ChildComparison struct {
	Left            string `json:"left"`
	Right           string `json:"right"`
	OmittedOverlaps int    `json:"omitted_overlaps,omitempty"`
	ScopeComparison
}

// CompareChildren only compares siblings that can run concurrently. The
// validation preview is also the dispatch preflight for the frozen graph.
func CompareChildren(children []ports.ChildDefinition) []ChildComparison {
	ancestors := make(map[string]map[string]bool)
	var out []ChildComparison
	for i, child := range children {
		deps := make(map[string]bool)
		for _, dep := range child.DependsOn {
			deps[dep] = true
			for name := range ancestors[dep] {
				deps[name] = true
			}
		}
		ancestors[child.Name] = deps
		for _, other := range children[:i] {
			if !deps[other.Name] {
				out = append(out, ChildComparison{Left: other.Name, Right: child.Name})
			}
		}
	}
	// Keep every pair and its strongest finding. Bound the escaped JSON size
	// of path samples across the graph, including when preflight repeats them.
	const pathBudget = 512 << 10
	contracts := make(map[string]ports.WorkerContract, len(children))
	for _, child := range children {
		contracts[child.Name] = child.Spec.Contract
	}
	for i := range out {
		row := &out[i]
		row.ScopeComparison = CompareScopes(contracts[row.Left], contracts[row.Right])
		remaining := pathBudget / len(out)
		for j, hit := range row.Overlaps {
			data, err := json.Marshal(hit)
			remaining -= len(data) + 1
			if err != nil || remaining < 0 {
				row.OmittedOverlaps = len(row.Overlaps) - j
				row.Overlaps = slices.Clone(row.Overlaps[:j])
				break
			}
		}
	}
	return out
}
