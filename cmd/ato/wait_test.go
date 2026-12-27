package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

const traceFixtureIngressID = "ingress-00000000000000000000000000000001"

func TestWaitUsesReadOnlyStartup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeLocal(t.Context(), layout.TasksDB))
	parentDB := sqlite.ParentPath(layout.TasksDB)
	requireNoError(t, sqlite.InitializeParents(t.Context(), layout.TasksDB))
	base := ports.GitOID("0000000000000000000000000000000000000001")
	spec := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	binding := createWaitTask(t, layout, root, ports.FrozenSpec{Document: spec, Digest: contract.SHA256(spec), Base: base})
	id := binding.ID
	parent := createWaitParent(t, layout, root, base, spec)

	taskSnapshot := waitLedgerSnapshot(t, layout.TasksDB, "sqlite_schema", "tasks", "events")
	parentSnapshot := waitLedgerSnapshot(t, parentDB, "sqlite_schema", "workflows", "workflow_tasks")
	beforeTasks, beforeParents := taskSnapshot(), parentSnapshot()
	if len(beforeTasks.Rows["tasks"]) != 1 || len(beforeParents.Rows["workflows"]) != 1 || beforeParents.HasLifecycle {
		t.Fatalf("unexpected fixture rows or lifecycle table: %+v, %+v", beforeTasks, beforeParents)
	}
	// The request ledger and parent lifecycle schema are absent in this fixture.
	exe, err := os.Executable()
	requireNoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "--ato-cli-fixture", "wait", string(id), string(parent.Task.ID), "--all", "--until", "queued", "--timeout", "2s")
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("wait failed: %v: %s", err, raw)
	}
	var reply envelope.Result
	requireNoError(t, json.Unmarshal(raw, &reply))
	var result host.WaitTasksResult
	requireNoError(t, json.Unmarshal(reply.Data, &result))
	want := []host.WaitTaskSnapshot{{TaskID: id, State: "queued"}, {TaskID: parent.Task.ID, State: "queued"}}
	if !reply.OK || result.TimedOut || !reflect.DeepEqual(result.Matched, want) {
		t.Fatalf("wait result = %s", raw)
	}
	if after := taskSnapshot(); !reflect.DeepEqual(after, beforeTasks) {
		t.Fatalf("wait changed task ledger: before %+v, after %+v", beforeTasks, after)
	}
	if after := parentSnapshot(); !reflect.DeepEqual(after, beforeParents) {
		t.Fatalf("wait changed parent ledger: before %+v, after %+v", beforeParents, after)
	}
	if _, err := os.Stat(layout.RequestsDB); !os.IsNotExist(err) {
		t.Fatalf("expected no request ledger after wait, stat returned %v", err)
	}

	services, err := host.BootstrapReadOnly(t.Context())
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, services.Close()) })
	writer := archiveDB(t, layout.TasksDB)
	queries := &waitCommitQueries{TaskQueries: services.Gateway.Backend.Queries, commit: func(ctx context.Context) error {
		_, err := writer.ExecContext(ctx, `UPDATE tasks SET status='completed',revision=revision+1 WHERE id=?`, id)
		return err
	}}
	services.Gateway.Backend.Queries = queries
	// Use the CLI's read-only bootstrap and automatic wake source, with a
	// fallback poll longer than the entire wait to isolate the commit signal.
	result, err = services.WaitForTasks(t.Context(), auth.LocalCaller(), host.WaitTasksRequest{
		TaskIDs: []ports.TaskID{id}, Timeout: 2 * time.Second, PollInterval: 5 * time.Second,
	})
	requireNoError(t, err)
	if result.TimedOut || !reflect.DeepEqual(result.Matched, []host.WaitTaskSnapshot{{TaskID: id, State: "completed"}}) {
		t.Fatalf("wait did not observe the live commit before the fallback status poll: %+v", result)
	}
}

type waitCommitQueries struct {
	ports.TaskQueries
	commit func(context.Context) error
}

func (q *waitCommitQueries) Status(ctx context.Context, caller ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	view, err := q.TaskQueries.Status(ctx, caller, req)
	if err == nil && q.commit != nil {
		err = q.commit(ctx)
		q.commit = nil
	}
	return view, err
}

