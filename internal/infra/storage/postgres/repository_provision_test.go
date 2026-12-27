package postgres

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func managedAuthorityFixture(t *testing.T) (*Store, context.Context) {
	t.Helper()
	for _, binary := range []string{"initdb", "pg_ctl"} {
		if _, err := exec.LookPath(binary); err != nil {
			// The required ATO check puts PostgreSQL 17 first on PATH. Leave
			// generic package runs without a PostgreSQL installation optional.
			if os.Getenv("ATO_REQUIRE_POSTGRES") == "1" || strings.Contains(os.Getenv("PATH"), "/postgresql@17/bin") {
				t.Fatal(err)
			}
			t.Skipf("isolated PostgreSQL fixture requires %s", binary)
		}
	}
	for _, name := range []string{"PGSERVICE", "PGSERVICEFILE", "PGHOSTADDR", "PGOPTIONS", "PGPASSWORD", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY"} {
		t.Setenv(name, "")
	}
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "fixture-pgpass"))
	s, ctx := testAuthority(t)
	prior := s.PolicySHA
	node := s.Nodes["node"]
	policy, err := contract.Encode(map[string]any{
		"nodes": map[string]any{"node": map[string]any{
			"capacity": node.Capacity, "repositories": node.Repositories, "token_sha256": node.TokenSHA,
		}},
		"principals": map[string]any{
			"fixture": map[string]any{"grants": map[string][]string{"node": {"fixture"}}, "managed_repository_nodes": map[string]bool{"node": true}, "scopes": []string{"maintain", "control"}},
			"viewer":  map[string]any{"managed_repository_nodes": map[string]bool{"node": true}, "scopes": []string{"read"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Codec, s.Policy, s.PolicySHA = contract.Codec{}, policy, contract.SHA256(policy)
	if _, err := s.Configure(ctx, prior, true); err != nil {
		t.Fatal(err)
	}
	bindManagedFixture(t, s, ctx)
	return s, ctx
}

func bindManagedFixture(t *testing.T, s *Store, ctx context.Context) ports.NodeBinding {
	t.Helper()
	node := ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}
	now := time.Now().UTC()
	config := s.Nodes[node.Node]
	err := s.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: node, Capacity: config.Capacity, Repositories: config.Repositories, ObservedAt: &now},
		[]ports.Repository{{Alias: "fixture", Root: "/fixture", Key: "/fixture/.git"}}, config.TokenSHA)
	if err != nil {
		t.Fatal(err)
	}
	return node
}

func applyProvisioningACL(t *testing.T, ctx context.Context, admin *Store) {
	t.Helper()
	if err := admin.EnsureLifecycle(ctx); err != nil {
		t.Fatal(err)
	}
	acl, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "examples", "deploy", "postgres", "least-privilege-roles.sql"))
	if err != nil {
		t.Fatal(err)
	}
	_, runtimeACL, ok := strings.Cut(string(acl), "\\else\n")
	runtimeACL, _, end := strings.Cut(runtimeACL, "\\endif")
	if !ok || !end {
		t.Fatal("runtime ACL section missing")
	}
	if _, err := admin.Pool.Exec(ctx, `CREATE ROLE ato_controller; CREATE ROLE ato_node;
		CREATE ROLE ato_migrator; BEGIN;`+runtimeACL+"COMMIT;", pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
}

func provisioningRole(t *testing.T, ctx context.Context, admin *Store, role string) *Store {
	t.Helper()
	config := admin.Pool.Config()
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := *admin
	store.Pool = pool
	return &store
}

func TestManagedRepositoryProvisionUnderControllerACL(t *testing.T) {
	admin, ctx := managedAuthorityFixture(t)
	applyProvisioningACL(t, ctx, admin)
	s := provisioningRole(t, ctx, admin, "ato_controller")
	node := ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}
	remote := "https://example.invalid/team/repo.git"
	owner := ports.PrincipalID("fixture")
	managed := ports.ManagedRepository{Owner: owner, Remote: remote, Alias: contract.ManagedRepoAlias(owner, remote)}
	request := ports.RequestIntent{Caller: ports.Caller{Principal: owner, Authority: ports.ClusterAuthority},
		Key: "managed-1", Operation: ports.OpRepositoryProvision, Digest: contract.SHA256([]byte(remote))}
	root := filepath.Join(t.TempDir(), string(managed.Alias))
	repo := ports.Repository{Alias: managed.Alias, Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}
	var calls atomic.Int32
	provision := func(context.Context) (ports.Repository, error) {
		calls.Add(1)
		return repo, nil
	}

	readerRequest := request
	readerRequest.Caller.Principal = "viewer"
	readerRepo := ports.ManagedRepository{Owner: "viewer", Remote: remote, Alias: contract.ManagedRepoAlias("viewer", remote)}
	if _, err := s.ProvisionRepository(ctx, readerRequest, node, readerRepo, provision); !record.Is(err, ports.ErrForbidden) || calls.Load() != 0 {
		t.Fatalf("read-only principal provisioned a repo: %v", err)
	}
	type result struct {
		receipt ports.RepositoryRegistration
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			receipt, err := s.ProvisionRepository(ctx, request, node, managed, provision)
			results <- result{receipt, err}
		}()
	}
	for range 2 {
		got := <-results
		if got.err != nil || got.receipt.Node != node || got.receipt.Alias != managed.Alias {
			t.Fatalf("provision receipt %+v: %v", got.receipt, got.err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("same key performed %d provisions", calls.Load())
	}
	changed := request
	changed.Digest = contract.SHA256([]byte("different inputs"))
	if _, err := s.ProvisionRepository(ctx, changed, node, managed, provision); !record.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("changed request returned %v", err)
	}
	bindManagedFixture(t, provisioningRole(t, ctx, admin, "ato_node"), ctx)
	mine, err := s.ManagedRepositoryGrants(ctx, owner)
	if err != nil || !mine[node.Node][managed.Alias] {
		t.Fatalf("owner lost grant after heartbeat: %v %v", mine, err)
	}
	other, err := s.ManagedRepositoryGrants(ctx, "viewer")
	if err != nil || len(other) != 0 {
		t.Fatalf("managed grant visible to another principal: %v %v", other, err)
	}
}
