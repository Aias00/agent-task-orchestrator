package postgres

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

func TestNodeCapabilityProtocolMatrix(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		slots int
		fresh bool
		ready bool
		code  ports.ErrorCode
		diag  int
	}{
		{"historical protocol 1", `{"protocol":1,"workers":{"codex":true},"codex_app_server":{"declared":true,"installed":true,"provider_verified":null}}`, 1, true, false, ports.ErrUnsupportedVersion, 1},
		{"missing protocol advertisement", `{}`, 1, true, false, ports.ErrUnsupportedVersion, 0},
		{"current Go writer", `{"protocol":2,"ato_runtime_ready":true}`, 1, true, true, "", 0},
		{"future protocol", `{"protocol":3,"ato_capability_witness_v1":{"Witnesses":"future"}}`, 1, true, false, ports.ErrUnsupportedVersion, 0},
		{"unknown capacity", `{"protocol":2,"ato_runtime_ready":true}`, 0, true, false, ports.ErrNodeUnavailable, 0},
		{"offline", `{"protocol":2,"ato_runtime_ready":true}`, 1, false, false, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Unix(100, 0).UTC()
			o := ports.NodeObservation{Binding: ports.NodeBinding{Cluster: "c", Node: "n", Instance: "i"},
				Capacity: tc.slots, Current: tc.fresh, Reservations: 1, ObservedAt: &at}
			if err := applyNodeCapabilities(&o, json.RawMessage(tc.raw)); err != nil {
				t.Fatal(err)
			}
			var code ports.ErrorCode
			if o.Error != nil {
				code = *o.Error
			}
			if o.Ready != tc.ready || code != tc.code || o.Reservations != 1 ||
				len(o.Capabilities.Diagnostics) != tc.diag || len(o.Capabilities.Witnesses) != 0 {
				t.Fatalf("unexpected observation: %#v", o)
			}
			if tc.diag > 0 && o.Capabilities.Diagnostics[0].Available != nil {
				t.Fatal("legacy installation was promoted to availability")
			}
		})
	}
}

func TestRepositoryStateHeartbeats(t *testing.T) {
	s, ctx := testAuthority(t)
	nodes, err := s.NodeInventory(ctx)
	if err != nil || len(nodes) != 1 || nodes[0].RepositoryStates != nil {
		t.Fatalf("legacy heartbeat: %+v %v", nodes, err)
	}
	o := nodes[0]
	at := time.Now().UTC()
	o.ObservedAt = &at
	state := ports.RepositoryState{Alias: "fixture", HeadCommit: "0123456789012345678901234567890123456789",
		AutoFetchEnabled: true, ObservedAt: at, Error: ports.ErrBaseCommitUnavailable}
	o.RepositoryStates = []ports.RepositoryState{state}
	if err := s.RecordNodeHeartbeat(ctx, o); err != nil {
		t.Fatal(err)
	}
	nodes, err = s.NodeInventory(ctx)
	if err != nil || len(nodes) != 1 || len(nodes[0].RepositoryStates) != 1 || nodes[0].RepositoryStates[0] != state {
		t.Fatalf("inventory round trip: %+v %v", nodes, err)
	}
	o.RepositoryStates = nil
	next := at.Add(time.Second)
	o.ObservedAt = &next
	if err := s.RecordNodeHeartbeat(ctx, o); err != nil {
		t.Fatal(err)
	}
	nodes, err = s.NodeInventory(ctx)
	if err != nil || len(nodes) != 1 || len(nodes[0].RepositoryStates) != 0 {
		t.Fatalf("legacy heartbeat retained stale states: %+v %v", nodes, err)
	}
}

func TestRepositoryStateHeartbeatProjection(t *testing.T) {
	at := time.Now().UTC()
	state := ports.RepositoryState{Alias: "fixture", HeadCommit: "0123456789012345678901234567890123456789", ObservedAt: at, AutoFetchEnabled: true}
	o := ports.NodeObservation{Repositories: []ports.RepoAlias{state.Alias}, RepositoryStates: []ports.RepositoryState{state}, ObservedAt: &at}
	store := Store{}
	tx := boardTestTx{query: func(_ string, args ...any) pgx.Row {
		var loaded ports.NodeObservation
		if err := applyNodeCapabilities(&loaded, json.RawMessage(args[0].(string))); err != nil || len(loaded.RepositoryStates) != 1 || loaded.RepositoryStates[0] != state {
			t.Fatalf("stored states: %+v, %v", loaded.RepositoryStates, err)
		}
		return boardTestRow(func(dst ...any) error { *dst[0].(*time.Time) = at; return nil })
	}}
	if err := store.saveHeartbeat(t.Context(), tx, o); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []ports.RepositoryState{
		{Alias: "unconfigured", ObservedAt: at}, {Alias: "fixture", HeadCommit: "unexpected", ObservedAt: at},
		{Alias: "fixture", Error: "unsafe detail", ObservedAt: at},
	} {
		o.RepositoryStates = []ports.RepositoryState{invalid}
		if err := store.saveHeartbeat(t.Context(), nil, o); !record.Is(err, ports.ErrInvalidEvidence) {
			t.Fatalf("invalid state accepted: %+v, %v", invalid, err)
		}
	}
}

func TestWorkerDiagnosticsHeartbeatProjection(t *testing.T) {
	binding := ports.NodeBinding{Cluster: "fixture", Node: "worker", Instance: "startup"}
	at := time.Now().UTC()
	version := "/private/fixture-version-output"
	o := ports.NodeObservation{Binding: binding, ObservedAt: &at, Capabilities: ports.DoctorReport{
		WorkerDiagnostics: []ports.WorkerDiagnostic{{Provider: ports.ProviderCodex, Protocol: "app_server", SelectedVersion: version,
			VersionSource: "cli_version", Candidates: []ports.WorkerCandidate{{Source: "path", State: "selected", Reason: "identity_and_protocol_match"}}}},
	}}
	store := Store{}
	tx := boardTestTx{query: func(_ string, args ...any) pgx.Row {
		wire := args[0].(string)
		loaded := ports.NodeObservation{Binding: binding}
		if err := applyNodeCapabilities(&loaded, json.RawMessage(wire)); err != nil {
			t.Fatal(err)
		}
		workers := loaded.Capabilities.WorkerDiagnostics
		if len(workers) != 1 || workers[0].Protocol != "app_server" || len(workers[0].Candidates) != 1 || workers[0].SelectedVersion != "" {
			t.Fatalf("stored Worker diagnostics: %+v", workers)
		}
		return boardTestRow(func(dst ...any) error { *dst[0].(*time.Time) = at; return nil })
	}}
	if err := store.saveHeartbeat(t.Context(), tx, o); err != nil {
		t.Fatal(err)
	}
}
