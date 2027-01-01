package presentation

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func comparePublicGolden(t *testing.T, name string, doc map[string]any) {
	t.Helper()
	want, err := os.ReadFile("../../../testdata/compat/public-dto/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if json.Unmarshal(want, &a) != nil || json.Unmarshal(got, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestPublicDTOPagingAndEvidence(t *testing.T) {
	p := New()
	at := time.Unix(100, 125_000_000)
	id := ports.TaskID("task-fixture")
	page := ports.TraceView{Paginated: true, Events: []ports.Event{
		{Ref: ports.EventRef{ID: 42, TaskID: id}, Kind: "queued", OccurredAt: at, Detail: json.RawMessage(`{"source":"fixture"}`)},
	}}
	comparePublicGolden(t, "trace-end", p.Trace(page))
	if empty := p.TraceForTask(ports.TraceView{}, id); empty["task_id"] != id || empty["next_cursor"] != nil {
		t.Fatalf("unpaged empty trace: %#v", empty)
	}
	total, next, answer := int64(3), int64(2), "private"
	inbox := ports.Page[ports.Question]{NextCursor: &next, Items: []ports.Question{
		{ID: "question-fixture", TaskID: id, Kind: "question", Text: "Continue?", Reason: "NEEDS_INPUT", OpenedAt: at, Answer: &answer},
	}}
	comparePublicGolden(t, "inbox-page", p.InboxPageWithTotal(inbox, &total))
	comparePublicGolden(t, "runtime-section", p.Evidence(ports.EvidenceView{
		Target: ports.TaskBinding{ID: id}, Section: ports.EvidenceRuntime,
		Document: json.RawMessage(`{"task_id":"internal-id","usage":{"input_tokens":null},"incidents":[],"incidents_truncated":false,"owner":"private"}`),
	}))
}

func TestWatchdogHistoricalObservationAndRestart(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/compat/public-dto/watchdog-python.json")
	if err != nil {
		t.Fatal(err)
	}
	start, now := time.Unix(90, 0), time.Unix(125, 0)
	task := ports.TaskRecord{Revision: 4}
	sample := &ports.WatchdogSample{Revision: 4, At: time.Unix(100, 0), Detail: raw}
	code := ports.ErrorCode("private-notification")
	alert := ports.WatchdogAlert{NotificationState: "unknown", NotificationError: &code}
	service := ports.ObserverReport{Current: true, StartedAt: &start, Heartbeat: &now}
	doc := Watchdog(task, nil, sample, []ports.WatchdogAlert{alert}, service, now)
	if obs := doc["observation"].(map[string]any); obs["current"] != true || obs["state"] != "quiet" {
		t.Fatalf("historical observation was lost: %v", obs)
	}
	if metrics := doc["metrics"].(map[string]any); metrics["observed_active_seconds"] != 4.75 ||
		metrics["kernel_execution_seconds"] != nil || metrics["run_count"] != int64(1) {
		t.Fatalf("historical metrics were lost: %v", metrics)
	}
	data, err := json.Marshal(doc)
	if err != nil || strings.Contains(string(data), "private") || !strings.Contains(string(data), "DELIVERY_UNCONFIRMED") {
		t.Fatalf("watchdog redaction: %s (%v)", data, err)
	}
	service.StartedAt = &now
	if obs := Watchdog(task, nil, sample, nil, service, now)["observation"].(map[string]any); obs["current"] != false || obs["state"] != "unknown" {
		t.Fatalf("prior observer became current after restart: %v", obs)
	}
}

func TestPublicStatusUsesAuthorityAndSanitizedStage(t *testing.T) {
	id := ports.TaskID("task-fixture")
	binding := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}
	reason := ports.ErrorCode("NODE_UNAVAILABLE")
	runReason := ports.ErrorCode("CHECKS_FAILED")
	view := ports.StatusView{
		Task: ports.TaskSummary{Task: binding, State: "running", Blocker: &reason},
		Run: &ports.RunRecord{Binding: ports.RunBinding{Task: binding, RunID: "run-fixture"},
			State: ports.RunRunning, Reason: &runReason,
			Stage: json.RawMessage(`{"stage_id":"verify","native_session_id":"private-stage"}`)},
		Execution: ports.ExecutionView{Source: "cluster_snapshot", Explanation: ports.Explanation{State: "active"}},
		Document:  json.RawMessage(`{"execution":{"state":"active","runtime":{"pid":42}},"origin_session_id":"private-origin"}`),
	}
	doc := New().Status(view)
	execution := doc["execution"].(map[string]any)
	explanation := doc["explanation"].(map[string]any)
	if doc["reason"] != "NODE_UNAVAILABLE" || explanation["reason_code"] != "NODE_UNAVAILABLE" ||
		execution["state"] != "unknown" || execution["verified"] != false {
		t.Fatalf("node evidence upgraded the authority status: %v", doc)
	}
	data, err := json.Marshal(doc)
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "\"pid\"") {
		t.Fatalf("status redaction: %s (%v)", data, err)
	}
}

