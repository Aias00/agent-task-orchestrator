package contract

import (
	"math"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var reviewerKinds = []string{"codex", "claude", "agy", "codex_acpx"}
var efforts = []string{"minimal", "low", "medium", "high", "xhigh", "max"}
var sessionModes = []string{"fresh_only", "resume_if_supported", "require_resume"}
var workerFields = []string{"objective", "scope", "authorization", "acceptance"}
var workerOptional = []string{"agent", "model", "sandbox", "permissions", "max_attempts", "max_no_progress_rounds", "timeout_seconds", "memory", "commit_on_completion", "push_on_completion", "validation_scope", "verification_policy", "quota_recovery", "expected_write_paths", "expected_read_paths"}

func normalizeAgent(value any, reviewer bool) (ports.AgentSelection, object, error) {
	var out ports.AgentSelection
	raw, _ := value.(object)
	option := "transport"
	if reviewer {
		option = "effort"
	}
	bad := Error(invalidSpec, nil)
	if !hasFields(raw, []string{"kind"}, []string{"model", option}) {
		return out, nil, bad
	}
	kind, _ := raw["kind"].(string)
	if reviewer && !slices.Contains(reviewerKinds, kind) {
		return out, nil, bad
	}
	out.Kind = ports.ProviderKind(kind)
	doc := object{"kind": kind}
	if raw["model"] != nil {
		model, ok := raw["model"].(string)
		if !ok || !ValidModel(model) {
			return out, nil, bad
		}
		out.Model, doc["model"] = &model, model
	}
	if reviewer {
		if raw["effort"] != nil {
			effort, _ := raw["effort"].(string)
			if !slices.Contains(efforts, effort) {
				return out, nil, bad
			}
			out.Effort, doc["effort"] = &effort, effort
		}
	} else {
		out.Transport = ports.WorkerBatch
		if transport, exists := raw["transport"]; exists {
			if transport != string(ports.WorkerAppServer) {
				return out, nil, bad
			}
			out.Transport, doc["transport"] = ports.WorkerAppServer, transport
		}
		if _, ok := WorkerCapabilityFor(out.Kind, out.Transport); !ok {
			return out, nil, bad
		}
	}
	return out, doc, nil
}

// retainFrozenTimeout keeps the digest of previously frozen specs.
func retainFrozenTimeout(raw, doc object, stored bool) error {
	value, present := raw["timeout_seconds"]
	if !present {
		return nil
	}
	timeout, ok := inRange(value, 0, math.MaxInt64)
	if !ok {
		return ErrorDetail(invalidSpec, nil, "Deprecated timeout_seconds must be a nonnegative 64-bit integer.")
	}
	if stored {
		doc["timeout_seconds"] = timeout
	}
	return nil
}

// EffectiveWorker applies the legacy model fallback without modifying the
// frozen document. A populated agent.model takes precedence.
func EffectiveWorker(worker ports.WorkerContract) ports.AgentSelection {
	agent := worker.Agent
	if agent.Model == nil {
		agent.Model = worker.LegacyModel
	}
	return agent
}

func normalizeWorker(value any, stored bool) (ports.WorkerContract, object, error) {
	var out ports.WorkerContract
	raw, _ := value.(object)
	bad := Error(invalidSpec, nil)
	if !hasFields(raw, workerFields, workerOptional) {
		return out, nil, bad
	}
	doc := object{}
	scopeLimit := 16384
	if stored {
		// DAG children prepend the frozen parent objective and scope.
		scopeLimit += 32768 + 16384 + len("Parent objective: \nParent scope: \nChild scope: ")
	}
	limits := []int{32768, scopeLimit, 16384}
	fields := []*string{&out.Objective, &out.Scope, &out.Authorization}
	for i, key := range workerFields[:3] {
		s, ok := boundedText(raw[key], limits[i])
		if !ok {
			return out, nil, bad
		}
		*fields[i], doc[key] = s, s
	}
	agent := raw["agent"]
	if agent == nil {
		agent = object{"kind": "codex"}
	}
	selection, agentDoc, err := normalizeAgent(agent, false)
	if err != nil {
		return out, nil, err
	}
	if value, exists := raw["quota_recovery"]; exists {
		enabled, ok := value.(bool)
		capability, _ := WorkerCapabilityFor(selection.Kind, selection.Transport)
		if !ok || enabled && (!capability.QuotaRecovery || selection.Model == nil) {
			return out, nil, ErrorDetail(invalidSpec, nil, "quota_recovery requires Codex app_server and an explicit agent model.")
		}
		out.QuotaRecovery, doc["quota_recovery"] = enabled, enabled
	}
	out.Agent, doc["agent"] = selection, agentDoc
	if raw["model"] != nil {
		model, ok := raw["model"].(string)
		if !ok || !ValidModel(model) {
			return out, nil, bad
		}
		out.LegacyModel, doc["model"] = &model, model
	}
	if v, exists := raw["commit_on_completion"]; exists {
		flag, ok := v.(bool)
		if !ok {
			return out, nil, bad
		}
		out.CommitOnCompletion, doc["commit_on_completion"] = flag, flag
	}
	if v, exists := raw["push_on_completion"]; exists {
		flag, ok := v.(bool)
		if !ok {
			return out, nil, bad
		}
		if flag && !out.CommitOnCompletion {
			return out, nil, ErrorDetail(invalidSpec, nil, "push_on_completion requires commit_on_completion to be true.")
		}
		out.PushOnCompletion, doc["push_on_completion"] = flag, flag
	}
	if v, exists := raw["verification_policy"]; exists {
		policy, _ := v.(string)
		switch ports.VerificationPolicy(policy) {
		case ports.VerificationObserveV1, ports.VerificationFingerprintV1:
			out.VerificationPolicy, doc["verification_policy"] = ports.VerificationPolicy(policy), policy
		default:
			return out, nil, ErrorDetail(invalidSpec, nil, "worker_contract.verification_policy must be observe_v1 or fingerprint_v1.")
		}
	}
	for _, key := range []string{"expected_write_paths", "expected_read_paths"} {
		if value, declared := raw[key]; declared {
			paths, ok := expectedPaths(value)
			if !ok {
				return out, nil, bad
			}
			doc[key] = paths
			if key == "expected_write_paths" {
				out.ExpectedWritePaths = &paths
			} else {
				out.ExpectedReadPaths = &paths
			}
		}
	}
	sandbox, _ := fallback(raw, "sandbox", "workspace-write").(string)
	if sandbox != string(ports.SandboxReadOnly) && sandbox != string(ports.SandboxWorkspaceWrite) {
		return out, nil, bad
	}
	out.Sandbox.Mode, doc["sandbox"] = ports.SandboxMode(sandbox), sandbox
	out.Sandbox.WritableRoots = []string{}
	if raw["permissions"] != nil {
		perms, _ := raw["permissions"].(object)
		if !hasFields(perms, nil, []string{"network_access", "writable_roots"}) {
			return out, nil, bad
		}
		policy := object{}
		if v, exists := perms["network_access"]; exists {
			flag, ok := v.(bool)
			if !ok {
				return out, nil, bad
			}
			out.Sandbox.NetworkAccess, policy["network_access"] = &flag, flag
		}
		if v, exists := perms["writable_roots"]; exists {
			roots, ok := textList(v, 16, func(path string) bool {
				return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/" && !strings.ContainsFunc(path, unicode.IsControl)
			}, false)
			if !ok {
				return out, nil, bad
			}
			out.Sandbox.WritableRoots, policy["writable_roots"] = roots, roots
		}
		doc["permissions"] = policy
	}
	attempts, ok := inRange(fallback(raw, "max_attempts", 3), 1, 10)
	if !ok {
		return out, nil, bad
	}
	out.MaxAttempts, doc["max_attempts"] = int(attempts), attempts
	if v, exists := raw["max_no_progress_rounds"]; exists {
		limit, ok := inRange(v, 1, 10)
		if !ok {
			return out, nil, bad
		}
		n := int(limit)
		out.MaxNoProgress, doc["max_no_progress_rounds"] = &n, n
	}
	if err := retainFrozenTimeout(raw, doc, stored); err != nil {
		return out, nil, err
	}
	if value, exists := raw["validation_scope"]; exists {
		scope, _ := value.(string)
		switch ports.ValidationScope(scope) {
		case ports.ValidationFocused, ports.ValidationFull:
			out.ValidationScope, doc["validation_scope"] = ports.ValidationScope(scope), scope
		default:
			return out, nil, ErrorDetail(invalidSpec, nil, "worker_contract.validation_scope must be focused or full.")
		}
	}
	criteria, criteriaDoc, err := normalizeCriteria(raw["acceptance"])
	if err != nil {
		return out, nil, err
	}
	out.Acceptance, doc["acceptance"] = criteria, criteriaDoc
	return out, doc, nil
}

func normalizeCriteria(value any) ([]ports.Criterion, []object, error) {
	bad := Error(invalidSpec, nil)
	raw, ok := value.([]any)
	if !ok || len(raw) == 0 || len(raw) > 64 {
		return nil, nil, bad
	}
	criteria := make([]ports.Criterion, 0, len(raw))
	docs := make([]object, 0, len(raw))
	seen := make(map[string]bool)
	for _, item := range raw {
		entry, _ := item.(object)
		if !hasFields(entry, []string{"id", "kind", "description"}, []string{"checks", "covers_parent", "source", "final_only", "requires_loopback", "precheck"}) {
			return nil, nil, bad
		}
		id, _ := entry["id"].(string)
		kind, _ := entry["kind"].(string)
		desc, ok := boundedText(entry["description"], 4096)
		if !ok || !ValidToken(id) || seen[id] {
			return nil, nil, bad
		}
		seen[id] = true
		criterion := ports.Criterion{ID: id, Kind: ports.CriterionKind(kind), Description: desc}
		if value, present := entry["source"]; present {
			if value != "task_contract" {
				return nil, nil, bad
			}
			criterion.ContractSource = "task_contract"
		}
		if value, present := entry["covers_parent"]; present {
			refs, ok := textList(value, 64, ValidToken, true)
			if !ok || len(refs) == 0 {
				return nil, nil, ErrorDetail(invalidSpec, nil, "covers_parent requires distinct parent acceptance IDs.")
			}
			criterion.CoversParent = refs
		}
		if value, present := entry["final_only"]; present {
			if value != true {
				return nil, nil, ErrorDetail(invalidSpec, nil, "final_only must be true when present.")
			}
			criterion.FinalOnly = true
		}
		if value, present := entry["requires_loopback"]; present {
			if value != true || criterion.Kind != ports.CommandCriterion {
				return nil, nil, bad
			}
			criterion.RequiresLoopback = true
		}
		if value, present := entry["precheck"]; present {
			if value != true || criterion.Kind != ports.CommandCriterion || criterion.RequiresLoopback {
				return nil, nil, bad
			}
			criterion.Precheck = true
		}
		switch criterion.Kind {
		case ports.CommandCriterion:
			checks, ok := entry["checks"].([]any)
			if !ok || len(checks) == 0 || len(checks) > 32 {
				return nil, nil, bad
			}
			for _, check := range checks {
				argv, ok := textList(check, 128, func(s string) bool { return s != "" && !strings.ContainsRune(s, 0) }, false)
				if !ok || len(argv) == 0 {
					return nil, nil, bad
				}
				criterion.Checks = append(criterion.Checks, argv)
			}
		case ports.ManualCriterion:
			if isTrue(entry["checks"]) {
				return nil, nil, bad
			}
		default:
			return nil, nil, bad
		}
		criteria = append(criteria, criterion)
		docs = append(docs, criterionObject(criterion))
	}
	return criteria, docs, nil
}

func criterionObject(c ports.Criterion) object {
	doc := object{"id": c.ID, "kind": c.Kind, "description": c.Description}
	if c.Kind == ports.CommandCriterion {
		doc["checks"] = c.Checks
		if c.Precheck {
			doc["precheck"] = true
		}
		if c.RequiresLoopback {
			doc["requires_loopback"] = true
		}
	}
	if c.ContractSource == "task_contract" {
		doc["source"] = "task_contract"
	}
	if len(c.CoversParent) != 0 {
		doc["covers_parent"] = c.CoversParent
	}
	if c.FinalOnly {
		doc["final_only"] = true
	}
	return doc
}

func CriteriaDocument(criteria []ports.Criterion) (ports.JSONDocument, error) {
	return Encode(criteriaObjects(criteria))
}

func criteriaObjects(criteria []ports.Criterion) []object {
	docs := make([]object, 0, len(criteria))
	for _, c := range criteria {
		docs = append(docs, criterionObject(c))
	}
	return docs
}

func addValidationPreview(preview object, worker ports.WorkerContract) {
	if worker.ValidationScope != "" {
		preview["validation_scope"] = worker.ValidationScope
	}
	preview["acceptance"] = criteriaObjects(worker.Acceptance)
}

func normalizeGuardrails(value any) (ports.Guardrails, object, error) {
	out := ports.Guardrails{}
	doc := object{}
	raw, _ := value.(object)
	keys := []string{"protected_paths", "forbid_delete_paths"}
	bad := Error(invalidSpec, nil)
	if !hasFields(raw, nil, keys) {
		return out, nil, bad
	}
	for i, field := range []*[]string{&out.ProtectedPaths, &out.ForbidDeletePaths} {
		key := keys[i]
		paths, ok := textList(fallback(raw, key, []any{}), 128, func(s string) bool {
			return strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) < 0
		}, false)
		if !ok {
			return out, nil, bad
		}
		for j, path := range paths {
			rel, ok := relativePath(strings.TrimSuffix(path, "/"))
			if !ok || slices.Contains(strings.Split(rel, "/"), ".git") ||
				rel == ".codex/tasks" || strings.HasPrefix(rel, ".codex/tasks/") || slices.Contains(paths[:j], rel) {
				return out, nil, bad
			}
			paths[j] = rel
		}
		slices.Sort(paths)
		*field, doc[key] = paths, paths
	}
	return out, doc, nil
}
