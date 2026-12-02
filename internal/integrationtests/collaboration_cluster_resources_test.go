package integrationtests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/projectenv"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	atohttp "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

type deliveryResourceAuthority struct {
	cluster.ServiceAuthority
	row   ports.ClusterTask
	nodes []ports.NodeObservation
}

func (a *deliveryResourceAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if a.row.Task.ID != id {
		return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.row, nil
}
func (a *deliveryResourceAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return a.nodes, nil
}
func (a *deliveryResourceAuthority) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, nil
}
func (a *deliveryResourceAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
}

type resourceNodeAuthority struct {
	cluster.NodeAuthority
	source *deliveryResourceAuthority
}

func (a resourceNodeAuthority) ClusterTask(ctx context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	return a.source.ClusterTask(ctx, id)
}

type resourceCollaborationStore struct{ ports.ProjectRepository }

func (s resourceCollaborationStore) Control() ports.TaskControl {
	control := s.ProjectRepository.Control()
	control.Authority = ports.ClusterAuthority
	return control
}

func TestCollaborationDeliveryClusterPreviewAndGitAttachment(t *testing.T) {
	f := newLocal(t)
	codec, _, _, commit := deliveryRepository(t, f)
	const controller = "collab-fixture"
	binding := ports.NodeBinding{Cluster: controller, Node: "fixture-node", Instance: "fixture-instance"}
	b := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Owner: "fixture", Node: &binding, Repository: f.repo}
	node := ports.NodeObservation{Binding: binding, Current: true, Ready: true, Repositories: []ports.RepoAlias{"demo"}}
	authority := &deliveryResourceAuthority{row: ports.ClusterTask{Task: b,
		Placement: ports.Placement{Node: binding, Repo: "demo", LocalTaskID: b.ID}}, nodes: []ports.NodeObservation{node}}
	allowed := map[ports.RepoAlias]bool{"demo": true}
	p := f.cfg.Principals["fixture"]
	p.Authority, p.Personal = ports.ClusterAuthority, true
	f.cfg.Principals[p.Name] = p
	grants := cluster.Grants{Authority: authority, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		p.Name: {Scopes: p.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{binding.Node: allowed}},
	}}
	done := make(chan error, 4)
	preview := (projectenv.Node{Root: filepath.Join(f.root, "cluster-environments"), ID: binding.Node,
		Declarations: []projectenv.Declaration{{Repository: "demo", Name: "fixture", Argv: []string{"/bin/sh", "-c",
			`cd "$ATO_PREVIEW_OUTPUT" && printf 'node preview' > .index.html.tmp && mv .index.html.tmp index.html && sleep 20`},
			Output: "output", TTLSeconds: 30}}}).
		WithPreviewSandbox(deliveryPreviewSandbox{}, func(err error) { done <- err })
	handler := cluster.RPCHandler{Node: &cluster.Node{Binding: binding, Authority: resourceNodeAuthority{source: authority},
		Repositories: map[ports.RepoAlias]ports.Repository{"demo": f.repo}},
		ProjectNode: preview, ResolveRepository: codec.ResolveRepository, ControllerToken: "synthetic-node-token",
		AllowedHosts: map[string]bool{"cluster-node.invalid": true}}
	replica := ports.NodeBinding{Cluster: controller, Node: "replica-node", Instance: "replica-instance"}
	replicaRepoPath := filepath.Join(f.root, "replica")
	must(t, exec.CommandContext(f.ctx, "/usr/bin/git", "init", "-q", replicaRepoPath).Run())
	replicaRepo, err := codec.ResolveRepository(f.ctx, replicaRepoPath)
	must(t, err)
	replicaRepo.Alias = "demo"
	replicaHandler := cluster.RPCHandler{Node: &cluster.Node{Binding: replica,
		Repositories: map[ports.RepoAlias]ports.Repository{"demo": replicaRepo}},
		ProjectNode: projectenv.Node{ID: replica.Node}, ResolveRepository: codec.ResolveRepository,
		ControllerToken: "synthetic-node-token", AllowedHosts: map[string]bool{"replica-node.invalid": true}}
	offline := false
	var rpcEntered, releaseRPC chan struct{}
	rpc := cluster.RPCClient{Cluster: controller, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{
		binding.Node: {URL: "https://cluster-node.invalid", Token: "synthetic-node-token"},
		replica.Node: {URL: "https://replica-node.invalid", Token: "synthetic-node-token"},
	}, HTTP: &http.Client{Transport: deliveryTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.URL.Hostname() == "replica-node.invalid" {
			replicaHandler.ServeHTTP(w, req)
			return w.Result(), nil
		}
		if rpcEntered != nil {
			close(rpcEntered)
			select {
			case <-releaseRPC:
			case <-req.Context().Done():
			}
			return nil, errors.New("fixture node did not answer")
		}
		if offline {
			return nil, errors.New("fixture node offline")
		}
		handler.ServeHTTP(w, req)
		return w.Result(), nil
	})}}
	service := cluster.Service{Authority: authority, Auth: grants, NodesRPC: rpc, RPCTimeout: 5 * time.Second}
	remote := cluster.ProjectResources{Service: service, RPC: rpc}
	// SQLite supplies the independent collaboration ledger. The controller
	// fixture runs the actual cluster grants, node client and RPC boundary.
	must(t, sqlite.MigrateProjects(f.ctx, f.path, controller))
	repo, err := sqlite.OpenProjects(f.ctx, f.path, controller, false)
	must(t, err)
	t.Cleanup(func() { must(t, repo.Close()) })
	caller := auth.NetworkCaller(p, ports.OriginREST, ports.ClusterAuthority)
	collab := resourceCollaborationStore{repo}
	identities := application.ProjectIdentityAdmin{Repository: collab}
	must(t, identities.EnrollConfigured(f.ctx, p.Name, true))
	native := application.NativeProjectTasks{Authorizer: grants, Backend: service}
	app := &application.Projects{LegacyBusiness: true, Repository: collab, Tasks: native, ResourceAuth: grants, ResourceNode: remote,
		ResolveAttachment: remote.ReadAttachment}
	gw := &gateway.Gateway{Backend: gateway.Backend{Projects: app, Resources: app, Authorizer: grants}}
	h := (&atohttp.Service{Config: f.cfg, Gateway: gw, Ops: catalog.Operations(true), MCPPath: "/mcp"}).NewHandler()
	localWorkspace, err := app.CreateWorkspace(f.ctx, caller, "bootstrap-workspace", "Fixture")
	must(t, err)
	project, err := app.CreateProject(f.ctx, caller, "bootstrap-project", localWorkspace.ID, "Node project", []ports.RepoAlias{"demo"})
	must(t, err)
	projectPath := "/api/v1/projects/" + string(project.ID)
	call := func(method, path, key string, body any) envelope.Result {
		t.Helper()
		raw, err := json.Marshal(body)
		must(t, err)
		if body == nil {
			raw = nil
		}
		return replyFrom(t, h, request(f.ctx, method, path, string(raw), key))
	}
	created := call("POST", projectPath+"/issues", "create", map[string]any{"title": "Preview review", "objective": "Read the frozen snapshot"})
	requireReply(t, created, "")
	issue := decode[ports.Issue](t, created.Data)
	path := "/api/v1/issues/" + string(issue.ID)
	requireReply(t, call("POST", path+"/task-links", "link", map[string]any{"revision": 1, "task_id": b.ID, "purpose": "fixture", "primary": true}), "")
	nodes := call("GET", projectPath+"/resource-nodes?repo=demo", "", nil)
	requireReply(t, nodes, "")
	if ids := decode[[]ports.NodeID](t, nodes.Data); len(ids) != 1 || ids[0] != binding.Node {
		t.Fatalf("wrong authorized nodes: %v", ids)
	}
	captured := call("POST", projectPath+"/resources", "capture", map[string]any{"repo": "demo", "nodes": []ports.NodeID{binding.Node}, "preview": "fixture"})
	requireReply(t, captured, "")
	resource := decode[ports.ProjectResource](t, captured.Data)
	env := projectPath + "/resources/" + string(resource.ID) + "/environments/" + string(b.ID)
	action := func(key, action, id string) envelope.Result {
		return call("POST", env, key, map[string]string{"action": action, "node": id})
	}
	requireReply(t, action("wrong", "start", "wrong-node"), ports.ErrForbidden)
	requireReply(t, action("start", "start", string(binding.Node)), "")
	// This receipt must remain a definite rejection after the active launch
	// stops. Otherwise replaying the same key would start another supervisor.
	rejected := action("rejected-start", "start", string(binding.Node))
	requireReply(t, rejected, ports.ErrBusy)
	if got := decode[map[string]string](t, rejected.Data)["rejection"]; got != string(ports.ErrBusy) {
		t.Fatalf("definite rejection was not exposed: %+v", rejected)
	}
	t.Cleanup(func() {
		offline = false
		target := ports.ResourceTarget{Project: project.ID, Resource: resource.ID, Node: binding.Node, Task: ports.TaskTarget{TaskID: b.ID}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = app.ResourceEnvironment(ctx, caller, "fixture-final-cleanup", target, ports.ResourceCleanup)
	})
	contentPath := env + "/content?node=" + string(binding.Node)
	expectContent := func() {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Second); ; {
			result := call("GET", contentPath, "", nil)
			if result.OK {
				if data := decode[ports.PreviewContent](t, result.Data).Data; string(data) != "node preview" {
					t.Fatalf("preview content: %q", data)
				}
				break
			}
			requireReply(t, result, ports.ErrNotFound)
			if time.Now().After(deadline) {
				t.Fatal("preview remained unavailable")
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	expectContent()
	stopped := action("stop", "stop", string(binding.Node))
	requireReply(t, stopped, "")
	if got := decode[ports.ResourceEnvironment](t, stopped.Data); got.State != "stopped" {
		t.Fatalf("stop receipt: %+v", got)
	}
	requireReply(t, call("GET", contentPath, "", nil), ports.ErrNotFound)
	requireReply(t, action("rejected-start", "start", string(binding.Node)), ports.ErrBusy)
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("node did not stop the first preview")
	}
	requireReply(t, action("start-again", "start", string(binding.Node)), "")
	expectContent()
	attachment := []ports.Attachment{{Name: "Fixed evidence", Git: &ports.GitAttachment{Repository: "demo", Commit: commit, Path: "interface.txt"}}}
	cmt := call("POST", path+"/comments", "git-comment", map[string]any{"revision": 2, "text": "Review evidence", "attachments": attachment})
	requireReply(t, cmt, "")
	file := decode[ports.IssueEvent](t, cmt.Data).Comment.Attachments[0]
	attachmentPath := path + "/attachments/" + file.ID
	got := call("GET", attachmentPath, "", nil)
	requireReply(t, got, "")
	text := decode[ports.Attachment](t, got.Data).Text
	if !strings.Contains(text, "interface") || file.Digest != contract.SHA256([]byte(text)) {
		t.Fatalf("node attachment digest or content mismatch: %q %+v", text, file)
	}
	other, err := app.CreateProject(f.ctx, caller, "other-project", localWorkspace.ID, "Unrelated project", []ports.RepoAlias{"demo"})
	must(t, err)
	otherIssue, err := app.CreateIssue(f.ctx, caller, ports.CreateIssue{Key: "unrelated-issue", Project: other.ID, Title: "Other", Objective: "No sharing"})
	must(t, err)
	requireReply(t, call("GET", "/api/v1/issues/"+string(otherIssue.ID)+"/attachments/"+file.ID, "", nil), ports.ErrNotFound)

	replicaAllowed := map[ports.RepoAlias]bool{"demo": true}
	grant := grants.Principals[p.Name]
	grant.Repositories[replica.Node] = replicaAllowed
	authority.nodes = append(authority.nodes, ports.NodeObservation{Binding: replica, Current: true, Ready: true, Repositories: []ports.RepoAlias{"demo"}})
	delete(allowed, "demo")
	must(t, remote.CheckPlacement(f.ctx, caller, ports.OpRepositories, "demo", replica.Node))
	if err := exec.CommandContext(f.ctx, "/usr/bin/git", "-C", replicaRepo.Root, "cat-file", "-e", string(commit)).Run(); err == nil {
		t.Fatal("replica unexpectedly contains the source attachment commit")
	}
	requireReply(t, call("GET", attachmentPath, "", nil), ports.ErrNotFound)
	requireReply(t, call("GET", contentPath, "", nil), ports.ErrNotFound)
	allowed["demo"] = true
	delete(replicaAllowed, "demo")
	must(t, identities.EnrollConfigured(f.ctx, "other-member", true))
	_, err = app.SetProjectMember(f.ctx, caller, "invite-other", ports.ProjectMembership{
		Project: other.ID, Principal: "other-member", Active: true, Role: ports.ProjectGuest})
	must(t, err)
	checkRead := func(name string, read func(context.Context) error) {
		t.Helper()
		rpcEntered, releaseRPC = make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- read(f.ctx) }()
		select {
		case <-rpcEntered:
		case early := <-result:
			t.Fatalf("%s returned before entering the node: %v", name, early)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not reach the node", name)
		}
		ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
		_, err := app.CreateIssue(ctx, caller, ports.CreateIssue{Key: ports.RequestKey(name), Project: other.ID,
			Title: name, Objective: "Write while another project is blocked"})
		cancel()
		close(releaseRPC)
		readErr := <-result
		rpcEntered = nil
		must(t, err)
		requireCode(t, readErr, ports.ErrNodeUnavailable)
	}
	checkRead("capture-outside-write-lock", func(ctx context.Context) error {
		_, err := app.CaptureResource(ctx, caller, "blocked-capture", ports.CaptureProjectResource{
			Project: project.ID, Repository: "demo", Nodes: []ports.NodeID{binding.Node},
		})
		return err
	})
	checkRead("attachment-outside-write-lock", func(ctx context.Context) error {
		_, err := app.Comment(ctx, caller, ports.IssueMutation{Issue: issue.ID, Expected: 3, Key: "blocked-comment"},
			ports.IssueComment{Text: "Reference the same commit", Attachments: attachment})
		return err
	})
	rpcEntered, releaseRPC = make(chan struct{}), make(chan struct{})
	waiting := make(chan error, 1)
	target := ports.ResourceTarget{Project: project.ID, Resource: resource.ID, Node: binding.Node, Task: ports.TaskTarget{TaskID: b.ID}}
	go func() {
		_, err := app.ResourceEnvironment(f.ctx, caller, "unresponsive-node", target, ports.ResourcePrepare)
		waiting <- err
	}()
	select {
	case <-rpcEntered:
	case err := <-waiting:
		t.Fatalf("node RPC returned before blocking: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("preview request did not reach the RPC")
	}
	writeCtx, cancelWrite := context.WithTimeout(f.ctx, 2*time.Second)
	_, revokeErr := app.SetProjectMember(writeCtx, caller, "revoke-other", ports.ProjectMembership{
		Project: other.ID, Principal: "other-member", Role: ports.ProjectGuest})
	_, issueErr := app.CreateIssue(writeCtx, caller, ports.CreateIssue{Key: "create-during-rpc", Project: other.ID, Title: "Responsive project", Objective: "Continue during node outage"})
	cancelWrite()
	drained := sqlite.DrainProjects(f.ctx, f.path, controller)
	downgrade := sqlite.DowngradeProjects(f.ctx, f.path, controller, false)
	close(releaseRPC)
	pendingErr := <-waiting
	rpcEntered = nil
	must(t, drained)
	requireCode(t, downgrade, ports.ErrBusy)
	requireCode(t, pendingErr, ports.ErrNodeUnavailable)
	must(t, revokeErr)
	must(t, issueErr)
	reopened, err := sqlite.OpenProjects(f.ctx, f.path, controller, false)
	must(t, err)
	defer reopened.Close()
	app.Repository = resourceCollaborationStore{reopened}
	requireReply(t, action("unresponsive-node", "prepare", string(binding.Node)), "")
	requireReply(t, action("new-prepare-in-drain", "prepare", string(binding.Node)), ports.ErrRuntimeDraining)
	must(t, sqlite.DowngradeProjects(f.ctx, f.path, controller, false))
	must(t, sqlite.MigrateProjects(f.ctx, f.path, controller))
	currentStore := app.Repository
	app.Repository = rollbackPreviewWrite{currentStore}
	requireReply(t, action("recorded-before-node-restart", "prepare", string(binding.Node)), ports.ErrRequestUnresolved)
	app.Repository = currentStore
	revoke := func() envelope.Result {
		return call("POST", projectPath+"/resources/"+string(resource.ID)+"/revoke", "revoke", nil)
	}
	offline = true
	requireReply(t, revoke(), ports.ErrNodeUnavailable)
	offline = false
	authority.nodes[0].Binding.Instance = "replacement-instance"
	handler.Node.Binding = authority.nodes[0].Binding
	requireReply(t, call("GET", contentPath, "", nil), ports.ErrForbidden)
	requireReply(t, revoke(), "")
	requireReply(t, action("no-new-prepare-after-revocation", "prepare", string(binding.Node)), ports.ErrForbidden)
	must(t, sqlite.DrainProjects(f.ctx, f.path, controller))
	requireCode(t, sqlite.DowngradeProjects(f.ctx, f.path, controller, false), ports.ErrBusy)
	requireReply(t, action("recorded-before-node-restart", "prepare", string(binding.Node)), "")
	must(t, sqlite.DowngradeProjects(f.ctx, f.path, controller, false))
	must(t, sqlite.MigrateProjects(f.ctx, f.path, controller))
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("replayed revocation did not clean the node")
	}
	cleaned := action("confirm-cleaned", "cleanup", string(binding.Node))
	requireReply(t, cleaned, "")
	if got := decode[ports.ResourceEnvironment](t, cleaned.Data); got.State != "cleaned" {
		t.Fatalf("node worktree not cleaned: %+v", got)
	}
}
