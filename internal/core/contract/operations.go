package contract

import (
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const TracePageLimit = 20
const MaxAcceptanceNoteBytes = 8192

type OperationDescription struct {
	Operation   ports.Operation
	Scope       ports.Scope
	Mutation    bool
	Description string
	Schema      ports.JSONDocument
}

type operation struct {
	op          ports.Operation
	scope       ports.Scope
	mutation    bool
	description string
	properties  object
	required    []string
}

func op(id ports.Operation, scope ports.Scope, mutation bool, description string, properties object, required ...string) operation {
	if properties == nil {
		properties = object{}
	}
	if required == nil {
		required = []string{}
	}
	return operation{id, scope, mutation, description, properties, required}
}

func combine(objects ...object) object {
	out := object{}
	for _, obj := range objects {
		maps.Copy(out, obj)
	}
	return out
}

func schema(properties object, required ...string) object {
	if required == nil {
		required = []string{}
	}
	return object{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

func stringRule(minimum, maximum int, pattern string) object {
	rule := object{"type": "string", "minLength": minimum, "maxLength": maximum}
	if pattern != "" {
		rule["pattern"] = pattern
	}
	return rule
}

func byteStringRule(minimum, maximum int, pattern string) object {
	return combine(stringRule(minimum, maximum, pattern), object{"x-maxBytes": maximum})
}

func intRule(low, high int64) object {
	return object{"type": "integer", "minimum": low, "maximum": high}
}

func arrayRule(item object, minItems, maxItems int) object {
	return object{"type": "array", "items": item, "minItems": minItems, "maxItems": maxItems}
}

func choice(items ...string) object { return object{"type": "string", "enum": items} }
func pattern(s string) string       { return "^" + s + "$" }

var (
	booleanRule         = object{"type": "boolean"}
	taskIDRule          = stringRule(0, 37, pattern(`task-[0-9a-f]{32}`))
	runIDRule           = stringRule(0, 36, pattern(`run-[0-9a-f]{32}`))
	keyRule             = stringRule(0, 128, pattern(keyPattern))
	receiptIDRule       = stringRule(1, 72, pattern(`receipt-[0-9a-f]{64}`))
	memberRule          = stringRule(0, 128, pattern(tokenPattern))
	shaRule             = stringRule(1, 64, pattern(`[0-9a-f]{64}`))
	previewSelectorRule = stringRule(1, 64, pattern(`(task-[0-9a-f]{32}|`+oidPattern+`)`))
	commitRule          = stringRule(1, 64, pattern(oidPattern))
	aliasRule           = stringRule(1, 64, pattern(aliasPattern))
	legacyTimeoutRule   = combine(intRule(0, math.MaxInt64), object{"deprecated": true,
		"description": "Optional historical value. ATO task execution has no deadline."})
	reviewSections = []string{"groups", "members", "findings", "checked_items", "residual_risks", "legacy", "responses",
		"revised_findings", "revised_checked_items", "revised_residual_risks"}
)

const activityCursorPattern = `^[0-9]{19}-run-[0-9a-f]{32}:[0-9]{6}:[0-9]{13}(:[0-9]{6})?$`

func resumeBindingSchema() object {
	nullable := func(rule object) object {
		return object{"anyOf": []object{rule, {"type": "null"}}}
	}
	return schema(object{"run_id": nullable(runIDRule), "generation": nullable(intRule(0, math.MaxInt64)),
		"control_epoch": nullable(intRule(0, math.MaxInt64)), "only_if_blocked": booleanRule},
		"run_id", "generation", "control_epoch")
}

var networkOperations = operationTable()

func operationTable() []operation {
	task := object{"task_id": taskIDRule}
	child := combine(task, object{"child_task_id": taskIDRule})
	mut := combine(child, object{"request_id": keyRule})
	page := object{"cursor": intRule(0, math.MaxInt64), "limit": intRule(1, 100)}
	tracePage := object{"cursor": intRule(0, math.MaxInt64), "limit": intRule(1, TracePageLimit)}
	timeline := object{"event_kinds": arrayRule(stringRule(1, 64, timelineEventKind.String()), 0, MaxTimelineEventKinds), "trace_version": intRule(1, 1), "run_id": runIDRule,
		"event_id": intRule(1, math.MaxInt64), "page_cursor": byteStringRule(1, ports.TimelineCursorMax, ""), "source_instance": shaRule}
	reviewIDs := object{"group_id": intRule(1, math.MaxInt64), "review_id": intRule(1, math.MaxInt64), "member_id": memberRule}
	material := combine(schema(object{"path": boundedRule(512), "commit": commitRule}), object{"minProperties": 1})
	read, control, human, maintain := ports.ScopeRead, ports.ScopeControl, ports.ScopeHuman, ports.ScopeMaintain
	return []operation{
		op(ports.OpRuntimeStatus, maintain, false, "Read witnessed service identity, compatibility and drain inventory.", nil),
		op(ports.OpRuntimeDrain, maintain, true, "Persist a runtime admission drain or reopen admission.",
			object{"mode": choice("drain", "open"), "request_id": keyRule}, "mode", "request_id"),
		op(ports.OpRepositories, read, false, "List repository aliases available to this principal.", nil),
		op(ports.OpNodes, read, false, "List execution nodes available to this principal.", nil),
		op(ports.OpWorktreeFacts, read, false, "Read narrowly granted live Git worktree facts for one repository.", object{"repo": aliasRule}, "repo"),
		op(ports.OpValidate, control, false, "Validate a local task workspace spec or a spec for an allowed repository.",
			object{"repo": stringRule(1, 8192, ""), "spec": object{"type": "object"}}, "spec"),
		op(ports.OpSubmit, control, true, "Submit asynchronously and use the returned task ID to read status and evidence.",
			object{"repo": stringRule(1, 8192, ""), "spec": object{"type": "object"}, "request_id": keyRule}, "spec", "request_id"),
		op(ports.OpList, read, false, "List authorized standalone tasks, parents and children.",
			object{"repo": stringRule(1, 8192, ""), "history_view": choice(string(ports.HistoryDefault), string(ports.HistoryOnly),
				string(ports.HistoryArchived), string(ports.HistoryAll), string(ports.HistoryPendingAcceptance)), "parent_task_id": taskIDRule, "cursor": taskIDRule, "limit": page["limit"]}),
		op(ports.OpActivity, read, false, "Read bounded semantic activity for the current run.", combine(child, object{"after_cursor": stringRule(1, 100, activityCursorPattern), "limit": page["limit"]}), "task_id"),
		op(ports.OpStatus, read, false, "Read task execution, checks, reviewer, STOP and Git finalization facts.",
			combine(child, object{"check_history": booleanRule, "overview": booleanRule, "result_key": keyRule}), "task_id"),
		op(ports.OpTaskSurface, read, false, "Read task coordination and input coverage.",
			combine(child, object{"details": booleanRule, "cursor": tracePage["cursor"]}), "task_id"),
		op(ports.OpDiff, read, false, "Read bounded task changes.", combine(child, object{"stat": booleanRule, "run_id": runIDRule, "attempt": intRule(1, math.MaxInt32)}), "task_id"),
		op(ports.OpReviews, read, false, "Read paginated review history and cross-review responses.",
			combine(child, tracePage, reviewIDs, object{"section": choice(reviewSections...)}), "task_id"),
		op(ports.OpTrace, read, false, "Read recent task events or page forward by task event ID.",
			combine(child, tracePage, timeline), "task_id"),
		op(ports.OpStop, control, true, "Request durable STOP.", mut, "task_id", "request_id"),
		op(ports.OpRecover, human, true, "Record a human reconciliation of unknown execution or input delivery.",
			combine(mut, object{"run_id": runIDRule, "recovery_token": shaRule, "evidence_sha256": shaRule}),
			"task_id", "request_id", "run_id", "recovery_token", "evidence_sha256"),
		op(ports.OpResume, control, true, "Resume an eligible task or retry verified Git publication.",
			combine(mut, object{"timeout_seconds": legacyTimeoutRule, "expected_binding": resumeBindingSchema()}), "task_id", "request_id"),
		op(ports.OpInputAdd, control, true, "Store, withdraw or supersede bounded task material.",
			combine(mut, object{"text": byteStringRule(1, 8192, nonblankPattern), "materials": arrayRule(material, 0, 8), "source_ref": sourceReferenceSchema(),
				"withdraw_input_id":   stringRule(1, 38, pattern(`input-[0-9a-f]{32}`)),
				"supersedes_input_id": stringRule(1, 38, pattern(`input-[0-9a-f]{32}`))}),
			"task_id", "request_id"),
		op(ports.OpInputList, read, false, "Read ordered task input records.", combine(child, page), "task_id"),
		op(ports.OpReceipts, read, false, "Read a parent receipt page or one receipt by ID. Omit cursor and limit for detail.",
			combine(task, page, object{"consumer": keyRule, "receipt_id": receiptIDRule}), "task_id", "consumer"),
		op(ports.OpReceiptAck, control, true, "Acknowledge a parent receipt cursor or record an explicit read, claim, or diagnosis for a current notice occurrence.",
			combine(task, object{"consumer": keyRule, "request_id": keyRule,
				"cursor": intRule(1, math.MaxInt64), "receipt_id": receiptIDRule,
				"follow_through": choice(string(ports.FollowRead), string(ports.FollowTakeover), string(ports.FollowDiagnose)), "occurrence_id": shaRule}),
			"task_id", "request_id"),
		op(ports.OpInbox, read, false, "Read open human questions for one allowed task.", combine(child, page), "task_id"),
		op(ports.OpActionItems, read, false, "Page authorized questions, manual acceptance, reconciliation, and controller follow-through.",
			object{"repo": aliasRule, "parent_task_id": taskIDRule, "cursor": shaRule, "limit": page["limit"], "questions_only": booleanRule}),
		op(ports.OpAnswer, human, true, "Record an explicit human answer.",
			combine(mut, object{"question_id": stringRule(0, 40, pattern(`request-[0-9a-f]{32}`)), "answer": byteStringRule(1, 8192, nonblankPattern),
				"occurrence_id": decisionOccurrenceRule()}),
			"task_id", "question_id", "answer", "request_id"),
		op(ports.OpAccept, human, true, "Record human acceptance for the bound product.",
			combine(mut, object{"evidence": byteStringRule(1, MaxAcceptanceNoteBytes, nonblankPattern), "product_id": stringRule(1, 72, pattern(`product-[0-9a-f]{64}`)),
				"run_id": runIDRule, "generation": intRule(0, 16), "input_sha256": shaRule, "occurrence_id": decisionOccurrenceRule()}), "task_id", "request_id"),
		op(ports.OpDecisionReceipt, human, false, "Read a recorded answer or acceptance decision.",
			combine(child, object{"occurrence_id": decisionOccurrenceRule()}), "task_id", "occurrence_id"),
		op(ports.OpResolve, control, true, "Record the exact resolved integration commit.",
			combine(mut, object{"commit": commitRule}), "task_id", "request_id", "commit"),
		op(ports.OpEvidence, read, false, "Read authorized task evidence.",
			combine(child, tracePage, timeline, reviewIDs, object{"preview_mode": choice("pair", "ordered_dependencies", "scope"), "preview_cache": choice("only"),
				"left":  previewSelectorRule,
				"right": previewSelectorRule, "base_oid": commitRule,
				"section": choice("merge_preview", "stall_diagnosis", "manifest", "history", "spec", "execution", "diff",
					"reviews", "trace", "runtime", "usage", "incidents", "run_usage", "execution_timeline", "standalone_delivery", "context", "run_eval", "attribution", "attempts", "verification_plan", "dependency_preview", "version_diff", "checks"),
				"check_id": stringRule(1, 38, pattern(`check-[0-9a-f]{32}`)), "wait_seconds": intRule(0, ports.CheckWaitMaxSeconds),
				"review_section": choice(reviewSections...), "stat": booleanRule, "check_history": booleanRule, "attempt": intRule(1, math.MaxInt32)}), "task_id"),
	}
}

func sourceReferenceSchema() object {
	return schema(object{"version": intRule(1, 1), "system": boundedRule(64), "project": boundedRule(256),
		"scope": boundedRule(64), "locator": boundedRule(1024), "checksum": boundedRule(128),
		"applicability": boundedRule(256), "witness": boundedRule(256), "excerpt_sha256": shaRule},
		"version", "system", "project", "scope", "locator", "checksum", "applicability", "witness", "excerpt_sha256")
}

func buildOperations(cluster bool) []operation {
	maintenanceText := byteStringRule(1, 8192, nonblankPattern)
	optionalMaintenanceText := byteStringRule(0, 8192, "")
	entries := append(slices.Clone(networkOperations),
		op(ports.OpBinding, ports.ScopeRead, false, "Read agent binding witnessed for a task.", object{"task_id": taskIDRule}, "task_id"),
		op(ports.OpLand, ports.ScopeMaintain, true, "Land a verified standalone product on the execution host.",
			object{"task_id": taskIDRule, "request_id": keyRule, "push": booleanRule, "force_review": booleanRule}, "task_id", "request_id"),
		op(ports.OpRecheck, ports.ScopeMaintain, true, "Recheck a retained verification run.",
			object{"task_id": taskIDRule, "request_id": keyRule, "checks_only": booleanRule}, "task_id", "request_id"),
		op(ports.OpCleanup, ports.ScopeMaintain, true, "Remove an eligible worktree.",
			object{"task_id": taskIDRule, "request_id": keyRule, "confirm": booleanRule}, "task_id", "request_id", "confirm"),
		op(ports.OpAsk, ports.ScopeControl, true, "Record a human question.",
			object{"task_id": taskIDRule, "request_id": keyRule, "kind": maintenanceText, "question": maintenanceText,
				"reason": optionalMaintenanceText, "continuation": optionalMaintenanceText, "purpose_ref": optionalMaintenanceText}, "task_id", "request_id", "kind", "question"),
		op(ports.OpSetReviewer, ports.ScopeMaintain, true, "Configure the task's reviewer.",
			object{"task_id": taskIDRule, "request_id": keyRule, "kind": maintenanceText, "member_id": optionalMaintenanceText,
				"model": optionalMaintenanceText, "effort": optionalMaintenanceText, "evidence": optionalMaintenanceText}, "task_id", "request_id", "kind"))
	if !cluster {
		entries = append(entries,
			op(ports.OpTaskGoal, ports.ScopeRead, false, "Read the task's authorized goal lineage and evidence coverage.", object{"task_id": taskIDRule}, "task_id"),
			op(ports.OpTaskBrief, ports.ScopeRead, false, "Read the authorized local task brief.",
				object{"repo": aliasRule, "expand": booleanRule, "limit": intRule(1, ports.TaskBriefMaxRows)}),
			op(ports.OpTaskChanges, ports.ScopeRead, false, "Read changes strictly after a task event.",
				object{"task_id": taskIDRule, "since": byteStringRule(1, 64, ""), "limit": intRule(1, ports.TaskChangesMaxRows)}, "task_id", "since"),
			op(ports.OpTaskEvent, ports.ScopeRead, false, "Read one authorized task event.",
				object{"task_id": taskIDRule, "event_id": byteStringRule(1, 64, "")}, "task_id", "event_id"))
	}
	if cluster {
		provider := stringRule(1, 10, "^(codex|claude|cursor|pi)$")
		version := stringRule(1, 48, workerVersion.String())
		entries = append(entries,
			op(ports.OpWorkerVersions, ports.ScopeRead, false, "Read Worker version inventory.",
				object{"node": aliasRule, "refresh": booleanRule}),
			op(ports.OpWorkerVersionPreview, ports.ScopeRead, false, "Preview an exact Worker version.",
				object{"node": aliasRule, "provider": provider, "version": version}, "node", "provider", "version"),
			op(ports.OpWorkerVersionUpgrade, ports.ScopeMaintain, true, "Install and verify an exact Worker version.",
				object{"node": aliasRule, "provider": provider, "version": version, "confirm": booleanRule, "request_id": keyRule},
				"node", "provider", "version", "confirm", "request_id"),
			op(ports.OpWorkerVersionStatus, ports.ScopeMaintain, false, "Read the caller's Worker upgrade receipt.",
				object{"node": aliasRule, "request_id": keyRule}, "node", "request_id"))
		entries = append(entries, op(ports.OpRepositoryProvision, ports.ScopeMaintain, true, "Provision a managed Git repository for the calling operator.",
			object{"node": aliasRule, "remote": stringRule(1, 2048, ""), "request_id": keyRule}, "node", "remote", "request_id"))
	}
	return append(entries,
		op(ports.OpGithubPREvidence, ports.ScopeRead, false, "Read cached GitHub PR evidence. MCP refresh=true requires control and request_id.",
			object{"repo": aliasRule, "number": intRule(1, math.MaxInt32), "refresh": booleanRule, "request_id": keyRule}, "repo", "number"),
		op(ports.OpGithubPRRefresh, ports.ScopeControl, true, "Refresh one visible GitHub PR with refresh=true and read access.",
			object{"repo": aliasRule, "number": intRule(1, math.MaxInt32), "refresh": booleanRule, "request_id": keyRule}, "repo", "number", "refresh", "request_id"),
		op(ports.OpGithubBoard, ports.ScopeRead, false, "Read the authorized GitHub dashboard snapshot.",
			object{"year": intRule(2008, 2100), "date": stringRule(10, 10, pattern(`\d{4}-\d{2}-\d{2}`)), "repo": aliasRule}),
		op(ports.OpGithubSync, ports.ScopeControl, true, "Synchronize cached GitHub dashboard data for tracked repositories.",
			object{"repo": aliasRule, "request_id": keyRule}, "request_id"),
		op(ports.OpGithubRepoAdd, ports.ScopeControl, true, "Start tracking a GitHub repository bound to an ATO repository alias.",
			object{"repo": aliasRule, "color_tag": stringRule(0, 32, pattern(`[A-Za-z0-9#_.\- ,()]*`)), "request_id": keyRule}, "repo", "request_id"),
		op(ports.OpGithubRepoUpdate, ports.ScopeControl, true, "Change the enabled flag or color tag of a tracked GitHub repository.",
			object{"repo": aliasRule, "enabled": booleanRule, "color_tag": stringRule(0, 32, pattern(`[A-Za-z0-9#_.\- ,()]*`)), "request_id": keyRule}, "repo", "request_id"),
		op(ports.OpGithubRepoRemove, ports.ScopeControl, true, "Stop tracking a GitHub repository and drop its cached dashboard rows.",
			object{"repo": aliasRule, "request_id": keyRule}, "repo", "request_id"),
		op(ports.OpArtifact, ports.ScopeRead, false, "Export an idle task's complete binary patch and manifest.",
			object{"task_id": taskIDRule}, "task_id"),
		op(ports.OpArtifactRead, ports.ScopeRead, false, "Read a bounded artifact chunk.",
			object{"task_id": taskIDRule, "artifact_id": shaRule, "offset": intRule(0, MaxParentBytes)}, "task_id", "artifact_id"))
}

func operationProperties(entry operation, cluster bool) object {
	props := maps.Clone(entry.properties)
	if cluster {
		switch entry.op {
		case ports.OpValidate, ports.OpSubmit, ports.OpList, ports.OpActionItems:
			props["node"] = aliasRule
		case ports.OpStatus:
			props["command_cursor"], props["command_limit"] = intRule(0, math.MaxInt64), intRule(1, 100)
		}
	}
	return props
}

var operationSets = map[bool][]operation{
	false: buildOperations(false),
	true:  buildOperations(true),
}

var operationByID = func() map[bool]map[ports.Operation]operation {
	out := make(map[bool]map[ports.Operation]operation, len(operationSets))
	for cluster, entries := range operationSets {
		index := make(map[ports.Operation]operation, len(entries))
		for _, entry := range entries {
			entry.properties = operationProperties(entry, cluster)
			index[entry.op] = entry
		}
		out[cluster] = index
	}
	return out
}()

var argumentPatterns = func() map[string]*regexp.Regexp {
	out := make(map[string]*regexp.Regexp)
	for _, entries := range operationByID {
		for _, entry := range entries {
			for _, property := range entry.properties {
				rule, _ := property.(object)
				if pattern, _ := rule["pattern"].(string); pattern != "" && pattern != nonblankPattern {
					out[pattern] = regexp.MustCompile(pattern)
				}
			}
		}
	}
	return out
}()

// CommandScope returns the same scope used at admission. The controller
// rechecks it against the command principal at the boundary of a new effect.
func CommandScope(kind ports.CommandKind) ports.Scope {
	if op, ok := operationByID[true][ports.Operation(kind)]; ok {
		return op.scope
	}
	return operationByID[false][ports.Operation(kind)].scope
}

const ToolProfileRouter = "router"

// ToolProfileAllows applies the operation allowlist at ingress and when a
// retained command is about to execute under the current policy.
func ToolProfileAllows(profile string, op ports.Operation) bool {
	if profile != ToolProfileRouter {
		return profile == ""
	}
	switch op {
	case ports.OpRepositories, ports.OpNodes, ports.OpList, ports.OpActivity,
		ports.OpStatus, ports.OpTaskSurface, ports.OpDiff, ports.OpReviews,
		ports.OpTrace, ports.OpInputList, ports.OpReceipts, ports.OpInbox,
		ports.OpActionItems, ports.OpEvidence, ports.OpBinding,
		ports.OpArtifact, ports.OpArtifactRead,
		ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent, ports.OpTaskGoal,
		ports.OpWorktreeFacts, ports.OpValidate, ports.OpSubmit:
		return true
	default:
		return false
	}
}

// BooleanOperationField reports whether an operation takes a boolean argument.
func BooleanOperationField(op ports.Operation, field string) bool {
	rule, _ := operationByID[true][op].properties[field].(object)
	if rule == nil {
		rule, _ = operationByID[false][op].properties[field].(object)
	}
	return rule["type"] == "boolean"
}

// Operations returns shared discovery facts. The transport owns routing,
// topology-specific CLI-only operations and the REST/MCP protocol envelopes.
func Operations(cluster, mcp bool) ([]OperationDescription, error) {
	return describeSurface(cluster, mcp, false)
}

// DeploymentOperations describes the normal desktop listener. It accepts
// the local forms plus explicit node placement and command pagination.
func DeploymentOperations(mcp bool) ([]OperationDescription, error) {
	return describeSurface(false, mcp, true)
}

func describeSurface(cluster, mcp, enrolled bool) ([]OperationDescription, error) {
	entries := operationSets[cluster]
	out := make([]OperationDescription, 0, len(entries))
	for _, entry := range entries {
		if mcp && !mcpOperation(entry.op, cluster) {
			continue
		}
		props := operationProperties(entry, cluster || enrolled)
		var variants []object
		if entry.op == ports.OpValidate || entry.op == ports.OpSubmit {
			submission := submissionSchema(cluster)
			props["spec"] = submission
			specVariants := submission["oneOf"].([]object)
			if cluster {
				variants = []object{
					{"required": []string{"node"}, "properties": object{"spec": specVariants[0]}},
					{"not": object{"required": []string{"node"}}, "properties": object{"spec": specVariants[1]}},
				}
			} else {
				variants = []object{
					{"required": []string{"repo"}, "properties": object{"spec": object{"oneOf": specVariants[:2]}}},
					{"not": object{"required": []string{"repo"}}, "properties": object{"spec": specVariants[2]}},
				}
			}
			if enrolled {
				placements := submissionSchema(true)["oneOf"].([]object)
				variants[0]["not"] = object{"required": []string{"node"}}
				variants[1]["not"] = object{"anyOf": []object{{"required": []string{"node"}}, {"required": []string{"repo"}}}}
				variants = append(variants,
					object{"required": []string{"repo", "node"}, "properties": object{"spec": placements[0]}},
					object{"required": []string{"repo"}, "not": object{"required": []string{"node"}}, "properties": object{"spec": placements[1]}},
				)
				props["spec"] = object{"type": "object"}
			}
			if mcp || enrolled {
				props["repo"] = aliasRule
			}
		}
		if mcp {
			for field := range props {
				if !mcpField(entry.op, field) {
					delete(props, field)
				}
			}
		}
		required := slices.Clone(entry.required)
		if cluster && (entry.op == ports.OpSubmit || entry.op == ports.OpValidate) {
			required = append(required, "repo")
		}
		shape := schema(props, required...)
		if variants != nil {
			shape["oneOf"] = variants
		}
		if entry.op == ports.OpReceipts {
			shape["not"] = object{"anyOf": []object{
				{"required": []string{"receipt_id", "cursor"}},
				{"required": []string{"receipt_id", "limit"}},
			}}
		}
		if entry.op == ports.OpReceiptAck {
			shape["oneOf"] = []object{
				{"required": []string{"consumer", "cursor", "receipt_id"}, "not": object{"anyOf": []object{
					{"required": []string{"follow_through"}}, {"required": []string{"occurrence_id"}},
				}}},
				{"required": []string{"follow_through", "occurrence_id"}, "not": object{"anyOf": []object{
					{"required": []string{"consumer"}}, {"required": []string{"cursor"}}, {"required": []string{"receipt_id"}},
				}}},
			}
		}
		doc, err := Encode(shape)
		if err != nil {
			return nil, err
		}
		out = append(out, OperationDescription{entry.op, entry.scope, entry.mutation, entry.description, doc})
	}
	return out, nil
}

func mcpOperation(op ports.Operation, cluster bool) bool {
	switch op {
	case ports.OpWorktreeFacts, ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent, ports.OpTaskGoal:
		return false
	default:
		return cluster || !ports.CommandKind(op).StandaloneMaintenance()
	}
}

func mcpField(op ports.Operation, field string) bool {
	switch op {
	case ports.OpStatus:
		return field != "result_key"
	case ports.OpActionItems:
		return field != "questions_only"
	default:
		return true
	}
}

type ArgumentSurface struct {
	Enrolled bool
	Cluster  bool
	MCP      bool
	LocalCLI bool
}

var localCLIProperties = map[ports.Operation]object{
	ports.OpSubmit: {"foreground": booleanRule},
	ports.OpResume: {"foreground": booleanRule, "force": booleanRule},
	ports.OpList:   {"local_repo_path": stringRule(1, 8192, "")},
}

// CheckArguments validates shallow decoded arguments and normalizes scalar
// values in place. Spec contents are validated after admission replay checks.
func CheckArguments(op ports.Operation, args map[string]any, surface ArgumentSurface) error {
	entry, ok := operationByID[surface.Cluster][op]
	if !ok || surface.MCP && !mcpOperation(op, surface.Cluster) {
		return Error(ports.ErrNotFound, nil)
	}
	if surface.Cluster && (op == ports.OpSubmit || op == ports.OpValidate) && args["repo"] == nil {
		return Error(ports.ErrUsage, nil)
	}
	for _, key := range entry.required {
		if _, exists := args[key]; exists {
			continue
		}
		if surface.LocalCLI && key == "task_id" &&
			(op == ports.OpTaskEvent || args["child_task_id"] == nil && (op == ports.OpInbox || op == ports.OpAnswer)) {
			continue
		}
		return Error(ports.ErrUsage, nil)
	}
	for key, value := range args {
		rule, _ := entry.properties[key].(object)
		if surface.Enrolled {
			switch key {
			case "node", "command_limit", "command_cursor":
				rule, _ = operationByID[true][op].properties[key].(object)
			case "repo":
				if op == ports.OpValidate || op == ports.OpSubmit {
					rule = aliasRule
				}
			}
		}
		if surface.MCP {
			if !mcpField(op, key) {
				return Error(ports.ErrUsage, nil)
			}
			if key == "repo" && (op == ports.OpValidate || op == ports.OpSubmit) {
				rule = aliasRule
			}
		}
		if rule == nil && surface.LocalCLI {
			rule, _ = localCLIProperties[op][key].(object)
		}
		if rule == nil {
			return Error(ports.ErrUsage, nil)
		}
		if !surface.MCP {
			value = transportScalar(op, key, value, rule, args, surface.LocalCLI)
		}
		if !validArgument(value, rule) {
			return invalidArgument(op, key, value, args)
		}
		if rule["type"] == "integer" {
			value, _ = integer(value)
		}
		args[key] = value
	}
	if op == ports.OpReceiptAck {
		if args["follow_through"] != nil {
			if args["occurrence_id"] == nil || args["consumer"] != nil || args["cursor"] != nil || args["receipt_id"] != nil {
				return Error(ports.ErrUsage, nil)
			}
		} else if args["occurrence_id"] != nil || args["consumer"] == nil || args["cursor"] == nil || args["receipt_id"] == nil {
			return Error(ports.ErrUsage, nil)
		}
	}
	return nil
}

func invalidArgument(op ports.Operation, key string, value any, args object) error {
	text, ok := value.(string)
	if !ok || text == "" {
		return Error(ports.ErrUsage, nil)
	}
	switch key {
	case "task_id", "question_id", "run_id":
		return Error(ports.ErrInvalidID, nil)
	case "parent_task_id":
		if op == ports.OpActionItems {
			return Error(ports.ErrInvalidID, nil)
		}
	case "child_task_id":
		switch op {
		case ports.OpTaskSurface, ports.OpActivity, ports.OpDiff, ports.OpTrace, ports.OpEvidence, ports.OpReviews, ports.OpInbox:
			return Error(ports.ErrInvalidID, nil)
		}
	case "evidence":
		if op == ports.OpAccept && args["product_id"] != nil && len(text) > MaxAcceptanceNoteBytes &&
			validChars(text, 1, len(text)) && strings.TrimSpace(text) != "" {
			return Error(ports.ErrInvalidEvidence, nil)
		}
	}
	return Error(ports.ErrUsage, nil)
}

func transportScalar(op ports.Operation, key string, value any, rule, args object, localCLI bool) any {
	text, ok := value.(string)
	if !ok {
		return value
	}
	switch rule["type"] {
	case "boolean":
		switch key {
		case "check_history", "overview", "stat", "questions_only":
			if text == "true" || text == "false" {
				return text == "true"
			}
		}
	case "integer":
		// Timeline paging keeps its numeric wire format. Other legacy flag
		// and query selectors accept decimal strings as well as JSON integers.
		timeline := op == ports.OpTrace || op == ports.OpEvidence && args["section"] == "trace"
		if !localCLI && (timeline && (key == "cursor" || key == "limit") || key == "timeout_seconds") {
			return value
		}
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n
		}
	}
	return value
}

func validArgument(value any, rule object) bool {
	switch rule["type"] {
	case "string":
		s, ok := value.(string)
		if !ok {
			return false
		}
		minimum, _ := fallback(rule, "minLength", 0).(int)
		maximum, _ := fallback(rule, "maxLength", 8192).(int)
		maxBytes, byteBounded := rule["x-maxBytes"].(int)
		if byteBounded && len(s) > maxBytes || !validChars(s, minimum, maximum) {
			return false
		}
		if items, ok := rule["enum"].([]string); ok {
			return slices.Contains(items, s)
		}
		if p, _ := rule["pattern"].(string); p == nonblankPattern {
			return strings.TrimSpace(s) != ""
		} else if p != "" {
			return argumentPatterns[p].MatchString(s)
		}
		return true
	case "integer":
		minimum, _ := rule["minimum"].(int64)
		maximum, _ := rule["maximum"].(int64)
		_, ok := inRange(value, minimum, maximum)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		switch value.(type) {
		case []any, []string:
			return true
		}
		return false
	case "object":
		_, ok := value.(object)
		return ok
	default:
		return false
	}
}

var sourceReference = sourceReferenceSchema()

func ParseSourceReference(raw map[string]any) (*ports.SourceRef, error) {
	required := sourceReference["required"].([]string)
	properties := sourceReference["properties"].(object)
	bad := Error(ports.ErrUsage, nil)
	if !hasFields(raw, required, nil) {
		return nil, bad
	}
	for _, key := range required {
		if !validArgument(raw[key], properties[key].(object)) {
			return nil, bad
		}
		if text, ok := raw[key].(string); ok && strings.TrimFunc(text, whitespace) == "" {
			return nil, bad
		}
	}
	return &ports.SourceRef{Version: 1, System: raw["system"].(string), Project: raw["project"].(string),
		Scope: raw["scope"].(string), Locator: raw["locator"].(string), Checksum: raw["checksum"].(string),
		Applicability: raw["applicability"].(string), Witness: raw["witness"].(string),
		ExcerptSHA256: ports.SHA256(raw["excerpt_sha256"].(string))}, nil
}

func SourceReferenceFields(ref *ports.SourceRef) map[string]any {
	return map[string]any{"version": ref.Version, "system": ref.System, "project": ref.Project, "scope": ref.Scope,
		"locator": ref.Locator, "checksum": ref.Checksum, "applicability": ref.Applicability,
		"witness": ref.Witness, "excerpt_sha256": string(ref.ExcerptSHA256)}
}

func decisionOccurrenceRule() object {
	return stringRule(75, 75, pattern(`occurrence-[0-9a-f]{64}`))
}
