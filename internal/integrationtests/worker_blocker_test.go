package integrationtests

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestWorkerBlockerOGO01(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil)
	r.onCheck = func(ports.ExecRequest) int {
		t.Fatal("worker blocker reached acceptance")
		return 1
	}
	const receipt = `{"status":"blocked","summary":"OGO-01","blocker":"bootstrap mapping does not supply launchId to storage","next_step":"Inspect the Go bootstrap mapping","blocker_details":{"version":1,"category":"missing_interface","missing":["launchId in the Go bootstrap-to-storage mapping"],"evidence":[{"path":"internal/upstream/launch.go","lines":"L12","observation":"Upstream already emits launchId"},{"path":"internal/bootstrap/map.go","lines":"L20-L28","observation":"Go bootstrap drops launchId"},{"path":"internal/integration/join.go","observation":"Integration runs after storage and cannot unblock it"}],"affected":["storage"],"suggested_owner":"bootstrap","next_step":"Map launchId in Go bootstrap and verify storage consumes it"}}`
	const legacy = `{"status":"blocked","summary":"legacy fixture","blocker":"legacy blocker","next_step":"Inspect legacy gap"}`
	worker := filepath.Join(r.root, "codex-fixture")
	must(t, os.WriteFile(worker, []byte("#!/bin/sh\nexit 1\n"), 0700))
	resultJSON := receipt
	// The process is synthetic. The real batch adapter parses its terminal
	// output file and the normal runtime settles the task.
	adapter := provider.Adapter{
		Exec: fixtureExec(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			if req.Role == ports.ProcessProbe {
				return fixtureCodexBatchHelp(), nil
			}
			output := slices.Index(req.Argv, "-o")
			if output < 0 || output+1 >= len(req.Argv) {
				t.Fatalf("worker argv has no output path: %v", req.Argv)
			}
			err := os.WriteFile(req.Argv[output+1], []byte(resultJSON), 0600)
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited}, err
		}),
		Config: provider.Config{Executables: map[ports.ProviderKind]string{ports.ProviderCodex: worker}, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + r.root}},
	}
	fixtureExecutorFields(r.engine).Workers[ports.ProviderCodex] = adapter
	r.run(t, "blocked", "WORKER_BLOCKED")
	first := r.prep.RunID
	db := openSQLite(t, r.path)
	defer db.Close()
	var legacyNext string
	must(t, db.QueryRowContext(r.ctx, "SELECT next_step FROM tasks WHERE id=?", taskOne).Scan(&legacyNext))
	if legacyNext != "Inspect the Go bootstrap mapping" {
		t.Fatalf("legacy next_step changed: %q", legacyNext)
	}
	readStatus := func() *ports.WorkerBlockerReceipt {
		t.Helper()
		status := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(taskOne)})
		requireReply(t, status, "")
		return decode[struct {
			Blocker *ports.WorkerBlockerReceipt `json:"worker_blocker"`
		}](t, status.Data).Blocker
	}
	got := readStatus()
	if got == nil || got.Source != "worker" || got.Run != first || got.Details.Category != "missing_interface" ||
		!slices.Equal(got.Details.Affected, []string{"storage"}) || got.Details.SuggestedOwner != "bootstrap" ||
		got.Details.NextStep != "Map launchId in Go bootstrap and verify storage consumes it" ||
		!slices.Equal(got.Details.Missing, []string{"launchId in the Go bootstrap-to-storage mapping"}) ||
		!slices.Equal(got.Details.Evidence, []ports.WorkerBlockerEvidence{
			{Path: "internal/upstream/launch.go", Lines: "L12", Observation: "Upstream already emits launchId"},
			{Path: "internal/bootstrap/map.go", Lines: "L20-L28", Observation: "Go bootstrap drops launchId"},
			{Path: "internal/integration/join.go", Observation: "Integration runs after storage and cannot unblock it"},
		}) {
		t.Fatalf("status lost the OGO-01 evidence: %+v", got)
	}
	retryPrepareKind(t, r, ports.RunResume)
	resultJSON = legacy
	r.run(t, "blocked", "WORKER_BLOCKED")
	if got := readStatus(); got != nil {
		t.Fatalf("historical receipt leaked into new run: %+v", got)
	}
	for _, run := range []ports.RunID{first, r.prep.RunID} {
		trace := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpTrace, map[string]any{"task_id": string(taskOne), "run_id": string(run)})
		requireReply(t, trace, "")
		page := decode[ports.TimelinePage](t, trace.Data)
		n := 0
		for _, event := range page.Events {
			if event.WorkerBlocker != nil {
				n++
				live, _ := json.Marshal(got)
				saved, _ := json.Marshal(event.WorkerBlocker)
				if run != first || event.ID != got.Event || string(saved) != string(live) {
					t.Fatalf("wrong run receipt: %s", saved)
				}
			}
		}
		if run == first && n != 1 || run != first && n != 0 {
			t.Fatalf("run %s contains %d blocker receipts", run, n)
		}
	}
}

