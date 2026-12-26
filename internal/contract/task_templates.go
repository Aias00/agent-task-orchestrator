package contract

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// TemplateSpecVersion is the default reusable template definition version.
const TemplateSpecVersion = "v1"

type templatePreset struct {
	id                 string
	kind               ports.TaskTemplateKind
	version            string
	primaryRole        ports.RoleProfile
	reviewerRole       ports.RoleProfile
	defaultAuth        string
	manualDescription  string
	requireManual      bool
	forbidExternalPush bool
}

var builtInTemplates = map[ports.TaskTemplateKind]templatePreset{
	ports.TemplateBugfix: {
		id:                "builtin/bugfix",
		kind:              ports.TemplateBugfix,
		version:           TemplateSpecVersion,
		primaryRole:       ports.RoleRigorousBackend,
		reviewerRole:      ports.RoleIndependentReview,
		defaultAuth:       "Local edits and verification commands only; do not push, tag, or modify credentials.",
		manualDescription: "Verify fix reproduction and regression coverage before landing.",
		requireManual:     false,
	},
	ports.TemplateFeature: {
		id:                "builtin/feature",
		kind:              ports.TemplateFeature,
		version:           TemplateSpecVersion,
		primaryRole:       ports.RoleCoordinatorVisual,
		reviewerRole:      ports.RoleIndependentReview,
		defaultAuth:       "Local edits and test execution inside the declared scope; no remote writes or pushes.",
		manualDescription: "Inspect user-facing behavior and scope alignment before acceptance.",
		requireManual:     true,
	},
	ports.TemplateReview: {
		id:                "builtin/review",
		kind:              ports.TemplateReview,
		version:           TemplateSpecVersion,
		primaryRole:       ports.RoleIndependentReview,
		reviewerRole:      ports.RoleReadOnlyAdvisor,
		defaultAuth:       "Read-only inspection and verification commands; no code writes, commits, or pushes.",
		manualDescription: "Confirm review findings and disposition before triggering follow-up rework.",
		requireManual:     true,
	},
	ports.TemplateRefactor: {
		id:                "builtin/refactor",
		kind:              ports.TemplateRefactor,
		version:           TemplateSpecVersion,
		primaryRole:       ports.RoleRigorousBackend,
		reviewerRole:      ports.RoleIndependentReview,
		defaultAuth:       "Local refactoring and behavior-preserving checks only; no pushes or external side effects.",
		manualDescription: "Verify zero behavior regressions across callers before landing.",
		requireManual:     false,
	},
	ports.TemplateRelease: {
		id:                 "builtin/release",
		kind:               ports.TemplateRelease,
		version:            TemplateSpecVersion,
		primaryRole:        ports.RoleRigorousBackend,
		reviewerRole:       ports.RoleIndependentReview,
		defaultAuth:        "Prepare release notes, changelog, and local verification checks only; pushing, tagging, and publishing are explicitly forbidden.",
		manualDescription:  "Human operator must verify release artifacts and perform any push/tag/publish separately.",
		requireManual:      true,
		forbidExternalPush: true,
	},
}

// SupportedTaskTemplates returns the sorted list of built-in template kinds.
func SupportedTaskTemplates() []ports.TaskTemplateKind {
	return []ports.TaskTemplateKind{
		ports.TemplateBugfix,
		ports.TemplateFeature,
		ports.TemplateRefactor,
		ports.TemplateRelease,
		ports.TemplateReview,
	}
}

