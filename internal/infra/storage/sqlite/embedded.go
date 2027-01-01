package sqlite

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// EmbeddedController has one in-process site. Its repository inventory is
// pinned by trusted local admissions, independently of static network policies.
func EmbeddedController(path string, codec ports.ContractCodec, token ports.SHA256, capacity int) (*Controller, error) {
	const local ports.NodeID = "local"
	policy, err := json.Marshal(map[string]any{"nodes": map[ports.NodeID]record.ClusterNodeConfig{
		local: {Capacity: capacity, TokenSHA: token},
	}})
	if err != nil {
		return nil, err
	}
	return &Controller{Path: path, Codec: codec, Cluster: "local", Policy: policy, embedded: local}, nil
}

// EmbeddedRepositories runs under the host enrollment lock. Existing pins
// are immutable. Every launch still checks the frozen binding against Git.
func (s *Controller) EmbeddedRepositories(ctx context.Context, b ports.NodeBinding, add *ports.Repository) (map[ports.RepoAlias]ports.Repository, error) {
	if s.embedded == "" || b.Cluster != s.Cluster || b.Node != s.embedded || b.Instance == "" {
		return nil, record.Error(ports.ErrForbidden)
	}
	var repos map[ports.RepoAlias]ports.Repository
	err := s.transaction(ctx, true, func(tx controllerTx) error {
		n, err := s.node(tx, b.Node)
		if err != nil {
			return err
		}
		if n.Binding.Instance != "" && n.Binding != b {
			return record.Error(ports.ErrBindingChanged)
		}
		repos = n.repos
		if repos == nil {
			repos = make(map[ports.RepoAlias]ports.Repository)
		}
		if add == nil && n.Binding.Instance != "" {
			return nil
		}
		if add != nil {
			if !contract.ValidAlias(string(add.Alias)) || add.Key == "" || add.Root == "" {
				return record.Error(ports.ErrInvalidRepo)
			}
			pinned := ports.Repository{Root: add.Root, Key: add.Key, Alias: add.Alias}
			if old, exists := repos[add.Alias]; exists {
				if old != pinned {
					return record.Error(ports.ErrBindingChanged)
				}
				return nil
			}
			repos[add.Alias] = pinned
		}
		raw, err := json.Marshal(repos)
		if err != nil {
			return err
		}
		return tx.exec("UPDATE nodes SET instance=?,repositories=? WHERE id=?", b.Instance, raw, b.Node)
	})
	return repos, err
}

// Initial text belongs to the controller input prefix. The normal launch
// fence copies that prefix to the execution journal before starting a run.
func (s *Controller) seedMaterials(tx controllerTx, t ports.ClusterTask, c ports.Caller) error {
	var source map[string]json.RawMessage
	if json.Unmarshal(t.RawSpec, &source) != nil {
		return record.Error(ports.ErrInvalidSpec)
	}
	if source["repo"] != nil {
		return nil
	}
	spec, materials, err := contract.NormalizeWorkspace(ports.SpecSource{RawSpec: t.RawSpec}, t.Spec.Repo)
	if err != nil {
		return err
	}
	if spec.Digest != t.Spec.Digest {
		return record.Error(ports.ErrBindingChanged)
	}
	var inputs []ports.InputRecord
	for i, text := range materials {
		key := ports.RequestKey("initial-" + string(t.Task.ID) + "-" + strconv.Itoa(i+1))
		input, _, err := record.AppendInput(s.Codec, inputs, t.Task.ID, c.Principal, c.Origin, ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: text}, func() error { return nil })
		if err != nil {
			return err
		}
		data, err := record.EncodeInput(input)
		if err != nil {
			return err
		}
		if err = tx.exec("INSERT INTO task_inputs VALUES(?,?,?)", t.Task.ID, input.Revision, data); err != nil {
			return err
		}
		inputs = append(inputs, input)
	}
	return nil
}
