package nativeevidence

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestNativeEvidenceVerifiesOfflineCampaign(t *testing.T) {
	f := newEvidenceFixture(t)
	f.doc.RealTaskID, f.doc.SyntheticTaskID = "task-real", "task-synthetic"
	realArgs := json.RawMessage(`{"repo":"demo","spec":{"objective":"fixture 任务"},"request_id":"real-key"}`)
	syntheticArgs := json.RawMessage(`{"request_id":"synthetic-key","spec":{"objective":"fixture 任务"},"repo":"demo"}`)
	f.artifact("real-submit.intent.json", fixtureJSON(t, intent{Arguments: realArgs, PreparedAt: 1}))
	f.artifact("synthetic-submit.intent.json", fixtureJSON(t, intent{Arguments: syntheticArgs, PreparedAt: 1}))
	f.artifact("lifecycle-keys.json", `{"keys":{"stop":"stop","resume":"resume","stop-final":"stop-final"},"prepared_at":1}`)
	f.artifact("marker.txt", marker)
	f.artifact("state/runtime/run-1/stdout.jsonl", completeTurn+"\n")
	f.artifact("authority.json", fixtureJSON(t, map[string]any{
		"missing_bearer": 401, "wrong_bearer": 401,
		"READER": map[string]any{
			"tools":         readTools,
			"answer_denial": json.RawMessage(`{"error":{"code":"FORBIDDEN"}}`),
			"submit_denial": json.RawMessage(`{"error":{"code":"FORBIDDEN"}}`),
		},
		"BOT": json.RawMessage(`{"answer_denial":{"error":{"code":"FORBIDDEN"}}}`),
	}))
	f.artifact("cleanup.json", `{
		"credential_copies_removed":true,"temp_removed":true,"live_config_auth_unchanged":true,"credential_scan_clean":true,
		"groups":[{"pid":2147483647,"birth":"fixture","exited":true}],"ports":[{"closed":true},{"closed":true}]
	}`)
	realDigest := f.state("state", f.doc.RealTaskID, "completed", "real-key", realArgs)
	syntheticDigest := f.state("synthetic", f.doc.SyntheticTaskID, "stopped", "synthetic-key", syntheticArgs)
	f.capture("stdio-submit", "stdio", "structured_content", realArgs, f.doc.RealTaskID, realDigest,
		"ato_repositories", "ato_validate", "ato_submit")
	f.capture("stdio-final", "stdio", "content", realArgs, f.doc.RealTaskID, realDigest,
		"ato_list", "ato_status", "ato_diff", "ato_trace", "ato_reviews", "ato_inbox")
	f.capture("http-replay", "http", "structuredContent", realArgs, f.doc.RealTaskID, realDigest,
		"ato_repositories", "ato_validate", "ato_submit", "ato_list", "ato_status", "ato_diff", "ato_trace", "ato_reviews", "ato_inbox")
	f.capture("http-lifecycle", "http", "structuredContent", syntheticArgs, f.doc.SyntheticTaskID, syntheticDigest,
		"ato_submit", "ato_stop", "ato_resume", "ato_stop", "ato_status", "ato_trace", "ato_inbox")
	f.save()
	if err := f.verify(); err != nil {
		t.Fatal(err)
	}
	f.requireInvocations("--version\n")
	for name, want := range f.doc.Artifacts {
		if got, err := fileDigest(filepath.Join(f.dir, name)); err != nil || got != want {
			t.Fatalf("%s changed during verification: %s, %v", name, got, err)
		}
	}

	// A worker completion witnessed only by a file outside the hashed manifest
	// cannot qualify the campaign.
	delete(f.doc.Artifacts, "state/runtime/run-1/stdout.jsonl")
	f.save()
	requireError(t, f.verify(), "Unhashed/missing required evidence: state/runtime/run-1/stdout.jsonl")
}

