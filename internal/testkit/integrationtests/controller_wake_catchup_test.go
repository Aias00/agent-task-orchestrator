package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type catchupResult struct {
	Partial  bool                          `json:"partial"`
	Gaps     []presentation.ControllerGap  `json:"missing_sources"`
	Items    []presentation.ControllerItem `json:"items"`
	Pages    int                           `json:"action_item_pages"`
	Receipts *struct {
		Consumer     string `json:"consumer"`
		Acknowledged int64  `json:"acknowledged_cursor"`
		Count        int    `json:"count"`
		Pages        int    `json:"pages"`
		Last         *struct {
			ID     string `json:"receipt_id"`
			Cursor int64  `json:"cursor"`
		} `json:"last_observed"`
	} `json:"receipts"`
}

func catchupView(t *testing.T, reply envelope.Result) catchupResult {
	t.Helper()
	requireReply(t, reply, "")
	if bytes.Contains(reply.Data, []byte("fixture-private")) {
		t.Fatalf("private question leaked: %s", reply.Data)
	}
	return decode[catchupResult](t, reply.Data)
}

func TestControllerWakeCatchup(t *testing.T) {
	t.Run("embedded_read_only", testControllerEmbeddedReads)
	t.Run("embedded_standalone_question", testControllerStandaloneQuestion)
	t.Run("embedded_policy_revocation", testControllerPolicyRevocation)
	t.Run("uncertain_execution_retains_the_current_handling_record", func(t *testing.T) {
		f := newLocal(t)
		f.seed(t, taskOne, runOne, f.repo)
		f.claim(t, taskOne, runOne)
		fixtureSQL(t, f, "UPDATE tasks SET status='blocked',reason=? WHERE id=?", ports.ErrExecutionUnknown, taskOne)
		call := func(args ...string) envelope.Result { return actionItemsCLI(t, f.ctx, f.gw, args...) }
		check := func(state string) *ports.NoticeFollowThrough {
			t.Helper()
			view := catchupView(t, call("inbox", "--aggregate", "--controller"))
			if len(view.Items) != 1 || view.Items[0].Type != ports.ActionReconciliation || view.Items[0].State != state ||
				view.Items[0].ExecutionState != "needs_verification" || view.Items[0].FollowThrough == nil || view.Items[0].ID != string(runOne) {
				t.Fatalf("lost current reconciliation or claim: %+v", view.Items)
			}
			return view.Items[0].FollowThrough
		}
		initial := check("unclaimed")
		if initial.ReadAt != nil || initial.ClaimedAt != nil || initial.Reason != ports.ErrExecutionUnknown {
			t.Fatalf("inspection changed handling: %+v", initial)
		}
		for _, phase := range []struct{ action, state string }{{"claim", "claimed_waiting_progress"}, {"diagnose", "diagnosing"}} {
			requireReply(t, call("receipt-ack", string(taskOne), "--follow-through", phase.action, "--occurrence-id", initial.ID, "--request-id", "explicit-"+phase.action), "")
			got := check(phase.state)
			if got.ID != initial.ID || got.ClaimedAt == nil || phase.action == "diagnose" && got.ProgressAt == nil {
				t.Fatalf("lost handling receipt: %+v", got)
			}
		}
	})
	t.Run("standalone_occurrence_and_handling", func(t *testing.T) {
		f := newLocal(t)
		f.repo.Root = t.TempDir()
		f.repo.Key = ports.RepoKey(filepath.Join(f.repo.Root, ".git"))
		f.queries.Repos[f.repo.Alias] = f.repo
		f.seed(t, taskOne, runOne, f.repo)
		run := f.claim(t, taskOne, runOne)
		row, err := f.store.Task(f.ctx, taskOne)
		must(t, err)
		reason := ports.ErrorCode("WORKER_FAILED")
		_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, State: "blocked", Reason: &reason})
		must(t, err)
		call := func(args ...string) envelope.Result {
			return actionItemsCLI(t, f.ctx, f.gw, args...)
		}
		get := func() ports.NoticeFollowThrough {
			return wakeStatus(t, call("status", string(taskOne)))
		}
		initial := get()
		query := []string{"inbox", "--aggregate", "--controller"}
		// Exercise the actual command startup with only the pre-existing task ledger.
		t.Setenv("ATO_HOME", f.root)
		t.Setenv("ATO_REPO_ROOT", f.repo.Root)
		t.Setenv("ATO_REPO_ALIAS", string(f.repo.Alias))
		fromDisk := catchupView(t, actionItemsCLI(t, f.ctx, nil, query...))
		if len(fromDisk.Items) != 1 || fromDisk.Items[0].Occurrence != initial.ID {
			t.Fatalf("read-only startup missed local authority: %+v", fromDisk)
		}
		scoped := catchupView(t, actionItemsCLI(t, f.ctx, nil, append(query, "--repo", "@demo")...))
		if len(scoped.Items) != 1 || scoped.Items[0].Occurrence != initial.ID {
			t.Fatalf("read-only startup lost repository binding: %+v", scoped)
		}
		requireReply(t, actionItemsCLI(t, f.ctx, nil, append(query, "--repo", "@unknown")...), ports.ErrNotFound)
		for range 2 {
			view := catchupView(t, call(query...))
			if view.Receipts != nil || len(view.Items) != 1 || view.Items[0].Occurrence != initial.ID ||
				view.Items[0].State != "unclaimed" || !slices.Equal(view.Items[0].Inspect, []string{"ato", "status", string(taskOne)}) {
				t.Fatalf("pending standalone: %+v", view)
			}
		}
		if after := get(); after.ReadAt != nil || after.ClaimedAt != nil || after.State != ports.FollowPending {
			t.Fatalf("query handled notice: %+v", after)
		}
		requireReply(t, call("receipt-ack", string(taskOne), "--follow-through", "read", "--occurrence-id", initial.ID, "--request-id", "explicit-read"), "")
		if got := catchupView(t, call(query...)).Items[0]; got.State != "unclaimed" || got.FollowThrough.ReadAt == nil {
			t.Fatalf("read was confused with claim: %+v", got)
		}
		requireReply(t, call("receipt-ack", string(taskOne), "--follow-through", "claim", "--occurrence-id", initial.ID, "--request-id", "explicit-claim"), "")
		if got := catchupView(t, call(query...)).Items[0]; got.State != "claimed_waiting_progress" || got.FollowThrough.ProgressAt != nil {
			t.Fatalf("claim did not survive reconnection: %+v", got)
		}
		requireReply(t, call("inbox", "--controller"), ports.ErrUsage)
		requireReply(t, call(append(query, "--consumer", "observer")...), ports.ErrUsage)
		requireReply(t, call(append(query, "--cursor", "1")...), ports.ErrUsage)
	})

	t.Run("two_questions_across_snapshot_pages", func(t *testing.T) {
		f := newLocal(t)
		f.seed(t, taskOne, runOne, f.repo)
		for range 2 {
			_, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskOne, Kind: "question",
				Text: "fixture-private-text", Reason: "fixture"}, nil)
			must(t, err)
		}
		before := actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate")
		view := catchupView(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate", "--controller", "--limit", "1"))
		if view.Pages != 2 || len(view.Items) != 2 || view.Items[0].ID == view.Items[1].ID ||
			view.Items[0].State != "waiting_user" || view.Items[1].State != "waiting_user" {
			t.Fatalf("current questions: %+v", view)
		}
		after := actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate")
		if !bytes.Equal(before.Data, after.Data) {
			t.Fatalf("catchup changed questions: %s -> %s", before.Data, after.Data)
		}
	})

	t.Run("parent_reconnect", testControllerParentCatchup)
	t.Run("cluster_authorization_and_offline_member", testControllerClusterCatchup)
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres_controller_snapshot", testControllerPostgresCatchup)
	}
}