// ResolveRoleAgent maps an abstract role capability profile onto a concrete
// local AgentSelection using caller bindings or available local adapters so
// templates never hardcode a single model vendor.
func ResolveRoleAgent(role ports.RoleProfile, bindings map[ports.RoleProfile]ports.AgentSelection, available []string) ports.AgentSelection {
	if sel, ok := bindings[role]; ok && sel.Kind != "" {
		return sel
	}
	availSet := map[string]bool{}
	for _, a := range available {
		if trimmed := strings.TrimSpace(a); trimmed != "" {
			availSet[trimmed] = true
		}
	}
	pick := func(order ...string) string {
		if len(availSet) > 0 {
			for _, candidate := range order {
				if availSet[candidate] {
					return candidate
				}
			}
			// Fallback to first sorted available adapter (supports single-adapter or domestic setups).
			sorted := slices.Clone(available)
			slices.Sort(sorted)
			for _, candidate := range sorted {
				if trimmed := strings.TrimSpace(candidate); trimmed != "" {
					return trimmed
				}
			}
		}
		return order[0]
	}
	switch role {
	case ports.RoleCoordinatorVisual:
		// Worker-capable providers for visual/frontend coordination.
		return ports.AgentSelection{Kind: ports.ProviderKind(pick(string(ports.ProviderClaude), string(ports.ProviderCursor), string(ports.ProviderCodex), string(ports.ProviderPi), string(ports.ProviderDSH)))}
	case ports.RoleReadOnlyAdvisor:
		// Read-only advisor / reviewer-capable providers (AGY/Gemini first).
		return ports.AgentSelection{Kind: ports.ProviderKind(pick(string(ports.ProviderAGY), string(ports.ProviderClaude), string(ports.ProviderCodex)))}
	case ports.RoleIndependentReview:
		// Independent reviewer providers.
		return ports.AgentSelection{Kind: ports.ProviderKind(pick(string(ports.ProviderCodex), string(ports.ProviderAGY), string(ports.ProviderClaude)))}
	case ports.RoleBrowserAutomation:
		// Worker-capable providers for browser automation.
		return ports.AgentSelection{Kind: ports.ProviderKind(pick(string(ports.ProviderCodex), string(ports.ProviderClaude), string(ports.ProviderCursor)))}
	default: // RoleRigorousBackend
		return ports.AgentSelection{Kind: ports.ProviderKind(pick(string(ports.ProviderCodex), string(ports.ProviderClaude), string(ports.ProviderCursor), string(ports.ProviderPi), string(ports.ProviderDSH)))}
	}
}

