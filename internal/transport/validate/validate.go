// Package validate performs shallow transport argument checks shared by every surface.
package validate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

var (
	taskID    = regexp.MustCompile(`^task-[0-9a-f]{32}$`)
	runID     = regexp.MustCompile(`^run-[0-9a-f]{32}$`)
	requestID = regexp.MustCompile(`^request-[0-9a-f]{32}$`)
	keyPat    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	memberID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	sha256    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	product   = regexp.MustCompile(`^product-[0-9a-f]{64}$`)
	receipt   = regexp.MustCompile(`^receipt-[0-9a-f]{64}$`)
	commit    = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)
)

// StrictObject parses a top-level JSON object using UseNumber and rejects trailing data.
func StrictObject(data []byte) (map[string]any, error) {
	if len(data) > 16*1024*1024 {
		return nil, &ports.APIError{Code: ports.ErrInvalidJSON, Message: "Invalid JSON document."}
	}
	raw, err := duplicateAwareObject(data)
	if err != nil {
		return nil, &ports.APIError{Code: ports.ErrInvalidJSON, Message: "Invalid JSON document."}
	}
	out := map[string]any{}
	for key, fragment := range raw {
		var value any
		dec := json.NewDecoder(bytes.NewReader(fragment))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			return nil, &ports.APIError{Code: ports.ErrInvalidJSON, Message: "Invalid JSON document."}
		}
		if err := rejectNonFinite(value); err != nil {
			return nil, &ports.APIError{Code: ports.ErrInvalidJSON, Message: "Invalid JSON document."}
		}
		out[key] = value
	}
	return out, nil
}

func duplicateAwareObject(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("expected object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("bad key")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate key")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		out[key] = raw
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data")
	}
	return out, nil
}

func rejectNonFinite(v any) error {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return fmt.Errorf("nonfinite")
		}
	case json.Number:
		if f, err := t.Float64(); err == nil && (math.IsNaN(f) || math.IsInf(f, 0)) {
			return fmt.Errorf("nonfinite")
		}
	case map[string]any:
		for _, child := range t {
			if err := rejectNonFinite(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range t {
			if err := rejectNonFinite(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// Arguments validates and normalizes arguments for an operation.
func Arguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, false, false)
}

// ClusterArguments also accepts cluster command pagination.
func ClusterArguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, false, true)
}

// LocalCLIArguments accepts the trusted local CLI's repository paths and unscoped inbox.
func LocalCLIArguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, true, false)
}