func createWaitTask(t *testing.T, layout host.Layout, root string, spec ports.FrozenSpec) ports.TaskBinding {
	t.Helper()
	store, err := sqlite.OpenLocal(t.Context(), layout.TasksDB, contract.Codec{}, "local", false)
	requireNoError(t, err)
	defer func() { requireNoError(t, store.Close()) }()
	binding := ports.TaskBinding{
		ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask,
		Repository: ports.Repository{Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))},
	}
	_, err = store.CreateTask(t.Context(), ports.TaskCreation{
		Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec},
	})
	requireNoError(t, err)
	return binding
}

func createWaitParent(t *testing.T, layout host.Layout, root string, base ports.GitOID, spec ports.JSONDocument) ports.ParentSnapshot {
	t.Helper()
	parents, err := sqlite.OpenParents(t.Context(), layout.TasksDB, contract.Codec{}, false)
	requireNoError(t, err)
	defer func() { requireNoError(t, parents.Close()) }()
	parent, err := parents.CreateParent(t.Context(), ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, ports.JSONDocument(fmt.Sprintf(
			`{"repo_root":%q,"repo_key":%q,"base_commit":%q,"max_parallel":1,"order":["child"],"parent":%s,"nodes":[{"id":"child","depends_on":[],"spec":%s}]}`,
			root, filepath.Join(root, ".git"), base, spec, spec)))},
		Request: ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "wait-fixture", Digest: "fixture-digest"},
	})
	requireNoError(t, err)
	return parent
}

