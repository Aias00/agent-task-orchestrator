package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestClusterRPCRefusesRedirectAndUnregisteredIdentity(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "node-a", Instance: "pinned"}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := calls.Add(1)
		if r.URL.Path != NodeRPCPath || r.Method != http.MethodPost ||
			r.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if count == 1 {
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
			return
		}
		if err := json.NewEncoder(w).Encode(rpcResponse{envelope.OK(ports.NodeObservation{}), RPCVersion, b.Cluster, "wrong", b.Instance}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	c := RPCClient{Cluster: b.Cluster, Endpoints: map[ports.NodeID]NodeEndpoint{b.Node: {URL: server.URL, Token: "synthetic-token"}}, HTTP: server.Client()}
	if _, err := c.Health(t.Context(), b); errorCode(err) != ports.ErrNodeProtocolError || calls.Load() != 1 {
		t.Fatalf("redirect response %v, calls %d", err, calls.Load())
	}
	if _, err := c.Health(t.Context(), b); errorCode(err) != ports.ErrNodeIdentityMismatch || calls.Load() != 2 {
		t.Fatalf("foreign identity response %v, calls %d", err, calls.Load())
	}
	b.Node = ports.NodeID(server.URL)
	if _, err := c.Health(t.Context(), b); errorCode(err) != ports.ErrNodeUnavailable || calls.Load() != 2 {
		t.Fatalf("unregistered URL response %v, calls %d", err, calls.Load())
	}
}

func clusterBundleFixture(t *testing.T) (ports.Repository, Bundles, Bundles, ports.BundleManifest) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Join(root, "repo")
	if err := os.Mkdir(repoRoot, 0700); err != nil {
		t.Fatal(err)
	}
	repo := ports.Repository{Alias: "demo", Root: repoRoot, Key: ports.RepoKey(filepath.Join(repoRoot, ".git"))}
	git := func(args ...string) ports.GitOID {
		t.Helper()
		value, err := bundleGitText(t.Context(), repoRoot, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return ports.GitOID(value)
	}
	git("init", "--object-format=sha1")
	commit := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repoRoot, "fixture.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "--", "fixture.txt")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@local", "commit", "-m", "fixture")
	}
	commit("base")
	base := git("rev-parse", "HEAD")
	commit(strings.Repeat("new", 1000))
	source := Bundles{Directory: filepath.Join(root, "source"), Locks: platform.Locks{}}
	target := Bundles{Directory: filepath.Join(root, "target"), Locks: platform.Locks{}}
	m, err := source.ExportBundle(t.Context(), repo, ports.BundleManifest{
		Base: base, Commit: git("rev-parse", "HEAD"), Tree: git("rev-parse", "HEAD^{tree}"),
		Binding: ports.BundleBinding{ParentID: "task-00000000000000000000000000000001", TaskID: "task-00000000000000000000000000000002",
			ChildName: parent.Final, InputSHA: contract.SHA256([]byte("fixture"))},
	})
	if err != nil {
		t.Fatalf("export fixture: %v", err)
	}
	return repo, source, target, m
}

