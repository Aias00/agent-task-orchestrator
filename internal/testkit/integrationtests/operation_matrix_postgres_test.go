package integrationtests

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestOperationMatrixClusterMaintenance(t *testing.T) {
	for _, action := range []string{"init", "migrate", "configure"} {
		t.Run(action, func(t *testing.T) {
			pool, ctx := privatePostgres(t)
			t.Setenv("ATO_CLUSTER_MATRIX_DSN", pool.Config().ConnString())
			t.Setenv("ATO_CLUSTER_MATRIX_NODE", strings.Repeat("n", 32))
			t.Setenv("ATO_SERVER_TOKEN_MATRIX", strings.Repeat("p", 32))
			config := filepath.Join(t.TempDir(), "cluster.json")
			node := map[string]any{"url": "https://node.invalid", "token_env": "ATO_CLUSTER_MATRIX_NODE",
				"repositories": []string{"demo"}, "capacity": 1}
			doc := map[string]any{
				"cluster_id": "fixture", "dsn_env": "ATO_CLUSTER_MATRIX_DSN", "allowed_hosts": []string{"fixture.invalid"},
				"nodes": map[string]any{"edge": node}, "principals": map[string]any{
					"operator": map[string]any{"token_env": "ATO_SERVER_TOKEN_MATRIX", "scopes": []string{"read", "maintain"},
						"grants": map[string][]string{"edge": {"demo"}}},
				},
				"stdio_principal": "operator",
			}
			writeConfig := func() {
				t.Helper()
				must(t, os.WriteFile(config, []byte(jsonText(t, doc)), 0o600))
			}
			writeConfig()
			run := func(operation string, flags ...string) envelope.Result {
				t.Helper()
				var out, stderr bytes.Buffer
				opts := cli.Options{Out: &out, Err: &stderr}
				args := append([]string{"cluster", operation, "--config", config}, flags...)
				code := cli.Run(ctx, opts, args)
				response := decode[envelope.Result](t, out.Bytes())
				if (code == 0) != response.OK {
					t.Fatalf("%v exit %d: %s (%s)", args, code, &out, &stderr)
				}
				return response
			}
			requireReply(t, run("init"), "")
			var version, capacity int
			var policy string
			var draining bool
			snapshot := func() {
				t.Helper()
				must(t, pool.QueryRow(ctx, `SELECT version,policy_sha256,draining FROM ato_cluster.meta`).Scan(&version, &policy, &draining))
				must(t, pool.QueryRow(ctx, `SELECT capacity FROM ato_cluster.nodes WHERE node_id='edge'`).Scan(&capacity))
			}
			snapshot()
			initialPolicy := policy
			if version != ports.PGSchemaVersion || capacity != 1 || len(policy) != 64 || draining {
				t.Fatalf("unexpected initialized authority %d/%d/%s draining=%v", version, capacity, policy, draining)
			}
			switch action {
			case "init":
				requireReply(t, run("init"), "")
				node["capacity"] = 2
				writeConfig()
				requireReply(t, run("init"), ports.ErrBindingChanged)
				snapshot()
				if capacity != 1 || policy != initialPolicy {
					t.Fatal("initialization changed pinned policy")
				}
			case "migrate":
				// Simulate a previously initialized schema marker. Independent
				// storage fixtures exercise historical retained rows and DDL faults.
				_, err := pool.Exec(ctx, `UPDATE ato_cluster.meta SET version=$1`, ports.PGSchemaVersion-1)
				must(t, err)
				requireReply(t, run("migrate"), ports.ErrUsage)
				requireReply(t, run("migrate", "--confirm"), ports.ErrBusy)
				snapshot()
				if version != ports.PGSchemaVersion-1 || policy != initialPolicy || capacity != 1 || draining {
					t.Fatal("refused migration changed schema, policy, capacity, or drain state")
				}
				_, err = pool.Exec(ctx, `UPDATE ato_cluster.meta SET draining=true WHERE singleton`)
				must(t, err)
				requireReply(t, run("migrate", "--confirm"), "")
				snapshot()
				if version != ports.PGSchemaVersion || policy != initialPolicy || capacity != 1 || !draining {
					t.Fatal("migration failed to advance schema and retain policy, capacity, and drain state")
				}
				_, err = pool.Exec(ctx, `UPDATE ato_cluster.meta SET draining=false WHERE singleton`)
				must(t, err)
				requireReply(t, run("migrate", "--confirm"), "")
				snapshot()
				if version != ports.PGSchemaVersion || policy != initialPolicy || capacity != 1 || draining {
					t.Fatal("idempotent migration changed schema, policy, capacity, or drain state")
				}
			case "configure":
				node["capacity"] = 2
				writeConfig()
				requireReply(t, run("configure", "--expected-policy-sha256", initialPolicy), ports.ErrUsage)
				requireReply(t, run("configure", "--confirm", "--expected-policy-sha256", strings.Repeat("0", 64)), ports.ErrBindingChanged)
				snapshot()
				if capacity != 1 || policy != initialPolicy {
					t.Fatal("refused configure changed policy")
				}
				_, err := pool.Exec(ctx, `INSERT INTO ato_cluster.tasks
					(task_id,node_id,repo,base_commit,spec_sha256,raw_spec,frozen,local_task_id)
					VALUES($1,'edge','demo','base','digest','{}','{}',$1)`, taskOne)
				must(t, err)
				requireReply(t, run("configure", "--confirm", "--expected-policy-sha256", initialPolicy), ports.ErrBusy)
				_, err = pool.Exec(ctx, `UPDATE ato_cluster.tasks SET reserved=false,status='stopped' WHERE task_id=$1`, taskOne)
				must(t, err)
				requireReply(t, run("configure", "--confirm", "--expected-policy-sha256", initialPolicy), "")
				snapshot()
				var retained ports.TaskID
				must(t, pool.QueryRow(ctx, `SELECT local_task_id FROM ato_cluster.tasks WHERE task_id=$1`, taskOne).Scan(&retained))
				if capacity != 2 || policy == initialPolicy || retained != taskOne {
					t.Fatalf("policy CAS lost pinned task: %d/%s/%s", capacity, policy, retained)
				}
			}
		})
	}
}
