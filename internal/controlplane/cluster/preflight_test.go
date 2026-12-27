package cluster

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type preflightValidateRPC struct {
	ports.NodeRPC
	validate func(context.Context, ports.NodeBinding, ports.SpecSource) (ports.NodeValidation, error)
}

func (r preflightValidateRPC) Validate(ctx context.Context, b ports.NodeBinding, src ports.SpecSource) (ports.NodeValidation, error) {
	return r.validate(ctx, b, src)
}

func TestClusterValidatePreflightAndBindingRecheck(t *testing.T) {
	node := ports.NodeBinding{Cluster: "fixture", Node: "node-a", Instance: "secret-instance-id"}
	now := time.Now().UTC()
	publicRepo := ports.Repository{Alias: "visible", Root: "/private/repos/visible", Key: "repo-visible"}
	privateRepo := ports.Repository{Alias: "restricted", Root: "/private/repos/restricted", Key: "repo-restricted"}
	visibleTask := ports.TaskID("task-00000000000000000000000000000001")
	hiddenTask := ports.TaskID("task-00000000000000000000000000000002")
	runID := ports.RunID("run-00000000000000000000000000000001")
	baseCommit := ports.GitOID("0123456789abcdef0123456789abcdef01234567")

	storageFact := contract.WorkerFact(ports.WorkerFailedState, ports.WorkerStorageSource, now, "check_storage")
	report := ports.DoctorReport{
		WorktreeStorage: &storageFact,
		WorkerDiagnostics: []ports.WorkerDiagnostic{{
			Provider:     ports.ProviderCursor,
			Protocol:     "batch",
			Declared:     true,
			Selection:    "selected",
			Installation: contract.WorkerFact(ports.WorkerPassed, ports.WorkerDiscoverySource, now, "none"),
			Preflight:    contract.WorkerFact(ports.WorkerPassed, ports.WorkerPreflightSource, now, "none"),
			CLILogin:     contract.WorkerFact(ports.WorkerUnknown, "", time.Time{}, "verify_cli_login"),
			Model:        contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "verify_model"),
			Quota:        contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_quota"),
		}},
		WorkerReceipts: []ports.WorkerDiagnosticReceipt{
			{
				Provider: ports.ProviderCursor, Protocol: "batch", Kind: "cli_login",
				Fact: contract.WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, now, "verify_cli_login"),
				Task: visibleTask, Run: runID, Node: &node, Repository: publicRepo.Alias, EventID: 11,
			},
			{
				Provider: ports.ProviderCursor, Protocol: "batch", Kind: "cli_login",
				Fact: contract.WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, now, "verify_cli_login"),
				Task: hiddenTask, Run: runID, Node: &node, Repository: privateRepo.Alias, EventID: 22,
			},
		},
	}

	obs := ports.NodeObservation{
		Binding:      node,
		Ready:        true,
		Current:      true,
		Capacity:     2,
		Capabilities: report,
		Repositories: []ports.RepoAlias{publicRepo.Alias, privateRepo.Alias},
		RepositoryStates: []ports.RepositoryState{
			{Alias: publicRepo.Alias, ObservedAt: now},
			{Alias: privateRepo.Alias, ObservedAt: now},
		},
		Runtime: &ports.RuntimeInstance{
			Binding: &node,
			Declaration: ports.RuntimeDeclaration{
				Role:     "node",
				Version:  "2.11.0",
				Handover: ports.RuntimeHandoverVersion,
				Policy:   ports.ObserverOnly,
			},
		},
	}
	authority := clusterReviewAuthority{
		node: obs,
		historyListFixture: historyListFixture{tasks: []ports.ClusterTask{
			{Task: ports.TaskBinding{ID: visibleTask, Repository: publicRepo}, Placement: ports.Placement{Node: node, Repo: publicRepo.Alias}},
			{Task: ports.TaskBinding{ID: hiddenTask, Repository: privateRepo}, Placement: ports.Placement{Node: node, Repo: privateRepo.Alias}},
		}},
	}
	spec := ports.FrozenSpec{
		Repo: publicRepo,
		Base: baseCommit,
		Contract: ports.WorkerContract{
			Agent:   ports.AgentSelection{Kind: ports.ProviderCursor, Transport: ports.WorkerBatch},
			Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite},
			Acceptance: []ports.Criterion{
				{ID: "c1", Checks: [][]string{{"go", "test", "./..."}, {"./scripts/custom.sh"}}},
			},
		},
	}
	rpc := preflightValidateRPC{
		validate: func(_ context.Context, _ ports.NodeBinding, src ports.SpecSource) (ports.NodeValidation, error) {
			preview, err := contract.ValidationPreview(spec, ports.SpecNormalization{Source: src, Repository: publicRepo})
			return ports.NodeValidation{Spec: spec, Preview: preview}, err
		},
	}
	s := Service{
		Authority:  authority,
		NodesRPC:   rpc,
		RPCTimeout: time.Second,
		Auth: Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{
			"operator": {
				Scopes:       map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
				Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {publicRepo.Alias: true}},
			},
		}},
	}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "operator"}
	nodeID := node.Node
	receipt, err := s.Validate(t.Context(), caller, ports.SpecSource{
		RepoAlias: publicRepo.Alias,
		Node:      &nodeID,
		RawSpec:   ports.JSONDocument(`{"schema_version":1}`),
	})
	if err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	raw := string(receipt.Preview)
	for _, secret := range []string{"secret-instance-id", "/private/repos", string(hiddenTask), "restricted"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("preview leaked %q: %s", secret, raw)
		}
	}
	var decoded struct {
		Valid     bool                   `json:"valid"`
		Preflight ports.PreflightSummary `json:"preflight"`
	}
	if err := json.Unmarshal(receipt.Preview, &decoded); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if !decoded.Valid || decoded.Preflight.Target.Topology != "cluster" || decoded.Preflight.Target.NodeID != "node-a" ||
		decoded.Preflight.Target.ServiceIdentity != "node:2.11.0" {
		t.Fatalf("unexpected preflight target: %+v", decoded.Preflight.Target)
	}
	if len(decoded.Preflight.Workers) != 1 {
		t.Fatalf("workers = %+v", decoded.Preflight.Workers)
	}
	w := decoded.Preflight.Workers[0]
	if w.CLILogin.State != ports.WorkerFailedState || len(w.FailureReceipts) != 1 || w.FailureReceipts[0].TaskID != visibleTask || w.FailureReceipts[0].EventID != 11 {
		t.Fatalf("worker auth failure receipt = %+v", w)
	}
	if decoded.Preflight.Repository.WorktreeStorage.State != ports.WorkerFailedState || decoded.Preflight.Repository.WorktreeStorage.NextStep != "check_storage" {
		t.Fatalf("worktree storage = %+v", decoded.Preflight.Repository.WorktreeStorage)
	}
	if len(decoded.Preflight.Repository.CheckTools) != 1 || decoded.Preflight.Repository.CheckTools[0].Tool != "go" || decoded.Preflight.Repository.CheckTools[0].Fact.State != ports.WorkerNotChecked {
		t.Fatalf("check tools = %+v", decoded.Preflight.Repository.CheckTools)
	}

	// Switching node after preview must re-check authorization on dispatch/validate.
	otherNode := ports.NodeID("node-b")
	if _, err := s.Validate(t.Context(), caller, ports.SpecSource{
		RepoAlias: publicRepo.Alias,
		Node:      &otherNode,
		RawSpec:   ports.JSONDocument(`{"schema_version":1}`),
	}); errorCode(err) != ports.ErrNotFound {
		t.Fatalf("switched node error = %v, want NOT_FOUND", err)
	}

	// Mismatched expected node instance must fail closed with ErrBindingChanged.
	if _, err := s.Validate(t.Context(), caller, ports.SpecSource{
		RepoAlias:             publicRepo.Alias,
		Node:                  &nodeID,
		RawSpec:               ports.JSONDocument(`{"schema_version":1}`),
		ExpectedNodeInstances: map[ports.NodeID]ports.InstanceID{nodeID: "stale-instance"},
	}); errorCode(err) != ports.ErrBindingChanged {
		t.Fatalf("stale instance error = %v, want BINDING_CHANGED", err)
	}
}