func blockedControllerWorkflow(t *testing.T, db *sqlite.Controller, repo ports.Repository, blockChild bool) ports.TaskID {
	t.Helper()
	ctx := t.Context()
	local, _, err := db.EmbeddedInventory(ctx)
	must(t, err)
	_, err = db.EmbeddedRepositories(ctx, local, &repo)
	must(t, err)
	base := strings.Repeat("a", 40)
	spec := map[string]any{"base_ref": base, "worker_contract": map[string]any{"acceptance": []string{}}}
	raw, err := contract.Encode(map[string]any{
		"base_commit": base, "repo_alias": "demo", "repo_root": "demo", "repo_key": "demo", "max_parallel": 1,
		"order": []string{"child"}, "integration_node_id": "local", "final_node_id": "local",
		"bindings": map[string]any{"local": map[string]any{"root": repo.Root, "key": repo.Key}},
		"parent":   spec, "nodes": []map[string]any{{"id": "child", "node_id": "local", "depends_on": []string{}, "spec": spec}},
	})
	must(t, err)
	p, err := db.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, raw)},
		Request: ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit,
			Key: "embedded-catchup", Digest: contract.SHA256(raw)},
	})
	must(t, err)
	lease, err := db.ClaimParent(ctx, "fixture-anchor", nil, time.Minute)
	must(t, err)
	if lease == nil {
		t.Fatal("missing embedded fixture lease")
	}
	blocked := p
	fields, err := record.Decode[record.Object](string(p.Document))
	must(t, err)
	must(t, fields.Set("status", "blocked"))
	if blockChild {
		// A member transition adds an actual consumer receipt to the response.
		nodes := record.Get[map[string]record.Object](fields, "nodes")
		must(t, nodes["child"].Set("state", "blocked"))
		must(t, nodes["child"].Set("error", "CHECKS_FAILED"))
		must(t, fields.Set("nodes", nodes))
	}
	blocked.Document, err = contract.Encode(fields)
	must(t, err)
	must(t, db.SaveTransition(ctx, ports.ParentTransition{Before: p, After: blocked, Lease: lease}))
	return p.Task.ID
}

