package record

import (
	"context"
	"fmt"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ParentTrace projects changed scheduler checkpoints from the frozen DAG.
func ParentTrace(before, after ports.ParentSnapshot) []ports.LifecycleEntry {
	var entries []ports.LifecycleEntry
	if before.Status != after.Status || before.Stop != after.Stop || before.Epoch != after.Epoch {
		entries = append(entries, ports.LifecycleEntry{TaskID: after.Task.ID, Kind: "parent_checkpoint", State: string(after.Status),
			Facts: map[string]any{"control_epoch": after.Epoch, "stop_requested": after.Stop}})
	}
	previous := make(map[ports.TaskID]ports.ChildSnapshot, len(before.Children)+1)
	for _, c := range before.Children {
		previous[c.Task.ID] = c
	}
	previous[before.Final.Task.ID] = before.Final
	add := func(c ports.ChildSnapshot) {
		old := previous[c.Task.ID]
		data, _ := Decode[Object](string(c.Document))
		oldData, _ := Decode[Object](string(old.Document))
		attempt := Get[int](data, "launch_attempts")
		if old.State == c.State && old.Generation == c.Generation && Equal(old.RunID, c.RunID) &&
			attempt == Get[int](oldData, "launch_attempts") && (old.Manifest == nil) == (c.Manifest == nil) {
			return
		}
		facts := map[string]any{"generation": c.Generation, "launch_attempt": attempt, "manifest_frozen": c.Manifest != nil,
			"control_epoch": after.Epoch}
		if node := lifecycleMemberNode(after, c); node != nil {
			facts["node_id"] = *node
		}
		entries = append(entries, ports.LifecycleEntry{TaskID: c.Task.ID, RunID: c.RunID,
			Kind: "member_checkpoint", State: c.State, Facts: facts})
	}
	for _, c := range after.Children {
		add(c)
	}
	add(after.Final)
	return entries
}

func LifecycleView(b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot) ports.LifecycleView {
	out := ports.LifecycleView{TaskID: b.ID, ParentID: b.ParentID, Kind: b.Kind, Sources: make(map[string]ports.LifecyclePage)}
	if p == nil {
		return out
	}
	out.State, out.Stop, out.Epoch = string(p.Status), &p.Stop, &p.Epoch
	doc, _ := Decode[Object](string(p.Document))
	origin := Get[[]string](doc, "origin")
	if len(origin) > 0 {
		out.Origin = LifecycleOrigin(origin[0])
	}
	if ch != nil {
		out.State, out.RunID = ch.State, ch.RunID
		return out
	}
	add := func(c ports.ChildSnapshot) {
		m := ports.LifecycleMember{TaskID: c.Task.ID, Kind: c.Task.Kind, State: c.State, Generation: c.Generation, RunID: c.RunID}
		m.NodeID = lifecycleMemberNode(*p, c)
		out.Members = append(out.Members, m)
	}
	for _, c := range p.Children {
		add(c)
	}
	add(p.Final)
	return out
}

func LifecycleOrigin(kind string) string {
	switch kind {
	case "cli", "api", "mcp", "codex", "agy", "cursor", "cluster", "cluster_host_git", "child_task":
		return kind
	default:
		return ""
	}
}

func LifecycleAdmission(ctx context.Context) map[string]any {
	if a := ports.Ingress(ctx); a != nil {
		return map[string]any{"ingress_id": a.ID, "operation_id": a.LogicalID}
	}
	return nil
}

func lifecycleMemberNode(p ports.ParentSnapshot, c ports.ChildSnapshot) *ports.NodeID {
	if c.Task.Node != nil {
		return &c.Task.Node.Node
	}
	if c.Task.ID == p.Final.Task.ID {
		return p.Definition.FinalExecution
	}
	for _, child := range p.Definition.Children {
		if child.Name == c.Task.ChildName {
			return child.Execution
		}
	}
	return nil
}

// LifecycleFacts projects bounded owner metadata for both local and remote evidence.
func LifecycleFacts(kind, raw string) (string, map[string]any) {
	switch kind {
	case ports.WorkerProtocolActivityEvent:
		if fact := ports.DecodeWorkerProtocolActivity(Document(raw)); fact != nil {
			return kind, map[string]any{"worker_activity": fact}
		}
		return kind, nil
	case ports.RemoteDeliveryIntentEvent, ports.RemoteDeliveryOpenedEvent, ports.RemoteDeliveryObservedEvent:
		event, err := Decode[struct {
			Scope       ports.RemoteDeliveryScope       `json:"scope"`
			Observation ports.RemoteDeliveryObservation `json:"observation"`
		}](raw)
		if err != nil {
			return kind, nil
		}
		facts := make(map[string]any)
		if contract.ValidOID(event.Scope.Source) {
			facts["source_commit"] = event.Scope.Source
		}
		if contract.ValidRemoteDeliveryRef(event.Scope.Ref) {
			facts["target_ref"] = event.Scope.Ref
		}
		if contract.ValidOID(event.Observation.Head) {
			facts["remote_head"] = event.Observation.Head
		}
		switch event.Observation.State {
		case "verified", "not_contained", "proof_unavailable", "remote_unavailable", "target_absent":
			facts["state"] = event.Observation.State
		}
		return kind, facts
	case "node_command", "task_created", "run_prepared", "run_request_prepared", "run_launch_reserved", "run_launch_settled", "run_launch_reconciled",
		"runtime_run_owner", "worker_dispatch_open", "worker_dispatch_resolved", "worker_started", "worker_finished", "worker_usage",
		ports.AttemptBeforeEvent, ports.AttemptAfterEvent, "worker_process_observed", "native_turn_started", "native_turn_terminal", "native_input_rejected", "worker_handoff", "worker_context_rejected", "worker_failure_evidence", "worker_cleanup_blocked", "runtime_incident", "runtime_reconciliation",
		"verification_dispatch_open", "verification_dispatch_resolved", ports.CheckExecutionStartedEvent, "checks_finished", "recheck_completed",
		"review_turn_started", "review_turn_recorded", "review_result_recorded", "review_turn_failed", "review_group_interrupted",
		"acpx_ack_intent", "acpx_ack", "acpx_capability_witness", "question_opened", "question_answered", "acceptance_recorded",
		"task_input_stored", "task_input_snapshot", "task_input_offer", "native_input_grant", "native_input_offered", "native_input_ack",
		"native_input_reconciled", "task_input_continuation_required", "host_git_finalization", "stop_requested", "stop_observed",
		"run_settled", "execution_stage_changed", "dependency_manifest", "notification_enqueued", "notification_disposed", "notification_dispatch_intent", "notification_sent":
	default:
		return "unclassified_event", nil
	}
	doc, _ := Decode[Object](raw)
	facts := make(map[string]any)
	for _, key := range []string{"lease_epoch", "control_version", "revision", "attempt", "generation", "dispatch_id", "covered_revision", "reconciled_event_id"} {
		if n, err := strconv.ParseInt(string(doc[key]), 10, 64); err == nil && n >= 0 {
			facts[key] = n
		}
	}
	for _, key := range []string{"checks_only", "verification_only", "passed", "checks_passed", "worker_timed_out", "reported", "queue_receipt"} {
		if v := string(doc[key]); v == "true" || v == "false" {
			facts[key] = v == "true"
		}
	}
	for _, key := range []string{"state", "outcome", "source", "provider", "run_kind", "worker_transport", "status", "State"} {
		switch v := Get[string](doc, key); v {
		case "applied", "unknown", "prepared", "not_issued", "rejected", "pending", "started", "recorded",
			"completed", "blocked", "waiting_input", "stopped", "failed", "passed", "operator_reconciled",
			"launching", "running", "settled", "checks", "review", "worker", "sent", "muted", "cancelled", "unsupported", "needs_input", "initial", "resume", "recheck", "host_git",
			"codex", "codex_cli", "codex_mcp", "codex_app", "codex_acpx", "dsh", "agy", "cursor", "claude", "pi", "batch", "app_server":
			if key == "State" {
				key = "state"
			}
			facts[key] = v
		}
	}
	for key, prefix := range map[string]string{"ingress_id": "ingress", "operation_id": "op", "command_id": "command", "notice_id": "notice", "request_id": "request"} {
		if v := Get[string](doc, key); contract.ValidID(v, prefix) {
			facts[key] = v
		}
	}
	if kind == "execution_stage_changed" {
		switch stage := Get[string](doc, "stage"); stage {
		case "implement", "review_rework", "verification_repair", "verify", "review":
			facts["stage"] = stage
		}
	}
	if kind == "node_command" {
		switch op := ports.CommandKind(Get[string](doc, "operation")); op {
		case ports.CommandSubmit, ports.CommandResume, ports.CommandStop, ports.CommandAnswer, ports.CommandAccept, ports.CommandRecover, ports.CommandResolve:
			facts["operation"] = op
		}
	}
	return kind, facts
}

// DAGLifecycleFacts applies the public lifecycle allowlist to a scheduler receipt.
func DAGLifecycleFacts(kind, raw string) (string, map[string]any) {
	switch kind {
	case "parent_admitted", "parent_checkpoint", "parent_stop_requested", "member_checkpoint":
	default:
		return "unclassified_event", nil
	}
	doc, _ := Decode[Object](raw)
	facts := make(map[string]any)
	for _, key := range []string{"generation", "launch_attempt", "control_epoch"} {
		if n, err := strconv.ParseInt(string(doc[key]), 10, 64); err == nil && n >= 0 {
			facts[key] = n
		}
	}
	for _, key := range []string{"stop_requested", "manifest_frozen"} {
		if v := string(doc[key]); v == "true" || v == "false" {
			facts[key] = v == "true"
		}
	}
	return kind, facts
}

func ValidateLifecyclePage(cursor int64, limit int) error {
	if cursor < 0 || limit < 1 || limit > 100 {
		return Error(ports.ErrUsage)
	}
	return nil
}

func CollectLifecyclePage(next func() bool, rowErr func() error, limit int, prefix string, parent ports.TaskID, scan func() (ports.LifecycleEntry, error)) (ports.LifecyclePage, error) {
	out := ports.LifecyclePage{Entries: []ports.LifecycleEntry{}}
	for next() {
		if len(out.Entries) == limit {
			cursor := out.Entries[limit-1].Cursor
			out.Next = &cursor
			break
		}
		entry, err := scan()
		if err != nil {
			return out, err
		}
		if prefix != "" {
			entry.EventID = fmt.Sprintf("%s:%s:%d", prefix, parent, entry.Cursor)
		}
		out.Entries = append(out.Entries, entry)
	}
	return out, rowErr()
}
