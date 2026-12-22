// Package validate performs shallow transport argument checks shared by every surface.
package validate

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

// StrictObject parses a JSON object and rejects duplicate keys at any depth.
func StrictObject(data []byte) (map[string]any, error) {
	return contract.ParseObject(data, ports.ErrInvalidJSON)
}

// Arguments validates and normalizes arguments for an operation.
func Arguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, false, false)
}

// ClusterArguments also accepts cluster command pagination.
func ClusterArguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, false, true)
}

// MCPArguments applies protocol-specific argument types where the CLI also
// accepts string-valued flags.
func MCPArguments(op ports.Operation, args map[string]any, cluster bool) (map[string]any, error) {
	if op != ports.OpReviews {
		return arguments(op, args, false, cluster)
	}
	if err := contract.CheckArguments(op, args, cluster); err != nil {
		return nil, err
	}
	out := maps.Clone(args)
	for _, key := range []string{"group_id", "review_id", "cursor", "limit"} {
		if v, ok := out[key]; ok {
			out[key], _ = asInt(v)
		}
	}
	return out, nil
}

// LocalCLIArguments accepts the trusted local CLI's repository paths and unscoped inbox.
func LocalCLIArguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, true, false)
}

func arguments(op ports.Operation, args map[string]any, localCLI, cluster bool) (map[string]any, error) {
	if _, ok := catalog.LocalOperations[op]; !ok {
		return nil, &ports.APIError{Code: ports.ErrNotFound, Message: "The requested record is unavailable."}
	}
	out := maps.Clone(args)
	if out == nil {
		out = make(map[string]any)
	}
	if ports.CommandKind(op).StandaloneMaintenance() {
		return out, maintenanceArguments(op, out)
	}
	if op == ports.OpExecutionBoard {
		_, err := ExecutionBoardQuery(out)
		return out, err
	}
	if op == ports.OpActionItems {
		return out, actionItemsArguments(out)
	}
	if catalog.IsResourceOperation(op) {
		return resourceArguments(op, out)
	}
	if !cluster && clusterOnlyArguments[op] {
		return nil, contract.Error(ports.ErrNotFound, nil)
	}
	for k := range out {
		if !knownField(op, k, localCLI, cluster) {
			return nil, usage()
		}
	}

	if rule := operationRules[op]; rule != nil {
		if err := rule(op, out, localCLI, cluster); err != nil {
			return nil, err
		}
	}
	if value, exists := out["occurrence_id"]; exists && !validDecisionOccurrence(value) {
		return nil, usage()
	}
	return out, nil
}

type operationRule func(ports.Operation, map[string]any, bool, bool) error

var clusterOnlyArguments = map[ports.Operation]bool{
	ports.OpWorkerVersions:       true,
	ports.OpWorkerVersionPreview: true,
	ports.OpWorkerVersionUpgrade: true,
	ports.OpWorkerVersionStatus:  true,
	ports.OpRepositoryProvision:  true,
}

var operationRules = map[ports.Operation]operationRule{
	ports.OpWorkerVersions:       workerVersionsArguments,
	ports.OpWorkerVersionPreview: workerVersionsArguments,
	ports.OpWorkerVersionUpgrade: workerVersionsArguments,
	ports.OpWorkerVersionStatus:  workerVersionsArguments,
	ports.OpRuntimeStatus:        emptyArguments,
	ports.OpRepositoryProvision:  repositoryProvisionArguments,
	ports.OpRepositories:         emptyArguments,
	ports.OpWorktreeFacts:        worktreeFactsArguments,
	ports.OpRuntimeDrain:         runtimeDrainArguments,
	ports.OpValidate:             validateArguments,
	ports.OpSubmit:               validateArguments,
	ports.OpList:                 listArguments,
	ports.OpTaskSurface:          taskSurfaceArguments,
	ports.OpActivity:             activityArguments,
	ports.OpTaskBrief:            taskReadRule,
	ports.OpTaskChanges:          taskReadRule,
	ports.OpTaskEvent:            taskReadRule,
	ports.OpTaskGoal:             taskGoalArguments,
	ports.OpStatus:               statusArguments,
	ports.OpDiff:                 diffArguments,
	ports.OpTrace:                diffArguments,
	ports.OpReviews:              diffArguments,
	ports.OpInbox:                diffArguments,
	ports.OpEvidence:             diffArguments,
	ports.OpStop:                 stopArguments,
	ports.OpResume:               stopArguments,
	ports.OpRecover:              recoverArguments,
	ports.OpInputAdd:             inputAddArguments,
	ports.OpInputList:            inputListArguments,
	ports.OpReceipts:             inputListArguments,
	ports.OpReceiptAck:           receiptAckArguments,
	ports.OpDecisionReceipt:      decisionReceiptArguments,
	ports.OpAnswer:               answerArguments,
	ports.OpAccept:               acceptArguments,
	ports.OpResolve:              resolveArguments,
	ports.OpNodes:                nodesArguments,
	ports.OpArtifact:             nodesArguments,
	ports.OpArtifactRead:         nodesArguments,
	ports.OpBinding:              nodesArguments,
}

