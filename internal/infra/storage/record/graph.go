package record

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const LegacyLocalGraphRevisions = "legacy_local_graph_revisions"

// RepairGraph derives a restricted overlay from an already authorized graph.
// The repair inherits the target's complete contract and frozen execution site.
func RepairGraph(children []ports.ChildDefinition, target, repair string) ([]ports.ChildDefinition, error) {
	result := make([]ports.ChildDefinition, 0, len(children)+1)
	found := target == Final && repair == ""
	for _, child := range children {
		if repair != "" && child.Name == repair {
			return nil, Error(ports.ErrInvalidSpec)
		}
		if child.Name == target {
			found = true
			if repair != "" {
				added := child
				added.Name = repair
				result = append(result, added)
				child.DependsOn = append(slices.Clone(child.DependsOn), repair)
				slices.Sort(child.DependsOn)
			}
		}
		result = append(result, child)
	}
	if !found || len(result) > 64 {
		return nil, Error(ports.ErrInvalidSpec)
	}
	return result, nil
}

func GraphDigest(children []ports.ChildDefinition) ports.SHA256 {
	type edge struct {
		Name    string
		Depends []string
		Node    *ports.NodeID
	}
	graph := make([]edge, 0, len(children))
	for _, child := range children {
		graph = append(graph, edge{child.Name, child.DependsOn, child.Execution})
	}
	doc, _ := json.Marshal(graph)
	return Digest(doc)
}

func (p *Parent) readGraph() error {
	raw := p.State["graph_revisions"]
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, &p.Graph); err != nil || len(p.Graph) == 0 || len(p.Graph) > 256 {
		return Error(ports.ErrStateCorrupt)
	}
	// Offline migration adds a site to a local graph. Its existing receipts
	// still attest the historical topology without sites. Later repairs use
	// the placed graph and publish their own receipts as usual.
	legacyCount := Get[int](p.State, LegacyLocalGraphRevisions)
	if legacyCount < 0 || legacyCount > len(p.Graph) || legacyCount > 0 && p.Backend != "cluster" {
		return Error(ports.ErrStateCorrupt)
	}
	var legacy []ports.ChildDefinition
	if legacyCount > 0 {
		legacy = slices.Clone(p.Definition.Children)
		for i := range legacy {
			legacy[i].Execution = nil
		}
	}
	for index, r := range p.Graph {
		witness := p.Definition.Children
		if index < legacyCount {
			witness = legacy
		}
		if r.Receipt.Revision != ports.Revision(index+1) || r.Request.Expected != ports.Revision(index) || r.Request.Target.TaskID != p.Task.ID ||
			r.Receipt.PriorDigest != GraphDigest(witness) || r.Request.Target.ChildTaskID == nil ||
			StableTaskID(p.Task.ID, r.Receipt.Child) != *r.Request.Target.ChildTaskID {
			return Error(ports.ErrStateCorrupt)
		}
		verified, err := RepairGraph(witness, r.Receipt.Child, r.Request.RepairChild)
		if err != nil || GraphDigest(verified) != r.Receipt.Digest {
			return Error(ports.ErrStateCorrupt)
		}
		children := verified
		if index < legacyCount {
			legacy = verified
			children, err = RepairGraph(p.Definition.Children, r.Receipt.Child, r.Request.RepairChild)
			if err != nil {
				return err
			}
		}
		if r.Request.RepairChild != "" {
			id := StableTaskID(p.Task.ID, r.Request.RepairChild)
			if r.Receipt.RepairTask == nil || *r.Receipt.RepairTask != id || Get[ports.TaskID](p.Nodes[r.Request.RepairChild], "task_id") != id {
				return Error(ports.ErrStateCorrupt)
			}
		}
		p.Definition.Children = children
	}
	return nil
}

// GraphAdditions verifies transition ownership of graph history before a
// storage adapter adds member index rows in the parent transition transaction.
func GraphAdditions(before, after Parent) ([]ports.ChildSnapshot, error) {
	bad := Error(ports.ErrBindingChanged)
	if len(after.Graph) < len(before.Graph) || len(after.Graph) > len(before.Graph)+1 {
		return nil, bad
	}
	for i, prior := range before.Graph {
		a, _ := json.Marshal(prior)
		b, _ := json.Marshal(after.Graph[i])
		if !bytes.Equal(a, b) {
			return nil, bad
		}
	}
	var added []ports.ChildSnapshot
	if len(after.Graph) != len(before.Graph) {
		r := after.Graph[len(before.Graph)]
		if before.Stop || r.Request.Epoch != before.Epoch {
			return nil, bad
		}
		if r.Request.RepairChild != "" {
			child, err := after.Child(r.Request.RepairChild)
			if err != nil || before.Nodes[r.Request.RepairChild] != nil || child.State != "pending" {
				return nil, bad
			}
			added = append(added, child)
		}
	}
	if len(after.Nodes) != len(before.Nodes)+len(added) {
		return nil, bad
	}
	for name, n := range before.Nodes {
		if Get[ports.TaskID](n, "task_id") != Get[ports.TaskID](after.Nodes[name], "task_id") {
			return nil, bad
		}
	}
	return added, nil
}
