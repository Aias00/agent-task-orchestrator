package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type actionItemsAuthority struct {
	ctx       context.Context
	authority cluster.ServiceAuthority
	index     cluster.ParentIndex
	config    string
	insert    func(ports.TaskID, ports.NodeID, ports.RepoAlias, string, map[string]any)
	parent    func(ports.Repository, ports.Repository, string, string) ports.ParentSnapshot
	snapshot  func() string
	expire    func(ports.TaskID)
	offline   func()
}

func newActionItemsAuthority(t *testing.T, usePG bool, id ports.ClusterID, addresses, tokens map[ports.NodeID]string, repos map[ports.NodeBinding][]ports.Repository) actionItemsAuthority {
	t.Helper()
	if !usePG {
		return newActionItemsMemory(t, id, repos)
	}
	pool, ctx := privatePostgres(t)
	t.Setenv("ATO_CLUSTER_ACTION_ITEMS_DSN", pool.Config().ConnString())
	t.Setenv("ATO_SERVER_TOKEN_ACTION_ITEMS", fixturePrincipalToken)
	config := filepath.Join(t.TempDir(), "controller.json")
	nodeConfig := map[ports.NodeID]postgres.NodeConfig{}
	nodeFile := map[ports.NodeID]map[string]any{}
	grantFile := map[ports.NodeID][]ports.RepoAlias{}
	for node, rs := range repos {
		env := "ATO_CLUSTER_ACTION_ITEMS_" + strings.ToUpper(string(node.Node))
		t.Setenv(env, tokens[node.Node])
		var aliases []ports.RepoAlias
		for _, repo := range rs {
			aliases = append(aliases, repo.Alias)
		}
		nodeConfig[node.Node] = postgres.NodeConfig{Capacity: 4, Repositories: aliases, TokenSHA: contract.SHA256([]byte(tokens[node.Node]))}
		nodeFile[node.Node] = map[string]any{"url": addresses[node.Node], "token_env": env, "repositories": aliases, "capacity": 4}
		grantFile[node.Node] = aliases
	}
	f := map[string]any{"cluster_id": id, "dsn_env": "ATO_CLUSTER_ACTION_ITEMS_DSN", "allowed_hosts": []string{"fixture.invalid"},
		"stdio_principal": "operator", "nodes": nodeFile, "principals": map[string]any{
			"operator": map[string]any{"token_env": "ATO_SERVER_TOKEN_ACTION_ITEMS", "scopes": []string{"read"}, "grants": grantFile},
		}}
	must(t, os.WriteFile(config, []byte(jsonText(t, f)), 0o600))
	requireReply(t, actionItemsCLI(t, ctx, nil, "cluster", "init", "--config", config), "")
	store := &postgres.Store{Pool: pool, Cluster: id, Codec: contract.Codec{}, Nodes: nodeConfig}
	must(t, pool.QueryRow(ctx, `SELECT policy,policy_sha256 FROM ato_cluster.meta`).Scan(&store.Policy, &store.PolicySHA))
	now := time.Now().UTC()
	for node, rs := range repos {
		cfg := nodeConfig[node.Node]
		must(t, store.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: node, Capacity: cfg.Capacity, ObservedAt: &now,
			Repositories: cfg.Repositories}, rs, cfg.TokenSHA))
	}
	return actionItemsAuthority{ctx: ctx, authority: store, index: store, config: config,
		insert: func(id ports.TaskID, node ports.NodeID, repo ports.RepoAlias, state string, snapshot map[string]any) {
			t.Helper()
			spec := json.RawMessage(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
			var doc *string
			if snapshot != nil {
				value := jsonText(t, snapshot)
				doc = &value
			}
			_, err := pool.Exec(ctx, `INSERT INTO ato_cluster.tasks(task_id,node_id,repo,base_commit,spec_sha256,raw_spec,frozen,
				local_task_id,status,snapshot,observed_at) VALUES($1,$2,$3,$4,$5,'{}',jsonb_build_object('document',$6::jsonb),$1,$7,$8::jsonb,
				CASE WHEN $8::jsonb IS NOT NULL THEN clock_timestamp() END)
				ON CONFLICT(task_id) DO UPDATE SET status=excluded.status,snapshot=excluded.snapshot,observed_at=excluded.observed_at`, id, node, repo,
				"0000000000000000000000000000000000000001", contract.SHA256(spec), string(spec), state, doc)
			must(t, err)
		},
		parent: func(east, west ports.Repository, question, stale string) ports.ParentSnapshot {
			p, err := store.CreateParent(ctx, actionParentAdmission(t, east, west))
			must(t, err)
			lease, err := store.ClaimParent(ctx, "fixture-controller", &p.Task.ID, time.Minute)
			must(t, err)
			if lease == nil {
				t.Fatal("fixture parent lease unavailable")
			}
			next := actionParentState(t, p, question, stale)
			must(t, store.SaveTransition(ctx, ports.ParentTransition{Before: p, After: next, Lease: lease}))
			return next
		},
		snapshot: func() string {
			t.Helper()
			var digest string
			must(t, pool.QueryRow(ctx, `SELECT md5(jsonb_build_array(
				(SELECT jsonb_agg(to_jsonb(t) ORDER BY task_id) FROM ato_cluster.tasks t),
				(SELECT jsonb_agg(to_jsonb(w) ORDER BY id) FROM ato_cluster.workflows w),
				(SELECT jsonb_agg(to_jsonb(n) ORDER BY node_id) FROM ato_cluster.nodes n),
				(SELECT count(*) FROM ato_cluster.commands), (SELECT count(*) FROM ato_cluster.workflow_commands),
				(SELECT count(*) FROM ato_cluster.requests), (SELECT count(*) FROM ato_cluster.workflow_slots))::text)`).Scan(&digest))
			return digest
		},
		expire: func(id ports.TaskID) {
			_, err := pool.Exec(ctx, `UPDATE ato_cluster.tasks SET observed_at=clock_timestamp()-interval '2 minutes' WHERE task_id=$1`, id)
			must(t, err)
		},
		offline: func() {
			_, err := pool.Exec(ctx, `UPDATE ato_cluster.nodes SET heartbeat=NULL`)
			must(t, err)
		},
	}
}

