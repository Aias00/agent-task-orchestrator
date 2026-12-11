package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type hostCheckRPCFunc func(context.Context, ports.NodeBinding, hostCheckRequest) (hostCheckResponse, error)

func (f hostCheckRPCFunc) HostCheck(ctx context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
	return f(ctx, node, req)
}

type checkRemoteRPC struct {
	ports.NodeRPC
	hostCheckRPCFunc
}

type hostCheckSubmitHistory struct {
	ports.ClusterAuthorityTx
	submits map[ports.TaskID]ports.CommandRecord
}

func (a hostCheckSubmitHistory) CommandHistory(_ context.Context, id ports.TaskID, _ ports.InputPage) (ports.Page[ports.CommandRecord], error) {
	return ports.Page[ports.CommandRecord]{Items: []ports.CommandRecord{a.submits[id]}}, nil
}

func TestHostCheckOwnerUsesSecondTasksSubmit(t *testing.T) {
	a := hostCheckSubmitHistory{submits: make(map[ports.TaskID]ports.CommandRecord)}
	submit := func(id ports.TaskID, principal ports.PrincipalID) ports.ClusterTask {
		a.submits[id] = ports.CommandRecord{TaskID: id, Sequence: int64(len(a.submits) + 1), Kind: ports.CommandSubmit, Principal: principal}
		return ports.ClusterTask{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}}
	}
	submit("first-task", "first-owner")
	second := submit("second-task", "second-owner")
	owner, err := hostCheckOwner(t.Context(), a, second)
	if err != nil || owner != "second-owner" {
		t.Fatalf("second task owner = %q, %v; want second-owner", owner, err)
	}
}

type checkSecurityAuthority struct {
	NodeAuthority
	ParentNodeAuthority
	clusterTask    ports.ClusterTask
	parent         ports.ParentSnapshot
	nodes          []ports.NodeObservation
	lease          ports.TaskLease
	denied         bool
	inputs         []ports.InputRecord
	beforeDispatch func(context.Context) error
	duringGrant    func(context.Context) error
	dispatchMu     sync.Mutex
}

func (a *checkSecurityAuthority) WithHostCheckDispatch(ctx context.Context, _ *ports.TaskLease, _ *ports.ParentFence, source, site ports.NodeBinding,
	fn func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error {
	if a.beforeDispatch != nil {
		if err := a.beforeDispatch(ctx); err != nil {
			return err
		}
	}
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()
	return fn(ctx, a.clusterTask, a.parent, ports.Revision(len(a.inputs)), func(owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error) {
		if a.duringGrant != nil {
			if err := a.duringGrant(ctx); err != nil {
				return ports.Repository{}, err
			}
		}
		return a.VerifyHostCheckSite(ctx, source, site, owner, repo)
	})
}

func (a *checkSecurityAuthority) FenceParent(ctx context.Context, f ports.ParentFence, source ports.NodeBinding) (ports.ParentSnapshot, error) {
	return a.FenceHostCheckParent(ctx, f, source)
}

func (a *checkSecurityAuthority) ClusterTask(context.Context, ports.TaskID) (ports.ClusterTask, error) {
	return a.clusterTask, nil
}

func (a *checkSecurityAuthority) RecordHostCheckClaim(context.Context, *ports.TaskLease, *ports.ParentFence, ports.NodeBinding,
	ports.TaskID, ports.RunID, ports.SHA256, time.Time) error {
	return nil
}

func (a *checkSecurityAuthority) FenceTask(_ context.Context, l ports.TaskLease, source *ports.NodeBinding) (ports.ClusterTask, error) {
	if l != a.lease || source == nil || a.clusterTask.Placement.Node != *source {
		return ports.ClusterTask{}, contract.Error(ports.ErrLeaseLost, nil)
	}
	return a.clusterTask, nil
}

func (a *checkSecurityAuthority) ClusterInputs(_ context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	if id != a.clusterTask.Task.ID {
		return nil, contract.Error(ports.ErrNotFound, &id)
	}
	return a.inputs, nil
}

func (a *checkSecurityAuthority) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if id != a.parent.Task.ID {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.parent, nil
}

func (a *checkSecurityAuthority) FenceHostCheckParent(ctx context.Context, f ports.ParentFence, source ports.NodeBinding) (ports.ParentSnapshot, error) {
	if f.Fence != a.lease.Epoch || f.Owner != a.lease.Owner || source != a.nodes[0].Binding {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrLeaseLost, nil)
	}
	return a.Parent(ctx, f.ParentID)
}

func (a *checkSecurityAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return a.nodes, nil
}

func (a *checkSecurityAuthority) VerifyHostCheckSite(_ context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error) {
	if a.nodes[0].Binding != source {
		return ports.Repository{}, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	if a.denied || a.nodes[1].Binding != site || owner != "owner" || repo != "fixture" {
		return ports.Repository{}, contract.Error(ports.ErrForbidden, nil)
	}
	return a.parent.Definition.NodeRepositories[site.Node], nil
}

func newCheckSecurityFixture(t *testing.T, member bool) (*checkSecurityAuthority, hostCheckTarget, hostCheckFence, checkTransfer) {
	t.Helper()
	run := ports.RunID("run-0123456789abcdef0123456789abcdef")
	id := ports.TaskID("task-0123456789abcdef0123456789abcdef")
	parentID := ports.TaskID("task-fedcba9876543210fedcba9876543210")
	source := ports.NodeBinding{Cluster: "fixture", Node: "source", Instance: "source-instance"}
	destination := ports.NodeBinding{Cluster: "fixture", Node: "check", Instance: "check-instance"}
	generation, epoch := ports.Generation(3), ports.Epoch(7)
	base := ports.GitOID(strings.Repeat("a", 40))
	sum := contract.SHA256([]byte("fixture"))
	localRepo := ports.Repository{Alias: "fixture", Key: "source-repo", Root: "/source"}
	remoteRepo := ports.Repository{Alias: "fixture", Key: "check-repo", Root: "/check"}
	spec := ports.FrozenSpec{Base: base, Digest: sum, Repo: localRepo, SharedEnvironmentLinks: []string{"venv"},
		Contract: ports.WorkerContract{CommitOnCompletion: true, Acceptance: []ports.Criterion{
			{ID: "checks", Kind: ports.CommandCriterion, RequiresLoopback: true, Checks: [][]string{{"fixture-check", "frozen"}}},
		}}}
	target := hostCheckTarget{Spec: spec, Task: id, Run: run, ControlEpoch: &epoch}
	if member {
		target.Generation = &generation
	}
	dispatch := ports.EventRef{ID: 1, TaskID: id, RunID: &run, SourceInstance: source.Instance}
	actor := checkIdentity(destination)
	probe, err := verification.LoopbackWitness(actor, ports.ObservationWitnessed, "")
	if err != nil {
		t.Fatal(err)
	}
	now := probe.At
	xfer := checkTransfer{checkTransferManifest: checkTransferManifest{
		Key:  hostCheckKey{Source: source, Site: destination, Task: id, Run: run, Open: 2, Lease: 3},
		Repo: "fixture", Open: ports.EventRef{ID: 2, TaskID: id, RunID: &run, SourceInstance: source.Instance},
		Plan: ports.HostCheckPlan{Version: ports.HostCheckHandoffVersion, Key: "fixture", Dispatch: dispatch, Attempt: 1,
			Generation: target.Generation, ControlEpoch: &epoch, Spec: sum, InputSHA: sum,
			Candidate: ports.HostCheckCandidate{Base: base, Head: base, SourceSHA: sum},
			Commands:  []ports.HostCheckCommand{{Criterion: "checks", Argv: []string{"fixture-check", "frozen"}}},
			Offer: ports.HostCheckRequirement{Capability: ports.CapabilityOfferHostCheck,
				Executor: ports.HostCheckIdentity{Principal: "worker", Role: ports.ProcessWorker, Node: source}},
			Execute: ports.HostCheckRequirement{Capability: ports.CapabilityExecuteHostCheck, Executor: actor},
			Import:  ports.HostCheckRequirement{Capability: ports.CapabilityImportHostCheck, Executor: checkAuthority(source).Identity},
			Resume:  ports.HostCheckRequirement{Capability: ports.CapabilityResumeHostCheck, Executor: checkAuthority(source).Identity}},
		Lease: ports.HostCheckLease{Event: ports.EventRef{ID: 3, TaskID: id, RunID: &run, SourceInstance: source.Instance},
			Executor: actor, Claim: ports.HostCheckClaim{Probe: probe}, ClaimedAt: now, ExpiresAt: now.Add(time.Hour)},
		Commit: true, Links: spec.SharedEnvironmentLinks,
	}}
	sealCheckTransfer(t, &xfer)
	lease := ports.TaskLease{TaskID: id, Owner: "scheduler", Epoch: epoch + 10, Until: now.Add(time.Minute)}
	claim := hostCheckClaim{Run: run, KeySHA: xfer.Key.claimDigest(), Expires: xfer.Lease.ExpiresAt}
	doc, err := json.Marshal(map[string]any{"status": "blocked", "reason": ports.ErrHostCheckHandoffPending,
		hostCheckRunField: standaloneCheckRun{Run: run, ControlEpoch: &epoch}, "host_check_claim": claim})
	if err != nil {
		t.Fatal(err)
	}
	ch := ports.ChildSnapshot{Task: ports.TaskBinding{ID: id, ChildName: "test", Kind: ports.ChildTask, Generation: &generation, ControlEpoch: &epoch},
		Generation: generation, RunID: &run, State: "blocked", Document: json.RawMessage(`{"error":"HOST_CHECK_HANDOFF_PENDING"}`)}
	parentDoc, err := json.Marshal(map[string]any{"nodes": map[string]json.RawMessage{"test": ch.Document, "__final__": json.RawMessage(`{}`)},
		"host_check_claims": map[string]hostCheckClaim{"test": claim}})
	if err != nil {
		t.Fatal(err)
	}
	a := &checkSecurityAuthority{
		clusterTask: ports.ClusterTask{Task: ports.TaskBinding{ID: id, Owner: "owner", ControlEpoch: &lease.Epoch}, Spec: spec, Desired: "run",
			Placement: ports.Placement{Node: source, Repo: "fixture", LocalTaskID: id, Reserved: true}, Snapshot: &ports.StatusView{Document: doc}},
		parent: ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID, Owner: "owner"}, Epoch: epoch, Children: []ports.ChildSnapshot{ch},
			Final:    ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: contract.FinalChild}},
			Document: parentDoc,
			Definition: ports.ParentDefinition{Spec: spec, MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "test", Execution: &source.Node, Spec: spec}},
				NodeRepositories: map[ports.NodeID]ports.Repository{source.Node: localRepo, destination.Node: remoteRepo}}},
		nodes: []ports.NodeObservation{{Binding: source, Current: true, Ready: true, Repositories: []ports.RepoAlias{"fixture"}},
			{Binding: destination, Current: true, Ready: true, Repositories: []ports.RepoAlias{"fixture"}}},
		lease: lease,
	}
	if member {
		control := ports.ParentFence{ParentID: parentID, ChildName: "test", Owner: lease.Owner, Fence: lease.Epoch,
			Generation: generation, ControlEpoch: epoch, RunID: &run}
		return a, target, hostCheckFence{Member: &control}, xfer
	}
	return a, target, hostCheckFence{Task: &lease}, xfer
}

