package gitops

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// PreviewBindings comes from the authorized product catalog or parent
// checkpoint. Never deserialize it from a preview request or a cached report.
type PreviewBindings struct {
	Products map[ports.TaskID]ports.DependencyProduct
	// Ordered is the current manifest including any accepted resolution.
	Ordered *MergePreviewInput
}

func (r *Repository) verifyPreviewBindings(ctx context.Context, repo ports.Repository, in MergePreviewInput) error {
	if in.Resolution == "" && !slices.ContainsFunc(in.Candidates, func(c PreviewCandidate) bool { return c.Source == "product" }) {
		return nil
	}
	if r.PreviewAuthority == nil {
		return errPreviewInput
	}
	current, err := r.PreviewAuthority(ctx, repo, in.Integration)
	if err != nil {
		return err
	}
	if in.Mode == PreviewOrdered {
		plan := current.Ordered
		if plan == nil || plan.Mode != in.Mode || plan.Repository != repo.Key || plan.Integration != in.Integration ||
			plan.Base != in.Base || plan.Resolution != in.Resolution || !slices.Equal(plan.Candidates, in.Candidates) {
			return errPreviewInput
		}
	}
	for _, c := range in.Candidates {
		if c.Source != "product" {
			continue
		}
		pin, ok := current.Products[c.TaskID]
		if !ok || pin.Commit == "" || pin.TaskID != c.TaskID || pin.Generation != c.Generation || pin.ProductID != c.ProductID ||
			pin.ChildName != c.Child || pin.Commit != c.Commit || pin.Tree != c.Tree {
			return errPreviewInput
		}
	}
	return nil
}

// CurrentPreviewInput refreshes the policy and authority before a cache
// comparison. No caller-supplied policy digest is trusted.
func (r *Repository) CurrentPreviewInput(ctx context.Context, repo ports.Repository, in MergePreviewInput) (*MergePreviewInput, error) {
	if repo.Key != in.Repository || r.VerifyRepository(ctx, repo) != nil || r.verifyPreviewBindings(ctx, repo, in) != nil {
		return nil, errPreviewInput
	}
	branch := ""
	if in.Mode == PreviewOrdered {
		if !contract.ValidID(string(in.Integration), "task") {
			return nil, errPreviewInput
		}
		branch = ports.TaskBranch(in.Integration)
	} else if in.Mode != PreviewPair || in.Integration != "" || in.Resolution != "" {
		return nil, errPreviewInput
	}
	policy, err := mergePolicy(ctx, repo, branch)
	if err != nil {
		return nil, err
	}
	in.Policy = policy
	in.Candidates = slices.Clone(in.Candidates)
	return &in, nil
}

// The real checkout and the private merge-tree must read the same settings.
// Hash the bounded effective config (never persist values) and reject branch
// options, signature enforcement and checkout-specific overrides we cannot replay.
func mergePolicy(ctx context.Context, repo ports.Repository, branch string) (ports.SHA256, error) {
	const relevant = `^(branch\..*\.mergeoptions|merge\.|diff\.|core\.|filter\.|extensions\.|includeif\.|submodule\.)`
	data, _, err := gitLimit(ctx, repo.Root, nil, nil, 4<<20, "config", "--includes", "--null", "--get-regexp", relevant)
	if err != nil {
		return "", err
	}
	for _, row := range nul(data) {
		key, value, _ := strings.Cut(row, "\n")
		key = strings.ToLower(key)
		if (branch != "" && key == "branch."+branch+".mergeoptions") ||
			strings.HasPrefix(key, "includeif.") || key == "extensions.worktreeconfig" {
			return "", errPreviewInput
		}
		if branch != "" && key == "merge.verifysignatures" {
			switch strings.ToLower(value) {
			case "false", "no", "off", "0":
			default:
				return "", errPreviewInput
			}
		}
	}
	// Tracked attributes are pinned by the snapshots. External attributes
	// can change in place without changing any config string.
	paths := []string{filepath.Join(string(repo.Key), "info", "attributes")}
	for _, variable := range []string{"GIT_ATTR_SYSTEM", "GIT_ATTR_GLOBAL"} {
		raw, code, err := gitLimit(ctx, repo.Root, nil, nil, 1<<16, "var", variable)
		if code == 1 && variable == "GIT_ATTR_GLOBAL" && !strings.Contains(strings.ToLower(string(data)), "core.attributesfile\n") {
			continue // no global file in the isolated Git environment
		}
		name := strings.TrimSuffix(string(raw), "\n")
		if err != nil || !filepath.IsAbs(name) {
			return "", errPreviewInput
		}
		paths = append(paths, name)
	}
	policy := string(contract.SHA256(data))
	for _, path := range paths {
		digest, err := attributeDigest(path)
		if err != nil {
			return "", err
		}
		policy += "\n" + string(digest)
	}
	return contract.SHA256([]byte(policy)), nil
}

func attributeDigest(path string) (ports.SHA256, error) {
	const limit = 4 << 20
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return "", errPreviewInput
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errPreviewInput
	}
	data, readErr := io.ReadAll(io.LimitReader(f, limit+1))
	end, statErr := f.Stat()
	if f.Close() != nil || readErr != nil || statErr != nil || !os.SameFile(info, end) ||
		int64(len(data)) != info.Size() || info.Size() != end.Size() || !info.ModTime().Equal(end.ModTime()) {
		return "", errPreviewInput
	}
	return contract.SHA256(data), nil
}
