package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func testWakeDesktopOrigin(t *testing.T) {
	requireGitIntegration(t)
	root := isolated(t)
	bindDecisionSession(t)
	tool := filepath.Join(root, "offline-worker")
	must(t, os.WriteFile(tool, []byte(syntheticCodex(workerOld)), 0700))
	t.Setenv("ATO_CODEX_BIN", tool)
	t.Setenv("ATO_QUEUE_BIN", filepath.Join(root, "absent"))
	t.Setenv("ATO_SOURCES_FILE", "")
	t.Setenv("ATO_TASK_SOURCES_FILE", "")
	ctx, layout := t.Context(), host.LayoutFromEnv()
	_, err := host.InitializeDesktop(ctx, layout)
	must(t, err)
	s, err := host.Bootstrap(ctx)
	must(t, err)
	defer s.Close()
	site, err := s.OpenLocalController(ctx)
	must(t, err)
	db, binding := s.Controller, site.Node.Binding
	must(t, site.Close())
	repo := ports.Repository{Alias: "demo", Root: filepath.Join(root, "repo"), Key: ports.RepoKey(filepath.Join(root, "repo", ".git"))}
	_, err = db.EmbeddedRepositories(ctx, binding, &repo)
	must(t, err)
	execution := &localFixture{ctx: ctx, root: root, repo: repo, store: s.Local}
	git := initGitFixture(t, execution)
	git(repo.Root, "commit", "--allow-empty", "-m", "wake fixture")
	spec := fixtureWorkerSpec(ports.GitOID(git(repo.Root, "rev-parse", "HEAD")))
	spec.Repo, spec.Contract.CommitOnCompletion = repo, true
	caller := auth.LocalCaller()
	caller.Authority = ports.ClusterAuthority
	admit := func(t *testing.T, id, after ports.TaskID, retry *ports.RetrySource) ports.AdmissionReceipt {
		t.Helper()
		target := ports.TaskBinding{ID: id, Repository: repo, Kind: ports.StandaloneTask, Node: &binding}
		raw, err := contract.Encode(map[string]any{"repo": repo.Alias})
		must(t, err)
		a, err := db.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: target, After: after, RetryFrom: retry,
			BusinessOrigin: "codex", SubmissionTarget: new(fixtureNotificationCodex),
			Request: ports.RequestIntent{Caller: caller, Operation: ports.OpSubmit, Key: ports.RequestKey(id), Digest: contract.SHA256(raw)},
			Frozen: &ports.ClusterTask{Task: target, Spec: spec, RawSpec: raw,
				Placement: ports.Placement{Node: binding, Repo: repo.Alias, LocalTaskID: id}}})
		must(t, err)
		return a
	}
	// Commit a run-bound blocker on the enrolled authority, without a worker.
	block := func(t *testing.T, id ports.TaskID, run ports.RunID) {
		t.Helper()
		a := admit(t, id, "", nil)
		lease, err := db.ClaimTaskByID(ctx, id, "wake-fixture", time.Minute)
		must(t, err)
		if lease == nil {
			t.Fatal("missing fixture lease")
		}
		doc, err := contract.Encode(map[string]any{"status": "blocked", "reason": "WORKER_BLOCKED",
			"execution": map[string]any{"state": "idle", "verified": true, "stop_requested": false, "run_id": run}})
		must(t, err)
		view := ports.StatusView{Task: ports.TaskSummary{Task: a.Task}, Document: doc}
		a.Command.State, a.Command.Result = ports.CommandAcknowledged, []byte(`{"ok":true}`)
		must(t, db.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: &a.Command, Snapshot: &view}))
		must(t, db.ReleaseLease(ctx, *lease))
	}
	block(t, taskOne, runOne)
	admit(t, taskTwo, taskOne, nil)
	_, err = db.RecordTaskHistory(ctx, caller.Principal, ports.TaskHistoryRequest{Task: taskOne, Action: ports.HistoryArchive, Reason: "fixture archive"})
	must(t, err)

	owner := auth.LocalCaller()
	sender := s.Gateway.Backend.Notification.(application.BoardNotifications)
	begin := func(t *testing.T, route string, run ports.RunID) ports.BoardNotice {
		t.Helper()
		pending, err := sender.Pending(ctx, owner, route)
		must(t, err)
		if len(pending) != 1 || pending[0].Kind != ports.BoardNoticeBlocked || !ports.Equal(pending[0].RunID, &run) {
			t.Fatalf("missing blocked run on the submission route: %+v", pending)
		}
		intent, err := sender.Begin(ctx, owner, ports.ChannelCodex, route, pending[0].ID)
		must(t, err)
		return intent
	}
	route := contract.SubmissionRouteID(taskOne)
	intent := begin(t, route, runOne)

	ordinary := func(t *testing.T, id ports.TaskID) envelope.Result {
		t.Helper()
		res := actionItemsCLI(t, ctx, s.Gateway, "status", string(id))
		requireReply(t, res, "")
		return res
	}
	monitor, ledger := openSQLite(t, db.Path), openSQLite(t, layout.TasksDB)
	monitor.SetMaxOpenConns(1)
	ledger.SetMaxOpenConns(1)
	snapshot := func(t *testing.T) (v [4]int64) {
		t.Helper()
		must(t, monitor.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v[0]))
		must(t, monitor.QueryRowContext(ctx, "SELECT receipt FROM nodes WHERE id='local'").Scan(&v[1]))
		must(t, monitor.QueryRowContext(ctx, "SELECT count(*) FROM lifecycle_ingress").Scan(&v[2]))
		must(t, ledger.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v[3]))
		return v
	}
	check := func(t *testing.T, state ports.NoticeState) {
		t.Helper()
		normal := ordinary(t, taskOne)
		expected := decode[struct {
			Intervention *ports.InterventionNotice `json:"intervention_notice"`
		}](t, normal.Data).Intervention
		if expected == nil || len(expected.Deliveries) != 1 || expected.Deliveries[0].Destination != "origin_codex" ||
			expected.Deliveries[0].State != state || !ports.Equal(expected.RunID, new(runOne)) ||
			state == ports.NoticeUnknown && expected.Deliveries[0].Reason != "DELIVERY_UNCONFIRMED" {
			t.Fatalf("ordinary status lost the origin receipt: %+v", expected)
		}
		// A writable host would also recover this pending worker selection.
		dir := filepath.Join(layout.StateRoot, "worker-releases")
		must(t, os.MkdirAll(dir, 0700))
		selection := filepath.Join(dir, "state.json")
		pending := []byte(`{"active":{},"pending":{"id":"fixture","receipt":{"provider":"codex"}},"receipts":{}}`)
		must(t, os.WriteFile(selection, pending, 0600))
		defer os.Remove(selection)
		before := snapshot(t)
		for _, args := range [][]string{{"status", string(taskOne)}, {"cluster", "status", "--task-id", string(taskOne)}} {
			for range 2 {
				preflight := wakeReadCLI(t, append(args, "--controller-wake")...)
				got := decode[struct {
					Intervention *ports.InterventionNotice      `json:"intervention_notice"`
					Wake         ports.ControllerWakeDiagnostic `json:"controller_wake"`
				}](t, preflight.Data)
				if !reflect.DeepEqual(got.Intervention, expected) || bytes.Contains(preflight.Data, []byte("NO_ORIGIN_DESTINATION")) ||
					got.Wake.Reachability != ports.ControllerProbeUnavailable || bytes.Contains(preflight.Data, []byte(fixtureNotificationCodex)) ||
					bytes.Contains(preflight.Data, []byte(observerFixtureReceipt)) {
					t.Errorf("%v lost or disclosed the bound delivery: %+v (%s)", args, got.Intervention, got.Wake.Reachability)
				}
				for _, row := range wakeRows(t, preflight) {
					if row.ReadAt != nil || row.ClaimedAt != nil || row.ProgressAt != nil {
						t.Fatal("preflight fabricated a handling receipt")
					}
				}
				saved, err := os.ReadFile(selection)
				must(t, err)
				if snapshot(t) != before || !bytes.Equal(saved, pending) {
					t.Fatal("preflight changed maintenance, heartbeat, ingress or a ledger")
				}
			}
		}
	}
	t.Run("unconfirmed", func(t *testing.T) { check(t, ports.NoticeUnknown) })
	uncertain, err := sender.Store.BoardNotice(ctx, route, intent.ID)
	must(t, err)
	if uncertain.State != ports.BoardNoticeUncertain || uncertain.Attempt != intent.Attempt || uncertain.Receipt != "" {
		t.Fatal("preflight retried or settled an unconfirmed attempt")
	}
	_, err = sender.Confirm(ctx, owner, ports.ChannelCodex, route, intent.ID, intent.Attempt, observerFixtureReceipt)
	must(t, err)
	t.Run("confirmed", func(t *testing.T) { check(t, ports.NoticeSent) })
	t.Run("local_links", func(t *testing.T) {
		// A local replacement requires a settled run in this instance's
		// execution ledger as well as the controller checkpoint.
		execution.seed(t, taskOne, runOne, repo)
		identity, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
		must(t, err)
		run, err := s.Local.ClaimRun(ctx, ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: identity})
		must(t, err)
		task, err := s.Local.Task(ctx, taskOne)
		must(t, err)
		reason := ports.ErrorCode("WORKER_BLOCKED")
		_, err = s.Local.SettleRun(ctx, ports.RunOutcome{Run: run.Binding, ExpectedRevision: task.Revision, State: "blocked", Reason: &reason})
		must(t, err)
		const replacement ports.TaskID = "task-00000000000000000000000000000003"
		admit(t, replacement, "", &ports.RetrySource{Task: taskOne, Run: runOne})
		for _, tc := range []struct {
			id    ports.TaskID
			field string
		}{{taskOne, "history"}, {taskOne, "retry_lineage"}, {replacement, "retry_lineage"}, {taskTwo, "followup"}} {
			id, field := tc.id, tc.field
			normal := decode[map[string]json.RawMessage](t, ordinary(t, id).Data)
			got := decode[map[string]json.RawMessage](t, wakeReadCLI(t, "status", string(id), "--controller-wake").Data)
			if len(normal[field]) == 0 || !bytes.Equal(got[field], normal[field]) {
				t.Errorf("preflight changed %s: %s -> %s", field, normal[field], got[field])
			}
		}
	})
	checkHidden := func(t *testing.T) {
		t.Helper()
		reply := wakeReadCLI(t, "cluster", "status", "--task-id", string(taskOne), "--controller-wake")
		if bytes.Contains(reply.Data, []byte("origin_codex")) || bytes.Contains(reply.Data, []byte(fixtureNotificationCodex)) ||
			bytes.Contains(reply.Data, []byte(observerFixtureReceipt)) {
			t.Fatal("unavailable route still disclosed an origin receipt")
		}
	}
	// Change the synthetic route owner while retaining the same event and receipt.
	_, err = monitor.ExecContext(ctx, "UPDATE notification_routes SET owner='fixture-other' WHERE id=?", route)
	must(t, err)
	t.Run("foreign_owner", checkHidden)
	_, err = monitor.ExecContext(ctx, "UPDATE notification_routes SET owner=? WHERE id=?", owner.Principal, route)
	must(t, err)
	must(t, sender.Revoke(ctx, owner, route))
	t.Run("revoked", checkHidden)

	for _, entry := range []string{"status", "cluster"} {
		t.Run("revoke_during_"+entry, func(t *testing.T) {
			task, err := contract.NewID("task")
			must(t, err)
			run, err := contract.NewID("run")
			must(t, err)
			id := ports.TaskID(task)
			block(t, id, ports.RunID(run))
			route := contract.SubmissionRouteID(id)
			intent := begin(t, route, ports.RunID(run))
			args := []string{"status", task, "--controller-wake"}
			if entry == "cluster" {
				args = []string{"cluster", "status", "--task-id", task, "--controller-wake"}
			}
			reader, err := host.BootstrapControllerReads(ctx)
			must(t, err)
			defer reader.Close()
			opts := cli.Options{Host: reader, Gateway: reader.Gateway}
			// Revoke after the gateway projects the receipt, before the first
			// origin lookup. The controller policy itself stays current.
			lookup := reader.Gateway.Backend.SubmissionOrigin
			revoked := false
			reader.Gateway.Backend.SubmissionOrigin = func(ctx context.Context, b ports.TaskBinding) (ports.SubmissionOrigin, error) {
				if !revoked {
					must(t, sender.Revoke(ctx, owner, route))
					revoked = true
				}
				return lookup(ctx, b)
			}
			reply := cliReply(t, ctx, opts, args...)
			if !revoked || !reader.Gateway.ResponseCurrent(ctx) {
				t.Fatal("expected a route-only revocation during preflight")
			}
			requireReply(t, reply, ports.ErrStaleRequest)
			if string(reply.Data) != "null" || reply.IngressID != "" {
				t.Fatal("revoked preflight retained private status or wrote ingress")
			}
			after, err := sender.Store.BoardNotice(ctx, route, intent.ID)
			must(t, err)
			if after.State != ports.BoardNoticeUncertain || after.Attempt != intent.Attempt || after.Receipt != "" {
				t.Fatal("revoked read changed an unconfirmed delivery")
			}
		})
	}
}