func workerVersionsArguments(op ports.Operation, out map[string]any, _, _ bool) error {
	if err := contract.CheckArguments(op, out, true); err != nil {
		return err
	}
	if op == ports.OpWorkerVersions {
		if out["refresh"] == true && out["node"] == nil {
			return usage()
		}
	} else if err := contract.ValidateWorkerVersionRequest(op, WorkerVersionRequest(out)); err != nil {
		return err
	}
	return nil
}

func emptyArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if len(out) != 0 {
		return usage()
	}
	return nil
}

func repositoryProvisionArguments(op ports.Operation, out map[string]any, _, _ bool) error {
	if err := contract.CheckArguments(op, out, true); err != nil {
		return err
	}
	remote, err := contract.ManagedRemote(out["remote"].(string))
	if err != nil {
		return err
	}
	out["remote"] = remote
	return nil // The operation schema already checked every field.
}

func worktreeFactsArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	repo, err := requireText(out, "repo")
	if err != nil || len(out) != 1 || !contract.ValidAlias(repo) {
		return usage()
	}
	return nil
}

func runtimeDrainArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	mode, err := requireText(out, "mode")
	if err != nil {
		return err
	}
	if mode != "drain" && mode != "open" {
		return usage()
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	return nil
}

func validateArguments(op ports.Operation, out map[string]any, _, cluster bool) error {
	if _, exists := out["repo"]; cluster || exists {
		if _, err := requireText(out, "repo"); err != nil {
			return err
		}
	}
	if _, err := requireAny(out, "spec"); err != nil {
		return err
	}
	if v, ok := out["node"]; ok {
		text, ok := v.(string)
		if !ok || !contract.ValidRequestKey(text) {
			return usage()
		}
	}
	if op == ports.OpSubmit {
		if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
			return err
		}
	}
	return nil
}

func listArguments(_ ports.Operation, out map[string]any, _, cluster bool) error {
	if _, ok := out["node"]; ok && cluster {
		if err := requireString(out, "node", contract.ValidAlias); err != nil {
			return err
		}
	}
	if v, ok := out["history_view"]; ok {
		view, valid := v.(string)
		if !valid || !task.ValidHistoryView(ports.TaskHistoryView(view)) {
			return usage()
		}
	}
	optionalText(out, "repo")
	if _, ok := out["local_repo_path"]; ok {
		if _, err := requireText(out, "local_repo_path"); err != nil || out["repo"] != nil {
			return usage()
		}
	}
	if err := optionalTask(out, "parent_task_id"); err != nil {
		return err
	}
	if err := optionalTask(out, "cursor"); err != nil {
		return err
	}
	optionalIntRange(out, "limit", 1, 100)
	return nil
}

func taskSurfaceArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if _, ok := out["child_task_id"]; ok {
		if err := requireID(out, "child_task_id", "task"); err != nil {
			return err
		}
	}
	if v, ok := out["details"]; ok {
		if _, valid := v.(bool); !valid {
			return usage()
		}
	}
	if _, ok := out["cursor"]; ok {
		if _, err := requireIntRange(out, "cursor", 0, math.MaxInt64); err != nil {
			return err
		}
	}
	if _, paging := out["cursor"]; paging && out["details"] != true {
		return usage()
	}
	return nil
}

func activityArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	for key := range out {
		switch key {
		case "task_id", "child_task_id":
			if err := requireID(out, key, "task"); err != nil {
				return err
			}
		case "after_cursor":
			s, ok := out[key].(string)
			if !ok || !activityCursor.MatchString(s) {
				return usage()
			}
		case "limit":
			if _, err := requireIntRange(out, key, 1, 100); err != nil {
				return err
			}
		default:
			return usage()
		}
	}
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	return nil
}

func taskReadRule(op ports.Operation, out map[string]any, _, cluster bool) error {
	return taskReadArguments(op, out, cluster)
}

func taskGoalArguments(_ ports.Operation, out map[string]any, _, cluster bool) error {
	if cluster {
		return contract.Error(ports.ErrNotFound, nil)
	}
	if err := requireID(out, "task_id", "task"); err != nil || len(out) != 1 {
		return usage()
	}
	return nil
}

func statusArguments(_ ports.Operation, out map[string]any, _, cluster bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	optionalBool(out, "check_history")
	if _, ok := out["result_key"]; ok {
		if err := requireString(out, "result_key", contract.ValidRequestKey); err != nil {
			return err
		}
	}
	if cluster {
		for key, bounds := range map[string][2]int64{"command_cursor": {0, math.MaxInt64}, "command_limit": {1, 100}} {
			if _, exists := out[key]; exists {
				if _, err := requireIntRange(out, key, bounds[0], bounds[1]); err != nil {
					return err
				}
			}
		}
	}
	if _, present := out["overview"]; present {
		optionalBool(out, "overview")
		if _, valid := out["overview"]; !valid {
			return usage()
		}
	}
	return nil
}