func arguments(op ports.Operation, args map[string]any, localCLI, cluster bool) (map[string]any, error) {
	if _, ok := catalog.LocalOperations[op]; !ok {
		return nil, &ports.APIError{Code: ports.ErrNotFound, Message: "The requested record is unavailable."}
	}
	out := map[string]any{}
	for k, v := range args {
		out[k] = v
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
	switch op {
	case ports.OpWorkerVersions, ports.OpWorkerVersionPreview, ports.OpWorkerVersionUpgrade, ports.OpWorkerVersionStatus:
		if !cluster {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
		raw, err := contract.Encode(out)
		if err != nil {
			return nil, err
		}
		if _, err := contract.ValidateArguments(op, raw, true); err != nil {
			return nil, err
		}
		if op == ports.OpWorkerVersions {
			if out["refresh"] == true && out["node"] == nil {
				return nil, usage()
			}
		} else if err := contract.ValidateWorkerVersionRequest(op, WorkerVersionRequest(out)); err != nil {
			return nil, err
		}
		return out, nil
	case ports.OpRuntimeStatus:
		if len(out) != 0 {
			return nil, usage()
		}
	case ports.OpRepositoryProvision:
		if !cluster {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
		raw, err := contract.Encode(out)
		if err != nil {
			return nil, err
		}
		if _, err = contract.ValidateArguments(op, raw, true); err != nil {
			return nil, err
		}
		remote, err := contract.ManagedRemote(out["remote"].(string))
		if err != nil {
			return nil, err
		}
		out["remote"] = remote
		return out, nil // The operation schema already checked every field.
	case ports.OpRepositories:
		if len(out) != 0 {
			return nil, usage()
		}
	case ports.OpWorktreeFacts:
		repo, err := requireText(out, "repo")
		if err != nil || len(out) != 1 || !contract.ValidAlias(repo) {
			return nil, usage()
		}
	case ports.OpRuntimeDrain:
		mode, err := requireText(out, "mode")
		if err != nil {
			return nil, err
		}
		if mode != "drain" && mode != "open" {
			return nil, usage()
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
	case ports.OpValidate, ports.OpSubmit:
		if _, exists := out["repo"]; cluster || exists {
			if _, err := requireText(out, "repo"); err != nil {
				return nil, err
			}
		}
		if _, err := requireAny(out, "spec"); err != nil {
			return nil, err
		}
		if v, ok := out["node"]; ok {
			text, ok := v.(string)
			if !ok || !keyPat.MatchString(text) {
				return nil, usage()
			}
		}
		if op == ports.OpSubmit {
			if _, err := requireKey(out, "request_id"); err != nil {
				return nil, err
			}
		}
	case ports.OpList:
		if v, ok := out["history_view"]; ok {
			view, valid := v.(string)
			if !valid || !task.ValidHistoryView(ports.TaskHistoryView(view)) {
				return nil, usage()
			}
		}
		optionalText(out, "repo")
		if _, ok := out["local_repo_path"]; ok {
			if _, err := requireText(out, "local_repo_path"); err != nil || out["repo"] != nil {
				return nil, usage()
			}
		}
		optionalTask(out, "parent_task_id")
		optionalTask(out, "cursor")
		optionalIntRange(out, "limit", 1, 100)
	case ports.OpTaskSurface:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if _, ok := out["child_task_id"]; ok {
			if _, err := requireTask(out, "child_task_id"); err != nil {
				return nil, err
			}
		}
		if v, ok := out["details"]; ok {
			if _, valid := v.(bool); !valid {
				return nil, usage()
			}
		}
		if _, ok := out["cursor"]; ok {
			if _, err := requireIntRange(out, "cursor", 0, math.MaxInt64); err != nil {
				return nil, err
			}
		}
		for key := range out {
			switch key {
			case "task_id", "child_task_id", "details", "cursor":
			default:
				return nil, usage()
			}
		}
		if _, paging := out["cursor"]; paging && out["details"] != true {
			return nil, usage()
		}
	case ports.OpActivity:
		for key := range out {
			switch key {
			case "task_id", "child_task_id":
				if _, err := requireTask(out, key); err != nil {
					return nil, err
				}
			case "after_cursor":
				s, ok := out[key].(string)
				if !ok || !activityCursor.MatchString(s) {
					return nil, usage()
				}
			case "limit":
				if _, err := requireIntRange(out, key, 1, 100); err != nil {
					return nil, err
				}
			default:
				return nil, usage()
			}
		}
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		return out, nil
	case ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent:
		return out, taskReadArguments(op, out, cluster)
	case ports.OpTaskGoal:
		if cluster {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
		if _, err := requireTask(out, "task_id"); err != nil || len(out) != 1 {
			return nil, usage()
		}
		return out, nil
	case ports.OpStatus:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		optionalTask(out, "child_task_id")
		optionalBool(out, "check_history")
		if _, ok := out["result_key"]; ok {
			if _, err := requireKey(out, "result_key"); err != nil {
				return nil, err
			}
		}
		if cluster {
			for key, bounds := range map[string][2]int64{"command_cursor": {0, math.MaxInt64}, "command_limit": {1, 100}} {
				if _, exists := out[key]; exists {
					if _, err := requireIntRange(out, key, bounds[0], bounds[1]); err != nil {
						return nil, err
					}
				}
			}
		}
		if _, present := out["overview"]; present {
			optionalBool(out, "overview")
			if _, valid := out["overview"]; !valid {
				return nil, usage()
			}
		}
	case ports.OpDiff, ports.OpTrace, ports.OpReviews, ports.OpInbox, ports.OpEvidence:
		_, hasTask := out["task_id"]
		_, hasChild := out["child_task_id"]
		if !localCLI || op != ports.OpInbox || hasTask || hasChild {
			if _, err := requireTask(out, "task_id"); err != nil {
				return nil, err
			}
		}
		if hasChild {
			if _, err := requireTask(out, "child_task_id"); err != nil {
				return nil, err
			}
		}
		if op == ports.OpDiff {
			optionalBool(out, "stat")
		}
		if op == ports.OpDiff || op == ports.OpEvidence && out["section"] == "diff" {
			_, run := out["run_id"]
			_, attempt := out["attempt"]
			if run != attempt {
				return nil, usage()
			}
			if attempt {
				if _, err := requireRun(out, "run_id"); err != nil {
					return nil, err
				}
				if _, err := requireIntRange(out, "attempt", 1, math.MaxInt32); err != nil {
					return nil, err
				}
				for key := range out {
					switch key {
					case "task_id", "child_task_id", "section", "run_id", "attempt", "stat":
					default:
						return nil, usage()
					}
				}
			} else if op == ports.OpEvidence {
				if err := normalizeTimeline(op, out); err != nil {
					return nil, err
				}
			}
		} else if op == ports.OpTrace || op == ports.OpEvidence {
			if _, exists := out["attempt"]; exists {
				return nil, usage()
			}
			if err := normalizeTimeline(op, out); err != nil {
				return nil, err
			}
		}
		if op == ports.OpReviews || op == ports.OpEvidence {
			for key, bounds := range map[string][2]int64{
				"group_id": {1, math.MaxInt64}, "review_id": {1, math.MaxInt64},
				"cursor": {0, math.MaxInt64}, "limit": {1, 20},
			} {
				if _, exists := out[key]; exists {
					if _, err := requireIntRange(out, key, bounds[0], bounds[1]); err != nil {
						return nil, err
					}
				}
			}
			if value, exists := out["member_id"]; exists {
				if member, ok := value.(string); !ok || !memberID.MatchString(member) {
					return nil, usage()
				}
			}
			if value, exists := out["section"]; op == ports.OpReviews && exists {
				if _, ok := value.(string); !ok {
					return nil, usage()
				}
			}
		}
		if op == ports.OpEvidence {
			optionalBool(out, "stat")
			optionalBool(out, "check_history")
			if value, exists := out["check_id"]; exists {
				id, ok := value.(string)
				if out["section"] != "checks" || !ok || !contract.ValidID(id, "check") {
					return nil, usage()
				}
			}
			if _, exists := out["wait_seconds"]; exists {
				if _, err := requireIntRange(out, "wait_seconds", 0, ports.CheckWaitMaxSeconds); out["section"] != "checks" || err != nil {
					return nil, usage()
				}
			}
		}
		if op == ports.OpInbox {
			for key, bounds := range map[string][2]int64{"cursor": {0, math.MaxInt64}, "limit": {1, 100}} {
				if _, exists := out[key]; exists {
					if _, err := requireIntRange(out, key, bounds[0], bounds[1]); err != nil {
						return nil, err
					}
				}
			}
		}
	case ports.OpStop, ports.OpResume:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
		optionalTask(out, "child_task_id")
		if op == ports.OpResume {
			if err := optionalLegacyTimeout(out, "timeout_seconds", localCLI); err != nil {
				return nil, err
			}
		}
	case ports.OpRecover:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
		if _, err := requireRun(out, "run_id"); err != nil {
			return nil, err
		}
		if _, err := requireSHA(out, "recovery_token"); err != nil {
			return nil, err
		}
		if _, err := requireSHA(out, "evidence_sha256"); err != nil {
			return nil, err
		}
		optionalTask(out, "child_task_id")
	case ports.OpInputAdd:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
		withdraw, _ := out["withdraw_input_id"].(string)
		supersedes, _ := out["supersedes_input_id"].(string)
		if withdraw != "" {
			if !contract.ValidID(withdraw, "input") || out["text"] != nil || out["materials"] != nil || out["source_ref"] != nil || out["supersedes_input_id"] != nil {
				return nil, usage()
			}
		} else {
			if _, err := requireText(out, "text"); err != nil {
				return nil, err
			}
			if out["withdraw_input_id"] != nil || out["supersedes_input_id"] != nil && !contract.ValidID(supersedes, "input") {
				return nil, usage()
			}
		}
		optionalTask(out, "child_task_id")
	case ports.OpInputList, ports.OpReceipts:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if op == ports.OpReceipts {
			if _, err := requireKey(out, "consumer"); err != nil {
				return nil, err
			}
			if _, detail := out["receipt_id"]; detail {
				_, cursor := out["cursor"]
				_, limit := out["limit"]
				if cursor || limit {
					return nil, usage()
				}
				if _, err := requireReceipt(out, "receipt_id"); err != nil {
					return nil, err
				}
			}
		}
		optionalIntRange(out, "cursor", 0, math.MaxInt64)
		optionalIntRange(out, "limit", 1, 100)
	case ports.OpReceiptAck:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "consumer"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
		if _, err := requireIntRange(out, "cursor", 1, math.MaxInt64); err != nil {
			return nil, err
		}
		if _, err := requireReceipt(out, "receipt_id"); err != nil {
			return nil, err
		}
	case ports.OpDecisionReceipt:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if !validDecisionOccurrence(out["occurrence_id"]) {
			return nil, usage()
		}
		optionalTask(out, "child_task_id")
	case ports.OpAnswer:
		_, hasTask := out["task_id"]
		_, hasChild := out["child_task_id"]
		if hasTask || hasChild || !localCLI {
			if _, err := requireTask(out, "task_id"); err != nil {
				return nil, err
			}
		}
		if _, err := requireRequest(out, "question_id"); err != nil {
			return nil, err
		}
		if _, err := requireText(out, "answer"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
		optionalTask(out, "child_task_id")
	case ports.OpAccept:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
		optionalTask(out, "child_task_id")
		_, productPresent := out["product_id"]
		_, runPresent := out["run_id"]
		_, genPresent := out["generation"]
		_, inputPresent := out["input_sha256"]
		if note, present := out["evidence"]; present {
			text, ok := note.(string)
			if !ok || !utf8.ValidString(text) || strings.ContainsRune(text, 0) || strings.TrimSpace(text) == "" {
				return nil, usage()
			}
			if len(text) > 8192 {
				if productPresent {
					return nil, &ports.APIError{Code: ports.ErrInvalidEvidence}
				}
				return nil, usage()
			}
		}
		if productPresent || runPresent || genPresent || inputPresent {
			reference, ok := out["product_id"].(string)
			if !ok || !product.MatchString(reference) {
				return nil, usage()
			}
			if _, err := requireRun(out, "run_id"); err != nil {
				return nil, err
			}
			if genPresent {
				if _, err := requireIntRange(out, "generation", 0, math.MaxInt64); err != nil {
					return nil, err
				}
			}
			if inputPresent {
				if !genPresent {
					return nil, usage()
				}
				if _, err := requireSHA(out, "input_sha256"); err != nil {
					return nil, err
				}
			}
		}
	case ports.OpResolve:
		if _, err := requireTask(out, "task_id"); err != nil {
			return nil, err
		}
		if _, err := requireKey(out, "request_id"); err != nil {
			return nil, err
		}
		if _, err := requireCommit(out, "commit"); err != nil {
			return nil, err
		}
		optionalTask(out, "child_task_id")
	case ports.OpNodes, ports.OpArtifact, ports.OpArtifactRead, ports.OpBinding:
		if op == ports.OpNodes {
			if len(out) != 0 {
				return nil, usage()
			}
		} else {
			if _, err := requireTask(out, "task_id"); err != nil {
				return nil, err
			}
			if op == ports.OpArtifactRead {
				if _, err := requireSHA(out, "artifact_id"); err != nil {
					return nil, err
				}
				optionalIntRange(out, "offset", 0, math.MaxInt64)
			}
		}
	}
	if value, exists := out["occurrence_id"]; exists && !validDecisionOccurrence(value) {
		return nil, usage()
	}
	for k := range out {
		if !knownField(op, k, localCLI, cluster) {
			return nil, usage()
		}
	}
	return out, nil
}

func maintenanceArguments(op ports.Operation, args map[string]any) error {
	if _, err := requireTask(args, "task_id"); err != nil {
		return err
	}
	if _, err := requireKey(args, "request_id"); err != nil {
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

func knownField(op ports.Operation, field string, localCLI, cluster bool) bool {
	if op == ports.OpDecisionReceipt {
		return field == "task_id" || field == "child_task_id" || field == "occurrence_id"
	}
	if field == "occurrence_id" {
		return op == ports.OpAnswer || op == ports.OpAccept
	}
	if field == "trace_version" || field == "page_cursor" || field == "event_id" || field == "source_instance" || field == "event_kinds" {
		return op == ports.OpTrace || op == ports.OpEvidence
	}
	// Allow path parameters and operation fields only.
	common := map[string]bool{
		"task_id": true, "child_task_id": true, "request_id": true, "repo": true, "spec": true,
		"parent_task_id": true, "cursor": true, "limit": true, "check_history": true, "stat": true,
		"mode": true, "question_id": true, "answer": true, "consumer": true, "receipt_id": true,
		"run_id": true, "recovery_token": true, "evidence_sha256": true, "text": true, "materials": true, "source_ref": op == ports.OpInputAdd,
		"commit": true, "evidence": true, "product_id": true, "generation": true, "input_sha256": true,
		"group_id": true, "review_id": true, "member_id": true, "section": true, "review_section": true,
		"artifact_id": true, "timeout_seconds": true, "offset": true, "node": op == ports.OpValidate || op == ports.OpSubmit,
		"withdraw_input_id": op == ports.OpInputAdd, "supersedes_input_id": op == ports.OpInputAdd,
		"attempt":  op == ports.OpDiff || op == ports.OpEvidence,
		"check_id": op == ports.OpEvidence, "wait_seconds": op == ports.OpEvidence,
		"details":          op == ports.OpTaskSurface,
		"expected_binding": op == ports.OpResume,
		"force":            localCLI && op == ports.OpResume,
		"foreground":       localCLI && (op == ports.OpSubmit || op == ports.OpResume),
		"local_repo_path":  localCLI && op == ports.OpList,
		"history_view":     op == ports.OpList,
		"overview":         op == ports.OpStatus,
		"command_cursor":   cluster && op == ports.OpStatus,
		"command_limit":    cluster && op == ports.OpStatus,
		"result_key":       op == ports.OpStatus,
	}
	return common[field]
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

func requireKey(m map[string]any, k string) (string, error) {
	s, err := requireText(m, k)
	if err != nil {
		return "", err
	}
	if !keyPat.MatchString(s) {
		return "", usage()
	}
	return s, nil
}

func requireTask(m map[string]any, k string) (string, error) {
	s, err := requireText(m, k)
	if err != nil {
		return "", err
	}
	if !taskID.MatchString(s) {
		return "", &ports.APIError{Code: ports.ErrInvalidID, Message: "Invalid identifier."}
	}
	return s, nil
}

func optionalTask(m map[string]any, k string) {
	if v, ok := m[k]; ok {
		if s, ok := v.(string); ok && taskID.MatchString(s) {
			m[k] = s
			return
		}
		delete(m, k)
	}
}

func requireRun(m map[string]any, k string) (string, error) {
	s, err := requireText(m, k)
	if err != nil {
		return "", err
	}
	if !runID.MatchString(s) {
		return "", &ports.APIError{Code: ports.ErrInvalidID, Message: "Invalid identifier."}
	}
	return s, nil
}

func requireRequest(m map[string]any, k string) (string, error) {
	s, err := requireText(m, k)
	if err != nil {
		return "", err
	}
	if !requestID.MatchString(s) {
		return "", &ports.APIError{Code: ports.ErrInvalidID, Message: "Invalid identifier."}
	}
	return s, nil
}

func requireSHA(m map[string]any, k string) (string, error) {
	s, err := requireText(m, k)
	if err != nil {
		return "", err
	}
	if !sha256.MatchString(s) {
		return "", usage()
	}
	return s, nil
}

func requireReceipt(m map[string]any, k string) (string, error) {
	s, err := requireText(m, k)
	if err != nil {
		return "", err
	}
	if !receipt.MatchString(s) {
		return "", usage()
	}
	return s, nil
}

func requireCommit(m map[string]any, k string) (string, error) {
	s, err := requireText(m, k)
	if err != nil {
		return "", err
	}
	if !commit.MatchString(s) {
		return "", usage()
	}
	return s, nil
}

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

func optionalLegacyTimeout(m map[string]any, k string, localCLI bool) error {
	if v, ok := m[k]; ok {
		switch n := v.(type) {
		case int64:
			if n >= 0 {
				return nil
			}
		case int:
			if n >= 0 {
				m[k] = int64(n)
				return nil
			}
		case json.Number:
			if sec, err := n.Int64(); err == nil && sec >= 0 {
				m[k] = sec
				return nil
			}
		case string:
			if localCLI && n != "" && !strings.ContainsFunc(n, func(r rune) bool { return r < '0' || r > '9' }) {
				if sec, err := strconv.ParseInt(n, 10, 64); err == nil {
					m[k] = sec
					return nil
				}
			}
		}
		return usage()
	}
	return nil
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
		if t != math.Trunc(t) {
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
