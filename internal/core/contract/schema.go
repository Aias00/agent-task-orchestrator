package contract

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

const writableRootPattern = `^(?:/(?!\.{1,2}(?:/|$))[^/\u0000-\u001f\u007f-\u009f]+)+$`
const nonblankPattern = `^(?=[\s\S]*\S)[^\u0000]+$`
const relativePathPattern = `^(?![/\\-])(?!.*\\)(?!\.{1,2}(?:/|$))(?!.*\/\.{1,2}(?:/|$))[^\u0000/]+(?:/[^\u0000/]+)*$`

func boundedRule(max int) object                { return stringRule(1, max, nonblankPattern) }
func defaultRule(rule object, value any) object { return combine(rule, object{"default": value}) }
func nullable(rule object) object {
	return combine(rule, object{"type": []string{rule["type"].(string), "null"}})
}

func submissionSchema(cluster bool) object {
	fields := specProperties()
	if cluster {
		delete(fields, "check_files")
		fields["base_ref"] = stringRule(1, 255, `^(?![-./]|@$)(?!.*(?:\.\.|@\{|//|/\.|\.lock(?:/|$)|[./]$))[^\s\u0000-\u001f\u007f~^:?*\[\\$\u0060;&|<>()]+$`)
	}
	single := schema(fields, taskRequired...)
	worker := fields["worker_contract"].(object)
	dagWorker := combine(worker, object{"properties": combine(worker["properties"].(object),
		object{"commit_on_completion": object{"type": "boolean", "const": false, "default": false}})})
	childWorker := withCriterionProperties(dagWorker, object{
		"covers_parent": combine(arrayRule(memberRule, 1, 64), object{"uniqueItems": true}),
	})
	parentWorker := withCriterionProperties(dagWorker, object{"final_only": object{"type": "boolean", "const": true}})
	consumption := schema(object{"child_key": memberRule, "deliverable": memberRule}, "child_key", "deliverable")
	childProps := object{"child_key": memberRule, "depends_on": combine(arrayRule(memberRule, 0, 64), object{"uniqueItems": true}),
		"worker_contract": childWorker, "reviewer": fields["reviewer"],
		"deliverables": combine(arrayRule(memberRule, 0, 64), object{"uniqueItems": true}),
		"consumes":     combine(arrayRule(consumption, 0, 64), object{"uniqueItems": true})}
	childReq := []string{"child_key", "depends_on", "worker_contract"}
	parentProps := object{"schema_version": fields["schema_version"], "repo": fields["repo"], "base_ref": fields["base_ref"],
		"worker_contract": parentWorker, "reviewer": fields["reviewer"], "guardrails": fields["guardrails"],
		"max_parallel": object{"oneOf": []object{intRule(1, ports.ParentParallelLimit), choice(ports.ParentParallelAuto)}}}
	parentReq := parentRequired
	if cluster {
		childProps["execution_node_id"] = aliasRule
		childReq = append(childReq, "execution_node_id")
		parentProps["integration_node_id"], parentProps["final_node_id"] = aliasRule, aliasRule
		parentReq = append(append([]string{}, parentReq...), "integration_node_id", "final_node_id")
	} else {
		childProps["check_files"], parentProps["check_files"] = fields["check_files"], fields["check_files"]
	}
	parentProps["children"] = arrayRule(schema(childProps, childReq...), 1, 64)
	parent := schema(parentProps, parentReq...)
	variants := []object{single, parent}
	props := combine(parentProps, fields, object{"worker_contract": withCriterionProperties(worker, object{
		"final_only": object{"type": "boolean", "const": true},
	})})
	required := taskRequired
	if !cluster {
		workspaceWorker := dagWorker["properties"].(object)
		permissions := nullable(schema(object{"network_access": booleanRule, "writable_roots": arrayRule(object{"type": "string"}, 0, 0)}))
		workspace := object{"schema_version": fields["schema_version"], "worker_contract": combine(dagWorker, object{"properties": combine(workspaceWorker, object{"permissions": permissions})}),
			"reviewer": fields["reviewer"], "guardrails": fields["guardrails"], "materials": arrayRule(boundedRule(8192), 0, 8)}
		variants = append(variants, schema(workspace, "schema_version", "worker_contract"))
		props["materials"] = workspace["materials"]
		required = []string{"schema_version", "worker_contract"}
	}
	return combine(schema(props, required...), object{"oneOf": variants,
		"description": "An isolated standalone task or a Git-backed task graph."})
}

