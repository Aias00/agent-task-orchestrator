package observer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const interventionRun = ports.RunID("run-00000000000000000000000000000014")

func blockInterventionRun(t *testing.T, f *boardRouteFixture, id ports.RunID, kind ports.RunKind, withNotice bool) {
	t.Helper()
	ctx := t.Context()
	row, err := f.local.Local.Task(ctx, fixtureNotificationTask)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.local.Local.PrepareRun(ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: id,
		ExpectedRowRevision: row.Revision, Frozen: row.Spec, Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.local.Local.ClaimRun(ctx, ports.RunClaim{TaskID: row.Summary.Task.ID, RunID: id, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	row, err = f.local.Local.Task(ctx, row.Summary.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var n *ports.Notification
	if withNotice {
		n = &ports.Notification{TaskID: row.Summary.Task.ID, Kind: ports.NoticeFailure, Target: row.Origin.SessionID,
			DedupeKey: "failure:" + string(row.Summary.Task.ID) + ":" + string(id), State: ports.NoticePending}
		if n.Target == nil {
			n.State, n.Reason = ports.NoticeUnsupported, new(ports.ErrorCode("NO_ORIGIN_DESTINATION"))
		}
	}
	reason := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
	_, err = f.local.Local.SettleRun(ctx, ports.RunOutcome{Run: run.Binding, ExpectedRevision: row.Revision,
		State: "blocked", Reason: &reason, Notify: n})
	if err != nil {
		t.Fatal(err)
	}
}

func interventionRoute(t *testing.T, f *boardRouteFixture, channel ports.NotificationChannel, target string) ports.NotificationRoute {
	t.Helper()
	body, err := json.Marshal(map[string]any{"task_id": fixtureNotificationTask, "channel": channel,
		"target": target, "events": []string{"blocked"}})
	if err != nil {
		t.Fatal(err)
	}
	return routeData[ports.NotificationRoute](t,
		routeRequest(f, "alice", http.MethodPost, notificationAPI, string(channel)+"-intervention", string(body)))
}

func interventionStatus(t *testing.T, f *boardRouteFixture) (*ports.InterventionNotice, map[string]any) {
	t.Helper()
	reply := routeRequest(f, "alice", http.MethodGet, "/api/v1/tasks/"+string(fixtureNotificationTask), "", "")
	if strings.Contains(reply.Body.String(), fixtureNotificationCodex) || strings.Contains(reply.Body.String(), "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee") {
		t.Fatalf("status exposed private session or queue receipt: %s", reply.Body)
	}
	status := routeData[struct {
		Intervention *ports.InterventionNotice `json:"intervention_notice"`
		Watchdog     map[string]any            `json:"watchdog"`
	}](t, reply)
	return status.Intervention, status.Watchdog
}

func TestInterventionNoticeAGYRouteAndWorkbench(t *testing.T) {
	f := setupBoardRouteFixture(t, ports.SubmissionOrigin{Kind: "agy"})
	ctx := t.Context()
	blockInterventionRun(t, f, interventionRun, ports.RunInitial, true)
	out, _ := interventionStatus(t, f)
	if out == nil || out.RunID == nil || *out.RunID != interventionRun || out.NextStep == "" ||
		len(out.Deliveries) != 1 || out.Deliveries[0].Reason != "NO_ORIGIN_DESTINATION" ||
		out.Deliveries[0].State != ports.NoticeUnsupported || out.Deliveries[0].At == nil {
		t.Fatalf("unrouted AGY intervention %+v", out)
	}
	if raw, err := json.Marshal(f.local.Gateway.PresentSubmission(ctx, ports.SubmissionReceipt{
		Task: ports.TaskBinding{ID: fixtureNotificationTask, Kind: ports.StandaloneTask},
	})); err != nil || !strings.Contains(string(raw), "intervention_next_step") {
		t.Fatalf("submit receipt lacked an actionable destination result: %s %v", raw, err)
	}
	cfg := f.config.Current()
	p := cfg.Principals["alice"]
	ctx = auth.WithPrincipal(auth.WithConfig(ctx, cfg), p)
	c := auth.NetworkCaller(p, ports.OriginREST, ports.LocalAuthority)
	board := f.local.Gateway.CallBoard(ctx, c, ports.OpExecutionBoard, map[string]any{"assigned_to_me": true})
	var page ports.ExecutionBoardPage
	if !board.OK || json.Unmarshal(board.Data, &page) != nil || len(page.Groups) != 1 ||
		!page.Groups[0].Root.NeedsIntervention || page.AssignedCount != 1 {
		t.Fatalf("blocked task invisible in workbench: %s", board.Data)
	}

	route := interventionRoute(t, f, ports.ChannelCodex, fixtureNotificationCodex)
	out, _ = interventionStatus(t, f)
	if d := out.Deliveries[1]; d.State != ports.NoticePending || d.RouteID != route.ID {
		t.Fatalf("eligible route not queued: %+v", d)
	}
	s := f.local.Gateway.Backend.Notification.(application.BoardNotifications)
	s.Board = f.local.Gateway.Backend.Board
	reauth := func(ctx context.Context) context.Context {
		cfg := f.config.Current()
		return auth.WithPrincipal(auth.WithConfig(ctx, cfg), cfg.Principals["alice"])
	}
	queue := &boardQueueFixture{target: fixtureNotificationCodex}
	if err := observer.DeliverBoardCodex(ctx, s, c, reauth, queue); err != nil || queue.calls != 1 {
		t.Fatalf("synthetic queue delivery: calls=%d error=%v", queue.calls, err)
	}
	if err := f.local.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
	s = f.local.Gateway.Backend.Notification.(application.BoardNotifications)
	s.Board = f.local.Gateway.Backend.Board
	if err := observer.DeliverBoardCodex(ctx, s, c, reauth, queue); err != nil || queue.calls != 1 {
		t.Fatalf("restart duplicated delivery: calls=%d error=%v", queue.calls, err)
	}
	out, _ = interventionStatus(t, f)
	if d := out.Deliveries[1]; d.State != ports.NoticeSent || d.At == nil || d.RouteID != route.ID {
		t.Fatalf("missing retained routed receipt: %+v", d)
	}
	t.Setenv("ATO_SERVER_TOKEN_INTERVENTION_FIXTURE", strings.Repeat("fixture-token-", 3))
	configPath := filepath.Join(t.TempDir(), "service.json")
	config := `{"allowed_hosts":["127.0.0.1:8787"],"stdio_principal":"alice","principals":{
		"alice":{"token_env":"ATO_SERVER_TOKEN_INTERVENTION_FIXTURE","scopes":["read","control"],"personal":true,"task_workspaces":true,
		"notification_targets":{"codex":["` + fixtureNotificationCodex + `"]}}}}`
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := cli.Run(ctx, cli.Options{Host: f.local, Gateway: f.local.Gateway, Out: &stdout, Err: &stderr},
		[]string{"status", string(fixtureNotificationTask), "--config", configPath}); code != 0 ||
		!strings.Contains(stdout.String(), route.ID) || !strings.Contains(stdout.String(), `"state":"sent"`) {
		t.Fatalf("authorized CLI status did not show the retained receipt: %d %s %s", code, stdout.String(), stderr.String())
	}
	cfg = f.config.Current()
	bob := cfg.Principals["bob"]
	bob.WorkspaceOwners = map[ports.PrincipalID]bool{"alice": true}
	cfg.Principals["bob"] = bob
	f.config.Swap(cfg)
	other := routeData[struct {
		Intervention *ports.InterventionNotice `json:"intervention_notice"`
	}](t, routeRequest(f, "bob", http.MethodGet, "/api/v1/tasks/"+string(fixtureNotificationTask), "", ""))
	if other.Intervention == nil || len(other.Intervention.Deliveries) != 1 || other.Intervention.Deliveries[0].State != ports.NoticeUnsupported {
		t.Fatalf("another reader inherited Alice's delivery: %+v", other.Intervention)
	}
	cfg = f.config.Current()
	p.NotificationTargets = nil
	cfg.Principals["alice"] = p
	f.config.Swap(cfg)
	out, _ = interventionStatus(t, f)
	if len(out.Deliveries) != 1 || out.Deliveries[0].State != ports.NoticeUnsupported {
		t.Fatalf("removed grant disclosed or misattributed a receipt: %+v", out)
	}
}

func TestInterventionNoticeOriginReceiptBindsWatchdog(t *testing.T) {
	f := setupBoardRouteFixture(t, ports.SubmissionOrigin{Kind: "codex", SessionID: new(fixtureNotificationCodex)})
	ctx := t.Context()
	blockInterventionRun(t, f, interventionRun, ports.RunInitial, true)
	route := interventionRoute(t, f, ports.ChannelFeishu, fixtureNotificationFeishu)
	box := f.local.Local
	pending, err := box.Pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("native queue: %+v %v", pending, err)
	}
	claim, err := box.Claim(ctx, pending[0])
	if err != nil || claim == nil {
		t.Fatalf("native claim: %+v %v", claim, err)
	}
	a, err := box.Begin(ctx, *claim, nil)
	if err != nil || a == nil {
		t.Fatalf("native intent: %+v %v", a, err)
	}
	if ok, err := box.Finish(ctx, *a, ports.QueueReceipt{
		AttemptID: a.AttemptID, Binding: a.Binding, Target: fixtureNotificationCodex,
		MessageID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	}); err != nil || !ok {
		t.Fatalf("native receipt: %t %v", ok, err)
	}
	row, run, err := box.WatchdogTarget(ctx, fixtureNotificationTask)
	if err != nil || run == nil {
		t.Fatalf("sample binding: %+v %v", run, err)
	}
	now := time.Now()
	alertID, err := contract.NewID("alert")
	if err != nil {
		t.Fatal(err)
	}
	sample := ports.WatchdogSample{Revision: row.Revision, Task: row.Summary.Task, Run: &run.Binding, At: now,
		Detail: json.RawMessage(`{"observer_progress":"terminal","status":"blocked"}`)}
	err = box.SaveWatchdog(ctx, sample, []ports.WatchdogAlert{{
		ID: alertID, TaskID: row.Summary.Task.ID, RunID: &run.Binding.RunID, State: "active", Kind: "UNHANDLED_FAILURE",
		LastSeenAt: now, Detail: json.RawMessage(`{"observer_version":1,"reason":"REVIEW_CHANGES_REQUESTED"}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	out, wd := interventionStatus(t, f)
	alerts, _ := wd["alerts"].([]any)
	if out.Occurrence != alertID || len(alerts) != 1 || out.Deliveries[0].State != ports.NoticeSent ||
		out.Deliveries[0].At == nil || out.Deliveries[1].Reason != "ORIGIN_PREFERRED" {
		t.Fatalf("status lost same-run receipt or duplicate suppression: %+v watchdog=%+v", out, wd)
	}
	alert := alerts[0].(map[string]any)["notification"].(map[string]any)
	if alert["state"] != "sent" || alert["destination"] != "origin_codex" {
		t.Fatalf("watchdog misreported the failure delivery: %+v", alert)
	}
	path := notificationAPI + "/" + route.ID + "/outbox"
	if rows := routeData[[]ports.BoardNotice](t, routeRequest(f, "alice", http.MethodGet, path, "", "")); len(rows) != 0 {
		t.Fatalf("same blocker queued another recipient after origin send: %+v", rows)
	}
	next := ports.RunID("run-00000000000000000000000000000015")
	blockInterventionRun(t, f, next, ports.RunResume, true)
	out, _ = interventionStatus(t, f)
	if out.RunID == nil || *out.RunID != next || out.Deliveries[0].State != ports.NoticePending || out.Occurrence != "" {
		t.Fatalf("historical receipt credited to new run: %+v", out)
	}
	pending, err = box.Pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("new failure pending: %+v %v", pending, err)
	}
	claim, err = box.Claim(ctx, pending[0])
	if err != nil || claim == nil {
		t.Fatalf("new failure claim: %+v %v", claim, err)
	}
	a, err = box.Begin(ctx, *claim, nil)
	if err != nil || a == nil {
		t.Fatalf("new failure intent: %+v %v", a, err)
	}
	out, _ = interventionStatus(t, f)
	if got := out.Deliveries[0]; got.State != ports.NoticeUnknown || got.Reason != "DELIVERY_UNCONFIRMED" || got.At == nil {
		t.Fatalf("lost queue receipt represented as queued or sent: %+v", got)
	}
}

func TestInterventionNoticeMutedRoutes(t *testing.T) {
	for _, reason := range []ports.ErrorCode{"NOTIFICATIONS_DISABLED", "REPOSITORY_MUTED"} {
		t.Run(string(reason), func(t *testing.T) {
			f := setupBoardRouteFixture(t, ports.SubmissionOrigin{Kind: "agy"})
			blockInterventionRun(t, f, interventionRun, ports.RunInitial, true)
			cfg := map[string]any{"progress_notification_interval_minutes": 0}
			if reason == "NOTIFICATIONS_DISABLED" {
				cfg["notifications_enabled"] = false
			} else {
				row, err := f.local.Local.Task(t.Context(), fixtureNotificationTask)
				if err != nil {
					t.Fatal(err)
				}
				cfg["muted_repos"] = []string{row.Summary.Task.Repository.Root}
			}
			data, _ := json.Marshal(cfg)
			if err := os.WriteFile(filepath.Join(f.local.Layout.StateRoot, "settings.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			route := interventionRoute(t, f, ports.ChannelFeishu, fixtureNotificationFeishu)
			out, _ := interventionStatus(t, f)
			if d := out.Deliveries[1]; d.State != ports.NoticeMuted || d.Reason != reason {
				t.Fatalf("muted route looks queued: %+v", d)
			}
			path := notificationAPI + "/" + route.ID + "/outbox"
			if rows := routeData[[]ports.BoardNotice](t, routeRequest(f, "alice", http.MethodGet, path, "", "")); len(rows) != 0 {
				t.Fatalf("muted route can be claimed: %+v", rows)
			}
		})
	}
}

func TestInterventionNoticeClusterStalledRoute(t *testing.T) {
	f := setupBoardRouteFixture(t)
	cfg := f.config.Current()
	alice := cfg.Principals["alice"]
	alice.Authority = ports.ClusterAuthority
	cfg.Principals["alice"] = alice
	f.config.Swap(cfg)
	node := ports.NodeBinding{Node: "fixture-node", Cluster: "fixture-cluster", Instance: "fixture-instance"}
	id := fixtureNotificationTask
	now := time.Now().UTC()
	alert, err := contract.NewID("alert")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(map[string]any{"status": "running", "execution": map[string]any{"run_id": interventionRun}})
	if err != nil {
		t.Fatal(err)
	}
	task := ports.ClusterTask{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}, Status: "running", Desired: "run",
		Placement: ports.Placement{Node: node, Repo: "fixture", LocalTaskID: id},
		Snapshot:  &ports.StatusView{Document: snapshot}}
	observation := ports.ClusterBoardObservation{Node: node, ObservedAt: now, BoardObservation: ports.BoardObservation{
		ExecutionBinding: ports.ExecutionBinding{TaskID: id, RunID: new(interventionRun)}, RunActive: true, Activity: "quiet",
		Stall: &ports.StallObservation{AlertID: alert, ObservedAt: now, ExpiresAt: now.Add(time.Minute)},
	}}
	authority := &boardRouteClusterFixture{ledger: f.local.Local.BoardNotifications(), view: ports.ClusterBoardAuthorityView{
		Now: now, Tasks: []ports.ClusterTask{task}, Nodes: map[ports.NodeID]ports.NodeObservation{
			node.Node: {Binding: node, Ready: true, Current: true}},
		Observations: map[ports.TaskID]ports.ClusterBoardObservation{id: observation},
	}}
	scopes := map[ports.PrincipalID]cluster.PrincipalGrant{"alice": {Scopes: alice.Scopes,
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {"fixture": true}}}}
	service := cluster.Service{Authority: authority, Auth: cluster.Grants{Authority: authority, Principals: scopes}}
	f.handler = (&rest.Service{ConfigSource: f.config.Current, Gateway: host.NewClusterGateway(service, cfg.InsightPricing, nil),
		Cluster: true, Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}).NewHandler()
	body := strings.Replace(routeSubscribeBody(ports.ChannelFeishu, fixtureNotificationFeishu), `["question","stopped"]`, `["stalled"]`, 1)
	route := routeData[ports.NotificationRoute](t, routeRequest(f, "alice", http.MethodPost, notificationAPI, "cluster-stall", body))
	path := notificationAPI + "/" + route.ID + "/outbox"
	read := func() []ports.BoardNotice {
		t.Helper()
		return routeData[[]ports.BoardNotice](t, routeRequest(f, "alice", http.MethodGet, path, "", ""))
	}
	if pending := read(); len(pending) != 0 {
		t.Fatalf("default mode exposed a heartbeat: %+v", pending)
	}
	settings := filepath.Join(f.local.Layout.StateRoot, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"notification_mode":"normal"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rows := read()
	if len(rows) != 1 || rows[0].OccurrenceID != alert || rows[0].RunID == nil || *rows[0].RunID != interventionRun ||
		strings.Contains(rows[0].Path, "occurrence_id") {
		t.Fatalf("missing exact cluster stall destination: %+v", rows)
	}
	url := path + "/" + rows[0].ID
	if err := os.WriteFile(settings, []byte(`{"notification_mode":"quiet"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if pending := read(); len(pending) != 0 {
		t.Fatalf("quiet mode exposed sendable stall: %+v", pending)
	}
	routeStatus(t, routeRequest(f, "alice", http.MethodPost, url+"/begin", "", ""), http.StatusConflict)
	if err := os.WriteFile(settings, []byte(`{"notification_mode":"verbose"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	intent := routeData[ports.BoardNotice](t, routeRequest(f, "alice", http.MethodPost, url+"/begin", "", ""))
	verify := routeData[ports.BoardNotice](t, routeRequest(f, "alice", http.MethodGet, url+"?attempt_id="+intent.Attempt, "", ""))
	if verify.Attempt != intent.Attempt || verify.State != ports.BoardNoticeUncertain || verify.UpdatedAt == nil {
		t.Fatalf("unconfirmed attempt misrepresented: %+v", verify)
	}
	// The node records actual progress before the next read. The old
	// attempt cannot be (re)verified or issued for a second send.
	observation.Activity, observation.Stall = "progressing", nil
	authority.view.Observations[id] = observation
	routeStatus(t, routeRequest(f, "alice", http.MethodGet, url+"?attempt_id="+intent.Attempt, "", ""), http.StatusConflict)
	if next := read(); len(next) != 0 {
		t.Fatalf("recovered cluster run retained a sendable stall: %+v", next)
	}
}