func testWakeLegacyReadOnly(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	run := f.claim(t, taskOne, runOne)
	task, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	reason := ports.ErrorCode("WORKER_FAILED")
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: task.Revision, State: "blocked", Reason: &reason})
	must(t, err)
	t.Setenv("ATO_HOME", t.TempDir())
	t.Setenv("ATO_CODEX_BIN", filepath.Join(f.root, "absent"))
	t.Setenv("ATO_QUEUE_BIN", filepath.Join(f.root, "absent"))
	layout := host.LayoutFromEnv()
	must(t, os.MkdirAll(layout.StateRoot, 0700))
	_, err = openSQLite(t, f.path).ExecContext(f.ctx, "VACUUM INTO ?", layout.TasksDB)
	must(t, err)
	// The missing request store must remain absent. Observe the existing
	// execution database from an independent connection across both reads.
	monitor := openSQLite(t, layout.TasksDB)
	monitor.SetMaxOpenConns(1)
	version := func() (v int64) {
		must(t, monitor.QueryRowContext(f.ctx, "PRAGMA data_version").Scan(&v))
		return v
	}
	before := version()
	for range 2 {
		row := wakeStatus(t, wakeReadCLI(t, "status", string(taskOne), "--controller-wake"))
		if !ports.Equal(row.RunID, new(runOne)) || row.Reason != reason || row.ReadAt != nil {
			t.Fatalf("lost the legacy controller binding: %+v", row)
		}
	}
	if version() != before {
		t.Fatal("preflight changed the legacy task database")
	}
	for _, path := range []string{layout.RequestsDB, sqlite.ParentPath(layout.TasksDB)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("preflight initialized a missing sidecar: %v", err)
		}
	}
}