func TestClusterBundleRestartsCorruptPartialAndPublishes(t *testing.T) {
	repo, source, target, m := clusterBundleFixture(t)
	ctx := t.Context()
	if err := os.MkdirAll(target.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	path := target.path(m.ID, ".incoming")
	if err := os.WriteFile(path, []byte("bad prefix"), 0600); err != nil {
		t.Fatal(err)
	}
	chunk, err := source.ReadBundle(ctx, m, 0)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		status, err := target.ReceiveBundle(ctx, m, chunk)
		if err != nil || status.NextOffset == nil || *status.NextOffset != m.Bytes {
			t.Fatalf("receive = %+v, %v", status, err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, chunk.Data) {
		t.Fatalf("incorrect staged bytes: %v", err)
	}
	// PostgreSQL JSONB may return the pin with different whitespace.
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, m.Document, "", "  "); err != nil {
		t.Fatal(err)
	}
	m.Document = formatted.Bytes()
	status, err := target.PublishBundle(ctx, repo, m)
	if err != nil || !status.Published {
		t.Fatalf("publish = %+v, %v", status, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("partial survived publish: %v", err)
	}
	for _, entry := range []struct {
		b      Bundles
		source bool
	}{{source, true}, {target, false}} {
		if status, err := entry.b.CheckBundle(ctx, repo, m, entry.source); err != nil || !status.Published {
			t.Fatalf("bundle availability = %+v, %v", status, err)
		}
	}
}

func TestClusterBundleInvalidPrerequisiteClearsPartial(t *testing.T) {
	repo, _, target, m := clusterBundleFixture(t)
	w, err := parseBundle(m)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("# v2 git bundle\n-\n" + string(m.Commit) + " " + m.Ref + "\n\n")
	m.Bytes, m.Digest = int64(len(data)), contract.SHA256(data)
	w.Length, w.SHA = m.Bytes, m.Digest
	m.Document, err = canonicalStruct(w)
	if err != nil {
		t.Fatal(err)
	}
	m.ID = contract.SHA256(m.Document)
	if _, err := target.ReceiveBundle(t.Context(), m, ports.BundleChunk{Data: data, Digest: m.Digest}); err != nil {
		t.Fatal(err)
	}
	if _, err := target.PublishBundle(t.Context(), repo, m); errorCode(err) != ports.ErrInvalidEvidence {
		t.Fatalf("publish rejected malformed prerequisite with %v", err)
	}
	if _, err := os.Stat(target.path(m.ID, ".incoming")); !os.IsNotExist(err) {
		t.Fatalf("invalid staged archive survived: %v", err)
	}
	if _, err := os.Stat(target.path(m.ID, ".published.json")); !os.IsNotExist(err) {
		t.Fatalf("invalid archive produced a receipt: %v", err)
	}
}

type publishedClusterTransfer struct {
	ports.NodeRPC
	calls int
	dst   ports.NodeBinding
	req   ports.BundleReadRequest
}

func (n *publishedClusterTransfer) BundleStatus(_ context.Context, dst ports.NodeBinding, req ports.BundleReadRequest) (ports.BundleStatus, error) {
	n.calls++
	n.dst, n.req = dst, req
	return ports.BundleStatus{Published: true}, nil
}

func TestClusterTransferSkipsLocalAndPublishedBytes(t *testing.T) {
	_, _, _, bundle := clusterBundleFixture(t)
	tree := bundle.Tree
	doc, err := contract.Encode(map[string]any{"base_commit": bundle.Commit, "input_tree": tree, "dependencies": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	base := ports.IntegrationManifest{Document: doc}
	input, err := parent.EncodeManifest(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the fixture bundle self-consistent after binding it to the real manifest.
	wire, err := parseBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	bundle.Binding.InputSHA, wire.Binding.Input = input.Digest, input.Digest
	key, err := canonicalStruct(wire.Binding)
	if err != nil {
		t.Fatal(err)
	}
	bundle.Ref = "refs/ato/bundle-export/" + string(contract.SHA256(key))
	wire.Ref = bundle.Ref
	bundle.Document, err = canonicalStruct(wire)
	if err != nil {
		t.Fatal(err)
	}
	bundle.ID = contract.SHA256(bundle.Document)
	manifest, err := parent.EncodeManifest(base, &bundle)
	if err != nil {
		t.Fatal(err)
	}
	source := ports.NodeBinding{Cluster: "fixture", Node: "source", Instance: "first"}
	dest := ports.NodeBinding{Cluster: "fixture", Node: "dest", Instance: "second"}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: bundle.Binding.ParentID}, Definition: ports.ParentDefinition{
		Integration: &source.Node, Spec: ports.FrozenSpec{Base: bundle.Base},
	}}
	ex := ports.ChildExecution{Child: ports.ChildSnapshot{Task: ports.TaskBinding{ID: bundle.Binding.TaskID, Kind: ports.FinalTask}},
		Manifest: manifest, Control: ports.ParentFence{ParentID: p.Task.ID, ChildName: parent.Final}}
	n := &publishedClusterTransfer{}
	backend := RemoteBackend{Nodes: n, Timeout: time.Second}
	if err := backend.transfer(t.Context(), p, ex, IntegrationSource, source); err != nil || n.calls != 0 {
		t.Fatalf("same-node transfer = %v, calls %d", err, n.calls)
	}
	backend.Inventory = remoteInputAuthority{node: ports.NodeObservation{Binding: source}}
	if err := backend.transfer(t.Context(), p, ex, IntegrationSource, dest); err != nil || n.calls != 1 || n.dst != dest ||
		n.req.Source != IntegrationSource || n.req.Fence != ex.Control || n.req.BundleID != bundle.ID {
		t.Fatalf("published transfer = %v, RPC %+v", err, n)
	}
}

type clusterApplyAuthority struct {
	replayInputAuthority
	fences          int
	stopOnAdmission bool
}

func (a *clusterApplyAuthority) WithTaskCommandFence(ctx context.Context, _ ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	a.fences++
	a.held = true
	defer func() { a.held = false }()
	return fn(ctx, a.task, a.command)
}

func (a *clusterApplyAuthority) WithTaskCommandInputs(ctx context.Context, req ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	if a.stopOnAdmission {
		a.task.Desired = "stop"
		a.task.Version = req.Version + 1
		return contract.Error(ports.ErrStopped, &req.Lease.TaskID)
	}
	return a.replayInputAuthority.WithTaskCommandInputs(ctx, req, fn)
}

type clusterApplyRuntime struct {
	StandaloneRuntime
	inspect func() ports.StatusView
	effect  func(func(context.Context, ports.RunID, func(context.Context) error) error) (ports.JSONDocument, error)
}

func (r clusterApplyRuntime) InspectStandalone(context.Context, ports.ClusterTask) (ports.StatusView, error) {
	return r.inspect(), nil
}

func (r clusterApplyRuntime) ApplyStandalone(_ context.Context, _ ports.ClusterTask, _ ports.CommandRecord, admit *StandaloneAdmission) (ports.JSONDocument, error) {
	if admit == nil {
		return r.effect(nil)
	}
	return r.effect(admit.Launch)
}

func TestClusterApplyReleasesAuthorityDuringWorkAndChecksStopBeforeLaunch(t *testing.T) {
	for _, launch := range []bool{false, true} {
		name, kind := "stop effects", ports.CommandStop
		if launch {
			name, kind = "stop before prepared launch", ports.CommandSubmit
		}
		t.Run(name, func(t *testing.T) {
			b := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
			repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
			id := ports.TaskID("task-00000000000000000000000000000001")
			cmd := ports.CommandRecord{ID: "command-00000000000000000000000000000001", TaskID: id, Kind: kind, Version: 1,
				State: ports.CommandUnknown, Payload: ports.JSONDocument(`{}`)}
			var err error
			cmd.Digest, err = contract.ClusterCommandDigest(id, string(kind), cmd.Version, cmd.Payload)
			if err != nil {
				t.Fatal(err)
			}
			a := &clusterApplyAuthority{replayInputAuthority: replayInputAuthority{command: cmd, task: ports.ClusterTask{
				Task: ports.TaskBinding{ID: id}, Spec: ports.FrozenSpec{Repo: repo}, Version: 1,
				Placement: ports.Placement{Node: b, Repo: repo.Alias, LocalTaskID: id, Reserved: true}}}, stopOnAdmission: launch}
			j := &replayInputJournal{}
			inspects, effects := 0, 0
			probe := expiredDispatchProbe(func() {
				if a.held || !launch || inspects != 0 {
					t.Fatal("unexpected probe during stop, after inspection or under authority transaction")
				}
			})
			r := clusterApplyRuntime{inspect: func() ports.StatusView {
				if a.held {
					t.Fatal("local inspection under authority transaction")
				}
				inspects++
				return ports.StatusView{}
			}, effect: func(before func(context.Context, ports.RunID, func(context.Context) error) error) (ports.JSONDocument, error) {
				if a.held {
					t.Fatal("host effect under authority transaction")
				}
				effects++
				if launch {
					return nil, before(t.Context(), "run-00000000000000000000000000000001", func(context.Context) error {
						t.Error("new STOP allowed a native launch")
						return nil
					})
				}
				return json.Marshal(envelope.OK(map[string]any{}))
			}}
			n := &Node{Binding: b, Authority: a, Journal: j, Runtime: r, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
			n.WorkerVersions = probe
			req := ports.LeaseCommand{Lease: ports.TaskLease{TaskID: id, Owner: "controller", Epoch: 1}, Node: b, Command: cmd.ID, Version: 1}
			result, err := n.Apply(t.Context(), b, req)
			if launch && probe.calls.Load() != 1 {
				t.Fatalf("dispatch probes: %d", probe.calls.Load())
			}
			if launch {
				if errorCode(err) != ports.ErrStopped || a.settlements != 0 || j.entry == nil || j.entry.RunID != nil || inspects != 1 {
					t.Fatalf("stale preparation left a run or settlement: %+v, %v", j.entry, err)
				}
			} else if err != nil || result.State != ports.CommandAcknowledged || a.settlements != 1 || inspects != 2 {
				t.Fatalf("stop result %+v, error %v, settlements %d, inspections %d", result, err, a.settlements, inspects)
			}
			if effects != 1 || a.fences != 2 {
				t.Fatalf("unexpected fence/effect arrangement: %d fences, %d effects", a.fences, effects)
			}
		})
	}
}

func TestClusterApplyRechecksMaintenanceBeforeReserving(t *testing.T) {
	binding := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
	id := ports.TaskID("task-00000000000000000000000000000001")
	cmd := ports.CommandRecord{ID: "command-00000000000000000000000000000001", TaskID: id, Kind: ports.CommandCleanup,
		Version: 1, State: ports.CommandUnknown, Payload: ports.JSONDocument(`{}`)}
	digest, err := contract.ClusterCommandDigest(id, string(cmd.Kind), cmd.Version, cmd.Payload)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Digest = digest
	authority := &clusterApplyAuthority{replayInputAuthority: replayInputAuthority{command: cmd, task: ports.ClusterTask{
		Task: ports.TaskBinding{ID: id}, Spec: ports.FrozenSpec{Repo: repo}, Version: cmd.Version,
		Placement: ports.Placement{Node: binding, Repo: repo.Alias, LocalTaskID: id}}}}
	journal := &replayInputJournal{}
	runtime := clusterApplyRuntime{inspect: func() ports.StatusView {
		if authority.held {
			t.Fatal("maintenance inspected under the controller transaction")
		}
		authority.task.Version++
		return ports.StatusView{}
	}, effect: func(func(context.Context, ports.RunID, func(context.Context) error) error) (ports.JSONDocument, error) {
		t.Fatal("stale maintenance reached the local effect")
		return nil, nil
	}}
	node := &Node{Binding: binding, Authority: authority, Journal: journal, Runtime: runtime,
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	request := ports.LeaseCommand{Lease: ports.TaskLease{TaskID: id, Owner: "controller", Epoch: 1},
		Node: binding, Command: cmd.ID, Version: cmd.Version}
	if _, err := node.Apply(t.Context(), binding, request); errorCode(err) != ports.ErrStaleRequest ||
		journal.entry != nil || authority.fences != 2 {
		t.Fatalf("maintenance reservation = %+v, fences = %d, error = %v", journal.entry, authority.fences, err)
	}
}

type clusterReviewAuthority struct {
	historyListFixture
	node    ports.NodeObservation
	members map[ports.TaskID]ports.TaskBinding
}

func (a clusterReviewAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return []ports.NodeObservation{a.node}, nil
}

func (a clusterReviewAuthority) ResolveMember(_ context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	if b, ok := a.members[id]; ok {
		return &b, nil
	}
	return nil, nil
}

type clusterReviewNode struct {
	ports.NodeRPC
	a, b     ports.TaskID
	run      *ports.RunID
	validate func(context.Context, ports.NodeBinding, ports.SpecSource) (ports.NodeParentValidation, error)
	calls    []ports.NodeEvidenceRequest
}

func (n *clusterReviewNode) ValidateParent(ctx context.Context, b ports.NodeBinding, q ports.SpecSource) (ports.NodeParentValidation, error) {
	return n.validate(ctx, b, q)
}

func (n *clusterReviewNode) ChildEvidence(_ context.Context, _ ports.NodeBinding, _ ports.ParentFence, r ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	n.calls = append(n.calls, r)
	if r.TaskID == n.b {
		return ports.NodeEvidence{}, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	if r.Operation == ports.OpEvidence {
		return ports.NodeEvidence{Evidence: &ports.EvidenceView{Target: ports.TaskBinding{ID: n.a}, Section: ports.EvidenceReviews, Document: ports.JSONDocument(`{"items":[]}`)}}, nil
	}
	now := time.Now().UTC()
	return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: []ports.Question{
		{ID: "request-00000000000000000000000000000001", TaskID: n.a, RunID: n.run, OpenedAt: now},
		{ID: "request-00000000000000000000000000000002", TaskID: n.a, RunID: n.run, OpenedAt: now.Add(-time.Second)},
		{ID: "request-00000000000000000000000000000003", TaskID: n.b, RunID: n.run, OpenedAt: now},
	}}}, nil
}

func TestClusterParentEvidencePreservesAuthorizationAndPartialInbox(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "demo", Root: "/mount/node/fixture", Key: "/mount/node/fixture/.git"}
	pid := ports.TaskID("task-00000000000000000000000000000001")
	run := ports.RunID("run-00000000000000000000000000000001")
	part := func(name string, id ports.TaskID) ports.ChildSnapshot {
		return ports.ChildSnapshot{Task: ports.TaskBinding{ID: id, Kind: ports.ChildTask, ChildName: name, ParentID: &pid, Owner: "bot", Repository: repo}, RunID: &run}
	}
	a, bad := part("first", "task-00000000000000000000000000000002"), part("second", "task-00000000000000000000000000000003")
	spec := ports.FrozenSpec{Repo: repo, Document: ports.JSONDocument(`{"repo":"/mount/node/fixture","worker_contract":{"objective":"fixture"}}`)}
	manifest := ports.JSONDocument(`{"integration":{"repo_key":"/mount/node/fixture/.git","repo_root":"/mount/node/fixture","worktree_path":"/mount/node/fixture"}}`)
	a.Manifest = &ports.IntegrationManifest{Digest: contract.SHA256(manifest), Document: manifest}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: pid, Kind: ports.ParentTask, Owner: "bot", Repository: repo},
		Definition: ports.ParentDefinition{Spec: spec, MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "first", Execution: &b.Node, Spec: spec}, {Name: "second", Execution: &b.Node, Spec: spec}},
			NodeRepositories: map[ports.NodeID]ports.Repository{b.Node: repo}}, Children: []ports.ChildSnapshot{a, bad}, Final: ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: parent.Final, Kind: ports.FinalTask}},
		Document: ports.JSONDocument(`{"nodes":{"first":{},"second":{},"__final__":{}}}`)}
	authority := clusterReviewAuthority{historyListFixture: historyListFixture{parents: map[ports.TaskID]ports.ParentSnapshot{pid: p}},
		node: ports.NodeObservation{Binding: b}, members: map[ports.TaskID]ports.TaskBinding{a.Task.ID: a.Task, bad.Task.ID: bad.Task}}
	grants := Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{
		"bot": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
			Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{b.Node: {repo.Alias: true}}}}}
	n := &clusterReviewNode{a: a.Task.ID, b: bad.Task.ID, run: &run}
	s := Service{Authority: authority, Auth: grants, NodesRPC: n, RPCTimeout: time.Second}
	c := ports.Caller{Principal: "bot", Origin: ports.OriginMCP, Authority: ports.ClusterAuthority}
	parentTarget := ports.TaskTarget{TaskID: pid}
	cursor, limit := int64(1), 1
	args := ports.InboxRequest{Target: &parentTarget, Page: ports.InputPage{Cursor: &cursor, Limit: &limit}}
	page, err := s.Inbox(t.Context(), c, args)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "request-00000000000000000000000000000002" ||
		page.InboxTotal != nil || page.NextCursor != nil || len(page.Unavailable) != 1 ||
		page.Unavailable[0] != (ports.InboxUnavailable{Task: bad.Task.ID, Node: b.Node, Code: ports.ErrNodeUnavailable}) || len(n.calls) != 2 {
		t.Fatalf("partial inbox = %+v, %v, %d RPCs", page, err, len(n.calls))
	}
	denied := s
	denied.Auth = Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{"bot": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}}}
	if _, err := denied.Inbox(t.Context(), c, args); errorCode(err) != ports.ErrNotFound || len(n.calls) != 2 {
		t.Fatalf("revoked grant = %v, %d RPCs", err, len(n.calls))
	}
	member := ports.TaskTarget{TaskID: pid, ChildTaskID: &a.Task.ID}
	section, g, review := ports.EvidenceReviews, int64(3), ports.ReviewSection("findings")
	out, err := s.Evidence(t.Context(), c, ports.EvidenceRequest{Target: member, Section: &section, GroupID: &g, ReviewSection: &review, Stat: true})
	if err != nil || string(out.Document) != `{"items":[]}` || len(n.calls) != 3 {
		t.Fatalf("review evidence = %s ,%v", out.Document, err)
	}
	rpc := n.calls[2].Evidence
	if rpc == nil || rpc.Target.TaskID != a.Task.ID || rpc.Target.ChildTaskID != nil || !record.Equal(rpc.GroupID, &g) || !record.Equal(rpc.ReviewSection, &review) {
		t.Fatalf("review evidence selectors = %+v", rpc)
	}
	for _, sec := range []ports.EvidenceSection{ports.EvidenceManifest, ports.EvidenceSpec} {
		out, err := s.Evidence(t.Context(), c, ports.EvidenceRequest{Target: member, Section: &sec})
		if err != nil || out.Target.Repository.Alias != repo.Alias || out.Target.Repository.Root != "" || out.Target.Repository.Key != "" ||
			strings.Contains(string(out.Document), repo.Root) || len(n.calls) != 3 {
			t.Fatalf("private binding in %s: %+v, %v", sec, out, err)
		}
	}
	key := ports.RequestKey("unsafe-stop")
	if _, err := s.Stop(t.Context(), c, ports.Mutation{Target: ports.TaskTarget{TaskID: a.Task.ID}, Key: &key}); errorCode(err) != ports.ErrParentTaskControl {
		t.Fatalf("direct child STOP = %v", err)
	}
}