func TestLegacyParentTraceUsesReadOnlyStartup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeLocal(t.Context(), layout.TasksDB))
	requireNoError(t, sqlite.InitializeParents(t.Context(), layout.TasksDB))
	parent := createWaitParent(t, layout, root, "0000000000000000000000000000000000000001",
		ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`))

	snapshot := waitLedgerSnapshot(t, sqlite.ParentPath(layout.TasksDB), "sqlite_schema", "workflows", "workflow_tasks")
	before := snapshot()
	if before.HasLifecycle {
		t.Fatal("fixture already has a parent lifecycle table")
	}
	exe, err := os.Executable()
	requireNoError(t, err)
	for _, args := range [][]string{nil, {"--source", "dag"}} {
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"--ato-cli-fixture", "trace", string(parent.Task.ID)}, args...)...)
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("parent trace %v failed: %v: %s", args, err, raw)
		}
		var reply envelope.Result
		requireNoError(t, json.Unmarshal(raw, &reply))
		var view ports.LifecycleView
		requireNoError(t, json.Unmarshal(reply.Data, &view))
		dag := view.Sources["dag"]
		if !reply.OK || view.TaskID != parent.Task.ID || view.Kind != ports.ParentTask || view.State != string(parent.Status) ||
			len(view.Members) != len(parent.Children)+1 || len(view.Sources) != 1 ||
			dag.Entries == nil || len(dag.Entries) != 0 || dag.Next != nil {
			t.Fatalf("unexpected parent trace %v: %s", args, raw)
		}
		if after := snapshot(); !reflect.DeepEqual(after, before) {
			t.Fatalf("parent trace %v changed the ledger: before %+v, after %+v", args, before, after)
		}
	}
}

func TestFilteredTraceUsesReadOnlyStartup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeLocal(t.Context(), layout.TasksDB))
	requireNoError(t, sqlite.InitializeParents(t.Context(), layout.TasksDB))
	requireNoError(t, sqlite.InitializeRequests(t.Context(), layout.RequestsDB))
	archiveSQL(t, archiveDB(t, layout.RequestsDB), `DROP TABLE lifecycle_ingress`)
	spec := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	binding := createWaitTask(t, layout, root, ports.FrozenSpec{
		Document: spec, Digest: contract.SHA256(spec), Base: "0000000000000000000000000000000000000001",
	})
	writer := archiveDB(t, layout.TasksDB)
	for _, kind := range []string{"fixture_kept", "fixture_ignored", "fixture_kept"} {
		archiveSQL(t, writer, `INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,?,'{}',1)`, binding.ID, kind)
	}

	taskSnapshot := waitLedgerSnapshot(t, layout.TasksDB, "sqlite_schema", "tasks", "events")
	parentSnapshot := waitLedgerSnapshot(t, sqlite.ParentPath(layout.TasksDB), "sqlite_schema", "workflows", "workflow_tasks")
	requestSnapshot := waitLedgerSnapshot(t, layout.RequestsDB, "sqlite_schema", "requests")
	beforeTasks, beforeParents, beforeRequests := taskSnapshot(), parentSnapshot(), requestSnapshot()
	if beforeParents.HasLifecycle || beforeRequests.HasLifecycle {
		t.Fatal("fixture already has lifecycle tables")
	}
	trace := func(args ...string) (envelope.Result, int) {
		t.Helper()
		return runTraceFixture(t, append([]string{string(binding.ID)}, args...)...)
	}
	reply, code := trace("--event-kind", "fixture_kept")
	if code != envelope.ExitCode(ports.ErrUnsupportedCapability) || reply.Error == nil || reply.Error.Code != ports.ErrUnsupportedCapability {
		t.Fatalf("read-only trace without cursor keys: exit %d, %+v", code, reply.Error)
	}
	for _, suffix := range []string{".timeline-key", ".timeline-cursor-key"} {
		if _, err := os.Stat(layout.TasksDB + suffix); !os.IsNotExist(err) {
			t.Fatalf("read-only trace created a key or could not stat it: %v", err)
		}
	}
	reply, code = trace()
	if code != 0 || !reply.OK {
		t.Fatalf("legacy trace: exit %d, %+v", code, reply.Error)
	}
	reply, code = trace("--source", "ingress")
	if code != 0 || !reply.OK {
		t.Fatalf("legacy ingress history: exit %d, %+v", code, reply.Error)
	}
	var history ports.LifecycleView
	requireNoError(t, json.Unmarshal(reply.Data, &history))
	if history.TaskID != binding.ID || len(history.Ingress) != 0 || history.IngressNext != nil {
		t.Fatalf("expected empty legacy ingress history, got %s", reply.Data)
	}
	reply, code = runTraceFixture(t, "--ingress", traceFixtureIngressID)
	if code != envelope.ExitCode(ports.ErrNotFound) || reply.Error == nil || reply.Error.Code != ports.ErrNotFound {
		t.Fatalf("legacy exact ingress lookup: exit %d, %+v", code, reply.Error)
	}
	if !reflect.DeepEqual(taskSnapshot(), beforeTasks) || !reflect.DeepEqual(parentSnapshot(), beforeParents) ||
		!reflect.DeepEqual(requestSnapshot(), beforeRequests) {
		t.Fatal("trace startup changed a ledger schema, version, or row")
	}

	// An older instance signed its cursors with the source key.
	legacyKey := bytes.Repeat([]byte{0x42}, 32)
	requireNoError(t, os.WriteFile(layout.TasksDB+".timeline-key", legacyKey, 0600))
	services, err := host.Bootstrap(t.Context())
	requireNoError(t, err)
	requireNoError(t, services.Close())
	for _, suffix := range []string{".timeline-key", ".timeline-cursor-key"} {
		key, err := os.ReadFile(layout.TasksDB + suffix)
		requireNoError(t, err)
		if !bytes.Equal(key, legacyKey) {
			t.Fatalf("writable startup changed the legacy key for %s", suffix)
		}
	}
	beforeTasks, beforeParents, beforeRequests = taskSnapshot(), parentSnapshot(), requestSnapshot()

	reply, code = trace("--event-kind", "fixture_kept", "--limit", "1")
	if code != 0 || !reply.OK {
		t.Fatalf("first filtered trace: exit %d, %+v", code, reply.Error)
	}
	var first ports.TimelinePage
	requireNoError(t, json.Unmarshal(reply.Data, &first))
	if len(first.Events) != 1 || first.Events[0].Kind != "fixture_kept" || first.NextCursor == nil {
		t.Fatalf("unexpected first filtered page: %s", reply.Data)
	}
	reply, code = trace("--event-kind=fixture_kept", "--page-cursor", *first.NextCursor)
	if code != 0 || !reply.OK {
		t.Fatalf("filtered trace continuation: exit %d, %+v", code, reply.Error)
	}
	var second ports.TimelinePage
	requireNoError(t, json.Unmarshal(reply.Data, &second))
	if len(second.Events) != 1 || second.Events[0].Kind != "fixture_kept" || second.Events[0].ID <= first.Events[0].ID ||
		second.HighWatermark != first.HighWatermark || second.CheckpointCursor == nil {
		t.Fatalf("unexpected filtered continuation: %s", reply.Data)
	}
	reply, code = trace("--event-kind", "bad token")
	if code != envelope.ExitCode(ports.ErrUsage) || reply.Error == nil || reply.Error.Code != ports.ErrUsage {
		t.Fatalf("invalid trace filter: exit %d, %+v", code, reply.Error)
	}
	if !reflect.DeepEqual(taskSnapshot(), beforeTasks) || !reflect.DeepEqual(parentSnapshot(), beforeParents) ||
		!reflect.DeepEqual(requestSnapshot(), beforeRequests) {
		t.Fatal("filtered trace changed a ledger schema, version, or row")
	}
}

func TestTraceRejectsInsecureIngressLedger(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hasTasks bool
	}{
		{name: "normal history", hasTasks: true},
		{name: "ingress-only fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ATO_HOME", root)
			layout := host.LayoutFromEnv()
			requireNoError(t, sqlite.InitializeRequests(t.Context(), layout.RequestsDB))
			args := []string{"--ingress", traceFixtureIngressID}
			if tc.hasTasks {
				requireNoError(t, sqlite.InitializeLocal(t.Context(), layout.TasksDB))
				spec := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
				binding := createWaitTask(t, layout, root, ports.FrozenSpec{
					Document: spec, Digest: contract.SHA256(spec), Base: "0000000000000000000000000000000000000001",
				})
				args = []string{string(binding.ID), "--source", "ingress"}
			}
			requireNoError(t, os.Chmod(layout.RequestsDB, 0620))
			reply, code := runTraceFixture(t, args...)
			if code != envelope.ExitCode(ports.ErrForbidden) || reply.Error == nil || reply.Error.Code != ports.ErrForbidden || string(reply.Data) != "null" {
				t.Fatalf("insecure ingress: exit %d, reply %+v", code, reply)
			}
		})
	}
}

func runTraceFixture(t *testing.T, args ...string) (envelope.Result, int) {
	t.Helper()
	exe, err := os.Executable()
	requireNoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, append([]string{"--ato-cli-fixture", "trace"}, args...)...)
	raw, err := cmd.Output()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	var reply envelope.Result
	requireNoError(t, json.Unmarshal(raw, &reply))
	return reply, code
}

type waitLedgerState struct {
	UserVersion, DataVersion int
	HasLifecycle             bool
	Rows                     map[string][][]any
}

func waitLedgerSnapshot(t *testing.T, path string, tables ...string) func() waitLedgerState {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, db.Close()) })
	ctx := t.Context()
	conn, err := db.Conn(ctx)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, conn.Close()) })
	return func() waitLedgerState {
		t.Helper()
		state := waitLedgerState{Rows: map[string][][]any{}}
		// data_version is meaningful across reads on the same connection.
		requireNoError(t, conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&state.UserVersion))
		requireNoError(t, conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&state.DataVersion))
		requireNoError(t, conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name IN ('lifecycle_parent','lifecycle_ingress'))`).Scan(&state.HasLifecycle))
		for _, table := range tables {
			rows, err := conn.QueryContext(ctx, `SELECT * FROM `+table+` ORDER BY rowid`)
			requireNoError(t, err)
			columns, err := rows.Columns()
			requireNoError(t, err)
			for rows.Next() {
				values, dest := make([]any, len(columns)), make([]any, len(columns))
				for i := range values {
					dest[i] = &values[i]
				}
				requireNoError(t, rows.Scan(dest...))
				state.Rows[table] = append(state.Rows[table], values)
			}
			requireNoError(t, rows.Err())
			requireNoError(t, rows.Close())
		}
		return state
	}
}