func withCriterionProperties(worker, extra object) object {
	props := worker["properties"].(object)
	acceptance := props["acceptance"].(object)
	criterion := acceptance["items"].(object)
	criterion = combine(criterion, object{"properties": combine(criterion["properties"].(object), extra)})
	acceptance = combine(acceptance, object{"items": criterion})
	return combine(worker, object{"properties": combine(props, object{"acceptance": acceptance})})
}

func specProperties() object {
	argv := arrayRule(stringRule(1, MaxSpecBytes, `^[^\u0000]+$`), 1, 128)
	falsy := object{"enum": []any{nil, false, 0, "", []any{}, object{}}}
	criterion := schema(object{"id": memberRule, "kind": choice("command", "manual"), "description": boundedRule(4096), "source": choice("task_contract"),
		"checks": object{"anyOf": []object{arrayRule(argv, 1, 32), falsy}}}, "id", "kind", "description")
	criterion["allOf"] = []object{{"if": object{"properties": object{"kind": object{"const": "command"}}},
		"then": object{"required": []string{"checks"}, "properties": object{"checks": object{"type": "array", "minItems": 1}}},
		"else": object{"properties": object{"checks": falsy}}}}
	model := nullable(stringRule(1, 256, pattern(modelPattern)))
	agent := schema(object{"kind": choice(workerKinds...), "model": model, "transport": object{"type": "string", "const": "app_server"}}, "kind")
	perms := nullable(schema(object{"network_access": booleanRule,
		"writable_roots": arrayRule(object{"type": "string", "pattern": writableRootPattern}, 0, 16)}))
	const expectedPathPattern = `^(?!/)(?!(?:\./+)*\.?$)(?![\s\S]*(?:^|/)(?:\.\.|\.[gG][iI][tT])(?:/|$))[^\u0000\\]+$`
	expectedPaths := arrayRule(object{"type": "string", "minLength": 1, "pattern": expectedPathPattern}, 0, 128)
	worker := schema(object{
		"expected_write_paths": expectedPaths, "expected_read_paths": expectedPaths,
		"objective": boundedRule(32768), "scope": boundedRule(16384), "authorization": boundedRule(16384),
		"acceptance": arrayRule(criterion, 1, 64), "agent": defaultRule(nullable(agent), object{"kind": "codex"}),
		"model": model, "sandbox": defaultRule(choice("workspace-write", "read-only"), "workspace-write"),
		"push_on_completion": defaultRule(booleanRule, false), "permissions": perms, "commit_on_completion": defaultRule(booleanRule, false),
		"max_attempts": defaultRule(intRule(1, 10), 3), "max_no_progress_rounds": defaultRule(intRule(1, 10), 2),
		"quota_recovery": booleanRule, "validation_scope": choice(string(ports.ValidationFocused), string(ports.ValidationFull)),
		"verification_policy": choice(string(ports.VerificationObserveV1), string(ports.VerificationFingerprintV1)),
		"timeout_seconds":     legacyTimeoutRule, "memory": object{"deprecated": true}}, workerFields...)
	worker["allOf"] = []object{{"if": object{"required": []string{"push_on_completion"}, "properties": object{"push_on_completion": object{"const": true}}},
		"then": object{"required": []string{"commit_on_completion"}, "properties": object{"commit_on_completion": object{"const": true}}}}}
	pathRule := stringRule(1, 1024, relativePathPattern)
	guardPath := stringRule(1, 1025, relativePathPattern[:len(relativePathPattern)-1]+"/?$")
	guardPaths := combine(defaultRule(arrayRule(guardPath, 0, 128), []string{}), object{"uniqueItems": true})
	guard := nullable(schema(object{"protected_paths": guardPaths, "forbid_delete_paths": guardPaths}))
	links := combine(defaultRule(arrayRule(choice(".venv", "node_modules", "venv"), 0, 3), []string{}), object{"uniqueItems": true})
	return object{"schema_version": object{"type": "integer", "const": 1}, "repo": aliasRule,
		"base_ref":        stringRule(1, 255, "^(?!-)[^\\s\\u0000-\\u001f\\u007f$`\\\\;&|<>()]+$"),
		"worker_contract": worker, "reviewer": reviewerSchema(model, pathRule), "guardrails": guard,
		"check_files": combine(arrayRule(pathRule, 0, maxCheckFiles), object{"uniqueItems": true,
			"description": "Freeze explicitly listed Git files and supported direct check entry points at the original base."}),
		"worktree": nullable(schema(object{"shared_env_links": links}))}
}

