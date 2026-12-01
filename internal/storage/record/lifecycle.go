package record

import (
	"context"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ParentTrace projects changed scheduler checkpoints from the frozen DAG.
func ParentTrace(before, after ports.ParentSnapshot) []ports.LifecycleEntry {
	var entries []ports.LifecycleEntry
	if before.Status != after.Status || before.Stop != after.Stop || before.Epoch != after.Epoch {
		entries = append(entries, ports.LifecycleEntry{TaskID: after.Task.ID, Kind: "parent_checkpoint", State: string(after.Status),
			Facts: map[string]any{"control_epoch": after.Epoch, "stop_requested": after.Stop}})
	}
	previous := make(map[ports.TaskID]ports.ChildSnapshot, len(before.Children)+1)
	for _, c := range before.Children {
		previous[c.Task.ID] = c
	}
	previous[before.Final.Task.ID] = before.Final
	add := func(c ports.ChildSnapshot) {
		old := previous[c.Task.ID]
		data, _ := Decode[Object](string(c.Document))
		oldData, _ := Decode[Object](string(old.Document))
		attempt := Get[int](data, "launch_attempts")
		if old.State == c.State && old.Generation == c.Generation && Equal(old.RunID, c.RunID) &&
			attempt == Get[int](oldData, "launch_attempts") && (old.Manifest == nil) == (c.Manifest == nil) {
			return
		}
		facts := map[string]any{"generation": c.Generation, "launch_attempt": attempt, "manifest_frozen": c.Manifest != nil,
			"control_epoch": after.Epoch}
		if node := lifecycleMemberNode(after, c); node != nil {
			facts["node_id"] = *node
		}
		entries = append(entries, ports.LifecycleEntry{TaskID: c.Task.ID, RunID: c.RunID,
			Kind: "member_checkpoint", State: c.State, Facts: facts})
	}
	for _, c := range after.Children {
		add(c)
	}
	add(after.Final)
	return entries
}

func LifecycleView(b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot) ports.LifecycleView {
	out := ports.LifecycleView{TaskID: b.ID, ParentID: b.ParentID, Kind: b.Kind, Sources: make(map[string]ports.LifecyclePage)}
	if p == nil {
		return out
	}
	out.State, out.Stop, out.Epoch = string(p.Status), &p.Stop, &p.Epoch
	doc, _ := Decode[Object](string(p.Document))
	origin := Get[[]string](doc, "origin")
	if len(origin) > 0 {
		out.Origin = LifecycleOrigin(origin[0])
	}
	if ch != nil {
		out.State, out.RunID = ch.State, ch.RunID
		return out
	}
	add := func(c ports.ChildSnapshot) {
		m := ports.LifecycleMember{TaskID: c.Task.ID, Kind: c.Task.Kind, State: c.State, Generation: c.Generation, RunID: c.RunID}
		m.NodeID = lifecycleMemberNode(*p, c)
		out.Members = append(out.Members, m)
	}
	for _, c := range p.Children {
		add(c)
	}
	add(p.Final)
	return out
}

func LifecycleOrigin(kind string) string {
	switch kind {
	case "cli", "api", "mcp", "codex", "agy", "cursor", "cluster", "cluster_host_git", "child_task":
		return kind
	default:
		return ""
	}
}

func LifecycleAdmission(ctx context.Context) map[string]any {
	if a := ports.Ingress(ctx); a != nil {
		return map[string]any{"ingress_id": a.ID, "operation_id": a.LogicalID}
	}
	return nil
}

func lifecycleMemberNode(p ports.ParentSnapshot, c ports.ChildSnapshot) *ports.NodeID {
	if c.Task.Node != nil {
		return &c.Task.Node.Node
	}
	if c.Task.ID == p.Final.Task.ID {
		return p.Definition.FinalExecution
	}
	for _, child := range p.Definition.Children {
		if child.Name == c.Task.ChildName {
			return child.Execution
		}
	}
	return nil
}