func TestNodeRepositoryStatesPublicFields(t *testing.T) {
	p := New()
	node := ports.NodeObservation{}
	if _, ok := p.NodeObservation(node)["repository_states"]; ok {
		t.Fatal("legacy node advertises Git observations")
	}
	now := time.Unix(100, 0)
	node.RepositoryStates = []ports.RepositoryState{{Alias: "demo", HeadCommit: "head", RemoteHeadCommit: "remote", AutoFetchEnabled: true, ObservedAt: now},
		{Alias: "empty", ObservedAt: now, Error: ports.ErrBaseCommitUnavailable}}
	want := []map[string]any{{"ref_source": "local_refs", "alias": "demo", "head_commit": "head", "remote_head_commit": "remote", "auto_fetch_enabled": true, "observed_at": now.Unix()},
		{"ref_source": "local_refs", "alias": "empty", "observed_at": now.Unix(), "auto_fetch_enabled": false, "error": string(ports.ErrBaseCommitUnavailable)}}
	if got := p.NodeObservation(node)["repository_states"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("repository_states = %#v", got)
	}
}

func TestNodeObservationSeparatesHeartbeatAndRefresh(t *testing.T) {
	now := time.Now().UTC()
	expired := now.Add(-time.Minute)
	node := ports.NodeObservation{Current: true, Ready: true}
	node.Capabilities.WorktreeStorage = &ports.WorkerDiagnosticFact{Source: ports.WorkerStorageSource, State: ports.WorkerPassed, ObservedAt: new(expired.Add(-time.Minute)), ExpiresAt: &expired, NextStep: "none"}
	node.RepositoryStates = []ports.RepositoryState{{Alias: "project", ObservedAt: now, BaseFetch: &ports.BaseFetchObservation{Result: "base_unavailable", At: now, LastSuccess: &expired}}}
	view := New().NodeObservation(node)
	if view["ready"] != true || view["worker_diagnostics"].(map[string]any)["refresh_hint"] != "refresh_worker_versions" {
		t.Fatalf("node %v", view)
	}
	if view["repository_states"].([]map[string]any)[0]["base_fetch"] == nil {
		t.Fatal("fetch missing")
	}
	node.RepositoryStates[0].BaseFetch.Result = "private"
	if New().NodeObservation(node)["repository_states"].([]map[string]any)[0]["base_fetch"] != nil {
		t.Fatal("untrusted fetch result")
	}
}

func TestNodeSandboxRefreshHint(t *testing.T) {
	now := time.Now().UTC()
	expired := now.Add(-time.Minute)
	node := ports.NodeObservation{Current: true, Ready: true}
	node.Capabilities.WorkerDiagnostics = []ports.WorkerDiagnostic{{Provider: ports.ProviderCodex, Protocol: "batch", Sandbox: []ports.WorkerSandboxDiagnostic{{
		Mode: ports.SandboxReadOnly, Fact: ports.WorkerDiagnosticFact{Source: ports.WorkerSandboxSource, State: ports.WorkerPassed, ObservedAt: new(expired.Add(-time.Minute)), ExpiresAt: &expired, NextStep: "none"},
	}}}}
	if got := nodeWorkerDiagnostics(node, now)["refresh_hint"]; got != "refresh_worker_versions" {
		t.Fatalf("expired sandbox hint %v", got)
	}
	node.Current = false
	if got := nodeWorkerDiagnostics(node, now)["refresh_hint"]; got != "check_node_heartbeat" {
		t.Fatalf("offline node hint %v", got)
	}
}