func testWakeMemberCheckpoint(t *testing.T) {
	f := newLocal(t)
	db, initial := seedParentFrom(t, f, []string{"child"},
		json.RawMessage(`[{"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}]`),
		auth.LocalCaller(), ports.SubmissionOrigin{})
	trust := host.LocalTrust{Parents: db, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.app.Authorization, f.queries.Auth = trust, trust, trust
	f.queries.Parent = &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: db, Auth: trust}}
	root := initial.Task.ID
	child, final := initial.Children[0], initial.Final
	// Freeze two distinct parent-authorized blockers before either has a run.
	update := func(before ports.ParentSnapshot, generation int) ports.ParentSnapshot {
		t.Helper()
		checkpoint := parentCheckpoint(t, before.Document)
		checkpoint["status"] = "blocked"
		nodes := checkpoint["nodes"].(map[string]any)
		for _, c := range []ports.ChildSnapshot{child, final} {
			n := nodes[c.Task.ChildName].(map[string]any)
			n["state"], n["state_at"], n["error"] = "blocked", record.Now(), "LAUNCH_FAILED"
			if c.Task.ID == final.Task.ID {
				n["state"], n["error"] = "integration_conflict", "INTEGRATION_CONFLICT"
				manifest := ports.JSONDocument(`{"conflict":{"previous_head":"fixture-head","commit":"fixture-incoming"}}`)
				bound := c
				bound.Generation, bound.State, bound.Manifest = ports.Generation(generation), "integration_conflict", &ports.IntegrationManifest{Document: manifest}
				key := record.ConflictKey(root, bound)
				n["manifest"] = manifest
				n["conflict_repairs"] = map[string]record.ConflictRepair{
					key: {Key: key, Epoch: before.Epoch, Owner: before.Task.Owner, Spec: before.Definition.Digest,
						Manifest: contract.SHA256(manifest), State: "needs_input", Reason: "REPAIR_PROTECTED_CHECKS_UNSUPPORTED"},
				}
			}
			n["generation"] = generation
		}
		after := before
		var err error
		after.Document, err = json.Marshal(checkpoint)
		must(t, err)
		must(t, db.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
		p, err := db.Parent(f.ctx, root)
		must(t, err)
		return p
	}
	status := func(member ...string) envelope.Result {
		return actionItemsCLI(t, f.ctx, f.gw, append([]string{"status", string(root)}, member...)...)
	}
	check := func(p ports.ParentSnapshot, c ports.ChildSnapshot) ports.NoticeFollowThrough {
		t.Helper()
		var expected *ports.NoticeFollowThrough
		for _, row := range wakeRows(t, status()) {
			if row.Current && row.TaskID == c.Task.ID {
				expected = &row
			}
		}
		if expected == nil || expected.RunID != nil || !ports.Equal(expected.Generation, &c.Generation) || !ports.Equal(expected.Epoch, &p.Epoch) {
			t.Fatalf("missing current parent checkpoint for %s: %+v", c.Task.ChildName, expected)
		}
		member := status("--child-task-id", string(c.Task.ID))
		if c.Task.Kind == ports.FinalTask {
			view := decode[struct {
				Repair *ports.ConflictRepairEvidence `json:"conflict_repair"`
			}](t, member.Data)
			if view.Repair == nil || view.Repair.Reason != "REPAIR_PROTECTED_CHECKS_UNSUPPORTED" {
				t.Fatalf("lost final conflict repair evidence for generation %d: %+v", c.Generation, view.Repair)
			}
		}
		rows := wakeRows(t, member)
		if len(rows) != 1 || rows[0].ID != expected.ID || rows[0].Responsible != expected.Responsible || rows[0].State != expected.State ||
			!ports.Equal(rows[0].ParentID, &root) || rows[0].RunID != nil || !ports.Equal(rows[0].Generation, &c.Generation) ||
			!ports.Equal(rows[0].Epoch, &p.Epoch) || presentation.ControllerWake(rows[0]).Stage != presentation.ControllerWake(*expected).Stage {
			t.Fatalf("member handling escaped its checkpoint: %+v / %+v", rows, expected)
		}
		return rows[0]
	}
	p := update(initial, 0)
	first := check(p, p.Children[0])
	check(p, p.Final)
	// A previous execution can still be visible while a replacement waits
	// for admission. It supplies neither the run nor the handling receipts.
	f.seed(t, child.Task.ID, runOne, f.repo)
	f.seed(t, final.Task.ID, runTwo, f.repo)
	next := update(p, 1)
	// Each old receipt differs from the current final checkpoint in just
	// one binding field. All remain in root history after the rebuild.
	currentEpoch := next.Epoch + 1
	old := make(map[string]ports.NoticeFollowThrough)
	binding := ports.ExecutionBinding{TaskID: next.Final.Task.ID, Generation: &next.Final.Generation}
	for field, row := range map[string]ports.NoticeFollowThrough{
		"a": {ExecutionBinding: ports.ExecutionBinding{TaskID: binding.TaskID, RunID: new(runTwo), Generation: binding.Generation}, Epoch: &currentEpoch},
		"b": {ExecutionBinding: ports.ExecutionBinding{TaskID: binding.TaskID, Generation: &p.Final.Generation}, Epoch: &currentEpoch},
		"c": {ExecutionBinding: binding, Epoch: &p.Epoch},
	} {
		row.ID, row.ParentID, row.ReadAt = strings.Repeat(field, 64), &root, new(time.Now().UTC())
		old[row.ID] = row
	}
	raw, err := json.Marshal(old)
	must(t, err)
	_, err = openSQLite(t, sqlite.ParentPath(f.path)).ExecContext(f.ctx, `UPDATE workflows
		SET state_json=json_set(state_json,'$.receipt_outbox.go_parent_follow_through',json(?)), control_epoch=?
		WHERE id=?`, string(raw), currentEpoch, root)
	must(t, err)
	next, err = db.Parent(f.ctx, root)
	must(t, err)
	count := 0
	for _, row := range wakeRows(t, status()) {
		if _, ok := old[row.ID]; ok && !row.Current {
			count++
		}
	}
	if count != len(old) {
		t.Fatalf("fixture lost historical receipts: %d/%d", count, len(old))
	}
	current := check(next, next.Children[0])
	if current.ID == first.ID || current.ReadAt != nil || current.ClaimedAt != nil {
		t.Fatalf("handling leaked across generations: %+v", current)
	}
	check(next, next.Final)
}