type actionItemsMemory struct {
	cluster.ServiceAuthority
	tasks  map[ports.TaskID]ports.ClusterTask
	parent ports.ParentSnapshot
	nodes  []ports.NodeObservation
}

func (a *actionItemsMemory) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return a.nodes, nil
}
func (a *actionItemsMemory) PendingCommand(context.Context, ports.TaskID) (*ports.CommandRecord, error) {
	return nil, nil
}
func (a *actionItemsMemory) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if row, found := a.tasks[id]; found {
		return row, nil
	}
	return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
}
func (a *actionItemsMemory) ClusterTasks(_ context.Context, req ports.ListRequest) ([]ports.ClusterTask, error) {
	var rows []ports.ClusterTask
	for _, row := range a.tasks {
		if (req.Repo == nil || *req.Repo == row.Placement.Repo) && (req.Node == nil || *req.Node == row.Placement.Node.Node) &&
			(req.Cursor == nil || row.Task.ID > *req.Cursor) {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b ports.ClusterTask) int { return strings.Compare(string(a.Task.ID), string(b.Task.ID)) })
	return rows[:min(*req.Limit, len(rows))], nil
}
func (a *actionItemsMemory) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if id == a.parent.Task.ID {
		return a.parent, nil
	}
	return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
}
func (a *actionItemsMemory) ParentIDs(_ context.Context, cursor *ports.TaskID, _ int) ([]ports.TaskID, error) {
	if a.parent.Task.ID != "" && (cursor == nil || a.parent.Task.ID > *cursor) {
		return []ports.TaskID{a.parent.Task.ID}, nil
	}
	return nil, nil
}
func (*actionItemsMemory) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, nil
}

func newActionItemsMemory(t *testing.T, clusterID ports.ClusterID, repos map[ports.NodeBinding][]ports.Repository) actionItemsAuthority {
	t.Helper()
	a := &actionItemsMemory{tasks: map[ports.TaskID]ports.ClusterTask{}}
	nodes := map[ports.NodeID]ports.NodeBinding{}
	for b, rs := range repos {
		node := ports.NodeObservation{Binding: b, Current: true, Ready: true}
		for _, repo := range rs {
			node.Repositories = append(node.Repositories, repo.Alias)
		}
		a.nodes = append(a.nodes, node)
		nodes[b.Node] = b
	}
	return actionItemsAuthority{ctx: t.Context(), authority: a, index: a,
		insert: func(id ports.TaskID, node ports.NodeID, repo ports.RepoAlias, state string, snapshot map[string]any) {
			now := time.Now().UTC()
			b := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: ports.Repository{Alias: repo}}
			row := ports.ClusterTask{Task: b, Placement: ports.Placement{Node: nodes[node], Repo: repo, LocalTaskID: id},
				Desired: "run", Status: ports.TaskState(state)}
			if snapshot != nil {
				row.Snapshot = &ports.StatusView{Document: json.RawMessage(jsonText(t, snapshot))}
				row.ObservedAt = &now
			}
			a.tasks[id] = row
		},
		parent: func(east, west ports.Repository, question, stale string) ports.ParentSnapshot {
			p, err := record.ParentForCreate(contract.Codec{}, actionParentAdmission(t, east, west),
				"task-00000000000000000000000000000099", "cluster", clusterID)
			must(t, err)
			state := actionParentState(t, p.ParentSnapshot, question, stale)
			p, err = record.DecodeParent(p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, string(state.Document), false, 0, record.Now())
			must(t, err)
			a.parent = p.ParentSnapshot
			return a.parent
		},
		snapshot: func() string {
			return jsonText(t, []any{a.tasks, a.parent, a.nodes})
		},
		expire: func(id ports.TaskID) {
			row, ok := a.tasks[id]
			if !ok {
				t.Fatal(fmt.Errorf("unknown fixture task %q", id))
			}
			at := time.Now().Add(-2 * time.Minute)
			row.ObservedAt = &at
			a.tasks[id] = row
		},
		offline: func() {
			for i := range a.nodes {
				a.nodes[i].Current = false
			}
		},
	}
}