func embeddedReadFixture(t *testing.T, expireHeartbeat bool) (string, func(*testing.T)) {
	t.Helper()
	root := isolated(t)
	ctx, layout := t.Context(), host.LayoutFromEnv()
	_, err := host.InitializeDesktop(ctx, layout)
	must(t, err)
	s, err := host.Bootstrap(ctx)
	must(t, err)
	t.Cleanup(func() { s.Close() })
	site, err := s.OpenLocalController(ctx)
	must(t, err)
	t.Cleanup(func() { site.Close() })
	db := s.Controller
	repo := ports.Repository{Alias: "demo", Root: filepath.Join(root, "repo"), Key: ports.RepoKey(filepath.Join(root, "repo", ".git"))}
	parentID := blockedControllerWorkflow(t, db, repo, false)
	path := filepath.Join(root, "sources.json")
	must(t, os.WriteFile(path, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", path)
	// Writable deployment startup would attempt recovery of this selection.
	workerDir := filepath.Join(layout.StateRoot, "worker-releases")
	must(t, os.MkdirAll(workerDir, 0700))
	selection := filepath.Join(workerDir, "state.json")
	pending := []byte(`{"active":{},"pending":{"id":"fixture","receipt":{"provider":"codex"}},"receipts":{}}`)
	must(t, os.WriteFile(selection, pending, 0600))
	// Keep one independent observer connection so data_version catches any
	// committed writes to the controller, even identical heartbeat payloads.
	monitor := openSQLite(t, db.Path)
	monitor.SetMaxOpenConns(1)
	type observation struct {
		version, received, ingress int64
		binding, heartbeat, state  string
	}
	snapshot := func() (o observation) {
		t.Helper()
		must(t, monitor.QueryRowContext(ctx, "PRAGMA data_version").Scan(&o.version))
		must(t, monitor.QueryRowContext(ctx, "SELECT instance,observation,receipt FROM nodes WHERE id='local'").Scan(&o.binding, &o.heartbeat, &o.received))
		must(t, monitor.QueryRowContext(ctx, "SELECT count(*) FROM lifecycle_ingress").Scan(&o.ingress))
		must(t, monitor.QueryRowContext(ctx, "SELECT state FROM workflows WHERE id=?", parentID).Scan(&o.state))
		return o
	}
	rootID := string(parentID)
	must(t, sqlite.WriteMigrationLinks(ctx, db.Path, map[string]map[ports.TaskID]ports.TaskID{"legacy": {taskOne: parentID}}))
	if expireHeartbeat {
		_, err := monitor.ExecContext(ctx, "UPDATE nodes SET receipt=0 WHERE id='local'")
		must(t, err)
	}
	before := snapshot()
	return rootID, func(t *testing.T) {
		t.Helper()
		if after := snapshot(); after != before {
			t.Fatal("inspection wrote the enrolled authority, node heartbeat, workflow or ingress")
		}
		data, err := os.ReadFile(selection)
		must(t, err)
		if !bytes.Equal(data, pending) {
			t.Fatal("inspection recovered worker maintenance")
		}
	}
}

func testControllerEmbeddedReads(t *testing.T) {
	rootID, checkReadOnly := embeddedReadFixture(t, false)
	ctx, parentID := t.Context(), ports.TaskID(rootID)
	args := []string{"inbox", "--aggregate", "--controller", "--parent-task-id", rootID, "--consumer", "reconnect"}
	for _, tc := range []struct {
		name  string
		query []string
	}{
		{"ordinary", args},
		{"cluster_alias", append([]string{"cluster"}, args...)},
		{"registry_local", append(slices.Clone(args), "--source", "desk")},
		{"registry_snapshot", []string{"inbox", "--aggregate", "--controller", "--source", "desk"}},
		{"migrated_parent", []string{"inbox", "--aggregate", "--controller", "--parent-task-id", "legacy:" + string(taskOne), "--consumer", "reconnect"}},
		{"registry_qualified", []string{"inbox", "--aggregate", "--controller", "--parent-task-id", "desk:" + rootID, "--consumer", "reconnect"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				got := catchupView(t, actionItemsCLI(t, ctx, nil, tc.query...))
				if len(got.Items) != 1 || got.Items[0].TaskID != parentID || got.Items[0].ParentID != nil ||
					got.Items[0].State != "unclaimed" || got.Items[0].FollowThrough == nil ||
					!ports.Equal(got.Items[0].FollowThrough.ParentID, &parentID) || len(got.Items[0].Inspect) != 3 {
					t.Fatalf("lost the workflow's own blocker: %+v", got.Items)
				}
				if tc.name != "registry_snapshot" && (got.Receipts == nil || got.Receipts.Consumer != "reconnect" || got.Receipts.Acknowledged != 0) {
					t.Fatalf("missing parent history: %+v", got)
				}
				checkReadOnly(t)
			}
		})
	}
}

// Populate a fresh standalone checkpoint without dispatching a worker.
func enrollControllerQuestion(t *testing.T, db *sqlite.Controller, binding ports.NodeBinding, spec ports.FrozenSpec, q ports.Question) {
	t.Helper()
	ctx, repo := t.Context(), spec.Repo
	raw, err := contract.Encode(map[string]any{"repo": repo.Alias})
	must(t, err)
	target := ports.TaskBinding{ID: q.TaskID, Repository: repo, Kind: ports.StandaloneTask, Node: &binding}
	a, err := db.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: target,
		Request: ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "fixture-question", Digest: contract.SHA256(raw)},
		Frozen: &ports.ClusterTask{Task: target, Spec: spec, RawSpec: raw,
			Placement: ports.Placement{Node: binding, Repo: repo.Alias, LocalTaskID: q.TaskID}}})
	must(t, err)
	lease, err := db.ClaimTaskByID(ctx, q.TaskID, "fixture-owner", time.Minute)
	must(t, err)
	if lease == nil {
		t.Fatal("missing fixture task lease")
	}
	doc, err := json.Marshal(map[string]any{
		"status": "waiting_input", "execution": map[string]any{"state": "idle", "verified": true, "run_id": q.RunID},
		"pending": []any{map[string]any{"kind": q.Kind, "request_id": q.ID, "occurrence": q.Occurrence}},
	})
	must(t, err)
	view := ports.StatusView{Task: ports.TaskSummary{Task: a.Task}, Document: doc}
	cmd := a.Command
	cmd.State, cmd.Result = ports.CommandAcknowledged, []byte(`{"ok":true}`)
	must(t, db.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: &cmd, Snapshot: &view}))
	must(t, db.ReleaseLease(ctx, *lease))
}

