package parent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const Final = contract.FinalChild
const maxGeneration = 16

func code(err error) ports.ErrorCode {
	var api *ports.APIError
	if errors.As(err, &api) {
		return api.Code
	}
	return ports.ErrInternal
}

func occupies(state string) bool {
	return task.HoldsChildSlot(state) || state == "resetting"
}

type checkpoint struct {
	command     ports.CommandID
	snapshot    ports.ParentSnapshot
	state       record.Object
	nodes       map[string]record.Object
	definitions map[string]ports.ChildDefinition
	order       []string
	lease       *ports.TaskLease
	graphChange bool
}

func load(snapshot ports.ParentSnapshot, lease *ports.TaskLease) (*checkpoint, error) {
	var state record.Object
	if err := json.Unmarshal(snapshot.Document, &state); err != nil {
		return nil, contract.Error(ports.ErrStateCorrupt, &snapshot.Task.ID)
	}
	c := &checkpoint{snapshot: snapshot, state: state, nodes: record.Get[map[string]record.Object](state, "nodes"), definitions: map[string]ports.ChildDefinition{}, lease: lease}
	for _, def := range snapshot.Definition.Children {
		c.definitions[def.Name] = def
	}
	c.definitions[Final] = task.FinalDefinition(snapshot.Definition)
	seen := map[string]bool{}
	for _, child := range append(append([]ports.ChildSnapshot(nil), snapshot.Children...), snapshot.Final) {
		name := child.Task.ChildName
		def, exists := c.definitions[name]
		if !exists || seen[name] || c.nodes[name] == nil {
			return nil, contract.Error(ports.ErrStateCorrupt, &snapshot.Task.ID)
		}
		for _, d := range def.DependsOn {
			if !seen[d] {
				return nil, contract.Error(ports.ErrStateCorrupt, &snapshot.Task.ID)
			}
		}
		seen[name] = true
		c.order = append(c.order, name)
	}
	if len(seen) != len(c.definitions) || len(seen) != len(c.nodes) || snapshot.Definition.MaxParallel < 1 {
		return nil, contract.Error(ports.ErrStateCorrupt, &snapshot.Task.ID)
	}
	return c, nil
}

func (c *checkpoint) child(name string) ports.ChildSnapshot {
	if name == Final {
		return c.snapshot.Final
	}
	for _, child := range c.snapshot.Children {
		if child.Task.ChildName == name {
			return child
		}
	}
	return ports.ChildSnapshot{}
}

func (c *checkpoint) execution(name string) (ports.ChildExecution, error) {
	ch := c.child(name)
	fence := ports.ParentFence{ParentID: c.snapshot.Task.ID, ChildName: name, ControlEpoch: c.snapshot.Epoch, Generation: ch.Generation, RunID: ch.RunID}
	if c.lease != nil {
		fence.Fence, fence.Owner = c.lease.Epoch, c.lease.Owner
	}
	snapshot := c.snapshot
	ex := ports.ChildExecution{Parent: snapshot.Task.ID, Authority: &snapshot, Child: ch, Frozen: c.definitions[name].Spec, Control: fence}
	var err error
	if ch.Manifest != nil {
		ex.Manifest, err = ReadManifest(ch.Manifest.Document)
		if err != nil || ex.Manifest.Digest != ch.Manifest.Digest {
			return ex, contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
		}
		ex.Control.ManifestSHA = &ex.Manifest.Digest
		if ch.Task.Kind != ports.FinalTask && ex.Manifest.Base != "" {
			var tree ports.GitOID
			if ex.Manifest.InputTree != nil {
				tree = *ex.Manifest.InputTree
			}
			ex.Frozen, err = contract.RebaseTask(ex.Frozen, ex.Manifest.Base, tree)
			if err != nil {
				return ex, err
			}
		}
	}
	ex.Inputs, err = record.ParentInputs(c.nodes[name])
	return ex, err
}

// Keep the previous observation available for inspection without making
// a completed retry window actionable on a later run.
func finishRevalidation(n record.Object) {
	if raw := n["revalidation"]; len(raw) > 0 {
		n["last_revalidation"] = raw
		delete(n, "revalidation")
	}
}

func (c *checkpoint) set(name, state string, reason ports.ErrorCode) {
	n := c.nodes[name]
	previous := record.Get[string](n, "state")
	if state == "unknown" && previous != "unknown" && previous != "" {
		_ = n.Set("last_known_state", map[string]any{"state": previous, "at": record.Get[*time.Time](n, "state_at"),
			"run_id": record.Get[*ports.RunID](n, "run_id"), "generation": record.Get[ports.Generation](n, "generation")})
	}
	if previous != state || record.Get[ports.ErrorCode](n, "error") != reason {
		_ = n.Set("state_at", time.Now().UTC())
	}
	_ = n.Set("state", state)
	if reason == "" {
		_ = n.Set("error", nil)
	} else {
		_ = n.Set("error", reason)
	}
}

