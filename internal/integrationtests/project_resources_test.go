package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/projectenv"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type resourceReceiptFailure struct{ ports.ProjectRepository }

type resourceRequestTx struct{ ports.ProjectWriteTx }

func (resourceRequestTx) SettleRequest(ports.PrincipalID, ports.RequestKey, ports.SHA256, ports.JSONDocument) error {
	return contract.Error(ports.ErrStateCorrupt, nil)
}

func (r resourceReceiptFailure) DispatchWrite(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
	return r.ProjectRepository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		return fn(resourceRequestTx{tx})
	})
}

type unavailableResourceEnvironment struct {
	ports.ProjectResourceNode
	entered chan<- struct{}
	release <-chan struct{}
}

func (n unavailableResourceEnvironment) Environment(ctx context.Context, _ ports.ResourceTarget, _ ports.StoredProjectResource,
	_ []ports.SnapshotEntry, _ ports.ResourceAction, _ ports.RequestKey) (ports.ResourceEnvironment, error) {
	close(n.entered)
	select {
	case <-n.release:
		return ports.ResourceEnvironment{}, contract.Error(ports.ErrNodeUnavailable, nil)
	case <-ctx.Done():
		return ports.ResourceEnvironment{}, ctx.Err()
	}
}

func TestProjectResourcesSnapshotAndEnvironment(t *testing.T) {
	f := newLocal(t)
	git := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "/usr/bin/git", append([]string{"-C", f.repo.Root,
			"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, stderr.Bytes())
		}
		return out
	}
	write := func(name, data string) {
		t.Helper()
		path := filepath.Join(f.repo.Root, name)
		must(t, os.MkdirAll(filepath.Dir(path), 0700))
		must(t, os.WriteFile(path, []byte(data), 0600))
	}
	must(t, os.Mkdir(f.repo.Root, 0700))
	git("init", "-q")
	write("tracked.txt", "baseline")
	write("other.txt", "baseline")
	write("removed.txt", "old")
	write(".gitignore", "ignored.txt\n")
	git("add", ".")
	git("commit", "-qm", "baseline")
	base := ports.GitOID(bytes.TrimSpace(git("rev-parse", "HEAD")))
	write("tracked.txt", "staged")
	git("add", "tracked.txt")
	write("tracked.txt", "selected visible bytes")
	write("other.txt", "unselected")
	write("dir/new.txt", "new file")
	write("dir/.env.local", "TEST_SECRET=synthetic-value")
	write("dir/plain.txt", "-----BEGIN PRIVATE KEY-----\nsynthetic\n-----END PRIVATE KEY-----")
	write("ignored.txt", "ignored")
	must(t, os.Symlink(filepath.Join(f.repo.Root, "dir/.env.local"), filepath.Join(f.repo.Root, "dir/link")))
	must(t, os.Link(filepath.Join(f.repo.Root, "dir/.env.local"), filepath.Join(f.repo.Root, "dir/hardlink")))
	must(t, os.Remove(filepath.Join(f.repo.Root, "removed.txt")))
	beforeIndex, err := os.ReadFile(filepath.Join(f.repo.Root, ".git/index"))
	must(t, err)
	beforeStatus := git("status", "--porcelain=v1", "-z", "--untracked-files=all")

	must(t, sqlite.MigrateProjects(f.ctx, f.path, "resources"))
	store, err := sqlite.OpenProjects(f.ctx, f.path, "resources", false)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	node := projectenv.Node{ID: "local", Root: filepath.Join(f.root, "project-environments")}
	projects := &application.Projects{Repository: store, ResourceAuth: f.gw.Backend.Authorizer,
		Tasks: application.NativeProjectTasks{Authorizer: f.gw.Backend.Authorizer, Backend: f.app}, ResourceNode: node}
	f.gw.Backend.Resources = projects
	operator := auth.LocalCaller()
	project, err := projects.DefaultLocalProject(f.ctx, operator, []ports.RepoAlias{"demo"})
	must(t, err)
	f.seed(t, taskOne, "", f.repo)
	issue, err := projects.CreateIssue(f.ctx, operator, ports.CreateIssue{Key: "issue", Project: project.ID, Title: "Preview", Objective: "Inspect selected paths"})
	must(t, err)
	_, err = projects.LinkIssueTask(f.ctx, operator, ports.LinkIssueTask{IssueMutation: ports.IssueMutation{Issue: issue.ID,
		Key: "link", Expected: issue.Revision}, Root: taskOne, Purpose: "preview", Primary: true})
	must(t, err)

	fixture := ports.ProjectPrincipal{ID: "fixture", Kind: ports.HumanPrincipal, Active: true}
	must(t, (application.ProjectIdentityAdmin{Repository: store}).PutPrincipal(f.ctx, fixture))
	member := ports.ProjectMembership{Project: project.ID, Principal: fixture.ID, Role: ports.ProjectGuest, Active: true}
	_, err = projects.SetProjectMember(f.ctx, operator, "guest", member)
	must(t, err)
	h := f.handler()
	route := fmt.Sprintf("/api/v1/projects/%s/resources", project.ID)
	nodesPath := fmt.Sprintf("/api/v1/projects/%s/resource-nodes?repo=demo", project.ID)
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodGet, route, "", "")), ports.ErrNotFound)
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodGet, nodesPath, "", "")), ports.ErrNotFound)
	member.Role = ports.ProjectAdmin
	_, err = projects.SetProjectMember(f.ctx, operator, "admin", member)
	must(t, err)
	nodes := replyFrom(t, h, request(f.ctx, http.MethodGet, nodesPath, "", ""))
	requireReply(t, nodes, "")
	if got := decode[[]ports.NodeID](t, nodes.Data); !slices.Equal(got, []ports.NodeID{"local"}) {
		t.Fatalf("unexpected capture placements: %v", got)
	}
	body := `{"repo":"demo","nodes":["local"],"paths":["removed.txt","tracked.txt","dir","ignored.txt"]}`
	capture := replyFrom(t, h, request(f.ctx, http.MethodPost, route, body, "capture"))
	requireReply(t, capture, "")
	resource := decode[ports.ProjectResource](t, capture.Data)
	var names []string
	for _, file := range resource.Files {
		names = append(names, file.Path)
	}
	if !slices.Equal(names, []string{"dir/new.txt", "removed.txt", "tracked.txt"}) || resource.Base != base ||
		!resource.Files[1].Deleted || !contract.ValidSHA(resource.Digest) ||
		resource.Files[2].Digest != contract.SHA256([]byte("selected visible bytes")) {
		t.Fatalf("unexpected snapshot summary: %+v", resource)
	}
	replay := replyFrom(t, h, request(f.ctx, http.MethodPost, route, body, "capture"))
	requireReply(t, replay, "")
	if !bytes.Equal(capture.Data, replay.Data) {
		t.Fatal("capture replay returned another snapshot")
	}
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodPost, route, `{"repo":"demo","nodes":["remote"]}`, "capture")), ports.ErrRequestConflict)
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodPost, route, `{"repo":"demo","nodes":["remote"]}`, "new-node")), ports.ErrForbidden)
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodPost, route, `{"repo":"demo","nodes":["local"],"paths":["../foreign"]}`, "traversal")), ports.ErrUsage)
	page := replyFrom(t, h, request(f.ctx, http.MethodGet, route, "", ""))
	requireReply(t, page, "")

	target := ports.ResourceTarget{Project: project.ID, Resource: resource.ID, Task: ports.TaskTarget{TaskID: taskOne}, Node: "local"}
	envRoute := fmt.Sprintf("%s/%s/environments/%s", route, resource.ID, taskOne)
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodPost, envRoute, `{"node":"local","action":"prepare"}`, "prepare")), ports.ErrUnsupportedCapability)
	stored, entries := historicalResource(t, f.ctx, store, target)
	seedCheckout := func(effect ports.RequestKey) {
		t.Helper()
		view, err := node.Environment(f.ctx, target, stored, entries, ports.ResourcePrepare, effect)
		must(t, err)
		if view.State != "ready" {
			t.Fatalf("historical checkout was not prepared: %+v", view)
		}
	}
	prepareKey := ports.RequestKey("retained-prepare")
	prepareEffect := resourceRequestHash(t, []any{operator.Principal, prepareKey})
	seedCheckout(ports.RequestKey(prepareEffect))
	seedResourceRequest(t, f.ctx, store, operator, prepareKey, target, ports.ResourcePrepare, stored, "issued")
	prepared, err := projects.ResourceEnvironment(f.ctx, operator, prepareKey, target, ports.ResourcePrepare)
	must(t, err)
	if prepared.State != "ready" {
		t.Fatalf("issued prepare receipt was not recovered: %+v", prepared)
	}
	unissuedKey := ports.RequestKey("retained-unissued-prepare")
	seedResourceRequest(t, f.ctx, store, operator, unissuedKey, target, ports.ResourcePrepare, stored, "prepared")
	_, err = projects.ResourceEnvironment(f.ctx, operator, unissuedKey, target, ports.ResourcePrepare)
	requireCode(t, err, ports.ErrUnsupportedCapability)
	trees, err := os.ReadDir(filepath.Join(node.Root, "worktrees"))
	must(t, err)
	if len(trees) != 1 {
		t.Fatalf("expected a single isolated checkout, found %d", len(trees))
	}
	wt := filepath.Join(node.Root, "worktrees", trees[0].Name())
	for name, expected := range map[string]string{"tracked.txt": "selected visible bytes", "other.txt": "baseline", "dir/new.txt": "new file"} {
		data, err := os.ReadFile(filepath.Join(wt, name))
		must(t, err)
		if string(data) != expected {
			t.Fatalf("%s = %q, want %q", name, data, expected)
		}
	}
	for _, name := range []string{"dir/.env.local", "dir/plain.txt", "dir/link", "dir/hardlink", "ignored.txt", "removed.txt"} {
		if _, err := os.Lstat(filepath.Join(wt, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected file %q in isolated checkout: %v", name, err)
		}
	}
	index, err := os.ReadFile(filepath.Join(f.repo.Root, ".git/index"))
	must(t, err)
	if !bytes.Equal(beforeIndex, index) || !bytes.Equal(beforeStatus, git("status", "--porcelain=v1", "-z", "--untracked-files=all")) ||
		base != ports.GitOID(bytes.TrimSpace(git("rev-parse", "HEAD"))) {
		t.Fatal("capture and prepare changed the source checkout, index or HEAD")
	}

	f.gw.Backend.Projects = projects
	services := &host.Services{Gateway: f.gw}
	var stdout, stderr bytes.Buffer
	args := fmt.Sprintf(`{"project_id":%q,"resource_id":%q,"task_id":%q,"node":"local"}`, project.ID, resource.ID, taskOne)
	if code := cli.Run(f.ctx, cli.Options{Host: services, Gateway: f.gw, Out: &stdout, Err: &stderr},
		[]string{"project", "resources", "status", "--args", args}); code != 0 {
		t.Fatalf("CLI status %d: %s %s", code, &stdout, &stderr)
	}
	cliStatus := decode[envelope.Result](t, stdout.Bytes())
	restStatus := replyFrom(t, h, request(f.ctx, http.MethodGet, envRoute+"?node=local", "", ""))
	requireReply(t, restStatus, "")
	if !bytes.Equal(cliStatus.Data, restStatus.Data) {
		t.Fatal("CLI and REST returned different status")
	}
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodPost, envRoute, `{"node":"local","action":"start","argv":["/bin/sh"]}`, "undeclared")), ports.ErrUsage)
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodPost, envRoute, `{"node":"local","action":"start"}`, "undeclared")), ports.ErrUnsupportedCapability)

	otherProject, err := projects.CreateProject(f.ctx, operator, "other-preview-project", project.Workspace, "Unrelated project", []ports.RepoAlias{"demo"})
	must(t, err)
	t.Run("unavailable environment does not hold project write lock", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		waiting := make(chan error, 1)
		projects.ResourceNode = unavailableResourceEnvironment{node, entered, release}
		defer func() { projects.ResourceNode = node }()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		go func() {
			_, err := projects.ResourceEnvironment(ctx, operator, "unavailable-cleanup", target, ports.ResourceCleanup)
			waiting <- err
		}()
		select {
		case <-entered:
		case err := <-waiting:
			t.Fatalf("cleanup did not reach the environment adapter: %v", err)
		case <-ctx.Done():
			<-waiting
			t.Fatal("cleanup did not reach the environment adapter before timeout")
		}
		writeCtx, stopWrite := context.WithTimeout(ctx, 2*time.Second)
		_, err := projects.CreateIssue(writeCtx, operator, ports.CreateIssue{
			Key: "issue-during-cleanup", Project: otherProject.ID, Title: "Unrelated write", Objective: "Keep the ledger responsive",
		})
		stopWrite()
		close(release)
		requireCode(t, <-waiting, ports.ErrNodeUnavailable)
		must(t, err)
	})

	projects.Repository = resourceReceiptFailure{store}
	_, lostErr := projects.ResourceEnvironment(f.ctx, operator, "cleanup-replay", target, ports.ResourceCleanup)
	projects.Repository = store
	requireCode(t, lostErr, ports.ErrStateCorrupt)
	if _, err := os.Lstat(wt); !os.IsNotExist(err) {
		t.Fatalf("metadata failure rolled back the independent checkout cleanup: %v", err)
	}
	seedCheckout("prepare-after-cleanup")
	cleaned, err := projects.ResourceEnvironment(f.ctx, operator, "cleanup-replay", target, ports.ResourceCleanup)
	must(t, err)
	if cleaned.State != "cleaned" {
		t.Fatalf("cleanup retry did not record the cleaned checkout: %+v", cleaned)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("retrying an unsettled cleanup removed the new checkout: %v", err)
	}
	replayed, err := projects.ResourceEnvironment(f.ctx, operator, "cleanup-replay", target, ports.ResourceCleanup)
	must(t, err)
	if !reflect.DeepEqual(cleaned, replayed) {
		t.Fatalf("old cleanup changed the recorded receipt: %+v -> %+v", cleaned, replayed)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("old cleanup replay removed the new checkout: %v", err)
	}

	member.Active = false
	_, err = projects.SetProjectMember(f.ctx, operator, "revoke-member", member)
	must(t, err)
	requireReply(t, replyFrom(t, h, request(f.ctx, http.MethodGet, envRoute+"?node=local", "", "")), ports.ErrNotFound)
	revoked, err := projects.RevokeResource(f.ctx, operator, "revoke-resource", project.ID, resource.ID)
	must(t, err)
	if !revoked.Revoked {
		t.Fatal("resource revoke was not persisted")
	}
	if _, err := os.Lstat(wt); !os.IsNotExist(err) {
		t.Fatalf("revocation did not remove the isolated checkout: %v", err)
	}
	_, err = projects.ResourceEnvironment(f.ctx, operator, "prepare-again", target, ports.ResourcePrepare)
	requireCode(t, err, ports.ErrUnsupportedCapability)
	receipt, err := projects.ResourceEnvironment(f.ctx, operator, "cleanup", target, ports.ResourceCleanup)
	must(t, err)
	if receipt.State != "cleaned" {
		t.Fatalf("unexpected cleanup receipt: %+v", receipt)
	}
	if _, err := os.Lstat(wt); !os.IsNotExist(err) {
		t.Fatalf("checkout still exists after cleanup: %v", err)
	}
	r := f.gw.Call(f.ctx, operator, ports.OpProjectResourceStatus,
		map[string]any{"project_id": string(project.ID), "resource_id": string(resource.ID), "task_id": string(taskOne), "node": "local"})
	requireReply(t, r, "")
	if decode[ports.ResourceEnvironment](t, r.Data).State != "cleaned" {
		t.Fatal("durable cleanup receipt was lost")
	}
}