func testControllerStandaloneQuestion(t *testing.T) {
	requireGitIntegration(t)
	root := isolated(t)
	ctx, layout := t.Context(), host.LayoutFromEnv()
	_, err := host.InitializeDesktop(ctx, layout)
	must(t, err)
	s, err := host.Bootstrap(ctx)
	must(t, err)
	defer s.Close()
	site, err := s.OpenLocalController(ctx)
	must(t, err)
	defer site.Close()
	db, binding := s.Controller, site.Node.Binding
	repo := ports.Repository{Alias: "demo", Root: filepath.Join(root, "repo"), Key: ports.RepoKey(filepath.Join(root, "repo", ".git"))}
	_, err = db.EmbeddedRepositories(ctx, binding, &repo)
	must(t, err)
	git := initGitFixture(t, &localFixture{ctx: ctx, root: root, repo: repo})
	git(repo.Root, "commit", "--allow-empty", "-m", "catchup fixture")
	spec := fixtureWorkerSpec(ports.GitOID(git(repo.Root, "rev-parse", "HEAD")))
	spec.Repo, spec.Contract.CommitOnCompletion = repo, true
	local := ports.TaskBinding{ID: taskOne, Repository: repo, Kind: ports.StandaloneTask}
	wt, err := s.Queries.Git.Create(ctx, local, spec)
	must(t, err)
	_, err = s.Local.CreateTask(ctx, ports.TaskCreation{
		Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: local}, Spec: spec, Worktree: &wt,
			Origin: ports.SubmissionOrigin{Kind: "cluster_host_git"}},
		Run: &ports.RunPreparation{Task: local, RunID: runOne, Kind: ports.RunInitial, Frozen: spec},
	})
	must(t, err)
	q, err := s.Local.OpenQuestion(ctx, ports.Question{TaskID: taskOne, Kind: "question", Text: "fixture-private-question"}, nil)
	must(t, err)
	if q.Occurrence == nil || !ports.Equal(q.RunID, new(runOne)) {
		t.Fatalf("missing local occurrence: %+v", q)
	}
	enrollControllerQuestion(t, db, binding, spec, q)

	registry := filepath.Join(root, "sources.json")
	must(t, os.WriteFile(registry, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", registry)
	ledger, execution := openSQLite(t, db.Path), openSQLite(t, layout.TasksDB)
	ledger.SetMaxOpenConns(1)
	execution.SetMaxOpenConns(1)
	versions := func() (v [2]int) {
		t.Helper()
		must(t, ledger.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v[0]))
		must(t, execution.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v[1]))
		return v
	}
	args := []string{"inbox", "--aggregate", "--controller"}
	for _, tc := range []struct {
		name, source string
		args         []string
	}{
		{"ordinary", "", args},
		{"cluster_alias", "", append([]string{"cluster"}, args...)},
		{"registry_local", "desk", append(slices.Clone(args), "--source", "desk")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := versions()
			for range 2 {
				got := catchupView(t, actionItemsCLI(t, ctx, nil, tc.args...))
				if got.Partial || len(got.Items) != 1 || got.Items[0].State != "waiting_user" || got.Items[0].TaskID != q.TaskID ||
					got.Items[0].Occurrence != q.Occurrence.ID || got.Items[0].ID != string(q.ID) || got.Items[0].TaskSource != tc.source {
					t.Fatalf("unconfirmed live question: %+v", got)
				}
			}
			if versions() != before {
				t.Fatal("reconnecting changed controller or execution storage")
			}
		})
	}
	_, err = execution.ExecContext(ctx, "UPDATE tasks SET worktree_path=? WHERE id=?", filepath.Join(root, "foreign"), taskOne)
	must(t, err)
	got := catchupView(t, actionItemsCLI(t, ctx, nil, append(args, "--source", "desk")...))
	if !got.Partial || len(got.Items) != 1 || got.Items[0].State != "needs_verification" {
		t.Fatalf("unbound worktree verified a question: %+v", got)
	}
}

// The peer is entirely in process. Only its execution evidence is simulated.
// Enrollment, repository grants, snapshots and request sessions use SQLite.
type catchupPolicyPeer struct {
	ports.NodeRPC
	question ports.Question
	onInbox  func()
}

func (p *catchupPolicyPeer) Health(_ context.Context, b ports.NodeBinding) (ports.NodeObservation, error) {
	return ports.NodeObservation{Binding: b, Ready: true, Current: true}, nil
}