func testWakeStoredClocks(t *testing.T) {
	for _, kind := range []string{"failure", "watchdog"} {
		t.Run(kind, func(t *testing.T) {
			f := newLocal(t)
			f.seed(t, taskOne, runOne, f.repo)
			run := f.claim(t, taskOne, runOne)
			task, err := f.store.Task(f.ctx, taskOne)
			must(t, err)
			key := "failure:" + string(taskOne) + ":" + string(runOne)
			now := time.Now().UTC()
			if kind == "failure" {
				reason := ports.ErrorCode("WORKER_FAILED")
				_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: task.Revision, State: "blocked", Reason: &reason})
				must(t, err)
				fixtureSQL(t, f, "UPDATE runs SET settled_at=0 WHERE id=?", runOne)
			} else {
				key = "watchdog:fixture-stall"
				must(t, f.store.SaveWatchdog(f.ctx, ports.WatchdogSample{Task: task.Summary.Task, Revision: task.Revision, Run: &run, At: now,
					Detail: ports.JSONDocument(`{"stall_ready":true,"interval_seconds":300}`), State: ports.ObservationWitnessed},
					[]ports.WatchdogAlert{{ID: "fixture-stall", TaskID: taskOne, RunID: &run.RunID, Kind: ports.WatchdogStalled, State: "active", LastSeenAt: now, Detail: ports.JSONDocument(`{}`)}}))
				fixtureSQL(t, f, "UPDATE watchdog_alerts SET first_seen=0 WHERE id='fixture-stall'")
			}
			fixtureSQL(t, f, `INSERT INTO notifications(id,dedupe_key,task_id,kind,target_session,body,state,receipt_id,created_at,updated_at)
				VALUES('synthetic-delivery',?,?,?,?,'fixture','sent','synthetic-receipt',?,?)`, key, taskOne, kind, session, record.Unix(now), record.Unix(now))
			call := func(args ...string) envelope.Result { return actionItemsCLI(t, f.ctx, f.gw, args...) }
			read := func() wakeHandling {
				t.Helper()
				reply := call("status", string(taskOne))
				requireReply(t, reply, "")
				for _, row := range decode[struct {
					Rows []wakeHandling `json:"notice_follow_through"`
				}](t, reply.Data).Rows {
					if row.Current {
						return row
					}
				}
				t.Fatalf("no current handling for %s", kind)
				return wakeHandling{}
			}
			first := read()
			if first.Since == nil || first.Since.Unix() != 0 || first.Delivery == nil || first.Wake.Delivery != "queued" || first.Wake.Timing.SinceToDelivery != nil {
				t.Fatalf("missing SQLite origin supplied a delay: %+v", first)
			}
			wakeReceipt(t, call("receipt-ack", string(taskOne), "--follow-through", "read", "--occurrence-id", first.ID, "--request-id", "clock-read"))
			if read().Wake.Timing.DeliveryToRead == nil {
				t.Fatal("valid adjacent evidence was discarded")
			}
			fixtureSQL(t, f, "UPDATE notifications SET updated_at=0 WHERE id='synthetic-delivery'")
			after := read()
			if after.ID != first.ID || after.Wake.Delivery != "queued" || after.Wake.Read != "explicit" || after.ReadAt == nil ||
				after.Wake.Timing.SinceToDelivery != nil || after.Wake.Timing.DeliveryToRead != nil {
				t.Fatalf("missing delivery time changed handling or manufactured a duration: %+v", after)
			}
		})
	}
}