type clusterParentFence struct {
	ParentNodeAuthority
	p             ports.ParentSnapshot
	active, stale bool
	reads, writes int
}

func (a *clusterParentFence) FenceParent(context.Context, ports.ParentFence, ports.NodeBinding) (ports.ParentSnapshot, error) {
	a.reads++
	if a.active {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrBusy, nil)
	}
	if a.stale {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrLeaseLost, nil)
	}
	return a.p, nil
}

func (a *clusterParentFence) WithParentFence(ctx context.Context, _ ports.ParentFence, _ ports.NodeBinding, _ bool, fn func(context.Context, ports.ParentSnapshot) error) error {
	a.writes++
	a.active = true
	defer func() { a.active = false }()
	return fn(ctx, a.p)
}

type clusterTestMirror struct{}

func (clusterTestMirror) SaveClusterMirror(context.Context, ports.ParentSnapshot, ports.NodeBinding, ports.Repository, ports.SHA256) error {
	return nil
}

type clusterChildStore struct {
	parent.ChildStore
	task func()
}

func (s clusterChildStore) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) {
	s.task()
	return ports.TaskRecord{}, contract.Error(ports.ErrNotFound, nil)
}

func TestClusterWorkflowQueryAndStopFenceAroundHostEffect(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "worker", Instance: "pinned"}
	id := ports.TaskID("task-00000000000000000000000000000001")
	child := ports.TaskID("task-00000000000000000000000000000002")
	repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
	def := ports.ParentDefinition{Spec: ports.FrozenSpec{Repo: repo}, MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "branch", Spec: ports.FrozenSpec{Repo: repo}, Execution: &b.Node}},
		Document: ports.JSONDocument(`{}`), NodeRepositories: map[ports.NodeID]ports.Repository{b.Node: repo}}
	snapshot := ports.ParentSnapshot{Task: ports.TaskBinding{ID: id}, Epoch: 1, Definition: def,
		Children: []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: child, ChildName: "branch", Kind: ports.ChildTask}, State: "running"}},
		Document: ports.JSONDocument(`{"nodes":{"branch":{},"__final__":{}}}`),
		Final:    ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: parent.Final, Kind: ports.FinalTask}}}
	a := &clusterParentFence{p: snapshot}
	f := ports.ParentFence{ParentID: id, ChildName: "branch", Owner: "scheduler", Fence: 1, ControlEpoch: snapshot.Epoch}
	effects := 0
	local := clusterChildStore{task: func() {
		if a.active {
			t.Fatal("host work under parent fence")
		}
		effects++
		if effects == 2 {
			a.stale = true
		}
	}}
	n := &Node{Binding: b, Journal: &replayInputJournal{}, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo},
		Parent: &ParentNode{Authority: a, Mirror: clusterTestMirror{}, Backend: parent.LocalBackend{Store: local}}}
	if r, err := n.QueryChild(t.Context(), b, f); err != nil || r.State != "absent" || a.writes != 0 || effects != 1 {
		t.Fatalf("query = %+v, %v, %d writes, %d effects", r, err, a.writes, effects)
	}
	if err := n.StopChild(t.Context(), b, f); errorCode(err) != ports.ErrLeaseLost || a.writes != 1 || a.reads != 4 || effects != 2 {
		t.Fatalf("stop = %v, %d write fences, %d read fences, %d effects", err, a.writes, a.reads, effects)
	}
}

