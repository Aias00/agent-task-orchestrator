package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestForegroundCloseCLI(t *testing.T) {
	for _, outcome := range []string{"stopped", "blocked"} {
		t.Run(outcome, func(t *testing.T) { verifyForegroundClose(t, outcome) })
	}
}

func verifyForegroundClose(t *testing.T, outcome string) {
	f := newRuntimeCLI(t, fixtureWorkerOK)
	const taskID ports.TaskID = "task-00000000000000000000000000000011"
	var runID ports.RunID = "run-00000000000000000000000000000011"
	ctx := t.Context()
	binding := ports.TaskBinding{ID: taskID, Kind: ports.StandaloneTask,
		Repository: ports.Repository{Root: f.repo, Key: ports.RepoKey(filepath.Join(f.repo, ".git"))}}
	head, err := exec.CommandContext(ctx, "git", "-C", f.repo, "rev-parse", "HEAD").Output()
	requireNoError(t, err)
	spec := ports.FrozenSpec{Repo: binding.Repository, Base: ports.GitOID(strings.TrimSpace(string(head))),
		Document: ports.JSONDocument(`{"schema_version":1,"worker_contract":{"agent":{"kind":"codex"},"acceptance":[{"id":"review","kind":"manual","description":"Sign off"}]}}`)}
	spec.Digest = contract.SHA256(spec.Document)
	repository := gitops.Repository{WorktreesDir: host.LayoutFromEnv().WorktreesDir}
	wt, err := repository.Create(ctx, binding, spec)
	requireNoError(t, err)
	_, err = f.store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &wt},
		Run: &ports.RunPreparation{Task: binding, RunID: runID, Kind: ports.RunInitial, Frozen: spec}})
	requireNoError(t, err)
	call := func(code ports.ErrorCode, args ...string) json.RawMessage {
		t.Helper()
		cmd := exec.CommandContext(ctx, f.bin, append([]string{"--ato-cli-fixture"}, args...)...)
		cmd.Dir = f.root
		raw, err := cmd.Output()
		reply := value[envelope.Result](t, raw)
		if reply.OK != (code == "") || (err == nil) != reply.OK || (!reply.OK && (reply.Error == nil || reply.Error.Code != code)) {
			t.Fatalf("%q: got %s (%v), want %s", args, raw, err, code)
		}
		return reply.Data
	}
	task := string(taskID)
	request := func(run, tests string) []string {
		return []string{"project", "close-foreground", task, "--run-id", run, "--operator", "Fixture owner", "--delivery-repo", "team/external",
			"--commit", strings.Repeat("a", 40), "--static-review", "Approved in review 42", "--product-tests", tests}
	}
	req := request(string(runID), "not_run")
	call(ports.ErrNotResumable, req...)
	if outcome == "blocked" {
		identity, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
		requireNoError(t, err)
		claimed, err := f.store.ClaimRun(ctx, ports.RunClaim{TaskID: taskID, RunID: runID, Identity: identity})
		requireNoError(t, err)
		row, err := f.store.Task(ctx, taskID)
		requireNoError(t, err)
		_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: claimed.Binding, ExpectedRevision: row.Revision, State: "blocked"})
		requireNoError(t, err)
	}
	stop := ports.StopRequest{TaskID: taskID, ExpectedRun: &runID}
	_, err = f.store.RequestStop(ctx, stop)
	requireNoError(t, err)
	requireNoError(t, f.store.SettleStop(ctx, stop, ports.ProcessAbsent))
	prepared, err := f.store.Task(ctx, taskID)
	requireNoError(t, err)
	before := value[map[string]json.RawMessage](t, call("", "status", task, "--check-history"))
	if string(before["status"]) != `"stopped"` {
		t.Fatalf("initial task state: %s", before["status"])
	}
	call("", "input-add", task, "--request-id", "operator-handoff-context", "--text", "Synthetic operator context")
	call(ports.ErrStaleRequest, request("run-"+strings.Repeat("0", 32), "not_run")...)
	call(ports.ErrInvalidEvidence, request(string(runID), "unknown")...)
	receipt := value[ports.ForegroundClosure](t, call("", req...))
	if receipt.TaskID != taskID || receipt.RunID != runID || receipt.RunOutcome != outcome || receipt.Source != "operator_attestation" ||
		receipt.InputRevision != 1 || receipt.SpecDigest != prepared.Spec.Digest || receipt.ObservedProduct != "" ||
		receipt.Actor != "@local" || receipt.Operator != "Fixture owner" || receipt.ProductTests != "not_run" || receipt.ReceiptID == "" ||
		receipt.DeliveryRepo != "team/external" || receipt.StaticReview != "Approved in review 42" || string(receipt.DeliveryCommit) != strings.Repeat("a", 40) {
		t.Fatalf("wrong closure receipt: %+v", receipt)
	}
	if replay := value[ports.ForegroundClosure](t, call("", req...)); replay != receipt {
		t.Fatalf("replayed receipt changed: %+v", replay)
	}
	call(ports.ErrDecisionConflict, request(string(runID), "passed")...)
	call(ports.ErrInputTaskCompleted, "input-add", task, "--request-id", "post-closure", "--text", "Late synthetic context")
	call(ports.ErrNotResumable, "resume", task)
	call(ports.ErrNotResumable, "project", "recheck", task)
	call(ports.ErrChecksRequired, "accept", task)
	_, err = f.store.PrepareRun(ctx, ports.RunPreparation{Task: binding, RunID: "run-00000000000000000000000000000012", Kind: ports.RunResume, ExpectedRowRevision: prepared.Revision})
	if err == nil || envelope.FromError(err).Error.Code != ports.ErrBusy {
		t.Fatalf("stale resume: %v", err)
	}
	after := value[map[string]json.RawMessage](t, call("", "status", task, "--check-history"))
	verify := func(row map[string]json.RawMessage) {
		t.Helper()
		if string(row["status"]) != `"completed"` || string(row["reason"]) != `"FOREGROUND_CLOSED"` || value[ports.ForegroundClosure](t, row["foreground_closure"]) != receipt {
			t.Fatalf("missing foreground closure for %s", row["task_id"])
		}
	}
	verify(after)
	for _, key := range []string{"run_history", "checks", "check_history", "criterion_evidence", "acceptance", "product", "delivery", "completion_notification"} {
		if !reflect.DeepEqual(before[key], after[key]) {
			t.Errorf("closure changed %s", key)
		}
	}
	history := value[[]struct{ Phase, Outcome string }](t, after["run_history"])
	if len(history) != 1 || history[0].Outcome != outcome || history[0].Phase != "settled" {
		t.Fatalf("run history: %+v", history)
	}
	list := value[struct{ Tasks []map[string]json.RawMessage }](t, call("", "list", "--repo", f.repo))
	if len(list.Tasks) != 1 {
		t.Fatalf("unexpected listing: %d tasks", len(list.Tasks))
	}
	verify(list.Tasks[0])
	surface := value[struct {
		Task struct{ Status, Reason string }
	}](t, call("", "task-surface", task))
	if surface.Task.Status != "completed" || surface.Task.Reason != "FOREGROUND_CLOSED" {
		t.Fatalf("surface: %+v", surface.Task)
	}
	trace := value[struct {
		Events []struct {
			Kind   string
			Detail json.RawMessage
		}
	}](t, call("", "project", "trace", task, "--limit", "20"))
	count := 0
	for _, ev := range trace.Events {
		if ev.Kind == ports.ForegroundClosedEvent {
			count++
			if value[ports.ForegroundClosure](t, ev.Detail) != receipt {
				t.Error("trace and receipt differ")
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d closure events", count)
	}
}