// historicalResource reads the storage fixture used to prepare a retained node checkout.
func historicalResource(t *testing.T, ctx context.Context, store ports.ProjectRepository, target ports.ResourceTarget) (ports.StoredProjectResource, []ports.SnapshotEntry) {
	t.Helper()
	var stored ports.StoredProjectResource
	var entries []ports.SnapshotEntry
	must(t, store.Read(ctx, func(tx ports.ProjectReadTx) error {
		var err error
		stored, err = tx.Resource(target.Project, target.Resource)
		if err == nil {
			entries, err = tx.ResourceEntries(target.Resource)
		}
		return err
	}))
	return stored, entries
}

func resourceRequestHash(t *testing.T, value any) ports.SHA256 {
	t.Helper()
	doc, err := json.Marshal(value)
	must(t, err)
	digest, err := contract.Digest(ports.JSONDocument(doc))
	must(t, err)
	return digest
}

func seedResourceRequest(t *testing.T, ctx context.Context, store ports.ProjectRepository, caller ports.Caller, key ports.RequestKey,
	target ports.ResourceTarget, action ports.ResourceAction, resource ports.StoredProjectResource, phase string) {
	t.Helper()
	requestTarget := target
	requestTarget.Placement = nil
	request := []any{requestTarget, action}
	digest := resourceRequestHash(t, []any{"resource.environment", request})
	doc, err := json.Marshal(map[string]any{"pending": map[string]any{
		"Placement": target.Placement, "Repository": resource.Repo, "Snapshot": resource.Summary.Digest, "phase": phase,
	}})
	must(t, err)
	must(t, store.Write(ctx, func(tx ports.ProjectWriteTx) error {
		return tx.SaveResourceRequest(caller.Principal, key, digest, doc)
	}))
}
