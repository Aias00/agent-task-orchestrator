package postgres

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestLifecycleRemotePageBinding(t *testing.T) {
	local := ports.TaskID("task-00000000000000000000000000000001")
	run := ports.RunID("run-00000000000000000000000000000002")
	node := ports.NodeBinding{Cluster: "test", Node: "edge", Instance: "original"}
	stream := ports.LifecycleStream{ID: 1, TaskID: local, LocalTask: local, Source: "runtime", Node: node, Cursor: 3, PollEpoch: 1}
	e := ports.LifecycleEntry{TaskID: local, RunID: &run, Cursor: 4, EventID: "sqlite:" + string(local) + ":4"}
	next := int64(4)
	valid := ports.LifecycleNodePage{Present: true, LifecyclePage: ports.LifecyclePage{Entries: []ports.LifecycleEntry{e}, Next: &next}}
	if err := validateLifecyclePage(stream, valid); err != nil {
		t.Fatal(err)
	}
	for name, invalid := range map[string]ports.LifecycleNodePage{
		"absent with data": {LifecyclePage: valid.LifecyclePage},
		"duplicate cursor": {Present: true, LifecyclePage: ports.LifecyclePage{Entries: []ports.LifecycleEntry{e, e}}},
		"unresolved idle":  {Present: true, Idle: true, Unresolved: true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateLifecyclePage(stream, invalid); !record.Is(err, ports.ErrInvalidEvidence) {
				t.Fatalf("accepted invalid page: %v", err)
			}
		})
	}
	for _, change := range []func(*ports.LifecycleStream){
		func(s *ports.LifecycleStream) { s.Node.Instance = "replacement" },
		func(s *ports.LifecycleStream) { s.PollEpoch++ },
		func(s *ports.LifecycleStream) { s.Cursor++ },
		func(s *ports.LifecycleStream) { s.Source = "journal" },
	} {
		other := stream
		change(&other)
		if sameStream(stream, other) {
			t.Fatalf("accepted stale stream: %+v", other)
		}
	}
}