// ExpandTaskTemplate previews the deterministic standard ATO task or parent DAG
// contract for a reusable template, retaining provenance, check_files,
// permissions, and only surfacing missing or conflicting fields for clarification.
func ExpandTaskTemplate(req ports.TaskTemplateExpandRequest) (ports.TaskTemplateExpandPreview, error) {
	preset, ok := builtInTemplates[req.Kind]
	if !ok {
		return ports.TaskTemplateExpandPreview{}, Error(ports.ErrUsage, nil)
	}
	version := strings.TrimSpace(req.Version)
	if version == "" {
		version = preset.version
	}

	preview := ports.TaskTemplateExpandPreview{
		ParentDAG:     len(req.Children) > 0,
		ResolvedRoles: map[ports.RoleProfile]ports.AgentSelection{},
	}

	resolveField := func(name, explicit, fallback string, required bool) string {
		exp := strings.TrimSpace(explicit)
		pref := strings.TrimSpace(req.PrefilledFacts[name])
		switch {
		case exp != "" && pref != "" && exp != pref:
			st := ports.TaskTemplateFieldStatus{
				Field:   name,
				Status:  "conflict",
				Source:  "request_vs_prefilled",
				Value:   exp,
				Message: fmt.Sprintf("request value %q conflicts with prefilled fact %q", exp, pref),
			}
			preview.Fields = append(preview.Fields, st)
			preview.ClarificationsNeeded = append(preview.ClarificationsNeeded, st)
			return exp
		case exp != "":
			preview.Fields = append(preview.Fields, ports.TaskTemplateFieldStatus{Field: name, Status: "resolved", Source: "request", Value: exp})
			return exp
		case pref != "":
			preview.Fields = append(preview.Fields, ports.TaskTemplateFieldStatus{Field: name, Status: "resolved", Source: "prefilled", Value: pref})
			return pref
		case fallback != "":
			preview.Fields = append(preview.Fields, ports.TaskTemplateFieldStatus{Field: name, Status: "resolved", Source: "template_default", Value: fallback})
			return fallback
		case required:
			st := ports.TaskTemplateFieldStatus{
				Field:   name,
				Status:  "missing",
				Message: fmt.Sprintf("required field %q must be provided before freezing", name),
			}
			preview.Fields = append(preview.Fields, st)
			preview.ClarificationsNeeded = append(preview.ClarificationsNeeded, st)
			return ""
		default:
			return ""
		}
	}

	repo := resolveField("repo", req.Repo, "", true)
	baseRef := resolveField("base_ref", req.BaseRef, "HEAD", true)
	objective := resolveField("objective", req.Objective, "", true)
	scope := resolveField("scope", req.Scope, "", true)
	authorization := resolveField("authorization", req.Authorization, preset.defaultAuth, true)

	primaryAgent := ResolveRoleAgent(preset.primaryRole, req.RoleBindings, req.AvailableAdapters)
	preview.ResolvedRoles[preset.primaryRole] = primaryAgent
	reviewerAgent := ResolveRoleAgent(preset.reviewerRole, req.RoleBindings, req.AvailableAdapters)
	preview.ResolvedRoles[preset.reviewerRole] = reviewerAgent

	// Enforce release template permission guardrail: never grant push/tag/publish.
	commitOnCompletion := req.RequestCommitOnCompletion
	pushOnCompletion := req.RequestPushOnCompletion
	var denied []string
	if preset.forbidExternalPush {
		commitOnCompletion = false
		pushOnCompletion = false
		denied = append(denied, "git_push", "git_tag", "external_publish", "network_access")
	} else {
		if pushOnCompletion {
			pushOnCompletion = false
			denied = append(denied, "git_push_requires_explicit_grant")
		}
		denied = append(denied, "network_access")
	}
	preview.Permissions = ports.TaskTemplatePermissionSummary{
		NetworkAccess:      false,
		CommitOnCompletion: commitOnCompletion,
		PushOnCompletion:   pushOnCompletion,
		DeniedCapabilities: denied,
	}

	var acceptance []map[string]any
	if len(req.Checks) > 0 {
		checksCopy := make([][]string, len(req.Checks))
		for i, c := range req.Checks {
			checksCopy[i] = slices.Clone(c)
		}
		preview.CheckCommands = checksCopy
		acceptance = append(acceptance, map[string]any{
			"id":          "host-checks",
			"kind":        "command",
			"description": "Run declared host verification checks for " + string(req.Kind),
			"checks":      checksCopy,
		})
	}
	manualNote := strings.TrimSpace(req.ManualAcceptanceNote)
	if preset.requireManual || manualNote != "" {
		if manualNote == "" {
			manualNote = preset.manualDescription
		}
		preview.ManualAcceptanceItems = append(preview.ManualAcceptanceItems, manualNote)
		acceptance = append(acceptance, map[string]any{
			"id":          "manual-review",
			"kind":        "manual",
			"description": manualNote,
		})
	}
	if len(acceptance) == 0 {
		st := ports.TaskTemplateFieldStatus{
			Field:   "acceptance",
			Status:  "missing",
			Message: "at least one verification check command or manual acceptance item is required",
		}
		preview.Fields = append(preview.Fields, st)
		preview.ClarificationsNeeded = append(preview.ClarificationsNeeded, st)
	}

	checkFiles := slices.Clone(req.CheckFiles)
	slices.Sort(checkFiles)
	checkFiles = slices.Compact(checkFiles)
	preview.CheckFiles = checkFiles

	buildAgentObj := func(sel ports.AgentSelection) map[string]any {
		obj := map[string]any{"kind": sel.Kind}
		if sel.Model != nil && *sel.Model != "" {
			obj["model"] = *sel.Model
		}
		if sel.Effort != nil && *sel.Effort != "" {
			obj["effort"] = *sel.Effort
		}
		return obj
	}

	workerContract := map[string]any{
		"objective":     objective,
		"scope":         scope,
		"authorization": authorization,
		"agent":         buildAgentObj(primaryAgent),
		"permissions": map[string]any{
			"network_access": false,
			"writable_roots": []string{},
		},
		"acceptance": acceptance,
	}
	if commitOnCompletion {
		workerContract["commit_on_completion"] = true
	}

	specObj := map[string]any{
		"schema_version":  1,
		"repo":            repo,
		"base_ref":        baseRef,
		"worker_contract": workerContract,
	}
	if len(checkFiles) > 0 {
		specObj["check_files"] = checkFiles
	}

	if len(req.Children) > 0 {
		maxParallel := req.MaxParallel
		if maxParallel <= 0 {
			maxParallel = min(len(req.Children), 3)
		}
		specObj["max_parallel"] = maxParallel
		preview.Dependencies = map[string][]string{}
		childrenDocs := make([]map[string]any, 0, len(req.Children))
		for _, ch := range req.Children {
			role := ch.Role
			if role == "" {
				role = preset.primaryRole
			}
			chAgent := ResolveRoleAgent(role, req.RoleBindings, req.AvailableAdapters)
			preview.ResolvedRoles[role] = chAgent

			deps := slices.Clone(ch.DependsOn)
			if deps == nil {
				deps = []string{}
			}
			preview.ChildKeys = append(preview.ChildKeys, ch.ChildKey)
			preview.Dependencies[ch.ChildKey] = deps

			chScope := strings.TrimSpace(ch.Scope)
			if chScope == "" {
				chScope = scope
			}
			var chAcc []map[string]any
			if len(ch.Checks) > 0 {
				chChecks := make([][]string, len(ch.Checks))
				for i, c := range ch.Checks {
					chChecks[i] = slices.Clone(c)
				}
				chAcc = append(chAcc, map[string]any{
					"id":          "child-checks",
					"kind":        "command",
					"description": "Child verification checks for " + ch.ChildKey,
					"checks":      chChecks,
				})
			} else {
				chAcc = append(chAcc, map[string]any{
					"id":          "child-manual",
					"kind":        "manual",
					"description": "Verify child output for " + ch.ChildKey,
				})
			}
			chDoc := map[string]any{
				"child_key":  ch.ChildKey,
				"depends_on": deps,
				"worker_contract": map[string]any{
					"objective":        ch.Objective,
					"scope":            chScope,
					"authorization":    authorization,
					"validation_scope": "focused",
					"agent":            buildAgentObj(chAgent),
					"permissions": map[string]any{
						"network_access": false,
						"writable_roots": []string{},
					},
					"acceptance": chAcc,
				},
			}
			if len(ch.CheckFiles) > 0 {
				cf := slices.Clone(ch.CheckFiles)
				slices.Sort(cf)
				chDoc["check_files"] = slices.Compact(cf)
			}
			childrenDocs = append(childrenDocs, chDoc)
		}
		specObj["children"] = childrenDocs
	}

	raw, err := json.Marshal(specObj)
	if err != nil {
		return ports.TaskTemplateExpandPreview{}, err
	}
	canonical, err := CanonicalJSON(raw)
	if err != nil {
		return ports.TaskTemplateExpandPreview{}, err
	}
	digest, err := Digest([]any{"task-template-v1", preset.id, version, json.RawMessage(canonical)})
	if err != nil {
		return ports.TaskTemplateExpandPreview{}, err
	}
	preview.SpecDocument = canonical
	preview.Provenance = ports.TaskTemplateProvenance{
		TemplateID: preset.id,
		Kind:       preset.kind,
		Version:    version,
		Digest:     digest,
	}
	preview.ReadyToFreeze = len(preview.ClarificationsNeeded) == 0
	return preview, nil
}