func (p *catchupPolicyPeer) Evidence(_ context.Context, _ ports.NodeBinding, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	switch q.Operation {
	case ports.OpDecisionReceipt:
		return ports.NodeEvidence{}, contract.Error(ports.ErrNotFound, nil)
	case ports.OpInbox:
		page := ports.Page[ports.Question]{Items: []ports.Question{p.question}, InboxTotal: new(int64(1))}
		if p.onInbox != nil {
			p.onInbox()
		}
		return ports.NodeEvidence{Inbox: &page}, nil
	default:
		return ports.NodeEvidence{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
}

type catchupPolicyQueries struct {
	cluster.Service
	afterSnapshot func()
}

func (q catchupPolicyQueries) ActionItems(ctx context.Context, c ports.Caller, req ports.ActionItemsRequest) (ports.ActionItemsPage, error) {
	view, err := q.Service.ActionItems(ctx, c, req)
	if err == nil && len(view.Items) > 0 && q.afterSnapshot != nil {
		q.afterSnapshot()
	}
	return view, err
}

func testControllerPolicyRevocation(t *testing.T) {
	for _, tc := range []struct {
		stage  string
		scoped bool
	}{
		{"during_node_read", false},
		{"after_snapshot", false},
		{"after_node_check", false},
		{"after_node_check", true},
		{"after_receipts_and_snapshot", true},
	} {
		name := tc.stage
		if tc.scoped {
			name = "registry_" + name
		}
		t.Run(name, func(t *testing.T) {
			ctx, root := t.Context(), isolated(t)
			_, err := host.InitializeDesktop(ctx, host.LayoutFromEnv())
			must(t, err)
			admin, err := host.Bootstrap(ctx)
			must(t, err)
			repo := ports.Repository{Alias: "demo", Root: filepath.Join(root, "peer"), Key: ports.RepoKey(filepath.Join(root, "peer", ".git"))}
			ref := ports.NodeBinding{Cluster: admin.Controller.Cluster, Node: "west", Instance: "catchup-west"}
			cfg := sqlite.EmbeddedPeer{ClusterNodeConfig: record.ClusterNodeConfig{Capacity: 2, Repositories: []ports.RepoAlias{repo.Alias},
				TokenSHA: contract.SHA256([]byte("synthetic-fixture"))}, URL: "https://peer.invalid", TokenEnv: "ATO_CATCHUP_FIXTURE_PEER",
				Grants: []ports.RepoAlias{repo.Alias}}
			t.Setenv(cfg.TokenEnv, "")
			must(t, admin.Controller.ConfigureEmbeddedPeers(ctx, admin.Controller.EmbeddedPolicyDigest(), map[ports.NodeID]sqlite.EmbeddedPeer{ref.Node: cfg}))
			// A committed enrollment change fences the handle which made it.
			must(t, admin.Close())
			writer, err := host.Bootstrap(ctx)
			must(t, err)
			defer writer.Close()
			db := writer.Controller
			now := time.Now().UTC()
			must(t, db.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: ref, Capacity: 2, Repositories: cfg.Repositories,
				Ready: true, Current: true, ObservedAt: &now}, []ports.Repository{repo}, cfg.TokenSHA))
			q := ports.Question{TaskID: taskOne, ID: "request-00000000000000000000000000000081", Kind: "question", RunID: new(runOne), Text: "fixture-private"}
			q.Occurrence = new(task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: q.TaskID, RunID: q.RunID, QuestionID: q.ID}))
			spec := fixtureWorkerSpec("0000000000000000000000000000000000000001")
			spec.Repo = repo
			enrollControllerQuestion(t, db, ref, spec, q)
			var parentID ports.TaskID
			if tc.stage == "after_receipts_and_snapshot" {
				parentID = blockedControllerWorkflow(t, db, repo, true)
			}
			reader, err := host.BootstrapControllerReads(ctx)
			must(t, err)
			defer reader.Close()
			gw := reader.Gateway
			peer := &catchupPolicyPeer{question: q}
			// Inject the peer into the pinned service below the desktop query projection.
			service := gw.Backend.Health.(cluster.Service)
			service.NodesRPC = peer
			queries := &catchupPolicyQueries{Service: service}
			gw.Backend.Queries = queries
			args := []string{"inbox", "--aggregate", "--controller"}
			if tc.scoped {
				registry := filepath.Join(root, "sources.json")
				must(t, os.WriteFile(registry, []byte(`{"local":"desk"}`), 0600))
				t.Setenv("ATO_SOURCES_FILE", registry)
				args = append(args, "--source", "desk")
			}
			if parentID != "" {
				args = append(args, "--parent-task-id", string(parentID), "--consumer", "reconnect")
			}
			query := func() envelope.Result {
				return cliReply(t, ctx, cli.Options{Gateway: gw, Host: reader}, args...)
			}
			before := catchupView(t, query())
			if parentID != "" {
				if before.Receipts == nil || before.Receipts.Consumer != "reconnect" || before.Receipts.Count == 0 ||
					len(before.Items) == 0 {
					t.Fatalf("expected a scoped workflow snapshot and receipt page: %+v, %d items", before.Receipts, len(before.Items))
				}
			} else if len(before.Items) != 1 || before.Items[0].Occurrence != q.Occurrence.ID || before.Items[0].State != "waiting_user" {
				t.Fatalf("expected a visible question before withdrawal: %+v", before)
			}
			revoke := func() {
				cfg.Grants = nil
				must(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), map[ports.NodeID]sqlite.EmbeddedPeer{ref.Node: cfg}))
			}
			switch tc.stage {
			case "during_node_read":
				peer.onInbox = revoke
			case "after_snapshot", "after_receipts_and_snapshot":
				queries.afterSnapshot = revoke
			case "after_node_check":
				// Withdraw after the operation-level check succeeds. The final
				// response check must still fence the entire assembled document.
				returned := false
				peer.onInbox = func() { returned = true }
				check := gw.Backend.CheckTaskSession
				gw.Backend.CheckTaskSession = func(ctx context.Context) error {
					err := check(ctx)
					if returned && err == nil {
						revoke()
					}
					return err
				}
			}
			reply := query()
			requireCode(t, reader.Controller.CheckSession(ctx), ports.ErrBindingChanged)
			requireReply(t, reply, ports.ErrStaleRequest)
			if reply.Error.TaskID != nil || len(reply.Data) > 0 && string(reply.Data) != "null" {
				t.Fatalf("withdrawn membership exposed a snapshot: %+v", reply)
			}
		})
	}
}

