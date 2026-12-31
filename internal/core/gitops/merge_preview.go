package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type PreviewMode string
type PreviewStatus string

const (
	PreviewPair        PreviewMode   = "pair"
	PreviewOrdered     PreviewMode   = "ordered_dependencies"
	PreviewClean       PreviewStatus = "clean"
	PreviewAutomatic   PreviewStatus = "auto_mergeable"
	PreviewConflict    PreviewStatus = "conflict"
	PreviewUnavailable PreviewStatus = "unavailable"
	PreviewCovered     PreviewStatus = "covered"
	PreviewPending     PreviewStatus = "not_previewed"
	PreviewAlgorithm                 = "merge-tree-ort-v2"
)

type PreviewCandidate struct {
	Source     string           `json:"source"` // explicit or product
	Child      string           `json:"child,omitempty"`
	TaskID     ports.TaskID     `json:"task_id,omitempty"`
	Generation ports.Generation `json:"generation"`
	ProductID  ports.ProductID  `json:"product_id,omitempty"`
	Commit     ports.GitOID     `json:"commit_oid"`
	Tree       ports.GitOID     `json:"tree_oid,omitempty"`
}

type MergePreviewInput struct {
	Integration ports.TaskID       `json:"integration_id,omitempty"`
	Policy      ports.SHA256       `json:"policy_sha256"`
	Repository  ports.RepoKey      `json:"repository"`
	Mode        PreviewMode        `json:"mode"`
	Algorithm   string             `json:"algorithm_version"`
	Base        ports.GitOID       `json:"base_oid"`
	Resolution  ports.GitOID       `json:"resolution_oid,omitempty"`
	Candidates  []PreviewCandidate `json:"candidates"`
}

type PreviewFiles struct {
	Shared        []string `json:"shared_files"`
	Conflicts     []string `json:"conflict_files"`
	Automatic     []string `json:"auto_mergeable_files"`
	PathsComplete bool     `json:"paths_complete"`
}

type PreviewStep struct {
	PreviewFiles
	Status PreviewStatus `json:"status"`
	Base   ports.GitOID  `json:"base_oid,omitempty"`
	Left   ports.GitOID  `json:"left_oid,omitempty"`
	Right  ports.GitOID  `json:"right_oid"`
	Tree   ports.GitOID  `json:"tree_oid,omitempty"`
	// Virtual commits are evidence of the two-parent chain, never inputs
	// for later Git reads outside this invocation.
	Commit ports.GitOID `json:"temporary_commit_oid,omitempty"`
}

type MergePreviewResult struct {
	MergePreviewInput
	PreviewFiles
	Steps       []PreviewStep `json:"steps"`
	Status      PreviewStatus `json:"status"`
	Complete    bool          `json:"complete"`
	PreviewedAt time.Time     `json:"previewed_at"`
	Fingerprint ports.SHA256  `json:"preview_fingerprint"`
}

func (in MergePreviewInput) Fingerprint() ports.SHA256 {
	data, err := json.Marshal(in)
	if err != nil {
		return ""
	}
	return contract.SHA256(data)
}

// Stale requires a newly authorized and verified binding. Pass nil when
// that binding cannot be obtained.
func (r MergePreviewResult) Stale(current *MergePreviewInput) bool {
	return current == nil || current.Policy == "" || current.Algorithm != PreviewAlgorithm || r.Fingerprint == "" ||
		r.Fingerprint != r.MergePreviewInput.Fingerprint() || r.Fingerprint != current.Fingerprint()
}

// PreviewMerge runs only on full, immutable OIDs in a caller-authorized repo.
// A pair has one step. Ordered steps correspond positionally to the manifest.
func (r *Repository) PreviewMerge(ctx context.Context, repo ports.Repository, in MergePreviewInput) (out MergePreviewResult) {
	in.Candidates = slices.Clone(in.Candidates)
	out = MergePreviewResult{MergePreviewInput: in, Status: PreviewUnavailable, PreviewedAt: time.Now().UTC()}
	if in.Algorithm != PreviewAlgorithm || !contract.ValidOID(in.Base) {
		return out
	}
	if out.prepareSteps() != nil {
		return out
	}
	bound, err := r.CurrentPreviewInput(ctx, repo, in)
	if err != nil {
		return out
	}
	out.MergePreviewInput = *bound
	out.Fingerprint = bound.Fingerprint()
	g, err := openPreviewGit(ctx, repo)
	if err != nil {
		return out
	}
	defer func() {
		if os.RemoveAll(g.root) != nil || ctx.Err() != nil {
			out.unavailable()
		}
	}()
	err = g.run(&out)
	current, refreshErr := r.CurrentPreviewInput(ctx, repo, *bound)
	if err != nil || refreshErr != nil || out.Stale(current) {
		out.unavailable()
	}
	return out
}