func TestClusterParentValidationOnlyReturnsAliasBindings(t *testing.T) {
	repo, _, _, bundle := clusterBundleFixture(t)
	b := ports.NodeBinding{Cluster: "fixture", Node: "worker", Instance: "pinned"}
	instance := ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}
	state := ports.NodeObservation{Binding: b, Runtime: &instance, Ready: true, Current: true, Capacity: 1}
	cfg := contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}
	n := &Node{Binding: b, Codec: cfg, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo},
		Observation: func(context.Context) (ports.NodeObservation, error) { return state, nil }}
	worker := map[string]any{"objective": "fixture", "scope": "fixture", "authorization": "fixture",
		"acceptance": []map[string]any{{"id": "proof", "kind": "manual", "description": "Inspect fixture"}}}
	raw, err := contract.Encode(map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": bundle.Base,
		"integration_node_id": b.Node, "final_node_id": b.Node, "max_parallel": 1, "worker_contract": worker,
		"children": []map[string]any{{"child_key": "fixture", "depends_on": []string{}, "worker_contract": worker, "execution_node_id": b.Node}}})
	if err != nil {
		t.Fatal(err)
	}
	a := clusterReviewAuthority{node: state}
	calls := 0
	rpc := &clusterReviewNode{validate: func(ctx context.Context, b ports.NodeBinding, q ports.SpecSource) (ports.NodeParentValidation, error) {
		calls++
		return n.ValidateParent(ctx, b, q)
	}}
	// Node validation runs real Git commands against the fixture repository.
	s := Service{Authority: a, NodesRPC: rpc, RPCTimeout: 30 * time.Second, Auth: Grants{Authority: a, Principals: map[ports.PrincipalID]PrincipalGrant{
		"bot": {Scopes: map[ports.Scope]bool{ports.ScopeControl: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{b.Node: {repo.Alias: true}}}}}}
	c := ports.Caller{Principal: "bot", Authority: ports.ClusterAuthority, Origin: ports.OriginREST}
	v, err := s.Validate(t.Context(), c, ports.SpecSource{RepoAlias: repo.Alias, RawSpec: raw})
	if err != nil || calls != 1 || v.Parent != nil || v.Spec != nil || strings.Contains(string(v.Preview), repo.Root) {
		t.Fatalf("controller validation = %s, %v, %d node validations", v.Preview, err, calls)
	}
	var view struct {
		Repo     ports.RepoAlias
		Bindings map[ports.NodeID]map[string]ports.RepoAlias
	}
	if err := json.Unmarshal(v.Preview, &view); err != nil || view.Repo != repo.Alias || len(view.Bindings) != 1 ||
		len(view.Bindings[b.Node]) != 1 || view.Bindings[b.Node]["repo"] != repo.Alias {
		t.Fatalf("public validation bindings = %s, %v", v.Preview, err)
	}
	standalone, err := contract.Encode(map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": "HEAD", "worker_contract": worker})
	if err != nil {
		t.Fatal(err)
	}
	source := ports.SpecSource{RepoAlias: repo.Alias, RawSpec: standalone}
	if _, err := s.Validate(t.Context(), c, source); errorCode(err) != ports.ErrUsage || calls != 1 {
		t.Fatalf("standalone validation accepted no node: %v", err)
	}
	source.Node = &b.Node
	resolved, err := n.Validate(t.Context(), b, source)
	if err != nil || resolved.Spec.Base != bundle.Commit {
		t.Fatalf("node validation of HEAD resolved to %q, want %q, error %v", resolved.Spec.Base, bundle.Commit, err)
	}
}

type clusterApplyReplyRPC struct {
	nodeTestRPC
	task ports.TaskID
	code ports.ErrorCode
}

func (n *clusterApplyReplyRPC) Reconcile(context.Context, ports.NodeBinding, ports.TaskLease) (ports.StatusView, error) {
	n.reconciles++
	return ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: n.task}},
		Execution: ports.ExecutionView{Policy: ports.ObserverOnly}}, nil
}
func (n *clusterApplyReplyRPC) Apply(context.Context, ports.NodeBinding, ports.LeaseCommand) (ports.CommandRecord, error) {
	n.applies++
	return ports.CommandRecord{}, contract.Error(n.code, nil)
}

