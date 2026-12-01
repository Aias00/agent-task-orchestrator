package integrationtests

import (
	"fmt"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/projectsql"
	"github.com/jackc/pgx/v5"
)

func TestPostgresCollaborationComposition(t *testing.T) {
	pool, ctx := privatePostgres(t)
	node := postgres.NodeConfig{Capacity: 1, Repositories: []ports.RepoAlias{"demo"}, TokenSHA: contract.SHA256([]byte("fixture"))}
	nodes := map[ports.NodeID]postgres.NodeConfig{"edge": node}
	policy, err := contract.Encode(map[string]any{"nodes": map[ports.NodeID]any{"edge": map[string]any{
		"capacity": node.Capacity, "repositories": node.Repositories, "token_sha256": node.TokenSHA,
	}}})
	must(t, err)
	store := &postgres.Store{Pool: pool, Cluster: "fixture", Policy: policy, PolicySHA: contract.SHA256(policy),
		Nodes: nodes, Codec: contract.Codec{}}
	_, err = store.Initialize(ctx)
	must(t, err)
	for _, tc := range []struct {
		version int
		schema  string
	}{
		{0, ""},
		{1, projectsql.Schema},
		{2, projectsql.Schema + projectsql.TeamSchema},
	} {
		t.Run(fmt.Sprintf("from_%d", tc.version), func(t *testing.T) {
			_, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS ato_collaboration CASCADE")
			must(t, err)
			if tc.version != 0 {
				tx, err := pool.Begin(ctx)
				must(t, err)
				defer tx.Rollback(ctx)
				_, err = tx.Exec(ctx, "CREATE SCHEMA ato_collaboration; SET LOCAL search_path TO ato_collaboration, pg_catalog; "+tc.schema,
					pgx.QueryExecModeSimpleProtocol)
				must(t, err)
				_, err = tx.Exec(ctx, `INSERT INTO collab_meta(singleton, version, mode, authority, control_id, position)
					VALUES(1, $1, 'active', 'cluster', 'fixture', 9)`, tc.version)
				must(t, err)
				_, err = tx.Exec(ctx, "INSERT INTO collab_principals(id,kind,active) VALUES('fixture-user','human',1)")
				must(t, err)
				must(t, tx.Commit(ctx))
				_, err = store.OpenProjects(ctx, true)
				requireCode(t, err, ports.ErrUnsupportedVersion)
			}
			must(t, store.MigrateProjects(ctx))
			must(t, store.MigrateProjects(ctx))
			repo, err := store.OpenProjects(ctx, false)
			must(t, err)
			admin := application.ProjectIdentityAdmin{Repository: repo}
			caller := ports.Caller{Principal: "fixture-user", Authority: ports.ClusterAuthority, Origin: ports.OriginMCP}
			if tc.version == 0 {
				must(t, admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: caller.Principal, Kind: ports.HumanPrincipal, Active: true}))
			}
			app := &application.Projects{Repository: repo}
			ws, err := app.CreateWorkspace(ctx, caller, "fixture-workspace", "Fixture")
			must(t, err)
			project, err := app.CreateProject(ctx, caller, "fixture-project", ws.ID, "Fixture", []ports.RepoAlias{"demo"})
			must(t, err)
			must(t, repo.Read(ctx, func(tx ports.ProjectReadTx) error {
				if _, err := tx.WorkbenchRecords("draft", string(caller.Principal), "", 1); err != nil {
					return err
				}
				if _, err := tx.Resources(project.ID, "", 1); err != nil {
					return err
				}
				if _, err := tx.TeamResources(project.ID, ports.TeamSkill); err != nil {
					return err
				}
				if _, err := tx.ReadyDispatches(1); err != nil {
					return err
				}
				_, err := tx.VCSReceipts("", 1)
				return err
			}))
			var version, position int
			must(t, pool.QueryRow(ctx, "SELECT version, position FROM ato_collaboration.collab_meta WHERE singleton=1").Scan(&version, &position))
			if version != ports.ProjectSchemaVersion || tc.version != 0 && position != 9 {
				t.Fatalf("unexpected collaboration metadata after migration: version=%d position=%d", version, position)
			}
		})
	}
}
