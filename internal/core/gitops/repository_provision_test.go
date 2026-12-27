package gitops

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRepositoryProvisionBindsCheckoutAndOrigin(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires isolated real Git repositories")
	}
	ctx := t.Context()
	f := newLandingFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	remote := "https://example.invalid/team/project.git"
	q := ports.ManagedRepository{Owner: "operator", Alias: contract.ManagedRepoAlias("operator", remote), Remote: remote}
	calls := 0
	clone := func(ctx context.Context, dir, protocol, address string) error {
		calls++
		if protocol != "https" || address != remote {
			t.Fatalf("unexpected endpoint %q %q", protocol, address)
		}
		if _, err := git(ctx, dir, deliveryEnvironment("file"), nil, "clone", "--template=", "--", f.root, "."); err != nil {
			return err
		}
		_, err := git(ctx, dir, nil, nil, "remote", "set-url", "origin", address)
		return err
	}
	first, err := provisionManagedRepository(ctx, root, q, clone)
	if err != nil {
		t.Fatal(err)
	}
	second, err := provisionManagedRepository(ctx, root, q, clone)
	if err != nil || first != second || calls != 1 {
		t.Fatalf("unstable provision: %+v %+v calls=%d (%v)", first, second, calls, err)
	}
	const rewritten = "https://other.invalid/rewrite"
	if _, err := git(ctx, first.Root, nil, nil, "config", "url."+rewritten+".insteadOf", remote); err != nil {
		t.Fatal(err)
	}
	head, err := gitText(ctx, first.Root, nil, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	probe := managedFetchProbe{t: t, remote: remote, head: head}
	if got, missing := FetchManagedNodeBase(ctx, first, "main", probe); missing || string(got) != head {
		t.Fatalf("managed fetch resolved %q, want %q", got, head)
	}
	if got, missing := FetchManagedNodeBase(ctx, first, "origin/retired", probe); !missing || got != "" {
		t.Fatalf("managed fetch ignored absent tracking branch: %q, missing=%t", got, missing)
	}
	if _, err := git(ctx, first.Root, nil, nil, "remote", "set-url", "origin", "https://example.invalid/other/project.git"); err != nil {
		t.Fatal(err)
	}
	if got, missing := FetchManagedNodeBase(ctx, first, "main", probe); missing || got != "" {
		t.Fatalf("managed fetch used an origin that changed: %q", got)
	}
	if _, err := provisionManagedRepository(ctx, root, q, clone); err == nil || calls != 1 {
		t.Fatal("changed origin was reused or overwritten")
	}
	other := ports.ManagedRepository{Owner: "other", Alias: contract.ManagedRepoAlias("other", remote), Remote: remote}
	if err := os.Symlink(first.Root, filepath.Join(root, string(other.Alias))); err != nil {
		t.Fatal(err)
	}
	if _, err := provisionManagedRepository(ctx, root, other, clone); err == nil || calls != 1 {
		t.Fatal("managed alias followed a checkout symlink")
	}
}

type managedFetchProbe struct {
	ports.Exec
	t            *testing.T
	remote, head string
}

func (p managedFetchProbe) Run(ctx context.Context, q ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	p.t.Helper()
	i := slices.IndexFunc(q.Argv, func(value string) bool { return value == "ls-remote" || value == "fetch" })
	if i < 3 {
		p.t.Fatalf("unexpected Git probe argv: %v", q.Argv)
	}
	// Ask Git which URL it would actually use without making a connection.
	got, err := gitText(ctx, q.Argv[2], q.Env, append(append([]string(nil), q.Argv[3:i]...), "ls-remote", "--get-url", "origin")...)
	if err != nil || got != p.remote {
		p.t.Fatalf("fetch URL = %q, want %q (%v)", got, p.remote, err)
	}
	code := 0
	return ports.ProcessResult{ExitCode: &code, Stdout: []byte(p.head + "\trefs/heads/main\n")}, nil
}

func TestRepositoryProvisionConcurrentInstallAndOccupiedPath(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires isolated real Git repositories")
	}
	f := newLandingFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	remote := "https://example.invalid/team/project.git"
	request := ports.ManagedRepository{Owner: "operator", Alias: contract.ManagedRepoAlias("operator", remote), Remote: remote}
	stage := func(ctx context.Context, dir, _, address string) error {
		if _, err := git(ctx, dir, deliveryEnvironment("file"), nil, "clone", "--template=", "--", f.root, "."); err != nil {
			return err
		}
		_, err := git(ctx, dir, nil, nil, "remote", "set-url", "origin", address)
		return err
	}
	path := filepath.Join(root, string(request.Alias))
	_, err = provisionManagedRepository(t.Context(), root, request, func(ctx context.Context, dir, protocol, address string) error {
		if err := stage(ctx, dir, protocol, address); err != nil {
			return err
		}
		return os.Mkdir(path, 0700)
	})
	if err == nil {
		t.Fatal("clone replaced an empty directory created during provisioning")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var staged sync.WaitGroup
	staged.Add(2)
	type result struct {
		repo ports.Repository
		err  error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			repo, err := provisionManagedRepository(t.Context(), root, request, func(ctx context.Context, dir, protocol, address string) error {
				err := stage(ctx, dir, protocol, address)
				staged.Done()
				staged.Wait()
				return err
			})
			results <- result{repo, err}
		}()
	}
	for range 2 {
		got := <-results
		if got.err != nil || got.repo.Alias != request.Alias || got.repo.Root != path {
			t.Fatalf("concurrent install returned %+v, %v", got.repo, got.err)
		}
	}
}