type clusterApplyReplyAuthority struct {
	schedulerTestAuthority
	events []ports.ClusterSettlement
}

func (a *clusterApplyReplyAuthority) RenewTask(_ context.Context, l ports.TaskLease, _ time.Duration) (ports.TaskLease, error) {
	return l, nil
}
func (a *clusterApplyReplyAuthority) SettleCommand(_ context.Context, s ports.ClusterSettlement) error {
	a.events = append(a.events, s)
	return nil
}

func TestClusterSchedulerKeepsDirectApplyErrorsUnknown(t *testing.T) {
	id := ports.TaskID("task-00000000000000000000000000000001")
	for _, code := range []ports.ErrorCode{ports.ErrForbidden, ports.ErrStaleRequest, ports.ErrStopped, ports.ErrBusy} {
		t.Run(string(code), func(t *testing.T) {
			a := &clusterApplyReplyAuthority{schedulerTestAuthority: schedulerTestAuthority{lease: ports.TaskLease{TaskID: id, Owner: "fixture", Epoch: 1},
				task:    ports.ClusterTask{Task: ports.TaskBinding{ID: id}, Placement: ports.Placement{LocalTaskID: id}},
				command: ports.CommandRecord{TaskID: id, Kind: ports.CommandResume, State: ports.CommandPending}}}
			n := &clusterApplyReplyRPC{task: id, code: code}
			s := Scheduler{Authority: a, Nodes: n, Owner: "fixture", LeaseDuration: time.Minute, RPCTimeout: time.Second}
			worked, err := s.Tick(t.Context())
			if err != nil || !worked || !a.released || len(a.events) != 3 || n.reconciles != 1 || n.applies != 1 ||
				a.events[0].Snapshot == nil || a.events[1].Command == nil || a.events[1].Command.State != ports.CommandUnknown ||
				a.events[2].Command != nil || a.events[2].Fault == nil || *a.events[2].Fault != code {
				t.Fatalf("dispatch without terminal receipt settled incorrectly: %+v, %v", a.events, err)
			}
		})
	}
}

