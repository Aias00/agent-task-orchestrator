package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// Run both admissions through the executable and the detached executor.
// Only the provider is replaced. CLI replay must use the committed run.
func TestSuccessorDetachedCLI(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+`/bin/cat > "$ATO_FIXTURE_ROOT/prompt"
printf '%s\n' "called" >> "$ATO_FIXTURE_ROOT/calls"
printf '%s\n' '{"version":2,"type":"worker.result","payload":{"self_checks":[],"status":"blocked","summary":"fixture blocked","gaps":[{"id":"test","category":"missing_evidence","reason":"check_receipt_missing","subject":{"kind":"criterion","ref":"check"},"evidence":[],"suggested_action":"verify"}],"acceptance_suggestions":[]}}' > "$destination"
`)
	args := f.spec(t, `{"objective":"fixture","scope":"local","authorization":"fixture","max_attempts":2,"acceptance":[{"id":"check","kind":"command","description":"fixture check","checks":[["true"]]}]}`, "")
	id := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
	row := requireRuntimeState(t, f, id, "blocked", "WORKER_BLOCKED")
	awaitExit := func(id ports.TaskID) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			run, err := f.store.ActiveRunID(t.Context(), id)
			requireNoError(t, err)
			if run != nil {
				entry, err := f.store.Run(t.Context(), *run)
				requireNoError(t, err)
				if entry.State == ports.RunSettled && entry.Executor != nil {
					obs, err := (platform.Inspector{}).Inspect(t.Context(), *entry.Executor)
					if err == nil && (obs.Disposition == ports.ProcessAbsent || obs.Disposition == ports.ProcessOther) {
						return
					}
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("executor did not exit: %s", id)
	}
	awaitExit(id)
	call := func(op string, r task.SuccessorRequest) json.RawMessage {
		t.Helper()
		path := filepath.Join(f.root, "request.json")
		raw, err := json.Marshal(r)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(path, raw, 0600))
		return f.call(t, "successor", op, path)
	}
	req := task.SuccessorRequest{Task: id, Agent: json.RawMessage(`{"kind":"codex","model":"fixture-successor"}`)}
	preview := value[task.SuccessorPreview](t, call("preview", req))
	if preview.Expected.Spec != row.Spec.Digest || len(preview.HandoffOptions) == 0 {
		t.Fatal("missing source evidence")
	}
	req.HandoffRefs = []task.HandoffRef{{Recipient: "author", Ref: preview.HandoffOptions[0]}}
	preview = value[task.SuccessorPreview](t, call("preview", req))
	req.Request = "fixture-successor"
	req.Expected = &preview.Expected
	receipt := value[sqlite.SuccessorReceipt](t, call("create", req))
	if receipt.Target == id || receipt.Target == "" || receipt.Run == "" {
		t.Fatal("invalid receipt")
	}
	if value[sqlite.SuccessorReceipt](t, call("lookup", task.SuccessorRequest{Task: id, Request: req.Request})) != receipt {
		t.Fatal("lookup changed run")
	}
	awaitExit(receipt.Target)
	requireRuntimeState(t, f, receipt.Target, "blocked", "WORKER_BLOCKED")
	if value[sqlite.SuccessorReceipt](t, call("create", req)) != receipt {
		t.Fatal("replay changed run")
	}
	calls, err := os.ReadFile(filepath.Join(f.root, "calls"))
	requireNoError(t, err)
	prompt, err := os.ReadFile(filepath.Join(f.root, "prompt"))
	requireNoError(t, err)
	var message struct {
		Payload struct {
			Evidence []struct{ Digest string } `json:"successor_evidence"`
		}
	}
	requireNoError(t, json.Unmarshal(prompt, &message))
	if strings.Count(string(calls), "called") != 2 || len(message.Payload.Evidence) != 1 || message.Payload.Evidence[0].Digest == "" {
		t.Fatal("missing handoff or duplicate dispatch")
	}
}