func diffArguments(op ports.Operation, out map[string]any, localCLI, _ bool) error {
	_, hasTask := out["task_id"]
	_, hasChild := out["child_task_id"]
	if !localCLI || op != ports.OpInbox || hasTask || hasChild {
		if err := requireID(out, "task_id", "task"); err != nil {
			return err
		}
	}
	if hasChild {
		if err := requireID(out, "child_task_id", "task"); err != nil {
			return err
		}
	}
	if op == ports.OpDiff {
		optionalBool(out, "stat")
	}
	if op == ports.OpDiff || op == ports.OpEvidence && out["section"] == "diff" {
		_, run := out["run_id"]
		_, attempt := out["attempt"]
		if run != attempt {
			return usage()
		}
		if attempt {
			if err := requireID(out, "run_id", "run"); err != nil {
				return err
			}
			if _, err := requireIntRange(out, "attempt", 1, math.MaxInt32); err != nil {
				return err
			}
			for key := range out {
				switch key {
				case "task_id", "child_task_id", "section", "run_id", "attempt", "stat":
				default:
					return usage()
				}
			}
		} else if op == ports.OpEvidence {
			if err := normalizeTimeline(op, out); err != nil {
				return err
			}
		}
	} else if op == ports.OpTrace || op == ports.OpEvidence {
		if _, exists := out["attempt"]; exists {
			return usage()
		}
		if err := normalizeTimeline(op, out); err != nil {
			return err
		}
	}
	if op == ports.OpReviews || op == ports.OpEvidence {
		for key, bounds := range map[string][2]int64{
			"group_id": {1, math.MaxInt64}, "review_id": {1, math.MaxInt64},
			"cursor": {0, math.MaxInt64}, "limit": {1, 20},
		} {
			if _, exists := out[key]; exists {
				if _, err := requireIntRange(out, key, bounds[0], bounds[1]); err != nil {
					return err
				}
			}
		}
		if value, exists := out["member_id"]; exists {
			if member, ok := value.(string); !ok || !contract.ValidToken(member) {
				return usage()
			}
		}
		if value, exists := out["section"]; op == ports.OpReviews && exists {
			if _, ok := value.(string); !ok {
				return usage()
			}
		}
	}
	if op == ports.OpEvidence {
		optionalBool(out, "stat")
		optionalBool(out, "check_history")
		if value, exists := out["check_id"]; exists {
			id, ok := value.(string)
			if out["section"] != "checks" || !ok || !contract.ValidID(id, "check") {
				return usage()
			}
		}
		if _, exists := out["wait_seconds"]; exists {
			if _, err := requireIntRange(out, "wait_seconds", 0, ports.CheckWaitMaxSeconds); out["section"] != "checks" || err != nil {
				return usage()
			}
		}
	}
	if op == ports.OpInbox {
		for key, bounds := range map[string][2]int64{"cursor": {0, math.MaxInt64}, "limit": {1, 100}} {
			if _, exists := out[key]; exists {
				if _, err := requireIntRange(out, key, bounds[0], bounds[1]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func stopArguments(op ports.Operation, out map[string]any, localCLI, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	if value, exists := out["timeout_seconds"]; op == ports.OpResume && exists {
		if _, text := value.(string); text && !localCLI {
			return usage()
		}
		seconds, err := asInt(value)
		if err != nil || seconds < 0 {
			return usage()
		}
		delete(out, "timeout_seconds")
	}
	return nil
}

func recoverArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	if err := requireID(out, "run_id", "run"); err != nil {
		return err
	}
	if err := requireString(out, "recovery_token", validSHA); err != nil {
		return err
	}
	if err := requireString(out, "evidence_sha256", validSHA); err != nil {
		return err
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	return nil
}

func inputAddArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	withdraw, _ := out["withdraw_input_id"].(string)
	supersedes, _ := out["supersedes_input_id"].(string)
	if withdraw != "" {
		if !contract.ValidID(withdraw, "input") || out["text"] != nil || out["materials"] != nil || out["source_ref"] != nil || out["supersedes_input_id"] != nil {
			return usage()
		}
	} else {
		if _, err := requireText(out, "text"); err != nil {
			return err
		}
		if out["withdraw_input_id"] != nil || out["supersedes_input_id"] != nil && !contract.ValidID(supersedes, "input") {
			return usage()
		}
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	return nil
}

func inputListArguments(op ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if op == ports.OpReceipts {
		if err := requireString(out, "consumer", contract.ValidRequestKey); err != nil {
			return err
		}
		if _, detail := out["receipt_id"]; detail {
			_, cursor := out["cursor"]
			_, limit := out["limit"]
			if cursor || limit {
				return usage()
			}
			if err := requireString(out, "receipt_id", contract.ValidReceipt); err != nil {
				return err
			}
		}
	}
	optionalIntRange(out, "cursor", 0, math.MaxInt64)
	optionalIntRange(out, "limit", 1, 100)
	return nil
}

func receiptAckArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if err := requireString(out, "consumer", contract.ValidRequestKey); err != nil {
		return err
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	if _, err := requireIntRange(out, "cursor", 1, math.MaxInt64); err != nil {
		return err
	}
	if err := requireString(out, "receipt_id", contract.ValidReceipt); err != nil {
		return err
	}
	return nil
}

func decisionReceiptArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if !validDecisionOccurrence(out["occurrence_id"]) {
		return usage()
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	return nil
}

func answerArguments(_ ports.Operation, out map[string]any, localCLI, _ bool) error {
	_, hasTask := out["task_id"]
	_, hasChild := out["child_task_id"]
	if hasTask || hasChild || !localCLI {
		if err := requireID(out, "task_id", "task"); err != nil {
			return err
		}
	}
	if err := requireID(out, "question_id", "request"); err != nil {
		return err
	}
	if _, err := requireText(out, "answer"); err != nil {
		return err
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	return nil
}

func acceptArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	_, productPresent := out["product_id"]
	_, runPresent := out["run_id"]
	_, genPresent := out["generation"]
	_, inputPresent := out["input_sha256"]
	if note, present := out["evidence"]; present {
		text, ok := note.(string)
		if !ok || !utf8.ValidString(text) || strings.ContainsRune(text, 0) || strings.TrimSpace(text) == "" {
			return usage()
		}
		if len(text) > contract.MaxAcceptanceNoteBytes {
			if productPresent {
				return &ports.APIError{Code: ports.ErrInvalidEvidence}
			}
			return usage()
		}
	}
	if productPresent || runPresent || genPresent || inputPresent {
		reference, ok := out["product_id"].(string)
		if !ok || !contract.ValidProduct(ports.ProductID(reference)) {
			return usage()
		}
		if err := requireID(out, "run_id", "run"); err != nil {
			return err
		}
		if genPresent {
			if _, err := requireIntRange(out, "generation", 0, math.MaxInt64); err != nil {
				return err
			}
		}
		if inputPresent {
			if !genPresent {
				return usage()
			}
			if err := requireString(out, "input_sha256", validSHA); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveArguments(_ ports.Operation, out map[string]any, _, _ bool) error {
	if err := requireID(out, "task_id", "task"); err != nil {
		return err
	}
	if err := requireString(out, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	if err := requireString(out, "commit", validOID); err != nil {
		return err
	}
	if err := optionalTask(out, "child_task_id"); err != nil {
		return err
	}
	return nil
}

func nodesArguments(op ports.Operation, out map[string]any, _, _ bool) error {
	if op == ports.OpNodes {
		if len(out) != 0 {
			return usage()
		}
	} else {
		if err := requireID(out, "task_id", "task"); err != nil {
			return err
		}
		if op == ports.OpArtifactRead {
			if err := requireString(out, "artifact_id", validSHA); err != nil {
				return err
			}
			optionalIntRange(out, "offset", 0, math.MaxInt64)
		}
	}
	return nil
}

func maintenanceArguments(op ports.Operation, args map[string]any) error {
	if err := requireID(args, "task_id", "task"); err != nil {
		return err
	}
	if err := requireString(args, "request_id", contract.ValidRequestKey); err != nil {
		return err
	}
	allowed := map[string]bool{"task_id": true, "request_id": true}
	switch op {
	case ports.OpLand:
		for _, field := range []string{"push", "force_review"} {
			allowed[field] = true
			if v, exists := args[field]; exists {
				if _, ok := v.(bool); !ok {
					return usage()
				}
			}
		}
	case ports.OpRecheck:
		allowed["checks_only"] = true
		if v, ok := args["checks_only"]; ok && v != true && v != false {
			return usage()
		}
	case ports.OpCleanup:
		allowed["confirm"] = true
		if args["confirm"] != true {
			return usage()
		}
	case ports.OpAsk, ports.OpSetReviewer:
		allowed["kind"] = true
		if _, err := requireText(args, "kind"); err != nil {
			return err
		}
		var fields []string
		if op == ports.OpAsk {
			allowed["question"] = true
			if _, err := requireText(args, "question"); err != nil {
				return err
			}
			fields = []string{"reason", "continuation", "purpose_ref"}
		} else {
			fields = []string{"member_id", "model", "effort", "evidence"}
		}
		for _, key := range fields {
			allowed[key] = true
			if v, ok := args[key]; ok {
				if _, ok := v.(string); !ok {
					return usage()
				}
			}
		}
	}
	for key, value := range args {
		if !allowed[key] {
			return usage()
		}
		if s, ok := value.(string); ok && (len(s) > 8192 || strings.ContainsRune(s, 0)) {
			return usage()
		}
	}
	return nil
}

func validDecisionOccurrence(v any) bool {
	id, ok := v.(string)
	return ok && task.ValidOccurrence(id)
}

var activityCursor = regexp.MustCompile(`^[0-9]{19}-run-[0-9a-f]{32}:[0-9]{6}:[0-9]{13}(:[0-9]{6})?$`)

// These fields extend the shared network schema on specific transports.
var extraFields = map[ports.Operation][]string{
	ports.OpValidate:    {"node"},
	ports.OpSubmit:      {"node"},
	ports.OpList:        {"history_view"},
	ports.OpStop:        {"child_task_id"},
	ports.OpTrace:       {"event_kinds"},
	ports.OpEvidence:    {"event_kinds"},
	ports.OpResume:      {"expected_binding"},
	ports.OpBinding:     {"task_id"},
	ports.OpTaskGoal:    {"task_id"},
	ports.OpTaskBrief:   {"repo", "expand", "limit"},
	ports.OpTaskChanges: {"task_id", "since", "limit"},
	ports.OpTaskEvent:   {"task_id", "event_id"},
}

var localCLIFields = map[ports.Operation][]string{
	ports.OpSubmit: {"foreground"},
	ports.OpResume: {"force", "foreground"},
	ports.OpList:   {"local_repo_path"},
}

func knownField(op ports.Operation, field string, localCLI, cluster bool) bool {
	return contract.OperationField(op, field, cluster) || slices.Contains(extraFields[op], field) ||
		localCLI && slices.Contains(localCLIFields[op], field)
}

func usage() error {
	return &ports.APIError{Code: ports.ErrUsage, Message: "Invalid command arguments."}
}

func requireText(m map[string]any, k string) (string, error) {
	v, ok := m[k]
	if !ok {
		return "", usage()
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return "", usage()
	}
	m[k] = s
	return s, nil
}

func optionalText(m map[string]any, k string) {
	if v, ok := m[k]; ok {
		if s, ok := v.(string); ok && s != "" {
			m[k] = s
		} else {
			delete(m, k)
		}
	}
}

func requireAny(m map[string]any, k string) (any, error) {
	v, ok := m[k]
	if !ok {
		return nil, usage()
	}
	return v, nil
}

func requireString(m map[string]any, key string, valid func(string) bool) error {
	text, err := requireText(m, key)
	if err != nil || !valid(text) {
		return usage()
	}
	return nil
}

func requireID(m map[string]any, key, kind string) error {
	text, err := requireText(m, key)
	if err != nil {
		return err
	}
	return contract.RequireID(text, kind)
}

func optionalTask(m map[string]any, k string) error {
	if v, ok := m[k]; ok {
		if s, ok := v.(string); ok && contract.ValidID(s, "task") {
			m[k] = s
			return nil
		}
		return usage()
	}
	return nil
}

func validSHA(s string) bool { return contract.ValidSHA(ports.SHA256(s)) }
func validOID(s string) bool { return contract.ValidOID(ports.GitOID(s)) }

func optionalBool(m map[string]any, k string) {
	if v, ok := m[k]; ok {
		switch t := v.(type) {
		case bool:
			m[k] = t
		case string:
			if t == "true" || t == "false" {
				m[k] = t == "true"
			} else {
				delete(m, k)
			}
		default:
			delete(m, k)
		}
	}
}

func requireIntRange(m map[string]any, k string, min, max int64) (int64, error) {
	v, ok := m[k]
	if !ok {
		return 0, usage()
	}
	n, err := asInt(v)
	if err != nil || n < min || n > max {
		return 0, usage()
	}
	m[k] = n
	return n, nil
}

func optionalIntRange(m map[string]any, k string, min, max int64) {
	if v, ok := m[k]; ok {
		if n, err := asInt(v); err == nil && n >= min && n <= max {
			m[k] = n
			return
		}
		delete(m, k)
	}
}

func requireJSONIntRange(args map[string]any, key string, low, high int64) error {
	switch args[key].(type) {
	case int, int64, json.Number:
		_, err := requireIntRange(args, key, low, high)
		return err
	default:
		return usage()
	}
}

func asInt(v any) (int64, error) {
	switch t := v.(type) {
	case int64:
		return t, nil
	case int:
		return int64(t), nil
	case float64:
		if t != math.Trunc(t) || t < -0x1p63 || t >= 0x1p63 {
			return 0, fmt.Errorf("non-int")
		}
		return int64(t), nil
	case json.Number:
		return strconv.ParseInt(string(t), 10, 64)
	case string:
		return strconv.ParseInt(t, 10, 64)
	default:
		return 0, fmt.Errorf("bad type")
	}
}