type clusterBusyResumeAuthority struct {
	ParentSchedulerAuthority
	snapshot ports.ParentSnapshot
	settled  ports.ParentCommand
	saves    int
}

func (a *clusterBusyResumeAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return a.snapshot, nil
}

func (a *clusterBusyResumeAuthority) SaveTransition(context.Context, ports.ParentTransition) error {
	a.saves++
	return contract.Error(ports.ErrBusy, nil)
}

func (a *clusterBusyResumeAuthority) SettleParentCommand(_ context.Context, _ ports.ParentFence, cmd ports.ParentCommand) error {
	a.settled = cmd
	return nil
}

func TestClusterParentBusyResumeRetainsUnknownCommand(t *testing.T) {
	id := ports.TaskID("task-00000000000000000000000000000001")
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: id}, Epoch: 1, Status: "blocked",
		Definition: ports.ParentDefinition{MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "child"}}},
		Children:   []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "task-00000000000000000000000000000002", ChildName: "child"}, State: "blocked"}},
		Final:      ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: parent.Final, Kind: ports.FinalTask}, State: "pending"},
		Document:   ports.JSONDocument(`{"status":"blocked","nodes":{"child":{"state":"blocked"},"__final__":{"state":"pending"}}}`)}
	a := &clusterBusyResumeAuthority{snapshot: p}
	s := ParentScheduler{Authority: a, Engine: &parent.Engine{Authority: a}}
	lease := ports.TaskLease{TaskID: id, Owner: "fixture", Epoch: 1}
	cmd := ports.ParentCommand{ID: "fixture-resume", Kind: ports.CommandResume, State: ports.CommandPending, Target: ports.ParentFence{ParentID: id, ControlEpoch: 1},
		Arguments: ports.JSONDocument(`{}`)}
	if err := s.command(t.Context(), lease, p, cmd); err != nil || a.saves != 1 || a.settled.State != ports.ParentCommandUnknown ||
		!strings.Contains(string(a.settled.Result), `"code":"BUSY"`) {
		t.Fatalf("BUSY resume settlement: %+v, writes=%d, error=%v", a.settled, a.saves, err)
	}
}