func (f *evidenceFixture) capture(name, transport, resultField string, submit json.RawMessage, task, digest string, tools ...string) {
	f.t.Helper()
	config := `{"mcp_servers":{"ato":{"args":["mcp","--stdio"]}}}`
	if transport == "http" {
		config = `{"mcp_servers":{"ato":{"url":"http://127.0.0.1:1/mcp","bearer_token_env_var":"ATO_SERVER_TOKEN_BOT"}}}`
	}
	f.doc.Sessions = append(f.doc.Sessions, session{Name: name, Transport: transport, Expected: tools, Started: 2})
	f.artifact(name+".config.json", config)
	f.artifact(name+".prompt.json", "{}")
	f.artifact(name+".process.json", "{}")
	f.artifact(name+".stderr", "")
	lines := []string{`{"type":"turn.started"}`}
	for _, tool := range tools {
		var data any = map[string]any{}
		var args = json.RawMessage("{}")
		switch tool {
		case "ato_submit":
			args = submit
			data = map[string]string{"task_id": task, "spec_sha256": digest}
		case "ato_status":
			data = json.RawMessage(`{"status":"completed","completion_notification":{"state":"unsupported"},"checks":[{"state":"passed"}]}`)
		case "ato_diff":
			data = json.RawMessage(`{"files":["marker.txt"]}`)
		}
		envelope := map[string]any{"ok": true, "data": data}
		var result any = map[string]any{resultField: envelope}
		if resultField == "content" {
			result = map[string]any{"content": []map[string]string{{"type": "text", "text": fixtureJSON(f.t, envelope)}}}
		}
		lines = append(lines, fixtureJSON(f.t, map[string]any{
			"type": "item.completed",
			"item": map[string]any{
				"type": "mcp_tool_call", "server": "ato", "tool": tool,
				"status": "completed", "arguments": args, "result": result,
			},
		}))
	}
	lines = append(lines, completeTurn)
	f.artifact(name+".jsonl", strings.Join(lines, "\n")+"\n")
}

func (f *evidenceFixture) state(state, task, status, key string, arguments json.RawMessage) string {
	f.t.Helper()
	const spec = `{"objective":"fixture 任务"}`
	digest := contract.SHA256([]byte(spec))
	taskPath := filepath.Join(f.dir, state, "ato.db")
	writeFixture(f.t, taskPath, "")
	db := openFixtureDB(f.t, taskPath)
	for _, ddl := range []string{
		taskSchema,
		"CREATE TABLE runs (id TEXT, task_id TEXT, kind TEXT, timeout_seconds INTEGER)",
		"CREATE TABLE events (task_id TEXT, kind TEXT, detail_json TEXT)",
		"CREATE TABLE checks (id INTEGER PRIMARY KEY, task_id TEXT, run_id TEXT, attempt INTEGER, criterion_id TEXT, state TEXT)",
	} {
		if _, err := db.Exec(ddl); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO tasks VALUES (?, '/fixture', 'repo-fixture', ?, ?, 'mcp', NULL, ?, 1)", task, spec, digest, status); err != nil {
		f.t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO runs VALUES ('run-1', ?, 'initial', NULL)", task); err != nil {
		f.t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO events VALUES (?, 'task_submitted', '{}')", task); err != nil {
		f.t.Fatal(err)
	}
	if state == "state" {
		if _, err := db.Exec("INSERT INTO checks VALUES (1, ?, 'run-1', 1, 'marker', 'passed')", task); err != nil {
			f.t.Fatal(err)
		}
	} else {
		if _, err := db.Exec("INSERT INTO runs VALUES ('run-2', ?, 'resume', NULL)", task); err != nil {
			f.t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO events VALUES
			(?, 'synthetic_native_boundary', '{}'), (?, 'synthetic_native_boundary', '{}'),
			(?, 'task_resumed', '{"execution_policy":"observer_only","execution_deadline":null}')`, task, task, task); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		f.t.Fatal(err)
	}

	journalPath := filepath.Join(f.dir, state, "transport-requests.db")
	journal := openFixtureDB(f.t, journalPath)
	if _, err := journal.Exec("CREATE TABLE requests (state TEXT, task_id TEXT, operation TEXT, key_hash TEXT, args_hash TEXT)"); err != nil {
		f.t.Fatal(err)
	}
	_, requestDigest, err := contract.LocalRequestDigest("submit", ports.JSONDocument(arguments), &ports.Repository{Root: "/fixture", Key: "repo-fixture"})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := journal.Exec("INSERT INTO requests VALUES ('complete', ?, 'submit', ?, ?)", task, contract.RequestKeyDigest(ports.RequestKey(key)), requestDigest); err != nil {
		f.t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		f.t.Fatal(err)
	}
	for _, name := range []string{state + "/ato.db", state + "/transport-requests.db"} {
		hash, err := fileDigest(filepath.Join(f.dir, name))
		if err != nil {
			f.t.Fatal(err)
		}
		f.doc.Artifacts[name] = hash
	}
	return string(digest)
}