// DiffTaskTemplatePreviews reports role, dependency, check, check_files, and
// permission differences between two template expansion previews.
func DiffTaskTemplatePreviews(before, after ports.TaskTemplateExpandPreview) ports.TaskTemplateVersionDiff {
	diff := ports.TaskTemplateVersionDiff{
		FromVersion: before.Provenance.Version,
		ToVersion:   after.Provenance.Version,
	}

	roleKeys := map[ports.RoleProfile]bool{}
	for k := range before.ResolvedRoles {
		roleKeys[k] = true
	}
	for k := range after.ResolvedRoles {
		roleKeys[k] = true
	}
	for k := range roleKeys {
		b, okB := before.ResolvedRoles[k]
		a, okA := after.ResolvedRoles[k]
		if okB != okA || b.Kind != a.Kind {
			diff.RolesChanged = append(diff.RolesChanged, fmt.Sprintf("%s: %s -> %s", k, b.Kind, a.Kind))
		}
	}
	slices.Sort(diff.RolesChanged)

	depKeys := map[string]bool{}
	for k := range before.Dependencies {
		depKeys[k] = true
	}
	for k := range after.Dependencies {
		depKeys[k] = true
	}
	for k := range depKeys {
		b := slices.Clone(before.Dependencies[k])
		a := slices.Clone(after.Dependencies[k])
		slices.Sort(b)
		slices.Sort(a)
		if !slices.Equal(b, a) {
			diff.DependenciesDiff = append(diff.DependenciesDiff, fmt.Sprintf("%s: [%s] -> [%s]", k, strings.Join(b, ","), strings.Join(a, ",")))
		}
	}
	slices.Sort(diff.DependenciesDiff)

	cmdSet := func(cmds [][]string) map[string]bool {
		m := map[string]bool{}
		for _, c := range cmds {
			m[strings.Join(c, " ")] = true
		}
		return m
	}
	beforeCmds, afterCmds := cmdSet(before.CheckCommands), cmdSet(after.CheckCommands)
	for c := range afterCmds {
		if !beforeCmds[c] {
			diff.ChecksAdded = append(diff.ChecksAdded, c)
		}
	}
	for c := range beforeCmds {
		if !afterCmds[c] {
			diff.ChecksRemoved = append(diff.ChecksRemoved, c)
		}
	}
	slices.Sort(diff.ChecksAdded)
	slices.Sort(diff.ChecksRemoved)

	for _, f := range after.CheckFiles {
		if !slices.Contains(before.CheckFiles, f) {
			diff.CheckFilesAdded = append(diff.CheckFilesAdded, f)
		}
	}
	for _, f := range before.CheckFiles {
		if !slices.Contains(after.CheckFiles, f) {
			diff.CheckFilesRemoved = append(diff.CheckFilesRemoved, f)
		}
	}
	slices.Sort(diff.CheckFilesAdded)
	slices.Sort(diff.CheckFilesRemoved)

	if before.Permissions.CommitOnCompletion != after.Permissions.CommitOnCompletion {
		diff.PermissionsDiff = append(diff.PermissionsDiff, fmt.Sprintf("commit_on_completion: %v -> %v", before.Permissions.CommitOnCompletion, after.Permissions.CommitOnCompletion))
	}
	if before.Permissions.PushOnCompletion != after.Permissions.PushOnCompletion {
		diff.PermissionsDiff = append(diff.PermissionsDiff, fmt.Sprintf("push_on_completion: %v -> %v", before.Permissions.PushOnCompletion, after.Permissions.PushOnCompletion))
	}
	if before.Permissions.NetworkAccess != after.Permissions.NetworkAccess {
		diff.PermissionsDiff = append(diff.PermissionsDiff, fmt.Sprintf("network_access: %v -> %v", before.Permissions.NetworkAccess, after.Permissions.NetworkAccess))
	}
	return diff
}
