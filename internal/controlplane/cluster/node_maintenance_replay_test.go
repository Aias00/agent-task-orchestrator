package cluster

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestClusterApplyReplaysSettledMaintenanceWithoutEffects(t *testing.T) {
	binding := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
	id := ports.TaskID("task-00000000000000000000000000000001")
	command := ports.CommandRecord{
		ID: "command-00000000000000000000000000000001", TaskID: id,
		Kind: ports.CommandCleanup, State: ports.CommandFailed, Version: 1,
		Payload: ports.JSONDocument(`{}`), Result: ports.JSONDocument(`{ "code": "cleanup_blocked" }`),
	}
	digest, err := contract.ClusterCommandDigest(id, string(command.Kind), command.Version, command.Payload)
	if err != nil {
		t.Fatal(err)
	}
	command.Digest = digest
	authority := &replayInputAuthority{command: command, task: ports.ClusterTask{
		Task: ports.TaskBinding{ID: id}, Spec: ports.FrozenSpec{Repo: repo}, Version: 2,
		Placement: ports.Placement{Node: binding, Repo: repo.Alias, LocalTaskID: id},
	}}
	journal := &replayInputJournal{}
	node := &Node{Binding: binding, Authority: authority, Journal: journal,
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo},
		Runtime: clusterApplyRuntime{inspect: func() ports.StatusView {
			t.Fatal("settled maintenance inspected the runtime")
			return ports.StatusView{}
		}, effect: func(func(context.Context, ports.RunID, func(context.Context) error) error) (ports.JSONDocument, error) {
			t.Fatal("settled maintenance repeated the effect")
			return nil, nil
		}},
	}
	request := ports.LeaseCommand{Lease: ports.TaskLease{TaskID: id, Owner: "controller", Epoch: 1},
		Node: binding, Command: command.ID, Version: command.Version}
	if _, err := node.Apply(t.Context(), binding, request); errorCode(err) != ports.ErrRequestUnresolved {
		t.Fatalf("failed command without a receipt returned %v", err)
	}
	journal.entry = &ports.JournalEntry{Command: command, State: ports.EffectApplied,
		Receipt: ports.JSONDocument(`{"code":"other"}`)}
	if _, err := node.Apply(t.Context(), binding, request); errorCode(err) != ports.ErrInvalidEvidence {
		t.Fatalf("failed command with a mismatched receipt returned %v", err)
	}
	journal.entry.Receipt = ports.JSONDocument(`{"code":"cleanup_blocked"}`)
	replayed, err := node.Apply(t.Context(), binding, request)
	if err != nil || replayed.State != ports.CommandFailed ||
		string(replayed.Result) != string(journal.entry.Receipt) || authority.settlements != 0 {
		t.Fatalf("failed command replay = %+v, settlements = %d, error = %v", replayed, authority.settlements, err)
	}
}