func sealCheckTransfer(t *testing.T, x *checkTransfer) {
	t.Helper()
	plan, err := record.JSON(x.Plan)
	if err != nil {
		t.Fatal(err)
	}
	x.Key.Plan = record.Digest([]byte(plan))
	x.Lease.Claim.PlanSHA = x.Key.Plan
	x.Hash, err = x.digest()
	if err != nil {
		t.Fatal(err)
	}
}

func TestHostCheckControllerRejectsTamperedTransfer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		member bool
		retry  bool
		repo   bool
	}{
		{name: "standalone initial"},
		{name: "standalone retry", retry: true},
		{name: "standalone retry repo", retry: true, repo: true},
		{name: "parent initial", member: true},
		{name: "parent retry", member: true, retry: true},
		{name: "parent retry repo", member: true, retry: true, repo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, target, fence, x := newCheckSecurityFixture(t, tc.member)
			if tc.repo {
				x.Repo = "other"
			} else {
				x.Plan.Commands[0].Argv = []string{"different-fixture-command"}
			}
			sealCheckTransfer(t, &x)
			if err := x.validate(x.Key.Site); err != nil {
				t.Fatalf("self-consistent transfer must need the frozen spec: %v", err)
			}
			state := ports.HostHandoffPending
			if tc.retry {
				state = ports.HostHandoffClaimed
			}
			rpc := hostCheckRPCFunc(func(_ context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
				switch req.Operation {
				case "inspect":
					return hostCheckResponse{State: state, Key: x.Key, Base: target.Spec.Base, Expires: &x.Lease.ExpiresAt}, nil
				case "probe":
					if node == x.Key.Source {
						return hostCheckResponse{}, contract.Error(ports.ErrHostCheckCapabilityMissing, nil)
					}
					return hostCheckResponse{Probe: &x.Lease.Claim.Probe}, nil
				case "prepare":
					return hostCheckResponse{State: ports.HostHandoffClaimed, Key: x.Key, Transfer: &x}, nil
				case "poll":
					if req.Fence == nil {
						t.Fatal("missing destination poll fence")
					}
					return hostCheckResponse{}, contract.Error(ports.ErrNotFound, nil)
				default:
					t.Fatalf("unexpected operation %q", req.Operation)
					return hostCheckResponse{}, nil
				}
			})
			grant := func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }
			var err error
			if tc.member {
				r := RemoteBackend{Authority: a, Inventory: a, Nodes: checkRemoteRPC{hostCheckRPCFunc: rpc}, Timeout: time.Second, HostCheckGrant: grant}
				_, err = r.HostCheckInput(t.Context(), ports.ChildExecution{Parent: a.parent.Task.ID, Child: a.parent.Children[0], Control: *fence.Member, Frozen: target.Spec})
			} else {
				_, err = driveHostCheck(t.Context(), rpc, a.nodes, grant, x.Key.Source, "owner", target, fence, a)
			}
			if errorCode(err) != ports.ErrBindingChanged {
				t.Fatalf("expected binding error, got %v", err)
			}
		})
	}
}

func TestHostCheckControllerRecordsOnlyClaimFromSourceLedger(t *testing.T) {
	a, target, fence, original := newCheckSecurityFixture(t, false)
	x := original
	x.Key.Lease++
	x.Lease.Event.ID = x.Key.Lease
	sealCheckTransfer(t, &x)
	inspections := 0
	rpc := hostCheckRPCFunc(func(_ context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
		switch req.Operation {
		case "inspect":
			inspections++
			if inspections == 1 {
				key := original.Key
				key.Lease = 0
				return hostCheckResponse{State: ports.HostHandoffPending, Key: key, Base: target.Spec.Base}, nil
			}
			return hostCheckResponse{State: ports.HostHandoffClaimed, Key: original.Key, Base: target.Spec.Base, Expires: &original.Lease.ExpiresAt}, nil
		case "probe":
			if node == x.Key.Source {
				return hostCheckResponse{}, contract.Error(ports.ErrHostCheckCapabilityMissing, nil)
			}
			return hostCheckResponse{Probe: &x.Lease.Claim.Probe}, nil
		case "prepare":
			return hostCheckResponse{State: ports.HostHandoffClaimed, Key: x.Key, Transfer: &x}, nil
		default:
			t.Fatalf("unrecorded claim passed to %s", req.Operation)
			return hostCheckResponse{}, nil
		}
	})
	grant := func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }
	if _, err := driveHostCheck(t.Context(), rpc, a.nodes, grant, x.Key.Source, "owner", target, fence, a); errorCode(err) != ports.ErrBindingChanged || inspections != 2 {
		t.Fatalf("claim comparison: inspections=%d, error=%v", inspections, err)
	}
}