func (out *MergePreviewResult) unavailable() {
	out.Status, out.Complete = PreviewUnavailable, false
	out.PreviewFiles = PreviewFiles{}
	for i := range out.Steps {
		step := &out.Steps[i]
		if step.Status == PreviewUnavailable {
			step.PreviewFiles = PreviewFiles{}
			step.Commit, step.Tree = "", ""
		}
	}
}

func (out *MergePreviewResult) prepareSteps() error {
	in := out.MergePreviewInput
	switch in.Mode {
	case PreviewPair:
		if len(in.Candidates) != 2 || in.Resolution != "" {
			return errPreviewInput
		}
		out.Steps = []PreviewStep{{Left: in.Candidates[0].Commit, Right: in.Candidates[1].Commit, Base: in.Base, Status: PreviewPending}}
	case PreviewOrdered:
		if len(in.Candidates) == 0 {
			return errPreviewInput
		}
		for _, candidate := range in.Candidates {
			out.Steps = append(out.Steps, PreviewStep{Right: candidate.Commit, Status: PreviewPending})
		}
	default:
		return errPreviewInput
	}
	return nil
}

type previewGit struct {
	ctx  context.Context
	root string
	env  []string
}

func openPreviewGit(ctx context.Context, repo ports.Repository) (previewGit, error) {
	env, err := checkoutEnv(ctx, repo.Root)
	if err != nil {
		return previewGit{}, err
	}
	dir, err := os.MkdirTemp("", "ato-merge-preview-*")
	if err != nil {
		return previewGit{}, err
	}
	// A private index and empty work tree also keep attributes and pending
	// edits in a linked checkout out of the computation.
	env = append(env, "GIT_DIR="+string(repo.Key), "GIT_WORK_TREE="+dir, "GIT_INDEX_FILE="+filepath.Join(dir, "index"),
		"GIT_OBJECT_DIRECTORY="+dir, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strconv.Quote(filepath.Join(string(repo.Key), "objects")))
	return previewGit{ctx: ctx, root: dir, env: env}, nil
}

var errPreviewInput = errors.New("unavailable merge preview input")

func (g previewGit) verifyCommit(base, commit, tree ports.GitOID) error {
	if !contract.ValidOID(commit) || len(commit) != len(base) {
		return errPreviewInput
	}
	kind, err := gitText(g.ctx, g.root, g.env, "cat-file", "-t", string(commit))
	if err != nil || kind != "commit" {
		return errPreviewInput
	}
	actual, err := gitText(g.ctx, g.root, g.env, "rev-parse", "--verify", string(commit)+"^{tree}")
	if err != nil || len(actual) != len(base) || !contract.ValidOID(ports.GitOID(actual)) || tree != "" && actual != string(tree) {
		return errPreviewInput
	}
	ok, err := ancestorIn(g.ctx, g.root, g.env, base, commit)
	if err != nil || !ok {
		return errPreviewInput
	}
	return nil
}

func (g previewGit) run(out *MergePreviewResult) error {
	head, commits, err := g.verifyInputs(out.MergePreviewInput)
	if err != nil {
		return err
	}
	if out.Resolution != "" {
		// The conflicting source must be reachable from an accepted
		// resolution. Descent from the initial base alone proves nothing.
		found := false
		for _, id := range commits {
			if id == out.Base {
				continue
			}
			included, err := ancestorIn(g.ctx, g.root, g.env, id, head)
			if err != nil {
				return err
			}
			if included {
				found = true
				break
			}
		}
		if !found {
			return errPreviewInput
		}
	}
	out.Status = PreviewClean
	for i := range out.Steps {
		step := &out.Steps[i]
		step.Status = PreviewUnavailable
		if out.Mode == PreviewOrdered {
			step.Left = head
			covered, err := dependencyCovered(g.ctx, g.root, g.env, head, commits, i)
			if err != nil {
				return err
			}
			if covered {
				step.Status = PreviewCovered
				continue
			}
			// With multiple best bases ort synthesizes a virtual base. A
			// single arbitrary base would give misleading path evidence.
			step.Base, err = g.dependencyBase(out.Base, head, step.Right)
			if err != nil {
				return err
			}
		}
		if err := g.merge(step, out.Mode); err != nil {
			return err
		}
		if step.Status == PreviewConflict {
			out.Status = PreviewConflict
			break
		}
		if step.Status == PreviewAutomatic {
			out.Status = PreviewAutomatic
		}
		head = step.Commit
	}
	out.Complete = out.Steps[len(out.Steps)-1].Status != PreviewPending
	out.collectFiles()
	return nil
}

func (g previewGit) verifySnapshots(commits ...ports.GitOID) error {
	var tips bytes.Buffer
	for _, oid := range commits {
		tips.WriteString(string(oid))
		tips.WriteByte('\n')
	}
	if _, _, err := gitLimit(g.ctx, g.root, g.env, tips.Bytes(), 4096,
		"rev-list", "--objects", "--no-walk", "--missing=error", "--quiet", "--stdin"); err != nil {
		return err
	}
	return nil
}