func testControllerParentCatchup(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false)
	configureUnifiedLocalParent(g)
	// Handling evidence is visible only to the original submitting principal.
	g.admission.Request.Caller, g.admission.Request.Key = auth.LocalCaller(), "controller-parent"
	owned, err := g.authority.CreateParent(g.ctx, g.admission)
	must(t, err)
	g.parentID = owned.Task.ID
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
		return actionableWorker("missing_evidence", "fixture evidence absent"), nil
	})
	g.tick(t)
	g.finish(t, "verify")
	first := g.tick(t)
	id := string(first.Task.ID)
	query := func(consumer string) catchupResult {
		t.Helper()
		return catchupView(t, actionItemsCLI(t, g.ctx, g.gw, "inbox", "--aggregate", "--controller",
			"--parent-task-id", id, "--consumer", consumer, "--limit", "1"))
	}
	initial := query("watch")
	if len(initial.Items) != 1 || initial.Receipts == nil || initial.Receipts.Last == nil || initial.Receipts.Acknowledged != 0 {
		t.Fatalf("initial catchup: %+v", initial)
	}
	initialPos := initial.Receipts.Last
	requireReply(t, actionItemsCLI(t, g.ctx, g.gw, "receipt-ack", id, "--consumer", "partial",
		"--receipt-id", initialPos.ID, "--cursor", strconv.FormatInt(initialPos.Cursor, 10), "--request-id", "ack-first"), "")
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "verify"}}))
	g.tick(t)
	run := g.launch(t, "verify").RunID
	g.finish(t, "verify")
	before := g.tick(t)
	if run == *initial.Items[0].RunID {
		t.Fatal("fixture reused first run")
	}
	catchup := query("watch")
	position := catchup.Receipts
	if position == nil || position.Pages < 2 || position.Count < 2 || position.Acknowledged != 0 ||
		len(catchup.Items) != 1 || catchup.Items[0].Occurrence == initial.Items[0].Occurrence ||
		!ports.Equal(catchup.Items[0].RunID, &run) || catchup.Items[0].FollowThrough.ReadAt != nil {
		t.Fatalf("replay crossed runs: %+v / %+v", catchup.Items, position)
	}
	retry := query("watch")
	if retry.Receipts.Count != position.Count || retry.Receipts.Last.ID != position.Last.ID || retry.Items[0].Occurrence != catchup.Items[0].Occurrence {
		t.Fatal("retry consumed a receipt or hid a pending occurrence")
	}
	partial := query("partial")
	if partial.Receipts.Acknowledged != initialPos.Cursor || partial.Receipts.Count != position.Count-initial.Receipts.Count ||
		partial.Receipts.Last.ID != position.Last.ID || partial.Items[0].Occurrence != catchup.Items[0].Occurrence {
		t.Fatalf("reconnect did not use the existing explicit ack: %+v", partial.Receipts)
	}
	after, err := g.authority.Parent(g.ctx, before.Task.ID)
	must(t, err)
	if !bytes.Equal(before.Document, after.Document) || before.Epoch != after.Epoch || !before.Updated.Equal(after.Updated) {
		t.Fatal("catchup changed parent checkpoint")
	}
	_, err = g.authority.AcknowledgeReceipt(g.ctx, auth.LocalCaller().Principal, ports.ReceiptAckRequest{ParentID: g.parentID,
		Key: "operator-ack", Consumer: "watch", ReceiptID: position.Last.ID, Cursor: position.Last.Cursor})
	must(t, err)
	empty := query("watch")
	if empty.Receipts.Count != 0 || empty.Receipts.Acknowledged != position.Last.Cursor ||
		len(empty.Items) != 1 || empty.Items[0].Occurrence != catchup.Items[0].Occurrence || empty.Items[0].FollowThrough.ReadAt != nil {
		t.Fatalf("empty history hid an active occurrence: %+v / %+v", empty.Items, empty.Receipts)
	}
	if other := query("independent"); other.Receipts.Count != position.Count || other.Receipts.Acknowledged != 0 {
		t.Fatalf("consumer isolation: %+v", other.Receipts)
	}
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	// Reopen the same synthetic facts with the repository outside ATO_HOME.
	for _, path := range []string{g.path, sqlite.ParentPath(g.path)} {
		_, err := openSQLite(t, path).ExecContext(g.ctx, "VACUUM INTO ?", filepath.Join(home, filepath.Base(path)))
		must(t, err)
	}
	t.Setenv("ATO_REPO_ROOT", g.repo.Root)
	t.Setenv("ATO_REPO_ALIAS", string(g.repo.Alias))
	byRepo := []string{"inbox", "--aggregate", "--controller", "--repo", "@" + string(g.repo.Alias), "--parent-task-id", id, "--consumer", "partial"}
	local := catchupView(t, actionItemsCLI(t, g.ctx, nil, byRepo...))
	if len(local.Items) != 1 || local.Items[0].Occurrence != catchup.Items[0].Occurrence || local.Receipts == nil || local.Receipts.Acknowledged != initialPos.Cursor {
		t.Fatalf("repository-scoped parent reconnect: %+v", local)
	}
	registry := filepath.Join(g.root, "sources.json")
	must(t, os.WriteFile(registry, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", registry)
	routed := catchupView(t, actionItemsCLI(t, g.ctx, g.gw, "inbox", "--aggregate", "--controller",
		"--parent-task-id", "desk:"+id, "--consumer", "partial", "--limit", "1"))
	if len(routed.Items) != 1 || routed.Items[0].TaskSource != "desk" || routed.Items[0].Inspect[2] != "desk:"+id ||
		routed.Items[0].Occurrence != catchup.Items[0].Occurrence || routed.Receipts.Count != partial.Receipts.Count {
		t.Fatalf("qualified controller lost binding: %+v / %+v", routed, routed.Receipts)
	}
}

func offlineControllerFixture(t *testing.T) (*sqlite.Controller, entrySurfaces, ports.ParentSnapshot, *ports.TaskLease) {
	t.Helper()
	ctx, root := t.Context(), isolated(t)
	path, config := filepath.Join(root, "fixture.db"), filepath.Join(root, "controller.json")
	const id ports.ClusterID = "wake-catchup"
	t.Setenv("ATO_SERVER_TOKEN_CATCHUP", fixturePrincipalToken)
	nodes, policyNodes := map[string]any{}, map[string]any{}
	grants := map[string][]string{"east": {"demo"}, "west": {"demo"}}
	repos := map[string]ports.Repository{}
	for alias := range grants {
		token := fixtureNodeToken + "-" + alias
		env := "ATO_CLUSTER_CATCHUP_" + strings.ToUpper(alias)
		t.Setenv(env, token)
		origin := offlineWakeEndpoint(t)
		nodes[alias] = map[string]any{"url": origin, "token_env": env, "repositories": grants[alias], "capacity": 2}
		policyNodes[alias] = map[string]any{"url": origin, "token_sha256": contract.SHA256([]byte(token)), "repositories": grants[alias], "capacity": 2}
		repos[alias] = ports.Repository{Alias: "demo", Root: filepath.Join(root, alias), Key: ports.RepoKey(filepath.Join(root, alias, ".git"))}
	}
	scopes := []string{"read"}
	cfg := map[string]any{"cluster_id": id, "sqlite_path": path, "allowed_hosts": []string{"fixture.invalid"}, "stdio_principal": "operator",
		"nodes": nodes, "principals": map[string]any{"operator": map[string]any{"token_env": "ATO_SERVER_TOKEN_CATCHUP", "grants": grants, "scopes": scopes}}}
	must(t, os.WriteFile(config, []byte(jsonText(t, cfg)), 0600))
	principal := map[string]any{"token_sha256": contract.SHA256([]byte(fixturePrincipalToken)), "grants": grants, "scopes": scopes}
	policy, err := contract.CanonicalJSON([]byte(jsonText(t, map[string]any{"nodes": policyNodes, "principals": map[string]any{"operator": principal}})))
	must(t, err)
	s := &sqlite.Controller{Path: path, Cluster: id, Policy: policy, Codec: contract.Codec{}}
	_, err = s.Initialize(ctx)
	must(t, err)
	must(t, s.Open(ctx))
	t.Cleanup(func() { s.Close() })
	now := time.Now().UTC()
	for alias, repo := range repos {
		node := ports.NodeBinding{Cluster: id, Node: ports.NodeID(alias), Instance: ports.InstanceID("catchup-" + alias)}
		must(t, s.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: node, Capacity: 2, ObservedAt: &now, Ready: true,
			Repositories: []ports.RepoAlias{repo.Alias}}, []ports.Repository{repo}, contract.SHA256([]byte(fixtureNodeToken+"-"+alias))))
	}
	p, err := s.CreateParent(ctx, actionParentAdmission(t, repos["east"], repos["west"]))
	must(t, err)
	lease, err := s.ClaimParent(ctx, "catchup-scheduler", nil, time.Minute)
	must(t, err)
	if lease == nil {
		t.Fatal("missing controller lease")
	}
	next := actionParentState(t, p, "request-00000000000000000000000000000041", "request-00000000000000000000000000000042")
	must(t, s.SaveTransition(ctx, ports.ParentTransition{Before: p, After: next, Lease: lease}))
	// Expire the heartbeat but keep the instance and protocol binding. Member
	// evidence can still attempt an RPC against the isolated endpoint.
	_, err = openSQLite(t, path).ExecContext(ctx, "UPDATE nodes SET receipt=0")
	must(t, err)
	return s, entrySurfaces{ctx: ctx, config: config, t: t}, next, lease
}