func TestHostCheckDestinationRejectsInvalidAuthority(t *testing.T) {
	for _, member := range []bool{false, true} {
		a, _, fence, x := newCheckSecurityFixture(t, member)
		root := t.TempDir()
		repo := a.parent.Definition.NodeRepositories[x.Key.Site.Node]
		n := Node{Binding: x.Key.Site, Authority: a, HostChecks: &NodeHostChecks{Root: root},
			Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
		chunk := &checkUpload{Bytes: 1}
		full := hostCheckRequest{Operation: "start", Transfer: &x}
		upload := hostCheckRequest{Operation: "upload", Key: x.Key, Manifest: &x.checkTransferManifest, Upload: chunk}
		uploaded := hostCheckRequest{Operation: "start-upload", Key: x.Key, Manifest: &x.checkTransferManifest, Upload: chunk}
		poll := hostCheckRequest{Operation: "poll", Key: x.Key}
		for _, req := range []hostCheckRequest{full, upload, uploaded, poll} {
			if _, err := n.HostCheck(t.Context(), n.Binding, req); errorCode(err) != ports.ErrLeaseLost {
				t.Errorf("member %v %s without fence: %v", member, req.Operation, err)
			}
			req.Fence = &fence
			a.clusterTask.Desired, a.parent.Stop = "stop", true
			if _, err := n.HostCheck(t.Context(), n.Binding, req); errorCode(err) != ports.ErrStopped {
				t.Errorf("member %v %s after STOP: %v", member, req.Operation, err)
			}
			a.clusterTask.Desired, a.parent.Stop = "run", false
		}
		if err := verifyCheckSite(t.Context(), a, nil, n.Binding, checkSiteRequest{Fence: fence, Key: x.Key, Manifest: &x.checkTransferManifest, Repo: repo}); err != nil {
			t.Fatalf("member %v, valid authority: %v", member, err)
		}
		if !member {
			poll.Fence = &fence
			a.nodes[0].Binding.Instance = "replacement-instance"
			if _, err := n.HostCheck(t.Context(), n.Binding, poll); errorCode(err) != ports.ErrNodeIdentityMismatch {
				t.Errorf("poll after source replacement: %v", err)
			}
			a.nodes[0].Binding = x.Key.Source
			a.clusterTask.Placement.Reserved = false
			if _, err := n.HostCheck(t.Context(), n.Binding, poll); errorCode(err) != ports.ErrBindingChanged {
				t.Errorf("poll after reservation release: %v", err)
			}
			a.clusterTask.Placement.Reserved = true
		} else {
			poll.Fence = &fence
			a.parent.Children[0].Document = json.RawMessage(`{"error":"EXECUTION_UNKNOWN"}`)
			if _, err := n.HostCheck(t.Context(), n.Binding, poll); errorCode(err) != ports.ErrBindingChanged {
				t.Errorf("poll after parent left its handoff checkpoint: %v", err)
			}
			a.parent.Children[0].Document = json.RawMessage(`{"error":"HOST_CHECK_HANDOFF_PENDING"}`)
		}
		drifted := repo
		drifted.Root = "/unregistered"
		n.Repositories[repo.Alias] = drifted
		upload.Fence = &fence
		if _, err := n.HostCheck(t.Context(), n.Binding, upload); errorCode(err) != ports.ErrBindingChanged {
			t.Errorf("member %v upload with a different local repository: %v", member, err)
		}
		n.Repositories[repo.Alias] = repo
		x.Plan.Commands[0].Argv = []string{"different-fixture-command"}
		sealCheckTransfer(t, &x)
		for _, req := range []hostCheckRequest{full, upload, uploaded} {
			req.Key, req.Fence = x.Key, &fence
			if _, err := n.HostCheck(t.Context(), n.Binding, req); errorCode(err) != ports.ErrBindingChanged {
				t.Errorf("member %v %s tampered plan: %v", member, req.Operation, err)
			}
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("member %v wrote a reservation or upload: %v, %v", member, entries, err)
		}
	}
}

func appendCheckSecurityInput(t *testing.T, a *checkSecurityAuthority, member bool, id ports.TaskID) {
	t.Helper()
	key := ports.RequestKey("fixture-input")
	input, _, err := record.AppendInput(contract.Codec{}, nil, id, "owner", "fixture",
		ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: "ordinary input after prepare"}, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !member {
		a.inputs = []ports.InputRecord{input}
		return
	}
	doc, err := record.EncodeInput(input)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := record.Decode[record.Object](string(a.parent.Document))
	if err != nil {
		t.Fatal(err)
	}
	fields["nodes"] = json.RawMessage(`{"test":{"error":"HOST_CHECK_HANDOFF_PENDING","task_inputs":[` + doc + `]},"__final__":{}}`)
	a.parent.Document, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
}

func TestHostCheckDestinationRejectsStaleInput(t *testing.T) {
	for _, name := range []string{"standalone", "DAG member"} {
		t.Run(name, func(t *testing.T) {
			member := name == "DAG member"
			a, _, fence, x := newCheckSecurityFixture(t, member)
			repo := a.parent.Definition.NodeRepositories[x.Key.Site.Node]
			h := &NodeHostChecks{Root: t.TempDir(), Probe: func(context.Context, string) error { return nil }}
			n := Node{Binding: x.Key.Site, Authority: a, HostChecks: h,
				Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
			q := checkSiteRequest{Fence: fence, Key: x.Key, Manifest: &x.checkTransferManifest, Repo: repo}
			if err := verifyCheckSite(t.Context(), a, nil, n.Binding, q); err != nil {
				t.Fatalf("prepared plan rejected before input change: %v", err)
			}

			appendCheckSecurityInput(t, a, member, x.Key.Task)
			start := hostCheckRequest{Operation: "start", Fence: &fence, Transfer: &x}
			_, startErr := n.HostCheck(t.Context(), n.Binding, start)
			if entries, err := os.ReadDir(h.Root); err != nil || len(entries) != 0 || len(h.jobs) != 0 || errorCode(startErr) != ports.ErrInputPending {
				t.Fatalf("stale start: error = %v, entries = %v (%v), jobs = %d", startErr, entries, err, len(h.jobs))
			}

			// Simulate a job reserved before the input changed and a
			// heartbeat still within the renewal window.
			if err := h.reserve(x); err != nil {
				t.Fatal(err)
			}
			pulse := time.Now().Add(-time.Second)
			h.jobs = map[hostCheckKey]*hostCheckJob{x.Key: {pulse: pulse, expiry: x.Lease.ExpiresAt}}
			poll := hostCheckRequest{Operation: "poll", Fence: &fence, Key: x.Key}
			if _, err := n.HostCheck(t.Context(), n.Binding, poll); errorCode(err) != ports.ErrInputPending || h.jobs[x.Key].pulse != pulse {
				t.Fatalf("stale poll: error = %v, heartbeat = %v, want %v", err, h.jobs[x.Key].pulse, pulse)
			}
		})
	}
}

type observingCheckAuthority struct {
	*checkSecurityAuthority
	once sync.Once
	seen chan struct{}
}

func (a *observingCheckAuthority) VerifyHostCheckSite(ctx context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error) {
	result, err := a.checkSecurityAuthority.VerifyHostCheckSite(ctx, source, site, owner, repo)
	a.once.Do(func() { close(a.seen) })
	return result, err
}

type recordingHostCheckExec struct {
	ports.Exec
	calls atomic.Int32
}

func (e *recordingHostCheckExec) Run(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
	e.calls.Add(1)
	exit := 0
	return ports.ProcessResult{Code: platform.OK, ExitCode: &exit, Cleanup: ports.ProcessExited}, nil
}

func prepareCheckSecurityRepository(t *testing.T, a *checkSecurityAuthority, x *checkTransfer) string {
	t.Helper()
	repo := a.parent.Definition.NodeRepositories[x.Key.Site.Node]
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo.Root = filepath.Join(root, "registered")
	if err := os.Mkdir(repo.Root, 0700); err != nil {
		t.Fatal(err)
	}
	repo.Key = ports.RepoKey(filepath.Join(repo.Root, ".git"))
	runGit := func(args ...string) string {
		t.Helper()
		out, err := bundleGitText(t.Context(), repo.Root,
			append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@invalid"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	runGit("init", "--object-format=sha1")
	runGit("commit", "--allow-empty", "-m", "fixture base")
	a.parent.Definition.NodeRepositories[x.Key.Site.Node] = repo
	spec := a.clusterTask.Spec
	spec.Base = ports.GitOID(runGit("rev-parse", "HEAD"))
	a.clusterTask.Spec.Base = spec.Base
	git, private, err := gitops.NewCheckCandidateRepository(t.Context(), root, repo, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Repo = private
	wt, err := git.Create(t.Context(), ports.TaskBinding{ID: x.Key.Task, Repository: private, Node: &x.Key.Site}, spec)
	if err != nil {
		t.Fatal(err)
	}
	x.Plan.Candidate, err = verification.ObserveHostCheckCandidate(t.Context(), git, wt)
	if err != nil {
		t.Fatal(err)
	}
	sealCheckTransfer(t, x)
	fields, err := record.Decode[record.Object](string(a.clusterTask.Snapshot.Document))
	if err != nil {
		t.Fatal(err)
	}
	if err := fields.Set("host_check_claim", hostCheckClaim{Run: x.Key.Run, KeySHA: x.Key.claimDigest(), Expires: x.Lease.ExpiresAt, Version: a.clusterTask.Version}); err != nil {
		t.Fatal(err)
	}
	a.clusterTask.Snapshot.Document, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestHostCheckPollDuringReservationPublication(t *testing.T) {
	a, _, fence, x := newCheckSecurityFixture(t, false)
	root := prepareCheckSecurityRepository(t, a, &x)
	repo := a.parent.Definition.NodeRepositories[x.Key.Site.Node]
	exec := &recordingHostCheckExec{}
	created, publish := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(publish) })
	defer release()
	h := &NodeHostChecks{Root: root, Probe: func(context.Context, string) error { return nil },
		Checks: verification.Checks{Exec: exec, Env: []string{}},
		afterReservationCreated: func(hostCheckKey) {
			close(created)
			<-publish
		},
	}
	n := Node{Binding: x.Key.Site, Authority: a, HostChecks: h,
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	// Collect the synthetic job's completion before removing its journal.
	t.Cleanup(func() {
		release()
		deadline := time.Now().Add(time.Second)
		for {
			h.mu.Lock()
			job := h.jobs[x.Key]
			h.mu.Unlock()
			if job == nil || job.finished() {
				if calls := exec.calls.Load(); calls != 0 {
					t.Errorf("stale authority invoked %d check commands", calls)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Error("fixture job did not finish")
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	started := make(chan error, 1)
	go func() {
		_, err := n.HostCheck(t.Context(), n.Binding, hostCheckRequest{Operation: "start", Fence: &fence, Transfer: &x})
		started <- err
	}()
	select {
	case <-created:
	case err := <-started:
		t.Fatalf("start did not pause during publication: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("start did not reach the reservation directory")
	}
	appendCheckSecurityInput(t, a, false, x.Key.Task)
	pollAuthority := &observingCheckAuthority{checkSecurityAuthority: a, seen: make(chan struct{})}
	pollNode := Node{Binding: n.Binding, Authority: pollAuthority, HostChecks: h, Repositories: n.Repositories}
	polled := make(chan error, 1)
	go func() {
		_, err := pollNode.HostCheck(t.Context(), n.Binding, hostCheckRequest{Operation: "poll", Fence: &fence, Key: x.Key})
		polled <- err
	}()
	select {
	case <-pollAuthority.seen:
	case err := <-polled:
		t.Fatalf("poll did not reach destination authorization: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not reach destination authorization")
	}
	select {
	case err := <-polled:
		t.Fatalf("poll interpreted the journal before claim publication: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-started; errorCode(err) != ports.ErrInputPending {
		t.Errorf("start did not revalidate the published claim: %v", err)
	}
	if err := <-polled; errorCode(err) != ports.ErrInputPending {
		t.Errorf("poll did not verify the published manifest: %v", err)
	}
	h.mu.Lock()
	job := h.jobs[x.Key]
	h.mu.Unlock()
	if job != nil {
		t.Fatal("stale authority registered a check job")
	}
	if _, err := h.restoreCheckResult(t.Context(), x.Key); errorCode(err) != ports.ErrExecutionUnknown {
		t.Fatalf("recovery did not find the retained claim: %v", err)
	}
}

type waitingHostCheckExec struct {
	ports.Exec
	running chan struct{}
	stopped chan error
}

func (e waitingHostCheckExec) Run(ctx context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	close(e.running)
	<-ctx.Done()
	e.stopped <- ctx.Err()
	return ports.ProcessResult{}, ctx.Err()
}

func TestHostCheckHeartbeatExpiresDuringOtherReservation(t *testing.T) {
	a, _, _, first := newCheckSecurityFixture(t, false)
	root := prepareCheckSecurityRepository(t, a, &first)
	repo := a.parent.Definition.NodeRepositories[first.Key.Site.Node]
	repos := map[ports.RepoAlias]ports.Repository{repo.Alias: repo}
	second := first
	second.Key.Lease++
	second.Lease.Event.ID++
	sealCheckTransfer(t, &second)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exec := waitingHostCheckExec{running: make(chan struct{}), stopped: make(chan error, 1)}
		created, publish := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(publish) })
		defer release()
		h := &NodeHostChecks{Root: root, Lifetime: ctx, Probe: func(context.Context, string) error { return nil },
			Checks: verification.Checks{Exec: exec, Env: []string{}},
			afterReservationCreated: func(key hostCheckKey) {
				if key == second.Key {
					close(created)
					<-publish
				}
			},
		}
		dispatch := func(ctx context.Context, release func(context.Context) error) error { return release(ctx) }
		if err := h.start(ctx, repos, first.Key.Site, &first, func() error { return nil }, dispatch); err != nil {
			t.Fatal(err)
		}
		select {
		case <-exec.running:
		case <-time.After(checkHeartbeat / 2):
			t.Fatal("first check never entered its command")
		}
		publication := make(chan error, 1)
		go func() {
			publication <- h.start(ctx, repos, second.Key.Site, &second, func() error {
				select {
				case <-publish:
					return contract.Error(ports.ErrInputPending, &second.Key.Task)
				default:
					return nil
				}
			}, dispatch)
		}()
		select {
		case <-created:
		case err := <-publication:
			t.Fatalf("second check did not pause during publication: %v", err)
		case <-time.After(checkHeartbeat / 2):
			t.Fatal("second check did not reach its reservation")
		}
		select {
		case err := <-exec.stopped:
			if err != context.Canceled {
				t.Fatalf("first check stopped with %v", err)
			}
		case <-time.After(checkHeartbeat + time.Second):
			t.Fatal("first check ran past its heartbeat while the second claim was paused")
		}
		release()
		if err := <-publication; errorCode(err) != ports.ErrInputPending {
			t.Fatalf("second check published without revalidating: %v", err)
		}
	})
}

func TestHostCheckQueuedPollRevalidatesInputRevision(t *testing.T) {
	a, _, fence, x := newCheckSecurityFixture(t, false)
	repo := a.parent.Definition.NodeRepositories[x.Key.Site.Node]
	h := &NodeHostChecks{Root: t.TempDir()}
	if err := h.reserve(x); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pulse := time.Now().Add(-time.Second)
		job := &hostCheckJob{pulse: pulse, expiry: x.Lease.ExpiresAt}
		h.jobs = map[hostCheckKey]*hostCheckJob{x.Key: job}
		go job.watchHeartbeat(ctx, cancel)
		unlock, err := h.lockCheck(ctx, x.Key)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(unlock)
		defer release()
		n := Node{Binding: x.Key.Site, Authority: a, HostChecks: h,
			Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
		polled := make(chan error, 1)
		go func() {
			_, err := n.HostCheck(ctx, n.Binding, hostCheckRequest{Operation: "poll", Fence: &fence, Key: x.Key})
			polled <- err
		}()
		synctest.Wait()
		select {
		case err := <-polled:
			t.Fatalf("poll completed while renewal was gated: %v", err)
		default:
		}
		appendCheckSecurityInput(t, a, false, x.Key.Task)
		release()
		if err := <-polled; errorCode(err) != ports.ErrInputPending || job.pulse != pulse {
			t.Fatalf("queued poll after input changed: error = %v, pulse = %v, want %v", err, job.pulse, pulse)
		}
	})
}

func TestHostCheckPollRenewalUsesActiveContextAndValidationStart(t *testing.T) {
	_, _, _, x := newCheckSecurityFixture(t, false)
	h := &NodeHostChecks{Root: t.TempDir()}
	if err := h.reserve(x); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		begin := time.Now()
		job := &hostCheckJob{pulse: begin.Add(-time.Second), expiry: x.Lease.ExpiresAt}
		h.jobs = map[hostCheckKey]*hostCheckJob{x.Key: job}
		if _, err := h.poll(ctx, x.Key.Site, x.Key, func(*checkTransferManifest) error {
			time.Sleep(time.Second)
			return nil
		}); err != nil || job.pulse != begin {
			t.Fatalf("delayed validation: error = %v, pulse = %v, want %v", err, job.pulse, begin)
		}
		if _, err := h.poll(ctx, x.Key.Site, x.Key, func(*checkTransferManifest) error {
			cancel()
			return nil
		}); err != context.Canceled || job.pulse != begin {
			t.Fatalf("canceled validation: error = %v, pulse = %v, want %v", err, job.pulse, begin)
		}
	})
}

func TestHostCheckExtraInputMustMatchReceipt(t *testing.T) {
	_, _, _, x := newCheckSecurityFixture(t, false)
	h := ports.HostCheckHandoff{State: ports.HostHandoffReceived, Open: &x.Open, Plan: &x.Plan, PlanSHA: x.Key.Plan,
		Receipt: &ports.HostCheckReceipt{Event: ports.EventRef{ID: x.Key.Lease + 1}, Digest: x.Hash, Executor: x.Lease.Executor}}
	req := task.HostCheckInputRequest(x.Key.Task, h)
	in, _, err := record.AppendInput(contract.Codec{}, nil, x.Key.Task, h.Plan.Import.Executor.Principal, "host_check",
		req, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	inputs := []ports.InputRecord{in}
	if !matchingHostCheckInput(x.Key.Task, x.Key.Task, h, inputs) {
		t.Fatal("matching receipt input was rejected")
	}
	inputs[0].Origin = "fixture"
	if matchingHostCheckInput(x.Key.Task, x.Key.Task, h, inputs) {
		t.Fatal("ordinary input was accepted as receipt replay")
	}
	inputs[0] = in
	inputs[0].SourceRef = nil
	if matchingHostCheckInput(x.Key.Task, x.Key.Task, h, inputs) {
		t.Fatal("input without the matching receipt reference was accepted")
	}
	h.State = ports.HostHandoffClaimed
	if matchingHostCheckInput(x.Key.Task, x.Key.Task, h, []ports.InputRecord{in}) {
		t.Fatal("a claimed handoff accepted an extra input")
	}
}

func TestHostCheckDestinationBindsExactDurableClaim(t *testing.T) {
	for _, member := range []bool{false, true} {
		a, _, fence, original := newCheckSecurityFixture(t, member)
		repo := a.parent.Definition.NodeRepositories[original.Key.Site.Node]
		x := original
		x.Key.Open++
		x.Open.ID = x.Key.Open
		x.Key.Lease++
		x.Lease.Event.ID = x.Key.Lease
		sealCheckTransfer(t, &x)
		if err := x.validate(x.Key.Site); err != nil {
			t.Fatalf("alternate claim should be internally consistent: %v", err)
		}
		pulse := time.Now().Add(-time.Second)
		job := &hostCheckJob{pulse: pulse, expiry: x.Lease.ExpiresAt}
		root := t.TempDir()
		h := &NodeHostChecks{Root: root, jobs: map[hostCheckKey]*hostCheckJob{x.Key: job}}
		n := Node{Binding: x.Key.Site, Authority: a, HostChecks: h,
			Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
		for _, req := range []hostCheckRequest{
			{Operation: "start", Fence: &fence, Transfer: &x},
			{Operation: "poll", Fence: &fence, Key: x.Key},
		} {
			if _, err := n.HostCheck(t.Context(), n.Binding, req); errorCode(err) != ports.ErrBindingChanged {
				t.Errorf("member=%v, %s alternate claim: %v", member, req.Operation, err)
			}
		}
		x = original
		x.Lease.ClaimedAt = x.Lease.ClaimedAt.Add(time.Minute)
		x.Lease.ExpiresAt = x.Lease.ExpiresAt.Add(time.Minute)
		sealCheckTransfer(t, &x)
		if _, err := n.HostCheck(t.Context(), n.Binding, hostCheckRequest{Operation: "start", Fence: &fence, Transfer: &x}); errorCode(err) != ports.ErrBindingChanged {
			t.Errorf("member=%v, unrecorded expiry: %v", member, err)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 || !job.pulse.Equal(pulse) {
			t.Fatalf("alternate claim changed the journal or heartbeat: %v, %v, %v", entries, err, job.pulse)
		}
	}
}

func TestHostCheckRejectsSourceSnapshotClaimAlias(t *testing.T) {
	a, _, fence, x := newCheckSecurityFixture(t, false)
	fields, err := record.Decode[record.Object](string(a.clusterTask.Snapshot.Document))
	if err != nil {
		t.Fatal(err)
	}
	fields["HOST_CHECK_CLAIM"] = fields["host_check_claim"]
	delete(fields, "host_check_claim")
	a.clusterTask.Snapshot.Document, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	repo := a.parent.Definition.NodeRepositories[x.Key.Site.Node]
	n := Node{Binding: x.Key.Site, Authority: a, HostChecks: &NodeHostChecks{Root: t.TempDir()},
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	for _, req := range []hostCheckRequest{
		{Operation: "start", Transfer: &x, Fence: &fence},
		{Operation: "poll", Key: x.Key, Fence: &fence},
	} {
		if _, err := n.HostCheck(t.Context(), n.Binding, req); errorCode(err) != ports.ErrBindingChanged {
			t.Fatalf("%s with only a source-supplied claim alias: %v", req.Operation, err)
		}
	}
}

func TestHostCheckTerminalRecovery(t *testing.T) {
	for _, cause := range []ports.ErrorCode{ports.ErrStopped, ports.ErrExecutionUnknown, ports.ErrCleanupBlocked, "expired"} {
		t.Run(string(cause), func(t *testing.T) {
			a, target, fence, x := newCheckSecurityFixture(t, false)
			service := &NodeHostChecks{Root: t.TempDir()}
			state, expected := ports.HostHandoffClaimed, cause
			if cause == "expired" {
				state, expected = ports.HostHandoffExpired, ports.ErrExecutionUnknown
			}
			polls, failures := 0, 0
			rpc := hostCheckRPCFunc(func(_ context.Context, _ ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
				out := hostCheckResponse{State: state, Key: x.Key, Base: target.Spec.Base, Expires: &x.Lease.ExpiresAt}
				switch req.Operation {
				case "inspect":
					var err error
					out.Recovery, err = service.checkRecovery(x.Key, false, "")
					return out, err
				case "poll":
					polls++
					return out, contract.Error(cause, nil)
				case "fail":
					failures++
					if req.Key != x.Key || req.Fence == nil || req.Recovery != expected {
						t.Fatalf("invalid recovery request: %+v", req)
					}
					var err error
					out.Recovery, err = service.checkRecovery(x.Key, true, req.Recovery)
					return out, err
				default:
					t.Fatalf("unexpected operation %q", req.Operation)
					return out, nil
				}
			})
			grant := func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }
			for range 2 {
				out, err := driveHostCheck(t.Context(), rpc, a.nodes, grant, x.Key.Source, "owner", target, fence, a)
				if out.Recovery != expected || errorCode(err) != ports.ErrExecutionUnknown {
					t.Fatalf("recovery %v, %v", out.Recovery, err)
				}
			}
			if failures != 1 || cause == "expired" && polls != 0 || cause != "expired" && polls != 1 {
				t.Fatalf("%d failure writes, %d polls", failures, polls)
			}
		})
	}
}

func TestHostCheckLatePollDoesNotRenewAndRestartRequiresRecovery(t *testing.T) {
	_, _, _, x := newCheckSecurityFixture(t, false)
	h := &NodeHostChecks{Root: t.TempDir()}
	if err := h.reserve(x); err != nil {
		t.Fatal(err)
	}
	pulse := time.Now().Add(-2 * checkHeartbeat)
	h.jobs = map[hostCheckKey]*hostCheckJob{x.Key: {pulse: pulse, expiry: x.Lease.ExpiresAt}}
	allow := func(*checkTransferManifest) error { return nil }
	if _, err := h.poll(t.Context(), x.Key.Site, x.Key, allow); err != nil || h.jobs[x.Key].pulse != pulse {
		t.Fatalf("late poll changed the watchdog: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.jobs[x.Key].watchHeartbeat(ctx, cancel)
	if ctx.Err() == nil {
		t.Fatal("expired heartbeat allowed checkout preparation to continue")
	}
	restarted := &NodeHostChecks{Root: h.Root}
	manifest, err := restarted.reservedManifest(x.Key)
	if err != nil || manifest == nil || manifest.Key != x.Key {
		t.Fatalf("reservation missing after restart: %v", err)
	}
	if _, err := restarted.poll(t.Context(), x.Key.Site, x.Key, allow); errorCode(err) != ports.ErrExecutionUnknown {
		t.Fatalf("interrupted reservation did not surface recovery: %v", err)
	}
	path, err := restarted.checkPath(x.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"/result", []byte(`{"Report":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.poll(t.Context(), x.Key.Site, x.Key, allow); errorCode(err) != ports.ErrExecutionUnknown {
		t.Fatalf("unusable result did not surface recovery: %v", err)
	}
}

func TestHostCheckRPCNegotiatesBaselineHealthAndStatus(t *testing.T) {
	_, target, _, x := newCheckSecurityFixture(t, false)
	board := []ports.BoardObservation{{ExecutionCount: 1, HostCheck: &ports.HostCheckGuidance{State: ports.HostHandoffClaimed}}}
	node := &Node{Binding: x.Key.Site, Observation: func(context.Context) (ports.NodeObservation, error) {
		return ports.NodeObservation{Binding: x.Key.Site, Ready: true, Board: board}, nil
	}}
	h := RPCHandler{Node: node, ControllerToken: "fixture", AllowedHosts: map[string]bool{"fixture.invalid": true}}
	for _, extended := range []bool{false, true} {
		body, err := json.Marshal(rpcRequest{RPCVersion, x.Key.Site.Cluster, x.Key.Site.Node, x.Key.Site.Instance, "health", json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "https://fixture.invalid"+NodeRPCPath, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Content-Type", "application/json")
		if extended {
			r.Header.Set(nodeCapabilitiesHeader, hostCheckV1)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || hostCheckOptIn(w.Header()) != extended {
			t.Fatalf("capability negotiation %v: %d %s", extended, w.Code, w.Body)
		}
		var out rpcResponse
		if err := decodeStrict(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(out.Data, []byte(`"host_check_handoff":`)) != extended || !bytes.Contains(out.Data, []byte(`"execution_count":1`)) {
			t.Fatalf("health data for extended=%v: %s", extended, out.Data)
		}
	}
	guidance := board[0].HostCheck
	criterion := target.Spec.Contract.Acceptance[0]
	status := ports.StatusView{Task: ports.TaskSummary{State: "blocked"}, HostCheckHandoff: guidance,
		Execution: ports.ExecutionView{HostCheck: &ports.HostCheckProgress{}}, Document: json.RawMessage(`{"status":"blocked"}`),
		Checks:   []ports.CheckReceipt{{Criterion: criterion.ID, Delegated: &x.Open}},
		Criteria: []ports.CriterionEvidence{{Criterion: criterion}}}
	trace := &ports.TraceView{TaskID: x.Key.Task, Execution: &status.Execution}
	evidence := baselineHostCheckData(ports.NodeEvidence{Status: &status, Trace: trace}).(ports.NodeEvidence)
	doc, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"HostCheckHandoff", "HostCheck", "Delegated", "requires_loopback"} {
		if bytes.Contains(doc, []byte(`"`+field+`":`)) {
			t.Fatalf("status still has field %q: %s", field, doc)
		}
	}
	if evidence.Status.Task.State != "blocked" || evidence.Status.Checks[0].Criterion != criterion.ID ||
		evidence.Trace.TaskID != trace.TaskID || trace.Execution.HostCheck == nil ||
		status.Checks[0].Delegated == nil || !status.Criteria[0].Criterion.RequiresLoopback || board[0].HostCheck == nil {
		t.Fatal("legacy projection lost baseline facts or modified current evidence")
	}
	child := baselineHostCheckData(ports.ChildReport{HostCheck: guidance, State: "blocked"}).(ports.ChildReport)
	if child.HostCheck != nil || child.State != "blocked" {
		t.Fatal("baseline child report lost status or retained host check guidance")
	}
}

func TestHostCheckRPCSeparatesUnsupportedPeerFromMissingReservation(t *testing.T) {
	a, _, fence, x := newCheckSecurityFixture(t, false)
	site := x.Key.Site
	current := RPCHandler{Node: &Node{Binding: site, Authority: a, HostChecks: &NodeHostChecks{Root: t.TempDir()}},
		ControllerToken: "fixture", AllowedHosts: map[string]bool{"fixture.invalid": true}}
	client := RPCClient{Cluster: site.Cluster, Endpoints: map[ports.NodeID]NodeEndpoint{
		site.Node: {URL: "https://fixture.invalid", Token: "fixture"},
	}, HTTP: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		current.ServeHTTP(w, r)
		return w.Result(), nil
	})}}
	_, err := client.HostCheck(t.Context(), site, hostCheckRequest{Operation: "poll", Fence: &fence, Key: x.Key})
	if errorCode(err) != ports.ErrNotFound {
		t.Fatalf("current listener's missing reservation returned %v", err)
	}
}

func TestHostCheckRPCRejectsCandidateListenerWithoutRetryingTransfer(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		name := "candidate listener"
		if rollback {
			name = "rollback after the fenced probe"
		}
		t.Run(name, func(t *testing.T) {
			a, target, fence, x := newCheckSecurityFixture(t, false)
			site := x.Key.Site
			current := RPCHandler{Node: &Node{Binding: site, HostChecks: &NodeHostChecks{}},
				ControllerToken: "fixture", AllowedHosts: map[string]bool{"fixture.invalid": true}}
			var operations []string
			client := RPCClient{Cluster: site.Cluster, Endpoints: map[ports.NodeID]NodeEndpoint{
				site.Node: {URL: "https://fixture.invalid", Token: "fixture"},
			}, HTTP: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				var q rpcRequest
				if err := json.Unmarshal(raw, &q); err != nil {
					t.Fatal(err)
				}
				operations = append(operations, q.Operation)
				if q.Instance != site.Instance {
					t.Fatalf("unexpected instance %q", q.Instance)
				}
				if rollback && len(operations) == 1 {
					r.Body = io.NopCloser(bytes.NewReader(raw))
					w := httptest.NewRecorder()
					current.ServeHTTP(w, r)
					return w.Result(), nil
				}
				// The candidate echoes host-check-v1 even for unknown operations.
				out := envelope.Fail(ports.ErrNotFound, "", nil)
				if q.Operation == "host_check_capabilities" {
					out = envelope.OK(struct{}{})
				}
				body, err := json.Marshal(rpcResponse{out, RPCVersion, site.Cluster, site.Node, site.Instance})
				headers := http.Header{nodeCapabilitiesHeader: {hostCheckV1}}
				return &http.Response{StatusCode: envelope.HTTPStatus(out), Header: headers, Body: io.NopCloser(bytes.NewReader(body))}, err
			})}}
			var pollErr error
			rpc := hostCheckRPCFunc(func(ctx context.Context, b ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
				out := hostCheckResponse{State: ports.HostHandoffClaimed, Key: x.Key, Base: target.Spec.Base, Expires: &x.Lease.ExpiresAt}
				switch req.Operation {
				case "inspect":
					return out, nil
				case "poll":
					reply, err := client.HostCheck(ctx, b, req)
					pollErr = err
					return reply, err
				case "fail":
					out.Recovery = req.Recovery
					return out, nil
				default:
					t.Fatalf("unsupported peer triggered %s", req.Operation)
					return hostCheckResponse{}, nil
				}
			})
			grant := func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }
			out, err := driveHostCheck(t.Context(), rpc, a.nodes, grant, x.Key.Source, "owner", target, fence, a)
			if errorCode(pollErr) != ports.ErrUnsupportedCapability || out.Recovery != ports.ErrUnsupportedCapability ||
				errorCode(err) != ports.ErrExecutionUnknown {
				t.Fatalf("poll = %v, recovery = %s, scheduler = %v", pollErr, out.Recovery, err)
			}
			want := []string{rpcFencedHostCheckCapabilities}
			if rollback {
				want = append(want, rpcFencedHostCheck)
			}
			if !slices.Equal(operations, want) {
				t.Fatalf("sent %v, want %v", operations, want)
			}
		})
	}
}

func TestHostCheckRPCRejectsFencedDispatchAfterListenerRollback(t *testing.T) {
	_, _, fence, transfer := newCheckSecurityFixture(t, false)
	for _, operation := range []string{"upload", "start", "start-upload", "poll", "prepare", "receive", "continue", "fail"} {
		t.Run(operation, func(t *testing.T) {
			site := transfer.Key.Source
			if isDestinationCheck(operation) {
				site = transfer.Key.Site
			}
			current := RPCHandler{Node: &Node{Binding: site, HostChecks: &NodeHostChecks{}},
				ControllerToken: "fixture", AllowedHosts: map[string]bool{"fixture.invalid": true}}
			calls, legacyDispatches := 0, 0
			client := RPCClient{Cluster: site.Cluster, Endpoints: map[ports.NodeID]NodeEndpoint{
				site.Node: {URL: "https://fixture.invalid", Token: "fixture"},
			}, HTTP: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					w := httptest.NewRecorder()
					current.ServeHTTP(w, r)
					return w.Result(), nil
				}
				var q rpcRequest
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Fatal(err)
				}
				if q.Instance != site.Instance {
					t.Fatalf("the fixture must keep the instance ID across rollback: %q", q.Instance)
				}
				// Count delivery to a state-changing handler as a failure, even
				// if the caller later rejects the response header.
				out := envelope.Fail(ports.ErrNotFound, "", nil)
				if q.Operation == "host_check" {
					legacyDispatches++
					out = envelope.OK(hostCheckResponse{})
				}
				body, err := json.Marshal(rpcResponse{out, RPCVersion, site.Cluster, site.Node, site.Instance})
				return &http.Response{StatusCode: envelope.HTTPStatus(out), Body: io.NopCloser(bytes.NewReader(body))}, err
			})}}
			q := hostCheckRequest{Operation: operation, Fence: &fence, Key: transfer.Key}
			if operation == "start" {
				q.Transfer = &transfer
			}
			_, err := client.HostCheck(t.Context(), site, q)
			if errorCode(err) != ports.ErrUnsupportedCapability || calls != 2 || legacyDispatches != 0 {
				t.Fatalf("rollback returned %v after %d calls and %d legacy dispatches", err, calls, legacyDispatches)
			}
			_, err = callRPC[hostCheckResponse](RPCClient{
				Cluster: site.Cluster, Endpoints: client.Endpoints,
				HTTP: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					current.ServeHTTP(w, r)
					return w.Result(), nil
				})},
			}, t.Context(), site, "host_check", q)
			if errorCode(err) != ports.ErrUnsupportedCapability {
				t.Fatalf("current listener accepted %s on the old operation: %v", operation, err)
			}
		})
	}
}

func TestHostCheckProxyHeartbeatNegotiatesBeforeSendingAdditiveFields(t *testing.T) {
	type baselineBoard struct {
		ports.ExecutionBinding
		Cursor         ports.EventID  `json:"cursor"`
		Revision       ports.Revision `json:"revision"`
		ExecutionCount int            `json:"execution_count"`
	}
	type baselineNodeObservation struct {
		Binding                ports.NodeBinding
		Ready                  bool
		Heartbeat, ObservedAt  *time.Time
		Current                bool
		State                  ports.Observation
		Error                  *ports.ErrorCode
		Capacity, Reservations int
		Repositories           []ports.RepoAlias
		Runtime                *ports.RuntimeInstance
		Capabilities           ports.DoctorReport
		Board                  []baselineBoard
	}
	type baselineHeartbeat struct {
		Observation  baselineNodeObservation `json:"observation"`
		Repositories []ports.Repository      `json:"repositories"`
	}
	for _, extended := range []bool{false, true} {
		heartbeats := 0
		client := &NodeProxyClient{
			binding: proxyNodeA, url: "https://fixture.invalid" + NodeAuthorityPath, token: proxyTokenA,
			http: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
				var req nodeAuthorityRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				headers := http.Header{"Content-Type": {"application/json"}}
				if extended {
					headers.Set(nodeCapabilitiesHeader, hostCheckV1)
				}
				reply := nodeAuthorityResponse{Protocol: nodeAuthorityVersion, OK: new(true), Data: json.RawMessage(`{}`)}
				status := http.StatusOK
				switch req.Operation {
				case opProxyCapabilities:
					if !extended {
						reply.OK, reply.Data, reply.Error = new(false), json.RawMessage(`null`), contract.Error(ports.ErrForbidden, nil)
						status = contract.HTTPStatus(reply.Error)
					}
				case opBindHeartbeat, opRecordHeartbeat:
					heartbeats++
					if extended {
						sample, err := decodeNodeAuthorityObject[proxyHeartbeat](req.Arguments)
						if err != nil || sample.Observation.Board[0].HostCheck == nil {
							t.Fatalf("current heartbeat lost host check guidance: %v", err)
						}
					} else {
						sample, err := decodeNodeAuthorityObject[baselineHeartbeat](req.Arguments)
						if err != nil || sample.Observation.Board[0].ExecutionCount != 1 {
							t.Fatalf("legacy strict heartbeat: %v", err)
						}
					}
				default:
					t.Fatalf("unexpected operation %q", req.Operation)
				}
				body, err := json.Marshal(reply)
				return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(bytes.NewReader(body))}, err
			})},
		}
		obs := ports.NodeObservation{Binding: proxyNodeA, Ready: true,
			Board: []ports.BoardObservation{{ExecutionCount: 1, HostCheck: &ports.HostCheckGuidance{State: ports.HostHandoffClaimed}}}}
		if err := client.BindNodeHeartbeat(t.Context(), obs, nil, contract.SHA256([]byte(proxyTokenA))); err != nil {
			t.Fatal(err)
		}
		if err := client.RecordNodeHeartbeat(t.Context(), obs); err != nil || heartbeats != 2 || obs.Board[0].HostCheck == nil {
			t.Fatalf("extended=%v heartbeats=%d error=%v", extended, heartbeats, err)
		}
	}
}

func TestHostCheckUploadIsOnlyCandidateBytes(t *testing.T) {
	a, _, f, x := newCheckSecurityFixture(t, false)
	x.Bytes.Visible = bytes.Repeat([]byte{42}, 2*BundleChunkBytes)
	sealCheckTransfer(t, &x)
	root := t.TempDir()
	h := &NodeHostChecks{Root: root, Locks: platform.Locks{}}
	// Inspect the bounded transfer through the same upload and strict
	// deserialization paths without starting a process.
	rpc := hostCheckRPCFunc(func(ctx context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
		q := checkSiteRequest{Fence: *req.Fence, Key: req.Key, Manifest: req.Manifest, Repo: a.parent.Definition.NodeRepositories[node.Node]}
		if err := verifyCheckSite(ctx, a, nil, node, q); err != nil {
			return hostCheckResponse{}, err
		}
		switch req.Operation {
		case "upload":
			return hostCheckResponse{}, h.receive(ctx, node, req.Key, req.Upload, func() error {
				return verifyCheckSite(ctx, a, nil, node, q)
			})
		case "start-upload":
			got, err := h.uploaded(ctx, node, *req.Manifest, req.Upload)
			if err != nil || got.Hash != x.Hash || !bytes.Equal(got.Bytes.Visible, x.Bytes.Visible) {
				t.Fatalf("uploaded candidate: %v", err)
			}
			if path, err := h.checkPath(x.Key); err != nil {
				t.Fatal(err)
			} else if _, err := os.Stat(path + ".upload"); !os.IsNotExist(err) {
				t.Fatalf("upload not removed: %v", err)
			}
			return hostCheckResponse{}, nil
		default:
			t.Fatalf("unexpected operation %q", req.Operation)
			return hostCheckResponse{}, nil
		}
	})
	if err := startHostCheck(t.Context(), rpc, f, &x); err != nil {
		t.Fatal(err)
	}
}

type checkSiteProxyBackend struct {
	NodeAuthorityBackend
	authority *checkSecurityAuthority
}

func (a checkSiteProxyBackend) FenceTask(ctx context.Context, l ports.TaskLease, source *ports.NodeBinding) (ports.ClusterTask, error) {
	return a.authority.FenceTask(ctx, l, source)
}
func (a checkSiteProxyBackend) ClusterInputs(ctx context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	return a.authority.ClusterInputs(ctx, id)
}
func (a checkSiteProxyBackend) FenceHostCheckParent(ctx context.Context, f ports.ParentFence, source ports.NodeBinding) (ports.ParentSnapshot, error) {
	return a.authority.FenceHostCheckParent(ctx, f, source)
}
func (a checkSiteProxyBackend) VerifyHostCheckSite(ctx context.Context, source, site ports.NodeBinding, principal ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error) {
	return a.authority.VerifyHostCheckSite(ctx, source, site, principal, repo)
}
func (a checkSiteProxyBackend) WithHostCheckDispatch(ctx context.Context, task *ports.TaskLease, parent *ports.ParentFence, source, site ports.NodeBinding,
	fn func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error {
	return a.authority.WithHostCheckDispatch(ctx, task, parent, source, site, fn)
}
func (a checkSiteProxyBackend) ClusterTask(context.Context, ports.TaskID) (ports.ClusterTask, error) {
	return a.authority.clusterTask, nil
}
func (a checkSiteProxyBackend) ClusterID() ports.ClusterID {
	return a.authority.nodes[0].Binding.Cluster
}

func TestHostCheckProxyVerifiesWithoutExposingSourceTask(t *testing.T) {
	for _, member := range []bool{false, true} {
		a, _, f, x := newCheckSecurityFixture(t, member)
		h, err := NewNodeProxyHandler(NodeProxyHandlerConfig{Backend: checkSiteProxyBackend{authority: a},
			NodeTokens:   map[ports.NodeID]string{x.Key.Site.Node: proxyTokenA},
			AllowedHosts: map[string]bool{"fixture.invalid": true}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		c := &NodeProxyClient{binding: x.Key.Site, url: "https://fixture.invalid" + NodeAuthorityPath, token: proxyTokenA,
			http: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Result(), nil
			})}}
		if _, err := c.ClusterTask(t.Context(), x.Key.Task); errorCode(err) != ports.ErrForbidden {
			t.Fatalf("ordinary cross-node read exposed a source task: %v", err)
		}
		q := checkSiteRequest{Fence: f, Key: x.Key, Manifest: &x.checkTransferManifest, Repo: a.parent.Definition.NodeRepositories[x.Key.Site.Node]}
		if err := c.verifyHostCheck(t.Context(), x.Key.Site, q); err != nil {
			t.Fatalf("member=%v authority verification: %v", member, err)
		}
		released := false
		release := func(context.Context) error { released = true; return nil }
		if err := c.withHostCheckDispatch(t.Context(), x.Key.Site, q, release); err != nil || !released {
			t.Fatalf("member=%v fenced dispatch: %v", member, err)
		}
		a.denied = true
		if err := c.verifyHostCheck(t.Context(), x.Key.Site, q); errorCode(err) != ports.ErrForbidden {
			t.Fatalf("revoked destination grant: %v", err)
		}
		released = false
		if err := c.withHostCheckDispatch(t.Context(), x.Key.Site, q, release); errorCode(err) != ports.ErrForbidden || released {
			t.Fatalf("dispatch with revoked destination grant: %v", err)
		}
		a.denied = false
		x.Commit = false
		if err := c.verifyHostCheck(t.Context(), x.Key.Site, q); errorCode(err) != ports.ErrBindingChanged {
			t.Fatalf("tampered commit flag: %v", err)
		}
		x.Commit = true
		appendCheckSecurityInput(t, a, member, x.Key.Task)
		if err := c.verifyHostCheck(t.Context(), x.Key.Site, q); errorCode(err) != ports.ErrInputPending {
			t.Fatalf("stale input through proxy: %v", err)
		}
	}
}

func TestHostCheckDestinationRejectsStaleInputThroughCandidateProxy(t *testing.T) {
	for _, name := range []string{"standalone", "DAG member"} {
		t.Run(name, func(t *testing.T) {
			member := name == "DAG member"
			a, _, fence, x := newCheckSecurityFixture(t, member)
			repo := a.parent.Definition.NodeRepositories[x.Key.Site.Node]
			appendCheckSecurityInput(t, a, member, x.Key.Task)

			var keyChecks, manifestChecks int
			proxy := &NodeProxyClient{
				binding: x.Key.Site, url: "https://fixture.invalid" + NodeAuthorityPath, token: proxyTokenA,
				http: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
					var req nodeAuthorityRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Fatal(err)
					}
					if req.Operation != "verify_host_check_site" || req.Binding != x.Key.Site || !hostCheckOptIn(r.Header) {
						t.Fatalf("unexpected proxy request: %s, %v", req.Operation, req.Binding)
					}
					args, err := decodeNodeAuthorityObject[proxyCheckSite](req.Arguments)
					if err != nil || args.Key != x.Key {
						t.Fatalf("invalid site arguments: %v", err)
					}
					if string(args.Manifest) == "null" {
						keyChecks++
					} else {
						manifest, err := rpcArgs[checkTransferManifest](args.Manifest)
						if err != nil || manifest.Plan.InputRevision != x.Plan.InputRevision {
							t.Fatalf("expected the stale manifest: %v", err)
						}
						manifestChecks++
					}
					// The candidate verifies site authority without comparing
					// inputs, and returns a null decision with host-check-v1.
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(nodeCapabilitiesHeader, hostCheckV1)
					_, err = io.WriteString(w, `{"protocol":1,"ok":true,"data":null,"error":null}`)
					return w.Result(), err
				})},
			}
			h := &NodeHostChecks{Root: t.TempDir(), Probe: func(context.Context, string) error { return nil }}
			n := Node{Binding: x.Key.Site, Authority: proxy, HostChecks: h,
				Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
			start := hostCheckRequest{Operation: "start", Fence: &fence, Transfer: &x}
			_, startErr := n.HostCheck(t.Context(), n.Binding, start)
			if entries, err := os.ReadDir(h.Root); err != nil || len(entries) != 0 || len(h.jobs) != 0 || errorCode(startErr) != ports.ErrUnsupportedCapability {
				t.Fatalf("stale start: error = %v, entries = %v (%v), jobs = %d", startErr, entries, err, len(h.jobs))
			}

			if err := h.reserve(x); err != nil {
				t.Fatal(err)
			}
			pulse := time.Now().Add(-time.Second)
			h.jobs = map[hostCheckKey]*hostCheckJob{x.Key: {pulse: pulse, expiry: x.Lease.ExpiresAt}}
			poll := hostCheckRequest{Operation: "poll", Fence: &fence, Key: x.Key}
			if _, err := n.HostCheck(t.Context(), n.Binding, poll); errorCode(err) != ports.ErrUnsupportedCapability || h.jobs[x.Key].pulse != pulse {
				t.Fatalf("stale poll: error = %v, heartbeat = %v, want %v", err, h.jobs[x.Key].pulse, pulse)
			}
			if keyChecks != 1 || manifestChecks != 2 {
				t.Fatalf("proxy verification calls: key = %d, manifest = %d", keyChecks, manifestChecks)
			}
		})
	}
}

func TestHostCheckProxyUnavailableLeavesClaimRetryable(t *testing.T) {
	a, target, f, x := newCheckSecurityFixture(t, false)
	h, err := NewNodeProxyHandler(NodeProxyHandlerConfig{Backend: checkSiteProxyBackend{authority: a},
		NodeTokens: map[ports.NodeID]string{x.Key.Site.Node: proxyTokenA}, AllowedHosts: map[string]bool{"fixture.invalid": true}})
	if err != nil {
		t.Fatal(err)
	}
	unavailable, err := NewNodeProxyHandler(NodeProxyHandlerConfig{Backend: checkSiteProxyBackend{authority: a},
		NodeTokens: map[ports.NodeID]string{x.Key.Site.Node: proxyTokenA}, AllowedHosts: map[string]bool{"fixture.invalid": true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if err := unavailable.Close(); err != nil {
		t.Fatal(err)
	}
	polls := 0
	client := &NodeProxyClient{binding: x.Key.Site, url: "https://fixture.invalid" + NodeAuthorityPath, token: proxyTokenA,
		http: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			if polls == 1 {
				unavailable.ServeHTTP(w, r)
			} else {
				h.ServeHTTP(w, r)
			}
			return w.Result(), nil
		})}}
	rpc := hostCheckRPCFunc(func(ctx context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
		switch req.Operation {
		case "inspect":
			return hostCheckResponse{State: ports.HostHandoffClaimed, Key: x.Key, Base: target.Spec.Base, Expires: &x.Lease.ExpiresAt}, nil
		case "poll":
			polls++
			return hostCheckResponse{}, client.verifyHostCheck(ctx, node, checkSiteRequest{Fence: *req.Fence, Key: req.Key})
		default:
			t.Fatalf("transient proxy failure caused %q", req.Operation)
			return hostCheckResponse{}, nil
		}
	})
	grant := func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }
	if out, err := driveHostCheck(t.Context(), rpc, a.nodes, grant, x.Key.Source, "owner", target, f, a); errorCode(err) != ports.ErrClusterUnavailable || out.Recovery != "" {
		t.Fatalf("proxy shutdown: recovery=%s, error=%v", out.Recovery, err)
	}
	if _, err := driveHostCheck(t.Context(), rpc, a.nodes, grant, x.Key.Source, "owner", target, f, a); err != nil || polls != 2 {
		t.Fatalf("proxy recovery: polls=%d, error=%v", polls, err)
	}
}

type hostCheckLedgerFixture struct {
	hostCheckStore
	handoff ports.HostCheckHandoff
	task    ports.TaskRecord
}

func (l *hostCheckLedgerFixture) ReadHostCheckHandoff(context.Context, ports.HostCheckHandoffRef) (ports.HostCheckHandoff, error) {
	return l.handoff, nil
}

func (l *hostCheckLedgerFixture) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) {
	return l.task, nil
}

type checkPreparationLock struct {
	waiting chan struct{}
	resume  chan struct{}
	lease   ports.FileLease
}

func (l checkPreparationLock) Acquire(ctx context.Context, _ string, _ bool) (ports.FileLease, error) {
	close(l.waiting)
	select {
	case <-l.resume:
		return l.lease, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type checkCandidateFixture struct {
	ports.Products
	ports.Worktrees
	candidate ports.HostCheckCandidate
}

func (p checkCandidateFixture) Snapshot(context.Context, ports.Worktree) (ports.Product, error) {
	return ports.Product{ID: ports.ProductID("product-" + string(p.candidate.SourceSHA)), Base: p.candidate.Base}, nil
}

func (p checkCandidateFixture) Verify(_ context.Context, wt ports.Worktree) (ports.Worktree, error) {
	wt.Head = &p.candidate.Head
	return wt, nil
}

type forbiddenCheckLaunch struct {
	ports.Exec
	launched chan struct{}
}

type checkGateExec struct {
	ports.Exec
	open func() error
}

func (e checkGateExec) Run(ctx context.Context, _ ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	result := ports.ProcessResult{}
	group := ports.ProcessGroup{PGID: 1, Leader: ports.ProcessIdentity{PID: 1, Birth: "fixture"}}
	if err := hooks.Started(group); err != nil {
		return result, err
	}
	if hooks.Reaped != nil {
		defer hooks.Reaped(ctx, group.Leader, true)
	}
	if stop, err := hooks.Stop(ctx); err != nil || stop {
		return result, err
	}
	if err := e.open(); err != nil {
		return result, err
	}
	hooks.Dispatched(group.Leader)
	return result, nil
}

func TestHostCheckStopDuringFinalAuthorization(t *testing.T) {
	for _, member := range []bool{false, true} {
		name := "standalone"
		if member {
			name = "member"
		}
		t.Run(name, func(t *testing.T) {
			a, _, f, x := newCheckSecurityFixture(t, member)
			q := checkSiteRequest{Fence: f, Key: x.Key, Manifest: &x.checkTransferManifest, Repo: a.parent.Definition.NodeRepositories[x.Key.Site.Node]}
			authStarted, resume := make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a.beforeDispatch = func(ctx context.Context) error {
				close(authStarted)
				select {
				case <-resume:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			launched := make(chan struct{})
			exec := &hostCheckExec{Exec: checkGateExec{open: func() error { close(launched); return nil }},
				withDispatch: func(ctx context.Context, release func(context.Context) error) error {
					return withCheckSiteDispatch(ctx, a, x.Key.Site, q, release)
				}}
			done := make(chan error, 1)
			go func() {
				_, err := exec.Run(ctx, ports.ExecRequest{}, ports.ExecHooks{
					Started: func(ports.ProcessGroup) error { return nil },
					Stop:    func(context.Context) (bool, error) { return false, nil },
				})
				done <- err
			}()
			select {
			case <-authStarted:
			case <-ctx.Done():
				t.Fatal("final authorization did not start")
			}
			a.clusterTask.Desired, a.parent.Stop = "stop", true
			close(resume)
			select {
			case err := <-done:
				if errorCode(err) != ports.ErrStopped {
					t.Fatalf("final authorization after STOP: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("gate did not return")
			}
			select {
			case <-launched:
				t.Fatal("gate opened after durable STOP")
			default:
			}
		})
	}
}

func TestHostCheckProcessGateRetainsDispatchFence(t *testing.T) {
	for _, member := range []bool{false, true} {
		a, _, f, x := newCheckSecurityFixture(t, member)
		q := checkSiteRequest{Fence: f, Key: x.Key, Manifest: &x.checkTransferManifest, Repo: a.parent.Definition.NodeRepositories[x.Key.Site.Node]}
		grantStarted, resumeGrant := make(chan struct{}), make(chan struct{})
		stopCommitted := make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		a.duringGrant = func(ctx context.Context) error {
			close(grantStarted)
			select {
			case <-resumeGrant:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		exec := &hostCheckExec{Exec: checkGateExec{open: func() error {
			if a.dispatchMu.TryLock() {
				a.dispatchMu.Unlock()
				return contract.Error(ports.ErrLeaseLost, nil)
			}
			select {
			case <-stopCommitted:
				return contract.Error(ports.ErrStopped, nil)
			default:
				return nil
			}
		}}, withDispatch: func(ctx context.Context, gate func(context.Context) error) error {
			return withCheckSiteDispatch(ctx, a, x.Key.Site, q, gate)
		}}
		done := make(chan error, 1)
		go func() {
			hooks := ports.ExecHooks{Started: func(ports.ProcessGroup) error { return nil }, Stop: func(context.Context) (bool, error) { return false, nil }}
			_, err := exec.Run(ctx, ports.ExecRequest{}, hooks)
			done <- errors.Join(err, exec.dispatchErr)
		}()
		select {
		case <-grantStarted:
		case <-ctx.Done():
			cancel()
			t.Fatal("final authorization did not reach the grant lookup")
		}
		go func() {
			a.dispatchMu.Lock()
			a.clusterTask.Desired, a.parent.Stop = "stop", true
			close(stopCommitted)
			a.dispatchMu.Unlock()
		}()
		close(resumeGrant)
		select {
		case err := <-done:
			if err != nil {
				cancel()
				t.Fatalf("member=%v fenced gate: %v", member, err)
			}
		case <-ctx.Done():
			cancel()
			t.Fatal("gate did not finish")
		}
		select {
		case <-stopCommitted:
		case <-ctx.Done():
			cancel()
			t.Fatal("STOP did not commit after the gate released")
		}
		cancel()
	}
}

func TestHostCheckReceivedInputConflictAfterControllerRestart(t *testing.T) {
	for _, member := range []bool{false, true} {
		name := "standalone"
		if member {
			name = "member"
		}
		t.Run(name, func(t *testing.T) {
			a, target, f, x := newCheckSecurityFixture(t, member)
			exit := 0
			report := ports.HostCheckReport{Key: "result", Lease: x.Key.Lease, PlanSHA: x.Key.Plan, Candidate: x.Plan.Candidate,
				StartedAt: x.Lease.ClaimedAt, FinishedAt: x.Lease.ClaimedAt.Add(time.Second),
				Commands: []ports.HostCheckCommandResult{{Result: ports.HostCheckPassed, ExitCode: &exit}}}
			raw, err := record.JSON(report)
			if err != nil {
				t.Fatal(err)
			}
			event := x.Lease.Event
			event.ID++
			ledger := &hostCheckLedgerFixture{handoff: ports.HostCheckHandoff{State: ports.HostHandoffReceived, Open: &x.Open,
				Plan: &x.Plan, PlanSHA: x.Key.Plan, Leases: []ports.HostCheckLease{x.Lease},
				Receipt: &ports.HostCheckReceipt{Event: event, Executor: x.Lease.Executor, Report: report, Digest: record.Digest([]byte(raw))}}}
			root := t.TempDir()
			a.parent.Definition.Document = json.RawMessage(`{}`)
			source := Node{Authority: a, Parent: &ParentNode{Authority: a}, Binding: x.Key.Source,
				Repositories: map[ports.RepoAlias]ports.Repository{target.Spec.Repo.Alias: target.Spec.Repo},
				HostChecks:   &NodeHostChecks{Root: root, Store: ledger}}
			reason := ports.ErrHostCheckHandoffPending
			nodes := checkRecoveryRPC{checkRemoteRPC: checkRemoteRPC{hostCheckRPCFunc: source.HostCheck}, snapshot: ports.StatusView{
				Task:     ports.TaskSummary{Task: a.clusterTask.Task, State: "blocked", Blocker: &reason},
				Run:      &ports.RunRecord{Binding: ports.RunBinding{RunID: x.Key.Run, Task: a.clusterTask.Task}, State: ports.RunSettled, Reason: &reason},
				Document: json.RawMessage(`{"status":"blocked","reason":"HOST_CHECK_HANDOFF_PENDING","execution":{"state":"idle","verified":true}}`),
			}}
			inputReq := task.HostCheckInputRequest(x.Key.Task, ledger.handoff)
			if before, err := source.HostCheck(t.Context(), x.Key.Source, hostCheckRequest{Operation: "inspect", Fence: &f}); err != nil ||
				before.Input == nil || *before.Input.Request.Key != *inputReq.Key || before.Recovery != "" {
				t.Fatalf("uncontended receipt: %+v, %v", before, err)
			}
			key := ports.RequestKey("ordinary-input")
			ordinary, _, err := record.AppendInput(contract.Codec{}, nil, x.Key.Task, "owner", "fixture",
				ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: "ordinary input"}, func() error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			a.inputs = []ports.InputRecord{ordinary}
			grant := func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }
			if member {
				fields, err := record.Decode[record.Object](string(a.parent.Document))
				if err != nil {
					t.Fatal(err)
				}
				members := record.Get[map[string]record.Object](fields, "nodes")
				input, err := record.EncodeInput(ordinary)
				if err != nil {
					t.Fatal(err)
				}
				if err := members[f.Member.ChildName].Set("task_inputs", []json.RawMessage{record.Document(input)}); err != nil {
					t.Fatal(err)
				}
				if err := fields.Set("nodes", members); err != nil {
					t.Fatal(err)
				}
				a.parent.Document, err = json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				remote := RemoteBackend{Authority: a, Inventory: a, Nodes: nodes, Timeout: time.Second, HostCheckGrant: grant}
				ex := ports.ChildExecution{Parent: a.parent.Task.ID, Child: a.parent.Children[0], Control: *f.Member, Frozen: target.Spec}
				got, err := remote.QueryChild(t.Context(), ex)
				if err != nil || got.State != "blocked" || got.Run == nil || got.Run.Reason == nil || *got.Run.Reason != ports.ErrExecutionUnknown ||
					got.HostCheck == nil || !strings.Contains(got.HostCheck.Next, "revision") {
					t.Fatalf("parent receipt recovery: %+v, %v", got, err)
				}
			} else {
				backend := &checkRecoveryAuthority{schedulerTestAuthority: schedulerTestAuthority{lease: a.lease, task: a.clusterTask}, nodes: a.nodes}
				scheduler := Scheduler{Authority: backend, Nodes: nodes, Owner: "scheduler", LeaseDuration: time.Minute,
					RPCTimeout: time.Second, HostCheckGrant: grant}
				if worked, err := scheduler.Tick(t.Context()); !worked || err != nil {
					t.Fatalf("standalone receipt settlement: %v", err)
				}
				w := backend.settlement
				if w == nil || w.Snapshot == nil || !bytes.Contains(w.Snapshot.Document, []byte(`"verified":true`)) ||
					!bytes.Contains(w.Snapshot.Document, []byte("revision reserved")) || !backend.released {
					t.Fatalf("receipt conflict did not settle with the idle witness: %+v", w)
				}
			}
			source.HostChecks = &NodeHostChecks{Root: root, Store: ledger}
			got, err := source.HostCheck(t.Context(), x.Key.Source, hostCheckRequest{Operation: "inspect", Fence: &f})
			if err != nil || got.Input != nil || got.Recovery != ports.ErrInputPending {
				t.Fatalf("receipt conflict after restart: %+v, %v", got, err)
			}
		})
	}
}

func (e forbiddenCheckLaunch) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	return (checkGateExec{open: func() error {
		close(e.launched)
		return contract.Error(ports.ErrInternal, nil)
	}}).Run(ctx, req, hooks)
}

func TestHostCheckStopWhileWaitingForCheckout(t *testing.T) {
	a, target, fence, x := newCheckSecurityFixture(t, false)
	x.Key.Site = x.Key.Source
	x.Plan.Execute.Executor, x.Lease.Executor = checkIdentity(x.Key.Site), checkIdentity(x.Key.Site)
	probe, err := verification.LoopbackWitness(x.Lease.Executor, ports.ObservationWitnessed, "")
	if err != nil {
		t.Fatal(err)
	}
	x.Lease.Claim.Probe = probe
	sealCheckTransfer(t, &x)
	a.nodes[1].Binding = x.Key.Site
	fields, err := record.Decode[record.Object](string(a.clusterTask.Snapshot.Document))
	if err != nil {
		t.Fatal(err)
	}
	if err := fields.Set("host_check_claim", hostCheckClaim{Run: x.Key.Run, KeySHA: x.Key.claimDigest(), Expires: x.Lease.ExpiresAt}); err != nil {
		t.Fatal(err)
	}
	a.clusterTask.Snapshot.Document, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	file, err := (platform.Locks{}).Acquire(t.Context(), root+"/fixture.lock", true)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lock := checkPreparationLock{waiting: make(chan struct{}), resume: make(chan struct{}), lease: file}
	launched := make(chan struct{})
	ledger := &hostCheckLedgerFixture{
		handoff: ports.HostCheckHandoff{State: ports.HostHandoffClaimed, Open: &x.Open, Plan: &x.Plan, PlanSHA: x.Key.Plan, Leases: []ports.HostCheckLease{x.Lease}},
		task:    ports.TaskRecord{Spec: target.Spec, Worktree: &ports.Worktree{Base: target.Spec.Base}},
	}
	h := &NodeHostChecks{Root: root, Locks: lock, Store: ledger, Lifetime: ctx,
		Probe:  func(context.Context, string) error { return nil },
		Checks: verification.Checks{Products: checkCandidateFixture{candidate: x.Plan.Candidate}, Exec: forbiddenCheckLaunch{launched: launched}}}
	n := Node{Binding: x.Key.Site, Authority: a, HostChecks: h, Repositories: map[ports.RepoAlias]ports.Repository{target.Spec.Repo.Alias: target.Spec.Repo}}
	if _, err := n.HostCheck(ctx, n.Binding, hostCheckRequest{Operation: "start", Fence: &fence, Transfer: &x}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lock.waiting:
	case <-ctx.Done():
		t.Fatal("check never waited for checkout")
	}
	a.lease.Epoch++
	a.clusterTask.Desired = "stop"
	close(lock.resume)
	for ctx.Err() == nil {
		if _, err := h.poll(ctx, n.Binding, x.Key, func(*checkTransferManifest) error { return nil }); err != nil {
			if errorCode(err) != ports.ErrStopped {
				t.Fatalf("check after STOP: %v", err)
			}
			select {
			case <-launched:
				t.Fatal("command launched after STOP")
			default:
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("check did not stop")
}

type checkRecoveryAuthority struct {
	schedulerTestAuthority
	nodes []ports.NodeObservation
}

func (a *checkRecoveryAuthority) PendingCommand(context.Context, ports.TaskID) (*ports.CommandRecord, error) {
	return nil, nil
}

func (a *checkRecoveryAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return a.nodes, nil
}

type checkRecoveryRPC struct {
	checkRemoteRPC
	snapshot ports.StatusView
}

func (r checkRecoveryRPC) Reconcile(context.Context, ports.NodeBinding, ports.TaskLease) (ports.StatusView, error) {
	return r.snapshot, nil
}

func (r checkRecoveryRPC) QueryChild(context.Context, ports.NodeBinding, ports.ParentFence) (ports.ChildReport, error) {
	return ports.ChildReport{State: "blocked", Run: r.snapshot.Run, Document: json.RawMessage(`{"error":"HOST_CHECK_HANDOFF_PENDING"}`)}, nil
}

type checkRecoveryHandoffStore struct {
	hostCheckStore
	handoff ports.HostCheckHandoff
}

func (s *checkRecoveryHandoffStore) ReadHostCheckHandoff(_ context.Context, ref ports.HostCheckHandoffRef) (ports.HostCheckHandoff, error) {
	h := s.handoff
	if ref.Task != h.Open.TaskID {
		return ports.HostCheckHandoff{}, contract.Error(ports.ErrBindingChanged, &ref.Task)
	}
	if !time.Now().Before(h.Leases[0].ExpiresAt) {
		h.State = ports.HostHandoffExpired
	}
	return h, nil
}

func TestHostCheckSchedulerRecoversExpiredClaimAfterNewInput(t *testing.T) {
	a, target, fence, x := newCheckSecurityFixture(t, false)
	store := &checkRecoveryHandoffStore{handoff: ports.HostCheckHandoff{
		State: ports.HostHandoffClaimed, Open: &x.Open, Plan: &x.Plan, PlanSHA: x.Key.Plan, Leases: []ports.HostCheckLease{x.Lease},
	}}
	service := &NodeHostChecks{Store: store, Root: t.TempDir(), Locks: platform.Locks{}}
	source := Node{Binding: x.Key.Source, Authority: a, HostChecks: service,
		Repositories: map[ports.RepoAlias]ports.Repository{x.Repo: target.Spec.Repo}}
	inspect := hostCheckRequest{Operation: "inspect", Fence: &fence}
	if out, err := source.HostCheck(t.Context(), source.Binding, inspect); err != nil || out.State != ports.HostHandoffClaimed {
		t.Fatalf("initial claim: %+v, %v", out, err)
	}
	a.inputs = []ports.InputRecord{{TaskID: a.clusterTask.Task.ID, Revision: x.Plan.InputRevision + 1, Text: "ordinary input"}}
	if _, err := source.HostCheck(t.Context(), source.Binding, inspect); errorCode(err) != ports.ErrInputPending {
		t.Fatalf("stale claim before expiry: %v", err)
	}
	store.handoff.Leases[0].ExpiresAt = time.Now().Add(-time.Second)
	for _, operation := range []string{"prepare", "receive", "continue"} {
		req := hostCheckRequest{Operation: operation, Fence: &fence, Key: x.Key, Report: &ports.HostCheckReport{}}
		if _, err := source.HostCheck(t.Context(), source.Binding, req); errorCode(err) != ports.ErrInputPending {
			t.Fatalf("stale %s after expiry: %v", operation, err)
		}
	}
	var calls []string
	rpc := hostCheckRPCFunc(func(ctx context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
		calls = append(calls, req.Operation)
		if node != source.Binding || req.Operation != "inspect" && req.Operation != "fail" {
			t.Fatalf("expired claim issued %s to %s", req.Operation, node.Node)
		}
		return source.HostCheck(ctx, node, req)
	})
	reason := ports.ErrHostCheckHandoffPending
	nodes := checkRecoveryRPC{checkRemoteRPC: checkRemoteRPC{hostCheckRPCFunc: rpc}, snapshot: ports.StatusView{
		Task:     ports.TaskSummary{Task: a.clusterTask.Task, State: "blocked", Blocker: &reason},
		Run:      &ports.RunRecord{Binding: ports.RunBinding{RunID: x.Key.Run, Task: a.clusterTask.Task}, State: ports.RunSettled, Reason: &reason},
		Document: a.clusterTask.Snapshot.Document,
	}}
	backend := &checkRecoveryAuthority{schedulerTestAuthority: schedulerTestAuthority{lease: a.lease, task: a.clusterTask}, nodes: a.nodes}
	s := Scheduler{Authority: backend, Nodes: nodes, Owner: a.lease.Owner, LeaseDuration: time.Minute, RPCTimeout: time.Second,
		HostCheckGrant: func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }}
	if worked, err := s.Tick(t.Context()); err != nil || !worked {
		t.Fatalf("expired claim tick: worked = %t, err = %v", worked, err)
	}
	if w := backend.settlement; w == nil || w.Fault == nil || *w.Fault != ports.ErrExecutionUnknown || !backend.released {
		t.Fatalf("expired claim settlement: %+v, released = %t", w, backend.released)
	}
	if !slices.Equal(calls, []string{"inspect", "fail"}) {
		t.Fatalf("expired claim RPCs: %v", calls)
	}
	if out, err := source.HostCheck(t.Context(), source.Binding, inspect); err != nil || out.Recovery != ports.ErrExecutionUnknown || out.Input != nil {
		t.Fatalf("persisted recovery: %+v, %v", out, err)
	}
}

func TestHostCheckRecoverySettlesStandaloneAndProjectsParentBlock(t *testing.T) {
	a, target, _, x := newCheckSecurityFixture(t, false)
	reason := ports.ErrHostCheckHandoffPending
	backend := &checkRecoveryAuthority{schedulerTestAuthority: schedulerTestAuthority{lease: a.lease, task: a.clusterTask}, nodes: a.nodes}
	a.inputs = make([]ports.InputRecord, int(x.Plan.InputRevision)+2)
	ledger := &hostCheckLedgerFixture{handoff: ports.HostCheckHandoff{State: ports.HostHandoffClaimed, Open: &x.Open,
		Plan: &x.Plan, PlanSHA: x.Key.Plan, Leases: []ports.HostCheckLease{x.Lease}}}
	source := Node{Authority: a, Binding: x.Key.Source, Repositories: map[ports.RepoAlias]ports.Repository{target.Spec.Repo.Alias: target.Spec.Repo},
		HostChecks: &NodeHostChecks{Root: t.TempDir(), Store: ledger}}
	rpc := hostCheckRPCFunc(func(ctx context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
		if req.Fence.Member != nil {
			code, err := source.HostChecks.checkRecovery(x.Key, false, "")
			return hostCheckResponse{State: ports.HostHandoffExpired, Key: x.Key, Recovery: code}, err
		}
		return source.HostCheck(ctx, node, req)
	})
	nodes := checkRecoveryRPC{checkRemoteRPC: checkRemoteRPC{hostCheckRPCFunc: rpc}, snapshot: ports.StatusView{
		Task:     ports.TaskSummary{Task: a.clusterTask.Task, State: "blocked", Blocker: &reason},
		Run:      &ports.RunRecord{Binding: ports.RunBinding{RunID: x.Key.Run, Task: a.clusterTask.Task}, State: ports.RunSettled, Reason: &reason},
		Document: json.RawMessage(`{"status":"blocked","reason":"HOST_CHECK_HANDOFF_PENDING","execution":{"state":"idle","verified":true}}`),
	}}
	s := Scheduler{Authority: backend, Nodes: nodes, Owner: "scheduler", LeaseDuration: time.Minute, RPCTimeout: time.Second,
		HostCheckGrant: func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool { return true }}
	if _, err := s.Tick(t.Context()); errorCode(err) != ports.ErrInputPending {
		t.Fatalf("changed inputs must fence an active claim: %v", err)
	}
	ledger.handoff.State = ports.HostHandoffExpired
	if worked, err := s.Tick(t.Context()); err != nil || !worked {
		t.Fatalf("terminal settlement: %v", err)
	}
	w := backend.settlement
	if w == nil || w.Fault == nil || *w.Fault != ports.ErrExecutionUnknown || w.Snapshot == nil ||
		!bytes.Contains(w.Snapshot.Document, []byte(`"verified":true`)) || !backend.released {
		t.Fatalf("terminal outcome did not preserve the idle witness and release the lease: %+v", w)
	}
	// A parent node reprojects the same recovery record as a blocked member
	// report so the DAG can complete its state transition and free its slot.
	remote := RemoteBackend{Authority: a, Inventory: a, Nodes: nodes, Timeout: time.Second}
	ch := a.parent.Children[0]
	f := ports.ParentFence{ControlEpoch: a.parent.Epoch}
	report, err := remote.QueryChild(t.Context(), ports.ChildExecution{Parent: a.parent.Task.ID, Child: ch, Control: f})
	if err != nil || report.Run == nil || report.Run.Reason == nil || *report.Run.Reason != ports.ErrExecutionUnknown ||
		report.HostCheck == nil || !strings.Contains(report.HostCheck.Next, string(x.Key.Site.Node)) || report.State != "blocked" {
		t.Fatalf("parent recovery report: %+v, %v", report, err)
	}
}