func TestClusterHealthProjectsOnlyRecordedCapabilityFacts(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "worker", Instance: "pinned"}
	path := "/private/fixture-provider"
	ready := true
	report := ports.DoctorReport{Diagnostics: []ports.CapabilityDiagnostic{{Path: &path, Detail: "private synthetic detail", Available: &ready}}}
	o := NodeObserver{Binding: b, Aliases: []ports.RepoAlias{"demo"}, Capacity: 2,
		Runtime: func(context.Context) (ports.RuntimeInstance, error) {
			return ports.RuntimeInstance{Binding: &b, Current: true, State: ports.ObservationWitnessed, Declaration: ports.RuntimeDeclaration{
				Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}, nil
		}, Capabilities: func(context.Context) (ports.DoctorReport, error) { return report, nil }}
	n := &Node{Binding: b, Observation: o.Observe}
	first, err := n.Health(t.Context(), b)
	if err != nil || !first.Ready || len(first.Capabilities.Diagnostics) != 1 {
		t.Fatalf("health=%+v,%v", first, err)
	}
	first.Capabilities.Diagnostics[0].Available = nil
	first.Repositories[0] = "tampered"
	next, err := n.Health(t.Context(), b)
	if err != nil || next.Repositories[0] != "demo" || next.Capabilities.Diagnostics[0].Available == nil ||
		next.Capabilities.Diagnostics[0].Path != nil || next.Capabilities.Diagnostics[0].Detail != "" {
		t.Fatalf("capability projection = %+v, %v", next, err)
	}
}