func (g previewGit) merge(step *PreviewStep, mode PreviewMode) error {
	forced := step.Base
	if mode == PreviewOrdered {
		forced = "" // let ort select the real merge base
	}
	result, err := boundedMergeTree(g.ctx, g.root, g.env, forced, step.Left, step.Right, 8<<20)
	if err != nil {
		return err
	}
	files, err := g.files(*step, result)
	if err != nil {
		return err
	}
	step.PreviewFiles = files
	if result.conflict {
		step.Status = PreviewConflict
		return nil
	}
	step.Tree = result.tree
	if mode == PreviewOrdered {
		parents := []ports.GitOID{step.Left, step.Right}
		step.Commit, err = commitTreeParents(g.ctx, g.root, g.env, step.Tree, parents, "ATO dependency preview", true)
		if err != nil || !contract.ValidOID(step.Commit) {
			return errPreviewInput
		}
	}
	step.Status = PreviewClean
	if len(step.Shared) > 0 {
		step.Status = PreviewAutomatic
	}
	return nil
}

func (g previewGit) dependencyBase(initial, head, right ports.GitOID) (ports.GitOID, error) {
	value, err := gitText(g.ctx, g.root, g.env, "merge-base", "--all", string(head), string(right))
	base := ports.GitOID(value)
	if err != nil || !contract.ValidOID(base) {
		return "", errPreviewInput
	}
	if base != initial && base != head && base != right {
		return base, g.verifySnapshots(base)
	}
	return base, nil
}

// CheckPreviewSnapshots derives each actual base from the authorized inputs.
// Cached object IDs are compared as evidence, never passed to Git.
func (r *Repository) CheckPreviewSnapshots(ctx context.Context, repo ports.Repository, in MergePreviewInput, steps ...PreviewStep) error {
	g, err := openPreviewGit(ctx, repo)
	if err != nil {
		return err
	}
	return g.checkSnapshots(in, steps)
}

func (g previewGit) checkSnapshots(in MergePreviewInput, steps []PreviewStep) (err error) {
	defer func() { err = errors.Join(err, os.RemoveAll(g.root), g.ctx.Err()) }()
	head, commits, err := g.verifyInputs(in)
	if err != nil || in.Mode == PreviewPair {
		return err
	}
	if len(steps) != 0 && len(steps) != len(commits) {
		return errPreviewInput
	}
	// Coverage and merge-base depend only on ancestry. Recreate that DAG
	// with the initial persistent tree; virtual trees disappeared at teardown.
	tree, err := gitText(g.ctx, g.root, g.env, "rev-parse", "--verify", string(in.Base)+"^{tree}")
	if err != nil || !contract.ValidOID(ports.GitOID(tree)) {
		return errPreviewInput
	}
	for i, right := range commits {
		covered, err := dependencyCovered(g.ctx, g.root, g.env, head, commits, i)
		if err != nil || len(steps) != 0 && covered != (steps[i].Status == PreviewCovered) {
			return errPreviewInput
		}
		if covered {
			continue
		}
		base, err := g.dependencyBase(in.Base, head, right)
		if err != nil || len(steps) != 0 && steps[i].Base != base {
			return errPreviewInput
		}
		if i == len(commits)-1 || len(steps) != 0 && steps[i].Status == PreviewConflict {
			break
		}
		head, err = commitTreeParents(g.ctx, g.root, g.env, ports.GitOID(tree), []ports.GitOID{head, right}, "ATO preview ancestry", true)
		if err != nil || !contract.ValidOID(head) {
			return errPreviewInput
		}
	}
	return nil
}

func (g previewGit) verifyInputs(out MergePreviewInput) (ports.GitOID, []ports.GitOID, error) {
	if err := g.verifyCommit(out.Base, out.Base, ""); err != nil {
		return "", nil, err
	}
	head := out.Base
	if out.Resolution != "" {
		if err := g.verifyCommit(out.Base, out.Resolution, ""); err != nil {
			return "", nil, err
		}
		head = out.Resolution
	}
	commits := make([]ports.GitOID, len(out.Candidates))
	for i, c := range out.Candidates {
		switch c.Source {
		case "product":
			if !contract.ValidID(string(c.TaskID), "task") || c.Generation < 0 || !contract.ValidProduct(c.ProductID) || !contract.ValidOID(c.Tree) {
				return "", nil, errPreviewInput
			}
		case "explicit":
			if c.TaskID != "" || c.Generation != 0 || c.ProductID != "" {
				return "", nil, errPreviewInput
			}
		default:
			return "", nil, errPreviewInput
		}
		if err := g.verifyCommit(out.Base, c.Commit, c.Tree); err != nil {
			return "", nil, err
		}
		commits[i] = c.Commit
	}
	// ort can reuse a one-sided change without reading the blob. Check all
	// input snapshots together, without walking unrelated commit history.
	if err := g.verifySnapshots(append(commits, out.Base, head)...); err != nil {
		return "", nil, err
	}
	return head, commits, nil
}
