package projectenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type previewFixtureSandbox struct{}

func (previewFixtureSandbox) Diagnose(context.Context, ports.SandboxRequest) (ports.CapabilityDiagnostic, error) {
	return ports.CapabilityDiagnostic{}, nil
}

func (previewFixtureSandbox) Prepare(_ context.Context, req ports.SandboxRequest, cmd ports.ExecRequest) (ports.SandboxedExec, error) {
	if req.Role != ports.ProcessPreview || req.Policy.Mode != ports.SandboxWorkspaceWrite ||
		req.Policy.NetworkAccess == nil || *req.Policy.NetworkAccess || len(cmd.Env) != 5 ||
		!strings.HasPrefix(cmd.Env[4], "ATO_PREVIEW_OUTPUT="+req.RuntimeDir+"/") ||
		cmd.Directory != req.Worktree || !cmd.NewSession {
		return ports.SandboxedExec{}, errors.New("unexpected preview isolation request")
	}
	return ports.SandboxedExec{Exec: cmd}, nil
}

func fixtureRequire(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixtureCode(t *testing.T, err error, code ports.ErrorCode) {
	t.Helper()
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

func previewFixture(t *testing.T, ttl int) (Node, ports.ResourceTarget, ports.StoredProjectResource, <-chan error) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	fixtureRequire(t, err)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	repo := filepath.Join(root, "repo")
	fixtureRequire(t, os.Mkdir(repo, 0700))
	git := func(args ...string) string {
		t.Helper()
		params := []string{"-C", repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append(params, args...)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME=" + root, "TMPDIR=" + root}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	fixtureRequire(t, os.WriteFile(filepath.Join(repo, "source.txt"), []byte("frozen fixture"), 0600))
	git("add", ".")
	git("commit", "-qm", "baseline")
	base := git("rev-parse", "HEAD")
	if !contract.ValidOID(ports.GitOID(base)) {
		t.Fatalf("unexpected fixture HEAD: %q", base)
	}
	d := Declaration{Name: "docs", Repository: "demo", Output: "site", TTLSeconds: ttl,
		Argv: []string{"/bin/sh", "-c", `/bin/cat source.txt > "$ATO_PREVIEW_OUTPUT/index.html"
          /bin/ln -s source.txt "$ATO_PREVIEW_OUTPUT/link.txt"
          while :; do /bin/sleep 1; done`}}
	done := make(chan error, 1)
	n := Node{ID: "local", Root: filepath.Join(root, "environments"), Declarations: []Declaration{d}}.
		WithPreviewSandbox(previewFixtureSandbox{}, func(err error) { done <- err })
	target := ports.ResourceTarget{
		Project: "project-00000000000000000000000000000001", Resource: "resource-00000000000000000000000000000001",
		Task: ports.TaskTarget{TaskID: "task-00000000000000000000000000000001"}, Node: "local",
	}
	sha, err := n.Declaration("local", "demo", "docs")
	fixtureRequire(t, err)
	resource := ports.StoredProjectResource{
		Repo: ports.Repository{Alias: "demo", Root: repo, Key: ports.RepoKey(filepath.Join(repo, ".git"))},
		Summary: ports.ProjectResource{ID: target.Resource, Project: target.Project, Preview: "docs",
			PreviewSHA: sha, Base: ports.GitOID(base), Digest: contract.SHA256([]byte(base))},
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = n.Environment(ctx, target, resource, nil, ports.ResourceCleanup, "fixture-cleanup")
	})
	if _, err := n.checkout(target, resource); err != nil {
		t.Fatalf("fixture checkout binding: %v, root %q", err, n.Root)
	}
	return n, target, resource, done
}

func awaitPreview(t *testing.T, node Node, target ports.ResourceTarget, resource ports.StoredProjectResource) ports.PreviewContent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		value, err := node.Content(ctx, target, resource, "")
		if err == nil {
			return value
		}
		fixtureCode(t, err, ports.ErrNotFound)
		select {
		case <-ctx.Done():
			t.Fatal("preview did not produce its declared content")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func awaitSupervisor(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		fixtureRequire(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("preview supervisor did not exit")
	}
}

func TestCollaborationDeliveryPreviewLifecycleAndRecovery(t *testing.T) {
	ctx := t.Context()
	n, target, resource, done := previewFixture(t, 30)
	_, err := n.Content(ctx, target, resource, "")
	fixtureCode(t, err, ports.ErrNotFound)
	fixtureCode(t, n.Authorize("other", ports.TaskBinding{}), ports.ErrForbidden)
	fixtureCode(t, n.Authorize("local", ports.TaskBinding{Node: &ports.NodeBinding{Node: "local"}}), ports.ErrUnsupportedCapability)
	changed := n
	changed.Declarations = append([]Declaration(nil), n.Declarations...)
	changed.Declarations[0].TTLSeconds++
	_, err = changed.Environment(ctx, target, resource, nil, ports.ResourceStart, "drift")
	fixtureCode(t, err, ports.ErrBindingChanged)
	_, err = n.Environment(ctx, target, resource, nil, ports.ResourceStart, "start")
	fixtureRequire(t, err)
	// A fresh adapter observes the same record and process after reattachment.
	reopened := Node{Root: n.Root, ID: n.ID, Declarations: n.Declarations}
	content := awaitPreview(t, reopened, target, resource)
	if string(content.Data) != "frozen fixture" || !strings.HasPrefix(content.ContentType, "text/html") {
		t.Fatalf("unexpected content: %+v", content)
	}
	_, err = reopened.Content(ctx, target, resource, "../environment.json")
	fixtureCode(t, err, ports.ErrNotFound)
	_, err = reopened.Content(ctx, target, resource, "link.txt")
	fixtureCode(t, err, ports.ErrNotFound)
	view, err := reopened.Environment(ctx, target, resource, nil, ports.ResourceStart, "start")
	fixtureRequire(t, err)
	if view.State != "running" || view.ExpiresAt == nil {
		t.Fatalf("unexpected replay state: %+v", view)
	}
	_, err = reopened.Environment(ctx, target, resource, nil, ports.ResourceStart, "concurrent")
	fixtureCode(t, err, ports.ErrBusy)

	c, err := reopened.checkout(target, resource)
	fixtureRequire(t, err)
	record, err := loadRecord(c.dir)
	fixtureRequire(t, err)
	group := *record.Group
	record.Group.Leader.Birth = "reused-pid"
	fixtureRequire(t, saveRecord(c.dir, record))
	_, err = reopened.Environment(ctx, target, resource, nil, ports.ResourceStop, "safe-stop")
	fixtureCode(t, err, ports.ErrCleanupBlocked)
	obs, err := (platform.Inspector{}).Inspect(ctx, group.Leader)
	fixtureRequire(t, err)
	if obs.Disposition != ports.ProcessLive {
		t.Fatal("unverified cleanup signaled a process")
	}
	_, err = reopened.Content(ctx, target, resource, "")
	fixtureCode(t, err, ports.ErrNotFound)
	record, err = loadRecord(c.dir)
	fixtureRequire(t, err)
	record.Group = &group
	fixtureRequire(t, saveRecord(c.dir, record))
	view, err = reopened.Environment(ctx, target, resource, nil, ports.ResourceCleanup, "recover-cleanup")
	fixtureRequire(t, err)
	if view.State != "cleaned" || view.ExpiresAt != nil {
		t.Fatalf("unexpected recovery receipt: %+v", view)
	}
	awaitSupervisor(t, done)
	for _, path := range []string{c.tree.Path, filepath.Join(c.dir, "run")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup left %s: %v", path, err)
		}
	}
}

func TestProjectResourcesPreviewExpires(t *testing.T) {
	n, target, resource, done := previewFixture(t, 2)
	_, err := n.Environment(t.Context(), target, resource, nil, ports.ResourceStart, "start")
	fixtureRequire(t, err)
	awaitPreview(t, n, target, resource)
	awaitSupervisor(t, done)
	view, err := n.Environment(t.Context(), target, resource, nil, ports.ResourceStatus, "")
	fixtureRequire(t, err)
	if view.State != "expired" || view.ExpiresAt == nil || view.ExpiresAt.After(time.Now()) {
		t.Fatalf("unexpected expiry: %+v", view)
	}
	_, err = n.Content(t.Context(), target, resource, "")
	fixtureCode(t, err, ports.ErrNotFound)
	c, err := n.checkout(target, resource)
	fixtureRequire(t, err)
	if _, err := os.Stat(filepath.Join(c.dir, "run")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired runtime still exists: %v", err)
	}
}

func TestCollaborationDeliveryCleanupReplayKeepsNewLaunch(t *testing.T) {
	n, target, resource, done := previewFixture(t, 60)
	ctx := t.Context()
	_, err := n.Environment(ctx, target, resource, nil, ports.ResourceStart, "first-launch")
	fixtureRequire(t, err)
	awaitPreview(t, n, target, resource)
	// The caller's collaboration transaction loses the successful response.
	saved, err := n.Environment(ctx, target, resource, nil, ports.ResourceCleanup, "lost-cleanup")
	fixtureRequire(t, err)
	awaitSupervisor(t, done)
	_, err = n.Environment(ctx, target, resource, nil, ports.ResourceStart, "next-launch")
	fixtureRequire(t, err)
	awaitPreview(t, n, target, resource)
	reopened := Node{ID: n.ID, Root: n.Root, Declarations: n.Declarations}
	replayed, err := reopened.Environment(ctx, target, resource, nil, ports.ResourceCleanup, "lost-cleanup")
	fixtureRequire(t, err)
	if replayed != saved || replayed.State != "cleaned" {
		t.Fatalf("replay returned %+v, want original %+v", replayed, saved)
	}
	c, err := reopened.checkout(target, resource)
	fixtureRequire(t, err)
	if _, err := os.Stat(c.tree.Path); err != nil {
		t.Fatal("old request removed the new worktree", err)
	}
	awaitPreview(t, reopened, target, resource)
	_, err = reopened.Environment(ctx, target, resource, nil, ports.ResourceCleanup, "final-cleanup")
	fixtureRequire(t, err)
	awaitSupervisor(t, done)
}
