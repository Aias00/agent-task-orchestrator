package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

func TestWorkerDiagnosticsNodeProjection(t *testing.T) {
	node := ports.NodeBinding{Cluster: "fixture", Node: "execution", Instance: "fixture-instance"}
	now := time.Now().UTC()
	public := ports.Repository{Alias: "visible"}
	private := ports.Repository{Alias: "restricted"}
	visibleTask := ports.TaskID("task-00000000000000000000000000000001")
	hiddenTask := ports.TaskID("task-00000000000000000000000000000002")
	missingTask := ports.TaskID("task-00000000000000000000000000000003")
	run := ports.RunID("run-00000000000000000000000000000001")
	receipt := func(task ports.TaskID, alias ports.RepoAlias, at time.Time, event ports.EventID) ports.WorkerDiagnosticReceipt {
		return ports.WorkerDiagnosticReceipt{Task: task, Repository: alias, Run: run, Node: &node, EventID: event,
			Provider: ports.ProviderCursor, Protocol: "batch", Kind: "cli_login", MeasuredVersion: "/private/receipt-output",
			Fact: contract.WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, at, "verify_cli_login")}
	}
	legacyDetail := "/private/legacy-output"
	report := ports.DoctorReport{
		Diagnostics: []ports.CapabilityDiagnostic{{Path: &legacyDetail, Version: &legacyDetail, Detail: legacyDetail}},
		WorkerDiagnostics: []ports.WorkerDiagnostic{{Provider: ports.ProviderCursor, Protocol: "batch", Declared: true, Selection: "selected",
			SelectionReason: "/private/rejection", SelectedVersion: "/private/candidate-output", VersionSource: "cli_version",
			Candidates: []ports.WorkerCandidate{{Source: "/private/path", State: "selected"}, {Source: "path", State: "rejected", Reason: "identity_mismatch"}},
			CLILogin:   contract.WorkerFact(ports.WorkerUnknown, "", time.Time{}, "verify_cli_login")}},
		WorkerReceipts: []ports.WorkerDiagnosticReceipt{
			receipt(visibleTask, public.Alias, now.Add(-2*ports.WorkerDiagnosticTTL), 1),
			receipt(visibleTask, public.Alias, now, 2),
			receipt(hiddenTask, private.Alias, now, 3),
			receipt(missingTask, public.Alias, now, 4),
		},
	}
	authority := clusterReviewAuthority{node: ports.NodeObservation{Binding: node, Ready: true, Current: true, Capabilities: report,
		Repositories: []ports.RepoAlias{public.Alias, private.Alias}, RepositoryStates: []ports.RepositoryState{
			{Alias: public.Alias, Error: ports.ErrInvalidRepo, ObservedAt: now}, {Alias: private.Alias, ObservedAt: now},
		}}, historyListFixture: historyListFixture{tasks: []ports.ClusterTask{
		{Task: ports.TaskBinding{ID: visibleTask, Repository: public}, Placement: ports.Placement{Node: node, Repo: public.Alias}},
		{Task: ports.TaskBinding{ID: hiddenTask, Repository: private}, Placement: ports.Placement{Node: node, Repo: private.Alias}},
	}}}
	s := Service{Authority: authority, Auth: Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{
		"reader": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {public.Alias: true}}},
	}}}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "reader"}
	nodes, err := s.Nodes(t.Context(), caller)
	if err != nil || len(nodes) != 1 || len(nodes[0].Capabilities.WorkerReceipts) != 2 || len(nodes[0].RepositoryStates) != 1 {
		t.Fatalf("authorized nodes = %+v, %v", nodes, err)
	}
	p := presentation.New()
	raw, err := json.Marshal(p.NodeObservation(nodes[0]))
	if err != nil {
		t.Fatal(err)
	}
	for _, rejected := range []string{"/private/", "fixture-instance", "restricted", string(hiddenTask), string(missingTask)} {
		if strings.Contains(string(raw), rejected) {
			t.Fatalf("unauthorized diagnostic value %q in %s", rejected, raw)
		}
	}
	var data struct {
		Diagnostics struct {
			Workers      []ports.WorkerDiagnostic `json:"workers"`
			Repositories []struct {
				Access ports.WorkerDiagnosticFact `json:"access"`
			} `json:"repositories"`
			Receipts []struct {
				Fact ports.WorkerDiagnosticFact `json:"fact"`
			} `json:"run_receipts"`
		} `json:"worker_diagnostics"`
	}
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	d := data.Diagnostics
	if len(d.Workers) != 1 || d.Workers[0].CLILogin.State != ports.WorkerUnknown ||
		len(d.Repositories) != 1 || d.Repositories[0].Access.State != ports.WorkerFailedState ||
		len(d.Receipts) != 2 || d.Receipts[0].Fact.State != ports.WorkerExpired || d.Receipts[1].Fact.State != ports.WorkerFailedState {
		t.Fatalf("projected evidence: %s", raw)
	}
	caller.Principal = "another"
	if nodes, err := s.Nodes(t.Context(), caller); errorCode(err) != ports.ErrForbidden || len(nodes) != 0 {
		t.Fatalf("ungranted node query = %+v, %v", nodes, err)
	}
	if _, ok := p.NodeObservation(ports.NodeObservation{})["worker_diagnostics"]; ok {
		t.Fatal("old node acquired invented diagnostics")
	}
}

func TestWorkerDiagnosticsHealthCompatibility(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "live"}
	node := &Node{Binding: b, Observation: func(context.Context) (ports.NodeObservation, error) {
		return ports.NodeObservation{Binding: b, Capabilities: ports.DoctorReport{
			WorkerDiagnostics: []ports.WorkerDiagnostic{{Provider: ports.ProviderPi, Protocol: "batch", Management: "available", AvailableVersions: []string{"1.2.3"}}},
		}}, nil
	}}
	h := RPCHandler{Node: node, ControllerToken: "fixture", AllowedHosts: map[string]bool{"node.invalid": true}}
	for _, optIn := range []int{0, 1, 2} {
		c := RPCClient{Cluster: b.Cluster, Endpoints: map[ports.NodeID]NodeEndpoint{b.Node: {URL: "https://node.invalid", Token: h.ControllerToken}},
			HTTP: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
				if optIn < 1 {
					r.Header.Del(workerDiagnosticsHeader)
				}
				if optIn < 2 {
					r.Header.Del(workerVersionsHeader)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Result(), nil
			})}}
		obs, err := c.Health(t.Context(), b)
		if err != nil || obs.Capabilities.HasWorkerDiagnostics() != (optIn > 0) {
			t.Fatalf("optIn=%d health=%+v err=%v", optIn, obs, err)
		}
		if optIn > 0 && (len(obs.Capabilities.WorkerDiagnostics[0].AvailableVersions) == 1) != (optIn == 2) {
			t.Fatalf("optIn=%d health=%+v leaked or lost release catalog", optIn, obs)
		}
	}
}
