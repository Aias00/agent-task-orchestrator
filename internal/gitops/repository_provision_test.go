package gitops

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
	if _, err := git(ctx, first.Root, nil, nil, "remote", "set-url", "origin", "https://example.invalid/other/project.git"); err != nil {
		t.Fatal(err)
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