func (c *checkpoint) status(state ports.TaskState, reason any) {
	if record.Get[ports.TaskState](c.state, "status") != state {
		_ = c.state.Set("state_at", time.Now().UTC())
	}
	_ = c.state.Set("status", state)
	_ = c.state.Set("reason", reason)
}

func (c *checkpoint) save(ctx context.Context, authority ports.ParentAuthority, clearStop bool) error {
	if err := c.state.Set("nodes", c.nodes); err != nil {
		return err
	}
	doc, err := contract.Encode(c.state)
	if err != nil {
		return err
	}
	if !clearStop && string(doc) == string(c.snapshot.Document) {
		return nil
	}
	after := c.snapshot
	after.Document = doc
	if clearStop && after.Stop {
		after.Stop = false
		after.Epoch++
	}
	if err = authority.SaveTransition(ctx, ports.ParentTransition{Command: c.command, Before: c.snapshot, After: after, Lease: c.lease, GraphChange: c.graphChange}); err != nil {
		return err
	}
	current, err := authority.Parent(ctx, c.snapshot.Task.ID)
	if err != nil {
		return err
	}
	if current.Epoch != after.Epoch || current.Stop != after.Stop {
		return contract.Error(ports.ErrStaleRequest, &after.Task.ID)
	}
	next, err := load(current, c.lease)
	if err != nil {
		return err
	}
	*c = *next
	return nil
}

func dependencyDocument(dep ports.DependencyProduct) map[string]any {
	doc := map[string]any{"node": dep.ChildName, "task_id": dep.TaskID, "run_id": dep.RunID, "generation": dep.Generation,
		"product_id": dep.ProductID, "commit": dep.Commit, "tree": dep.Tree}
	if dep.Bundle != nil {
		doc["bundle"] = BundleDocument(*dep.Bundle)
	}
	return doc
}

func BundleDocument(bundle ports.BundleManifest) map[string]any {
	return map[string]any{"bundle_id": bundle.ID, "manifest": bundle.Document}
}

