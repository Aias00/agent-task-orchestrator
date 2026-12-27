package contract

import (
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const WorkspaceBase ports.GitOID = "c0d8ef2ecaa501fd97718410a499ed7119c61974"
const WorkspaceTree ports.GitOID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func WorkspaceRepository(dir string, owner ports.PrincipalID, id ports.TaskID) ports.Repository {
	root := filepath.Join(dir, string(SHA256([]byte(owner))), string(id))
	return ports.Repository{Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}
}

func IsWorkspace(dir string, repo ports.Repository) bool {
	if dir == "" || repo.Key != ports.RepoKey(filepath.Join(repo.Root, ".git")) {
		return false
	}
	return filepath.Dir(filepath.Dir(repo.Root)) == dir &&
		ValidSHA(ports.SHA256(filepath.Base(filepath.Dir(repo.Root)))) &&
		ValidID(filepath.Base(repo.Root), "task")
}

// NormalizeWorkspace uses the host-owned empty seed. It performs no Git
// operations and is safe to call for validation before reserving a task ID.
func NormalizeWorkspace(source ports.SpecSource, repo ports.Repository) (ports.FrozenSpec, []string, error) {
	var blank ports.FrozenSpec
	raw, err := readSpecSource(source)
	if err != nil {
		return blank, nil, err
	}
	if !isInteger(raw["schema_version"]) {
		return blank, nil, Error(ports.ErrInvalidSpec, nil)
	}
	if !versionOne(raw["schema_version"]) {
		return blank, nil, Error(ports.ErrUnsupportedVersion, nil)
	}
	if !hasFields(raw, []string{"schema_version", "worker_contract"}, []string{"reviewer", "guardrails", "materials"}) {
		return blank, nil, Error(ports.ErrInvalidSpec, nil)
	}
	materials, ok := textList(fallback(raw, "materials", []any{}), 8, func(text string) bool {
		_, ok := boundedText(text, 8192)
		return ok
	}, false)
	if !ok {
		return blank, nil, Error(ports.ErrInvalidSpec, nil)
	}
	worker, _ := raw["worker_contract"].(object)
	perms, _ := worker["permissions"].(object)
	if isTrue(perms["writable_roots"]) || isTrue(worker["commit_on_completion"]) {
		return blank, nil, Error(ports.ErrForbidden, nil)
	}
	frozen, err := freezeTask(raw, repo, WorkspaceBase, WorkspaceTree, false, nil, nil, func(string) (ports.SHA256, error) {
		return "", Error(ports.ErrInvalidSpec, nil)
	})
	if err == nil && hasFinalOnlyCriterion(frozen.Contract.Acceptance) {
		return blank, nil, ErrorDetail(invalidSpec, nil, "final_only is only valid in a parent worker contract.")
	}
	return frozen, materials, err
}