func testControllerClusterCatchup(t *testing.T) {
	s, client, p, lease := offlineControllerFixture(t)
	ctx, path := client.ctx, s.Path
	before, err := s.Parent(ctx, p.Task.ID)
	must(t, err)
	view := catchupView(t, client.cli("cluster", "inbox", "--aggregate", "--controller", "--parent-task-id", string(p.Task.ID),
		"--consumer", "stdio", "--limit", "1"))
	assertControllerClusterSnapshot(t, view, p)
	must(t, sqlite.WriteMigrationLinks(ctx, path, map[string]map[ports.TaskID]ports.TaskID{"archive": {taskOne: p.Task.ID}}))
	alias := catchupView(t, client.cli("cluster", "inbox", "--aggregate", "--controller", "--parent-task-id", "archive:"+string(taskOne), "--consumer", "stdio", "--limit", "1"))
	assertControllerClusterSnapshot(t, alias, p)
	if alias.Receipts.Acknowledged != view.Receipts.Acknowledged || alias.Receipts.Count != view.Receipts.Count {
		t.Fatalf("native and migrated receipt selectors diverged: %+v / %+v", alias.Receipts, view.Receipts)
	}
	requireReply(t, client.cli("cluster", "inbox", "--aggregate", "--controller", "--parent-task-id", "archive:"+string(taskTwo), "--consumer", "stdio"), ports.ErrNotFound)
	requireReply(t, client.cli("cluster", "inbox", "--aggregate", "--controller", "--node", "hidden"), ports.ErrNotFound)
	after, err := s.Parent(ctx, p.Task.ID)
	must(t, err)
	if !bytes.Equal(before.Document, after.Document) || before.Epoch != after.Epoch || !before.Updated.Equal(after.Updated) ||
		controllerFinal(t, ctx, s, p).ReadAt != nil {
		t.Fatal("inspection changed the controller")
	}
	t.Run("authorized_member_decision_reads", func(t *testing.T) {
		testControllerMemberDecisions(t, s, after, lease)
	})
}

type controllerQuestionNode struct {
	ports.NodeRPC
	open ports.Question
}

func (n controllerQuestionNode) Health(_ context.Context, b ports.NodeBinding) (ports.NodeObservation, error) {
	return ports.NodeObservation{Binding: b, Current: true, Ready: true}, nil
}

func (n controllerQuestionNode) ChildEvidence(_ context.Context, _ ports.NodeBinding, _ ports.ParentFence, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	switch req.Operation {
	case ports.OpDecisionReceipt:
		return ports.NodeEvidence{}, contract.Error(ports.ErrNotFound, nil)
	case ports.OpInbox:
		return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: []ports.Question{n.open}, InboxTotal: new(int64(1))}}, nil
	}
	return ports.NodeEvidence{}, contract.Error(ports.ErrUnsupportedCapability, nil)
}