func TestWorkerBlockerSensitiveDetailsAtPublicBoundaries(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil)
	const requestSession = "fixture-request-session"
	const responseSession = "fixture-response-session"
	const clusterToken = "w5F4Ts9qP8rZ2mY6sD3kL1XcV7nJ0uHb"
	const clusterAssignment = "Logged export ATO_CLUSTER_FIXTURE_NODE=" + clusterToken
	const dshKey = "configuredProviderFixture58uH2"
	const feishuKey = "configuredEncryptFixture92fM4"
	t.Setenv("ATO_DSH_PROVIDER_TEST_KEY", dshKey)
	t.Setenv("ATO_FEISHU_ENCRYPT_KEY", feishuKey)
	t.Setenv("ATO_CLUSTER_FIXTURE_NODE", clusterToken)
	t.Setenv("ATO_HOME", r.root)
	services, err := host.Bootstrap(r.ctx)
	must(t, err)
	t.Cleanup(func() { must(t, services.Close()) })
	r.cfg.CredentialNames = []string{"ATO_CLUSTER_FIXTURE_NODE"}
	must(t, services.ConfigureLocal(r.cfg))
	*fixtureExecutorFields(r.engine).Redact = services.Executor.Redact
	r.app.RejectMaterial = services.App.RejectMaterial

	details := ports.WorkerBlockerDetails{Version: 1, Category: "missing_evidence", Evidence: []ports.WorkerBlockerEvidence{
		{Path: "internal/bootstrap/config.go"},
	}}
	// Exercise the host boundary independently of the provider's parser.
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, BlockerDetails: &details}
	}
	db := openSQLite(t, r.path)
	defer db.Close()
	var event ports.EventID
	checkPublic := func(private string, redacted bool) {
		t.Helper()
		for _, read := range []struct {
			op         ports.Operation
			parameters map[string]any
			versioned  bool
		}{
			{ports.OpStatus, map[string]any{}, false},
			{ports.OpTrace, map[string]any{"run_id": string(r.prep.RunID)}, true},
			{ports.OpTrace, map[string]any{"run_id": string(r.prep.RunID), "event_id": int64(event)}, true},
			{ports.OpEvidence, map[string]any{"section": "trace", "run_id": string(r.prep.RunID), "event_id": int64(event)}, true},
			{ports.OpTrace, map[string]any{}, false},
			{ports.OpEvidence, map[string]any{"section": "trace"}, false},
		} {
			read.parameters["task_id"] = string(taskOne)
			reply := r.gw.Call(r.ctx, auth.LocalCaller(), read.op, read.parameters)
			if !reply.OK {
				t.Fatalf("%s %v failed: %v", read.op, read.parameters, reply.Error)
			}
			output := string(reply.Data)
			if strings.Contains(output, private) || !redacted && (strings.Contains(output, "worker_blocker") || strings.Contains(output, "blocker_details")) {
				t.Fatalf("%s exposed the private diagnostic", read.op)
			}
			if redacted && read.op == ports.OpStatus && !strings.Contains(output, "[redacted]") {
				t.Fatal("status lost the redacted diagnostic")
			}
			if read.versioned {
				page := decode[ports.TimelinePage](t, reply.Data)
				matchesFinish := func(e ports.TimelineEvent) bool {
					return e.ID == event && e.Kind == "worker_finished" && e.RunID != nil && *e.RunID == r.prep.RunID &&
						e.Ref.TaskID == taskOne && e.Ref.EventID == event
				}
				if !slices.ContainsFunc(page.Events, matchesFinish) {
					t.Fatal("timeline dropped the worker finish event")
				}
				if _, exact := read.parameters["event_id"]; exact && (page.Event == nil || !matchesFinish(*page.Event)) {
					t.Fatal("exact event response dropped the worker finish event")
				}
			}
		}
	}
	for i, fixture := range []struct {
		observation string
		private     string
		redacted    bool
	}{
		{observation: clusterAssignment, private: clusterToken},
		{observation: dshKey, private: dshKey},
		{observation: feishuKey, private: feishuKey},
		{observation: `Compiler used -f/Users/fixture/include`, private: `/Users/fixture/include`, redacted: true},
		{observation: `Compiler used -l/Users/fixture/include`, private: `/Users/fixture/include`, redacted: true},
		{observation: `Compiler used -b/Users/fixture/include`, private: `/Users/fixture/include`, redacted: true},
		{observation: `Compiler used -iquote/Users/fixture/include`, private: `/Users/fixture/include`, redacted: true},
		{observation: `Compiler used -include "/Users/fixture/include"`, private: `/Users/fixture/include`, redacted: true},
		{observation: `Compiler used -idirafter /Users/fixture/include`, private: `/Users/fixture/include`, redacted: true},
	} {
		if i > 0 {
			retryPrepareKind(t, r, ports.RunResume)
		}
		details.Evidence[0].Observation = fixture.observation
		r.run(t, "blocked", "WORKER_BLOCKED")
		var raw string
		must(t, db.QueryRowContext(r.ctx, "SELECT id, detail_json FROM events WHERE task_id=? AND run_id=? AND kind='worker_finished'",
			taskOne, r.prep.RunID).Scan(&event, &raw))
		if strings.Contains(raw, fixture.private) || !fixture.redacted && strings.Contains(raw, "blocker_details") {
			t.Fatalf("host persisted credential-bearing diagnostic in run %d", i+1)
		}
		checkPublic(fixture.private, fixture.redacted)
	}

	gitLabToken := "glpat-" + strings.Repeat("x", 20)
	// Seed the event shape produced before the credential check to verify
	// filtering also applies when reopening persisted history.
	for _, fixture := range []struct{ observation, private string }{
		{"Repository config contained password=fixture-config-value-123", "fixture-config-value-123"},
		{"Logged export ATO_SERVER_TOKEN_OPERATOR_2=zU4PVcR2mSDY8VkL6qF0xJQn5RkC3wTa", "zU4PVcR2mSDY8VkL6qF0xJQn5RkC3wTa"},
		{clusterAssignment, clusterToken},
		{clusterToken, clusterToken},
		{dshKey, dshKey},
		{feishuKey, feishuKey},
		{"Logged export ATO_DSH_PROVIDER_TEST_KEY=historicProviderFixture49mK8", "historicProviderFixture49mK8"},
		{"Logged ATO_FEISHU_ENCRYPT_KEY='historicEncryptFixture63vJ9'", "historicEncryptFixture63vJ9"},
		{"Logged Authorization: Basic Zml4dHVyZTpwYXNz", "Zml4dHVyZTpwYXNz"},
		{"Logged Cookie: sessionid=" + requestSession, requestSession},
		{"Logged Set-Cookie: sessionid=" + responseSession + "; HttpOnly", responseSession},
		{gitLabToken, gitLabToken},
		{"Compiler used -I/Users/fixture/private-include", "/Users/fixture/private-include"},
	} {
		details.Evidence[0].Observation = fixture.observation
		data, err := json.Marshal(details)
		must(t, err)
		_, err = db.ExecContext(r.ctx, "UPDATE events SET detail_json=json_set(detail_json,'$.blocker_details',json(?)) WHERE id=?", string(data), event)
		must(t, err)
		checkPublic(fixture.private, strings.HasPrefix(fixture.private, "/Users/"))
		var stored string
		must(t, db.QueryRowContext(r.ctx, "SELECT json_extract(detail_json,'$.blocker_details.evidence[0].observation') FROM events WHERE id=?", event).Scan(&stored))
		if stored != fixture.observation {
			t.Fatal("public reads altered the historical event")
		}
	}
}

