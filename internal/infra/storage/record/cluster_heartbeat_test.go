package record

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestHeartbeatCarriesValidatedBaseFetch(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-time.Minute)
	fetch := &ports.BaseFetchObservation{Result: "fetched", At: at, LastSuccess: &at}
	node := ports.NodeObservation{ObservedAt: &now, Repositories: []ports.RepoAlias{"project"},
		RepositoryStates: []ports.RepositoryState{{Alias: "project", ObservedAt: now, BaseFetch: fetch}}}
	raw, err := HeartbeatDocument(node)
	if err != nil {
		t.Fatal(err)
	}
	var observed ports.NodeObservation
	if err := ApplyNodeCapabilities(&observed, []byte(raw)); err != nil || len(observed.RepositoryStates) != 1 {
		t.Fatalf("heartbeat read: %v %+v", err, observed)
	}
	got := observed.RepositoryStates[0].BaseFetch
	if got == nil || !got.ValidAt(now) || got.Result != "fetched" || !got.At.Equal(at) {
		t.Fatalf("fetch observation: %+v", got)
	}
	fetch.At = now.Add(time.Minute)
	if _, err := HeartbeatDocument(node); err == nil {
		t.Fatal("future observation accepted")
	}
	fetch.At, fetch.Result = at, "arbitrary detail"
	if _, err := HeartbeatDocument(node); err == nil {
		t.Fatal("unknown result accepted")
	}
	node.RepositoryStates[0].BaseFetch = nil
	if _, err := HeartbeatDocument(node); err != nil {
		t.Fatal(err)
	}
}