func testControllerMemberDecisions(t *testing.T, s *sqlite.Controller, p ports.ParentSnapshot, lease *ports.TaskLease) {
	ctx := t.Context()
	child := p.Children[0]
	question := func(key ports.RequestID) ports.Question {
		o := task.BindDecision(ports.DecisionOccurrence{TaskID: child.Task.ID, Kind: ports.CommandAnswer, RunID: child.RunID,
			Generation: &child.Generation, QuestionID: key})
		return ports.Question{TaskID: child.Task.ID, RunID: child.RunID, ID: key, Text: "fixture-private-question", Occurrence: &o}
	}
	closed := question("request-00000000000000000000000000000041")
	open := question("request-00000000000000000000000000000044")
	// Simulate a settled answer made durable before the scheduler refreshes
	// its question checkpoint. The read+human principal does not own the DAG.
	ledger := openSQLite(t, s.Path)
	payload := jsonText(t, map[string]any{"data": map[string]any{"Task": map[string]any{"ID": child.Task.ID},
		"Detail": map[string]any{"decision": task.NewDecision(*closed.Occurrence, auth.LocalCaller(), float64(time.Now().Unix()))}}})
	_, err := ledger.ExecContext(ctx, `INSERT INTO workflow_commands(id,workflow_id,operation,principal,arguments,state,result)
		VALUES(?,?,'answer','operator','{}','acknowledged',?)`, "command-00000000000000000000000000000041", p.Task.ID, payload)
	must(t, err)
	_, err = ledger.ExecContext(ctx, "UPDATE nodes SET receipt=? WHERE id='east'", time.Now().UnixNano())
	must(t, err)
	service := cluster.Service{Authority: s, Index: s, NodesRPC: controllerQuestionNode{open: open}, RPCTimeout: time.Second,
		Auth: cluster.Grants{Authority: s, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{auth.LocalCaller().Principal: {
			Scopes:       map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true},
			Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"east": {"demo": true}, "west": {"demo": true}},
		}}}}
	gw := host.NewClusterGateway(service, auth.Config{}.InsightPricing, nil)
	opts := cli.Options{Host: &host.Services{Controller: s, Gateway: gw}, Gateway: gw}
	for _, state := range []string{"waiting_input", "running"} {
		fields, err := record.Decode[record.Object](string(p.Document))
		must(t, err)
		members := record.Get[map[string]record.Object](fields, "nodes")
		member := members[child.Task.ChildName]
		now := time.Now().UTC()
		obs := ports.ActionObservation{RunID: child.RunID, Generation: &child.Generation, ObservedAt: &now,
			Questions: []ports.RequestID{closed.ID, open.ID}, QuestionOccurrences: map[ports.RequestID]ports.DecisionOccurrence{
				closed.ID: *closed.Occurrence, open.ID: *open.Occurrence}}
		must(t, member.Set("state", state))
		must(t, member.Set("action_items", obs))
		must(t, fields.Set("nodes", members))
		next := p
		next.Document, err = contract.Encode(fields)
		must(t, err)
		must(t, s.SaveTransition(ctx, ports.ParentTransition{Before: p, After: next, Lease: lease}))
		p, err = s.Parent(ctx, p.Task.ID)
		must(t, err)
		snapshot := catchupView(t, cliReply(t, ctx, opts, "inbox", "--aggregate", "--controller", "--parent-task-id", string(p.Task.ID), "--limit", "1"))
		found := 0
		for _, item := range snapshot.Items {
			if item.FollowThrough != nil {
				t.Fatal("owner-only evidence returned to another reader")
			}
			if item.Type == ports.ActionQuestion {
				found++
				if item.Occurrence != open.Occurrence.ID || item.State != "waiting_user" {
					t.Fatalf("state %s: stale question returned: %+v", state, item)
				}
			}
		}
		if found != 1 {
			t.Fatalf("state %s: lost independently open question: %+v", state, snapshot)
		}
	}
}

func testControllerPostgresCatchup(t *testing.T) {
	const id ports.ClusterID = "controller-catchup"
	east, west := ports.Repository{Alias: "demo", Root: "/fixture/east", Key: "/fixture/east/.git"},
		ports.Repository{Alias: "demo", Root: "/fixture/west", Key: "/fixture/west/.git"}
	f := newActionItemsAuthority(t, id, map[ports.NodeID]string{"east": "https://east.invalid", "west": "https://west.invalid"},
		map[ports.NodeID]string{"east": fixtureNodeToken, "west": fixtureNodeToken + "-west"}, map[ports.NodeBinding][]ports.Repository{
			{Cluster: id, Node: "east", Instance: "catchup-east"}: {east},
			{Cluster: id, Node: "west", Instance: "catchup-west"}: {west},
		})
	p := f.parent(east, west, "request-00000000000000000000000000000041", "request-00000000000000000000000000000042")
	f.offline()
	before := f.snapshot()
	view := catchupView(t, actionItemsCLI(t, f.ctx, nil, "cluster", "inbox", "--aggregate", "--controller", "--config", f.config,
		"--parent-task-id", string(p.Task.ID), "--consumer", "stdio", "--limit", "1"))
	assertControllerClusterSnapshot(t, view, p)
	if f.snapshot() != before {
		t.Fatal("controller catchup changed the cluster authority")
	}
}

func assertControllerClusterSnapshot(t *testing.T, view catchupResult, p ports.ParentSnapshot) {
	t.Helper()
	if view.Pages != 2 || len(view.Items) != 2 || view.Receipts == nil || !view.Partial || len(view.Gaps) == 0 {
		t.Fatalf("missing partial authority evidence: %+v", view)
	}
	for _, item := range view.Items {
		switch item.TaskID {
		case p.Children[0].Task.ID:
			if item.State != "needs_verification" || item.Freshness == "current" {
				t.Fatalf("unavailable question promoted: %+v", item)
			}
		case p.Final.Task.ID:
			if item.State != "unclaimed" || item.FollowThrough == nil || item.FollowThrough.ReadAt != nil ||
				!ports.Equal(item.RunID, new(runTwo)) || !ports.Equal(item.Generation, new(ports.Generation(1))) {
				t.Fatalf("final occurrence lost its current binding: %+v", item)
			}
		default:
			t.Fatalf("unexpected controller member: %+v", item)
		}
	}
}