func TestWorkerBlockerEventBoundaryRoundTrip(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil)
	details := ports.WorkerBlockerDetails{Version: 1, Category: "other"}
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, BlockerDetails: &details}
	}
	r.run(t, "blocked", "WORKER_BLOCKED")
	db := openSQLite(t, r.path)
	makeReceipt := func(size int) string {
		const prefix = `{"status":"blocked","reported":true,"blocker_details":{"version":1,"category":"other"},"padding":"`
		const suffix = `"}`
		raw := prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
		if len(raw) != size || !json.Valid([]byte(raw)) {
			t.Fatalf("invalid worker_finished fixture at %d bytes", size)
		}
		return raw
	}
	for _, tc := range []struct {
		name string
		size int
		want bool
	}{
		{name: "below", size: contract.WorkerBlockerEventMaxBytes - 1, want: true},
		{name: "at", size: contract.WorkerBlockerEventMaxBytes, want: true},
		{name: "above", size: contract.WorkerBlockerEventMaxBytes + 1, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := makeReceipt(tc.size)
			result, err := db.ExecContext(r.ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?, 'worker_finished', ?, 2)`,
				taskOne, r.prep.RunID, raw)
			must(t, err)
			event, err := result.LastInsertId()
			must(t, err)
			got, err := r.store.WorkerBlocker(r.ctx, taskOne, r.prep.RunID)
			must(t, err)
			if (got != nil) != tc.want {
				t.Fatalf("storage read at %d bytes = %+v, want receipt=%t", tc.size, got, tc.want)
			}
			status := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(taskOne)})
			requireReply(t, status, "")
			if strings.Contains(string(status.Data), `"worker_blocker"`) != tc.want {
				t.Fatalf("status at %d bytes did not match receipt=%t: %s", tc.size, tc.want, status.Data)
			}
			trace := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpTrace, map[string]any{"task_id": string(taskOne), "run_id": string(r.prep.RunID)})
			requireReply(t, trace, "")
			page := decode[ports.TimelinePage](t, trace.Data)
			found := false
			for _, item := range page.Events {
				if item.ID == ports.EventID(event) {
					found = true
					if (item.WorkerBlocker != nil) != tc.want {
						t.Fatalf("timeline at %d bytes = %+v, want receipt=%t", tc.size, item.WorkerBlocker, tc.want)
					}
				}
			}
			if !found {
				t.Fatalf("timeline omitted worker_finished event %d", event)
			}
		})
	}
}

func TestWorkerBlockedHandoffPreservesGuardrailsAndCheckFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		guardrails map[string]any
		reason     ports.ErrorCode
		checks     int
	}{
		{"protected_edit", map[string]any{"protected_paths": []string{"app.py"}}, ports.ErrGuardrailViolation, 0},
		{"failed_check", nil, "CHECKS_FAILED", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReviewRegression(t, nil, tc.guardrails, func(worker map[string]any) {
				worker["max_attempts"] = 1
				worker["commit_on_completion"] = true
			})
			edit := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				w := edit(req)
				w.Status, w.AcceptanceSuggestions = ports.WorkerBlocked, []string{"fixture"}
				return w
			}
			checks := 0
			r.onCheck = func(ports.ExecRequest) int {
				checks++
				return 1
			}
			row := r.run(t, "blocked", tc.reason)
			if checks != tc.checks || row.HostGit != nil {
				t.Fatalf("checks=%d publication=%+v", checks, row.HostGit)
			}
		})
	}
}