func ReadManifest(doc ports.JSONDocument) (ports.IntegrationManifest, error) {
	canonical, err := contract.CanonicalJSON(doc)
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	var fields record.Object
	if err = json.Unmarshal(canonical, &fields); err != nil || fields == nil {
		return ports.IntegrationManifest{}, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	m := ports.IntegrationManifest{Document: canonical, Digest: contract.SHA256(canonical), Base: record.Get[ports.GitOID](fields, "base_commit"),
		InputTree: record.Get[*ports.GitOID](fields, "input_tree"), Resolution: record.Get[*ports.GitOID](record.Get[record.Object](fields, "resolution"), "commit")}
	for _, d := range record.Get[[]record.Object](fields, "dependencies") {
		dep := ports.DependencyProduct{ChildName: record.Get[string](d, "node"), TaskID: record.Get[ports.TaskID](d, "task_id"), RunID: record.Get[ports.RunID](d, "run_id"),
			Generation: record.Get[ports.Generation](d, "generation"), ProductID: record.Get[ports.ProductID](d, "product_id"), Commit: record.Get[ports.GitOID](d, "commit"), Tree: record.Get[ports.GitOID](d, "tree")}
		if b := record.Get[record.Object](d, "bundle"); b != nil {
			dep.Bundle = readBundle(b)
		}
		m.Dependencies = append(m.Dependencies, dep)
	}
	if b := record.Get[record.Object](fields, "integrated_bundle"); b != nil {
		m.Integrated = readBundle(b)
	}
	return m, nil
}

func readBundle(w record.Object) *ports.BundleManifest {
	m := record.Get[record.Object](w, "manifest")
	b := record.Get[record.Object](m, "binding")
	parentID := record.Get[ports.TaskID](b, "parent_id")
	childName := record.Get[string](b, "child_name")
	if parentID == "" {
		parentID = record.Get[ports.TaskID](b, "parent_task_id")
		childName = record.Get[string](b, "name")
	}
	base := record.Get[ports.GitOID](m, "initial_base")
	if base == "" {
		base = record.Get[ports.GitOID](m, "base")
	}
	return &ports.BundleManifest{ID: record.Get[ports.SHA256](w, "bundle_id"), Commit: record.Get[ports.GitOID](m, "commit"),
		Tree: record.Get[ports.GitOID](m, "tree"), Base: base, Ref: record.Get[string](m, "ref"), Bytes: record.Get[int64](m, "bytes"), Digest: record.Get[ports.SHA256](m, "sha256"), Document: w["manifest"],
		Binding: ports.BundleBinding{ParentID: parentID, ChildName: childName, TaskID: record.Get[ports.TaskID](b, "task_id"),
			Generation: record.Get[ports.Generation](b, "generation"), RunID: record.Get[*ports.RunID](b, "run_id"), InputSHA: record.Get[ports.SHA256](b, "input_sha256"),
			ProductID: record.Get[*ports.ProductID](b, "product_id")}}
}

func manifestFrom(fields record.Object) (ports.IntegrationManifest, error) {
	doc, err := contract.Encode(fields)
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	return ReadManifest(doc)
}

func (c *checkpoint) plan(name string) (ports.IntegrationManifest, error) {
	deps := make([]map[string]any, 0, len(c.definitions[name].DependsOn))
	for _, d := range c.definitions[name].DependsOn {
		up := c.child(d)
		if up.State != "passed" || up.Artifact == nil || !artifactMatches(up, *up.Artifact) {
			return ports.IntegrationManifest{}, contract.Error(ports.ErrProductChanged, &up.Task.ID)
		}
		doc := dependencyDocument(*up.Artifact)
		stored := c.nodes[d]
		if rev := stored["input_revision"]; len(rev) > 0 {
			doc["input_revision"] = rev
		}
		if sha := stored["input_material_sha256"]; len(sha) > 0 {
			doc["input_material_sha256"] = sha
		}
		deps = append(deps, doc)
	}
	fields := map[string]any{"parent_spec_sha256": c.snapshot.Definition.Digest, "initial_base": c.snapshot.Definition.Spec.Base, "dependencies": deps}
	if graph := record.Get[ports.Revision](c.nodes[name], "graph_revision"); graph > 0 {
		fields["graph_revision"] = graph
	}
	doc, err := contract.Encode(fields)
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	return ReadManifest(doc)
}

func artifactMatches(c ports.ChildSnapshot, a ports.DependencyProduct) bool {
	return a.ChildName == c.Task.ChildName && a.TaskID == c.Task.ID && c.RunID != nil && a.RunID == *c.RunID &&
		a.Generation == c.Generation && contract.ValidProduct(a.ProductID) && contract.ValidOID(a.Commit) && contract.ValidOID(a.Tree)
}

// Execution derives a member's execution context exclusively from its frozen
// parent document and the current checkpoint.
func Execution(p ports.ParentSnapshot, name string, lease *ports.TaskLease) (ports.ChildExecution, error) {
	c, err := load(p, lease)
	if err != nil {
		return ports.ChildExecution{}, err
	}
	if c.nodes[name] == nil {
		return ports.ChildExecution{}, contract.Error(ports.ErrNotFound, &p.Task.ID)
	}
	return c.execution(name)
}

func ReadBundle(doc ports.JSONDocument) (*ports.BundleManifest, error) {
	var fields record.Object
	if json.Unmarshal(doc, &fields) != nil || fields == nil {
		return nil, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	b := readBundle(fields)
	if !contract.ValidSHA(b.ID) || !json.Valid(b.Document) {
		return nil, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	return b, nil
}

func EncodeManifest(m ports.IntegrationManifest, integrated *ports.BundleManifest) (ports.IntegrationManifest, error) {
	var fields record.Object
	if json.Unmarshal(m.Document, &fields) != nil || fields == nil {
		return m, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	if integrated != nil {
		if err := fields.Set("integrated_bundle", BundleDocument(*integrated)); err != nil {
			return m, err
		}
	} else {
		delete(fields, "integrated_bundle")
	}
	return manifestFrom(fields)
}

// PreviewExecution uses a frozen manifest when present. Before reservation
// derive the same prospective plan in memory, leaving the checkpoint intact.
func PreviewExecution(p ports.ParentSnapshot, name string) (ports.ChildExecution, error) {
	c, err := load(p, nil)
	if err != nil {
		return ports.ChildExecution{}, err
	}
	if c.nodes[name] == nil {
		return ports.ChildExecution{}, contract.Error(ports.ErrNotFound, nil)
	}
	if c.child(name).Manifest == nil {
		m, err := c.plan(name)
		if err != nil {
			return ports.ChildExecution{}, err
		}
		if name == Final {
			c.snapshot.Final.Manifest = &m
		} else {
			c.snapshot.Children = slices.Clone(p.Children)
			for i, child := range c.snapshot.Children {
				if child.Task.ChildName == name {
					c.snapshot.Children[i].Manifest = &m
					break
				}
			}
		}
	}
	return c.execution(name)
}