func reviewerSchema(model, pathRule object) object {
	effortChoices := []any{nil}
	for _, effort := range efforts {
		effortChoices = append(effortChoices, effort)
	}
	fields := object{
		"agent": schema(object{"kind": choice(reviewerKinds...), "model": model,
			"effort": object{"type": []string{"string", "null"}, "enum": effortChoices}}, "kind"),
		"allowed_kinds":   combine(arrayRule(choice(reviewerKinds...), 1, len(reviewerKinds)), object{"uniqueItems": true}),
		"session_mode":    defaultRule(choice(sessionModes...), "fresh_only"),
		"timeout_seconds": legacyTimeoutRule, "checklist": defaultRule(arrayRule(boundedRule(4096), 0, 128), []string{}),
	}
	rounds := defaultRule(intRule(1, 50), 10)
	autoRework := nullable(intRule(1, 50))
	docs := defaultRule(arrayRule(pathRule, 0, 128), []string{})
	constraints := []object{{"if": object{"type": "object", "required": []string{"agent"}, "properties": object{
		"agent": object{"required": []string{"kind"}, "properties": object{"kind": object{"const": "codex_acpx"}}}}},
		"then": object{"properties": object{"session_mode": object{"const": "fresh_only"}, "agent": object{"properties": object{
			"model": object{"type": "null"}, "effort": object{"type": "null"}}}}}}}
	single := nullable(schema(combine(fields, object{"max_review_rounds": rounds, "auto_rework_limit": autoRework, "design_docs": docs}), "agent"))
	single["allOf"] = constraints
	member := schema(combine(fields, object{"id": memberRule}), "id", "agent")
	member["allOf"] = constraints
	panel := schema(object{"policy": defaultRule(choice("all"), "all"), "max_review_rounds": rounds, "auto_rework_limit": autoRework, "design_docs": docs,
		"checklist": fields["checklist"], "cross_review": defaultRule(booleanRule, false), "members": arrayRule(member, 2, 8)}, "members")
	contains := make([]object, 0, 2)
	for _, kind := range []string{"agy", "codex"} {
		contains = append(contains, object{"contains": object{"properties": object{"agent": object{"properties": object{"kind": object{"const": kind}}}}}})
	}
	panel["allOf"] = []object{{"if": object{"required": []string{"cross_review"}, "properties": object{"cross_review": object{"const": true}}},
		"then": object{"properties": object{"members": object{"minItems": 2, "maxItems": 2, "allOf": contains}}}}}
	return object{"oneOf": []object{single, panel}}
}

// Codex requires every property to be required. Advertise repair_checks
// only on repair attempts, keeping ordinary worker schemas unchanged.
func WorkerResultSchema(strict bool, repairItems int) (ports.JSONDocument, error) {
	evidenceFields := []string{"path", "observation"}
	detailFields := []string{"version", "category"}
	fields := []string{"status", "summary", "blocker", "next_step", "acceptance_suggestions"}
	if strict {
		evidenceFields = append(evidenceFields, "lines")
		detailFields = append(detailFields, "missing", "evidence", "affected", "suggested_owner", "next_step")
		fields = append(fields, "blocker_details")
	}
	evidence := schema(object{"path": stringRule(1, blockerPathMax, pattern(blockerPathPattern)),
		"lines": stringRule(0, 32, pattern("(?:"+linePattern+")?")), "observation": stringRule(1, blockerTextMax, "")}, evidenceFields...)
	details := schema(object{"version": intRule(1, 1), "category": choice(blockerCategories...),
		"missing":         arrayRule(stringRule(1, blockerTextMax, ""), 0, WorkerBlockerMaxItems),
		"evidence":        arrayRule(evidence, 0, WorkerBlockerMaxItems),
		"affected":        arrayRule(stringRule(1, blockerLabelMax, pattern(blockerLabelPattern)), 0, WorkerBlockerMaxItems),
		"suggested_owner": stringRule(0, blockerLabelMax, pattern("(?:"+blockerLabelPattern+")?")),
		"next_step":       stringRule(0, blockerTextMax, "")}, detailFields...)
	props := object{"status": choice("completed", "blocked", "needs_input"), "summary": stringRule(1, 8192, ""),
		"blocker": stringRule(0, 4096, ""), "next_step": stringRule(0, 4096, ""),
		"acceptance_suggestions": arrayRule(memberRule, 0, 16),
		"blocker_details":        object{"anyOf": []object{details, {"type": "null"}}}}
	if repairItems > 0 {
		check := schema(object{
			"item_id": stringRule(1, 140, ""), "verified": booleanRule,
			"path": stringRule(1, 1024, ""), "lines": stringRule(1, 32, pattern(linePattern)),
			"observation": stringRule(1, blockerTextMax, ""),
		}, repairCheckFields...)
		props["repair_checks"] = arrayRule(check, 0, repairItems)
		fields = append(fields, "repair_checks")
	}
	return Encode(schema(props, fields...))
}
