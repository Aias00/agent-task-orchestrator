package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const FinalChild = "__final__"

var parentRequired = []string{"schema_version", "repo", "base_ref", "worker_contract", "children", "max_parallel"}

func IsParentSpec(doc ports.JSONDocument) (bool, error) {
	raw, err := parseObject(doc, ports.ErrInvalidJSON)
	if err != nil {
		return false, err
	}
	for _, key := range []string{"children", "max_parallel", "integration_node_id", "final_node_id"} {
		if _, ok := raw[key]; ok {
			return true, nil
		}
	}
	return false, nil
}

func ParentValidationPreview(d ports.ParentDefinition) (ports.JSONDocument, error) {
	repo := string(d.Spec.Repo.Alias)
	if repo == "" {
		repo = d.Spec.Repo.Root
	}
	preview := object{"valid": true, "role": "parent", "repo": repo,
		"spec_sha256": d.Digest, "base_commit": d.Spec.Base, "max_parallel": d.MaxParallel,
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil}
	graph, err := ParentDependencyGraph(d)
	if err != nil {
		return nil, err
	}
	preview["dependency_graph"] = graph
	hints := CompareChildren(d.Children)
	if len(hints) > 0 {
		raw, err := json.Marshal(hints)
		if err != nil {
			return nil, err
		}
		preview["scope_comparisons"] = json.RawMessage(raw)
	}
	if d.AutoParallel {
		plan, err := parallelPlanPreview(d, hints)
		if err != nil {
			return nil, err
		}
		preview["max_parallel"] = ports.ParentParallelAuto
		preview["parallel_plan"] = plan
	}
	if d.Integration == nil {
		order := make([]string, 0, len(d.Children))
		for _, child := range d.Children {
			order = append(order, child.Name)
		}
		preview["backend"], preview["order"] = "local", order
	} else {
		bindings := make(map[ports.NodeID]object, len(d.NodeRepositories))
		for node, binding := range d.NodeRepositories {
			bindings[node] = object{"repo": binding.Alias}
		}
		preview["backend"], preview["bindings"] = "cluster", bindings
	}
	plan, mapped := parentEvidencePlan(d)
	preview["evidence_plan"] = plan
	addCheckFilesPreview(preview, d.Spec)
	if mapped || d.Spec.Contract.ValidationScope != "" || hasFinalOnlyCriterion(d.Spec.Contract.Acceptance) ||
		slices.ContainsFunc(d.Children, func(child ports.ChildDefinition) bool {
			return child.Spec.Contract.ValidationScope != "" || child.Spec.CheckFiles != nil
		}) {
		addValidationPreview(preview, d.Spec.Contract)
		children := make([]object, 0, len(d.Children))
		for _, child := range d.Children {
			entry := object{"child_key": child.Name}
			addValidationPreview(entry, child.Spec.Contract)
			addCheckFilesPreview(entry, child.Spec)
			children = append(children, entry)
		}
		preview["children"] = children
	}
	return Encode(preview)
}

func parentEvidencePlan(d ports.ParentDefinition) ([]object, bool) {
	byID := make(map[string][]object)
	for _, child := range d.Children {
		for _, criterion := range child.Spec.Contract.Acceptance {
			for _, parentID := range criterion.CoversParent {
				byID[parentID] = append(byID[parentID], object{
					"child_key": child.Name, "criterion_id": criterion.ID, "kind": criterion.Kind,
				})
			}
		}
	}
	plan := make([]object, 0, len(d.Spec.Contract.Acceptance))
	for _, criterion := range d.Spec.Contract.Acceptance {
		row := object{
			"criterion_id": criterion.ID, "kind": criterion.Kind, "description": criterion.Description,
			"contributions": []object{},
		}
		switch {
		case len(byID[criterion.ID]) != 0:
			row["status"], row["contributions"] = "child_mapped", byID[criterion.ID]
		case criterion.FinalOnly:
			row["status"] = "final_only"
		default:
			row["status"] = "unmapped"
			row["hint"] = "Declare covers_parent on a contributing child criterion or final_only: true on this parent criterion."
		}
		plan = append(plan, row)
	}
	return plan, len(byID) != 0
}

func (c Codec) NormalizeParent(ctx context.Context, request ports.SpecNormalization) (ports.ParentDefinition, error) {
	var out ports.ParentDefinition
	raw, err := readSpecSource(request.Source)
	if err != nil {
		return out, err
	}
	_, hasIntegration := raw["integration_node_id"]
	_, hasFinal := raw["final_node_id"]
	cluster := request.Source.Node != nil || hasIntegration || hasFinal
	out, children, err := submittedParent(raw, cluster, true)
	if err != nil {
		return out, err
	}
	bad := Error(invalidSpec, nil)
	if request.Source.RepoAlias == "" {
		canonical, err := Encode(raw)
		if err != nil || len(canonical) > MaxSpecBytes {
			return out, bad
		}
	}
	if cluster && request.Source.Node == nil {
		return ports.ParentDefinition{}, Error(ports.ErrUnsupportedCapability, nil)
	}
	parentRaw := object{"schema_version": raw["schema_version"], "repo": raw["repo"], "base_ref": raw["base_ref"],
		"worker_contract": raw["worker_contract"], "reviewer": raw["reviewer"]}
	if guard, ok := raw["guardrails"]; ok {
		parentRaw["guardrails"] = guard
	}
	if paths, ok := raw["check_files"]; ok {
		parentRaw["check_files"] = paths
	}
	parent, err := c.normalizeTask(ctx, request, parentRaw, func(w *ports.WorkerContract, doc object) error {
		if w.CommitOnCompletion {
			return Error(ports.ErrHostGitScopeUnsupported, nil)
		}
		w.MaxAttempts, doc["max_attempts"] = 1, 1
		setFrozenPermissions(doc, w.Sandbox)
		return nil
	})
	if err != nil {
		return ports.ParentDefinition{}, err
	}
	out.Spec = parent
	var selected *ports.NodeID
	if cluster {
		selected = request.Source.Node
	}
	err = finalizeParentChildren(&out, children, cluster, true, selected, func(entry object, n *ports.ChildDefinition) error {
		entryRaw := maps.Clone(parentRaw)
		delete(entryRaw, "check_files")
		if paths, ok := entry["check_files"]; ok {
			entryRaw["check_files"] = paths
		}
		if _, declared := entryRaw["check_files"]; declared && cluster {
			return ErrorDetail(ports.ErrUnsupportedCapability, nil, "check_files requires local execution without delegated checks.")
		}
		entryRaw["worker_contract"], entryRaw["reviewer"] = entry["worker_contract"], entry["reviewer"]
		child, err := c.freezeResolvedTask(ctx, entryRaw, parent.Repo, parent.Base, parent.BaseTree, func(w *ports.WorkerContract, doc object) error {
			if err := inheritWorker(parent.Contract, w); err != nil {
				return err
			}
			doc["scope"] = w.Scope
			setFrozenPermissions(doc, w.Sandbox)
			return nil
		})
		if err != nil {
			return err
		}
		n.Spec = child
		return nil
	})
	if err != nil {
		return ports.ParentDefinition{}, err
	}
	doc := parentObject(out)
	data, err := Encode(doc)
	if err != nil || len(data) > MaxParentBytes {
		return ports.ParentDefinition{}, bad
	}
	out.Document, out.Digest = data, SHA256(data)
	return out, nil
}

func finalizeParentChildren(out *ports.ParentDefinition, items []any, cluster, allowCheckFiles bool, selected *ports.NodeID,
	build func(entry object, child *ports.ChildDefinition) error) error {
	atSelected := selected == nil || *selected == *out.Integration || *selected == *out.FinalExecution
	for _, item := range items {
		entry, _ := item.(object)
		n, err := submittedChild(entry, cluster, allowCheckFiles)
		if err != nil {
			return err
		}
		if err := build(entry, &n); err != nil {
			return err
		}
		if selected != nil && n.Execution != nil && *selected == *n.Execution {
			atSelected = true
		}
		out.Children = append(out.Children, n)
	}
	if !atSelected {
		return Error(ports.ErrNotFound, nil)
	}
	ordered, err := orderChildren(out.Children)
	if err != nil {
		return err
	}
	out.Children = ordered
	return validateParentCoverage(*out, invalidSpec)
}

func parentLimits(out *ports.ParentDefinition, raw object, childrenKey string) ([]any, bool) {
	parallel, ok := inRange(raw["max_parallel"], 1, ports.ParentParallelLimit)
	auto := raw["max_parallel"] == ports.ParentParallelAuto
	if auto {
		parallel, ok = ports.ParentParallelLimit, true
	}
	children, list := raw[childrenKey].([]any)
	if !ok || !list || len(children) == 0 || len(children) > 64 {
		return nil, false
	}
	out.MaxParallel, out.AutoParallel = int(parallel), auto
	return children, true
}

func submittedParent(raw object, cluster, allowCheckFiles bool) (ports.ParentDefinition, []any, error) {
	var out ports.ParentDefinition
	required := parentRequired
	optional := []string{"reviewer", "guardrails"}
	if allowCheckFiles {
		optional = append(optional, "check_files")
	}
	if cluster {
		required = slices.Concat(required, []string{"integration_node_id", "final_node_id"})
	}
	bad := Error(invalidSpec, nil)
	if !hasFields(raw, required, optional) {
		return out, nil, bad
	}
	if !versionOne(raw["schema_version"]) {
		return out, nil, Error(ports.ErrUnsupportedVersion, nil)
	}
	children, ok := parentLimits(&out, raw, "children")
	if !ok {
		return out, nil, bad
	}
	if cluster {
		integration, intOK := nodeID(raw["integration_node_id"])
		final, finalOK := nodeID(raw["final_node_id"])
		base, _ := raw["base_ref"].(string)
		if !intOK || !finalOK || !validNodeBase(base) {
			return ports.ParentDefinition{}, nil, bad
		}
		out.Integration, out.FinalExecution = integration, final
		out.Spec.Base = ports.GitOID(base)
	}
	return out, children, nil
}

func submittedChild(raw object, cluster, allowCheckFiles bool) (ports.ChildDefinition, error) {
	var child ports.ChildDefinition
	required := []string{"child_key", "depends_on", "worker_contract"}
	optional := []string{"reviewer", "deliverables", "consumes"}
	if cluster {
		required = append(required, "execution_node_id")
	}
	if allowCheckFiles {
		optional = append(optional, "check_files")
	}
	name, _ := raw["child_key"].(string)
	deps, valid := textList(raw["depends_on"], 64, ValidToken, true)
	bad := Error(invalidSpec, nil)
	if !hasFields(raw, required, optional) || !valid || !ValidToken(name) {
		return child, bad
	}
	slices.Sort(deps)
	child.Name, child.DependsOn = name, deps
	if cluster {
		site, ok := nodeID(raw["execution_node_id"])
		if !ok {
			return ports.ChildDefinition{}, bad
		}
		child.Execution = site
	}
	if err := readChildDeliverables(raw, &child, invalidSpec); err != nil {
		return ports.ChildDefinition{}, err
	}
	return child, nil
}

func nodeID(v any) (*ports.NodeID, bool) {
	s, ok := v.(string)
	if !ok || !ValidToken(s) {
		return nil, false
	}
	node := ports.NodeID(s)
	return &node, true
}

func inheritWorker(parent ports.WorkerContract, child *ports.WorkerContract) error {
	if child.CommitOnCompletion {
		return Error(ports.ErrHostGitScopeUnsupported, nil)
	}
	if child.Authorization != parent.Authorization ||
		parent.Sandbox.Mode == ports.SandboxReadOnly && child.Sandbox.Mode != ports.SandboxReadOnly ||
		isEnabled(child.Sandbox.NetworkAccess) && !isEnabled(parent.Sandbox.NetworkAccess) {
		return Error(ports.ErrForbidden, nil)
	}
	if child.Sandbox.NetworkAccess == nil {
		child.Sandbox.NetworkAccess = parent.Sandbox.NetworkAccess
	}
	if child.Agent.Kind == ports.ProviderCodex && child.Sandbox.Mode == ports.SandboxReadOnly && isEnabled(child.Sandbox.NetworkAccess) {
		return Error(ports.ErrUnsupportedCapability, nil)
	}
	child.Scope = "Parent objective: " + parent.Objective + "\nParent scope: " + parent.Scope + "\nChild scope: " + child.Scope
	return nil
}

func isEnabled(value *bool) bool { return value != nil && *value }

func setFrozenPermissions(doc object, sandbox ports.SandboxPolicy) {
	perms := object{"writable_roots": sandbox.WritableRoots}
	if sandbox.NetworkAccess != nil {
		perms["network_access"] = *sandbox.NetworkAccess
	}
	doc["permissions"] = perms
}

// Python chooses all currently ready nodes per wave, in lexical order.
func orderChildren(children []ports.ChildDefinition) ([]ports.ChildDefinition, error) {
	byName := make(map[string]ports.ChildDefinition, len(children))
	for _, child := range children {
		if !ValidToken(child.Name) || byName[child.Name].Name != "" {
			return nil, Error(invalidSpec, nil)
		}
		byName[child.Name] = child
	}
	for _, child := range children {
		for _, dep := range child.DependsOn {
			if byName[dep].Name == "" || dep == child.Name {
				return nil, Error(invalidSpec, nil)
			}
		}
	}
	out := make([]ports.ChildDefinition, 0, len(children))
	ordered := make(map[string]bool, len(children))
	for len(out) < len(children) {
		ready := make([]string, 0)
		for name, child := range byName {
			if !ordered[name] && !slices.ContainsFunc(child.DependsOn, func(dep string) bool { return !ordered[dep] }) {
				ready = append(ready, name)
			}
		}
		if len(ready) == 0 {
			return nil, ErrorDetail(invalidSpec, nil, "Task dependencies contain a cycle.")
		}
		slices.Sort(ready)
		for _, name := range ready {
			ordered[name] = true
			out = append(out, byName[name])
		}
	}
	if err := validateDeliverableSources(out, byName); err != nil {
		return nil, err
	}
	return out, nil
}

func parentObject(parent ports.ParentDefinition) object {
	// Keep the mode in the digest and make integer-only readers reject auto.
	var parallel any = parent.MaxParallel
	if parent.AutoParallel {
		parallel = ports.ParentParallelAuto
	}
	order := make([]string, 0, len(parent.Children))
	nodes := make([]object, 0, len(parent.Children))
	for _, child := range parent.Children {
		order = append(order, child.Name)
		node := object{"id": child.Name, "depends_on": child.DependsOn, "spec": child.Spec.Document}
		if child.Execution != nil {
			node["node_id"] = *child.Execution
		}
		if len(child.Deliverables) != 0 {
			node["deliverables"] = child.Deliverables
		}
		if len(child.Consumes) != 0 {
			consumes := make([]object, 0, len(child.Consumes))
			for _, ref := range child.Consumes {
				consumes = append(consumes, object{"child_key": ref.ChildKey, "deliverable": ref.Deliverable})
			}
			node["consumes"] = consumes
		}
		nodes = append(nodes, node)
	}
	return object{"schema_version": 1, "repo_root": parent.Spec.Repo.Root, "repo_key": parent.Spec.Repo.Key,
		"base_commit": parent.Spec.Base, "parent": parent.Spec.Document, "max_parallel": parallel,
		"failure_policy": "continue_independent", "order": order, "nodes": nodes}
}

// AssembleClusterParent combines authenticated node-local normalizations with
// their original wire capability documents. The application authorizes every
// site and verifies node identity before collecting these inputs.
func AssembleClusterParent(alias ports.RepoAlias, definition ports.ParentDefinition,
	sites map[ports.NodeID]ports.ParentDefinition, capabilities map[ports.NodeID]ports.JSONDocument) (ports.ParentDefinition, error) {
	var out ports.ParentDefinition
	bad := Error(ports.ErrBindingChanged, nil)
	if definition.Integration == nil || definition.FinalExecution == nil || !ValidAlias(string(alias)) {
		return out, bad
	}
	final, ok := sites[*definition.FinalExecution]
	if !ok {
		return out, bad
	}
	selected := map[ports.NodeID]bool{*definition.Integration: true, *definition.FinalExecution: true}
	for _, planned := range definition.Children {
		if planned.Execution == nil {
			return out, bad
		}
		selected[*planned.Execution] = true
	}
	caps := make(map[ports.NodeID]ports.JSONDocument, len(selected))
	bindings := make(map[ports.NodeID]object, len(selected))
	repos := make(map[ports.NodeID]ports.Repository, len(selected))
	for node := range selected {
		site, ok := sites[node]
		if !ok || !sameParentPlan(definition, site) || site.Spec.Repo.Alias != alias ||
			site.Spec.Repo.Root == "" || site.Spec.Repo.Key == "" {
			return out, bad
		}
		facts, err := parseObject(capabilities[node], ports.ErrInvalidEvidence)
		if err != nil {
			return out, err
		}
		runtime, _ := facts["runtime"].(object)
		if runtime["execution_policy"] != ports.ObserverOnly {
			return out, Error(ports.ErrRuntimeHandoverIncompatible, nil)
		}
		caps[node] = capabilities[node]
		repos[node] = site.Spec.Repo
		bindings[node] = object{"root": site.Spec.Repo.Root, "key": site.Spec.Repo.Key}
	}
	out = final
	out.Children = slices.Clone(final.Children)
	out.NodeRepositories = repos
	for i, planned := range definition.Children {
		out.Children[i] = sites[*planned.Execution].Children[i]
	}
	if err := validateParentCoverage(out, ports.ErrBindingChanged); err != nil {
		return ports.ParentDefinition{}, err
	}
	doc := parentObject(out)
	doc["repo_root"], doc["repo_key"], doc["repo_alias"] = alias, alias, alias
	doc["integration_node_id"], doc["final_node_id"] = *definition.Integration, *definition.FinalExecution
	doc["bindings"], doc["capabilities"] = bindings, caps
	data, err := Encode(doc)
	if err != nil {
		return ports.ParentDefinition{}, err
	}
	if len(data) > MaxParentBytes {
		return ports.ParentDefinition{}, Error(ports.ErrBodyTooLarge, nil)
	}
	out.Document, out.Digest = data, SHA256(data)
	return out, nil
}

func sameParentPlan(a, b ports.ParentDefinition) bool {
	if a.Spec.Base != b.Spec.Base || a.MaxParallel != b.MaxParallel || a.AutoParallel != b.AutoParallel ||
		len(a.Children) != len(b.Children) || a.Integration == nil || b.Integration == nil ||
		a.FinalExecution == nil || b.FinalExecution == nil ||
		*a.Integration != *b.Integration || *a.FinalExecution != *b.FinalExecution ||
		!sameCriterionCoverage(a.Spec.Contract.Acceptance, b.Spec.Contract.Acceptance) {
		return false
	}
	for i, child := range a.Children {
		other := b.Children[i]
		if child.Name != other.Name || !slices.Equal(child.DependsOn, other.DependsOn) ||
			!slices.Equal(child.Deliverables, other.Deliverables) || !slices.Equal(child.Consumes, other.Consumes) ||
			child.Execution == nil || other.Execution == nil || *child.Execution != *other.Execution ||
			!sameCriterionCoverage(child.Spec.Contract.Acceptance, other.Spec.Contract.Acceptance) {
			return false
		}
	}
	return true
}

func sameCriterionCoverage(a, b []ports.Criterion) bool {
	planned := make(map[string]ports.Criterion)
	for _, c := range a {
		if len(c.CoversParent) != 0 || c.FinalOnly {
			planned[c.ID] = c
		}
	}
	for _, c := range b {
		if len(c.CoversParent) != 0 || c.FinalOnly {
			other := planned[c.ID]
			if other.FinalOnly != c.FinalOnly || !slices.Equal(other.CoversParent, c.CoversParent) {
				return false
			}
			delete(planned, c.ID)
		}
	}
	return len(planned) == 0
}

// RebaseTask freezes the selected integration commit for child/final execution.
// The DAG supplies the verified base and tree.
func RebaseTask(spec ports.FrozenSpec, base, tree ports.GitOID) (ports.FrozenSpec, error) {
	if !ValidOID(base) || tree != "" && !ValidOID(tree) {
		return ports.FrozenSpec{}, Error(ports.ErrInvalidSpec, nil)
	}
	raw, err := parseObject(spec.Document, ports.ErrStateCorrupt)
	if err != nil {
		return ports.FrozenSpec{}, err
	}
	if raw["base_ref"] != string(spec.Base) {
		return ports.FrozenSpec{}, Error(ports.ErrStateCorrupt, nil)
	}
	raw["base_ref"] = base
	doc, err := Encode(raw)
	if err != nil {
		return ports.FrozenSpec{}, err
	}
	spec.Document, spec.Digest, spec.Base, spec.BaseTree = doc, SHA256(doc), base, tree
	return spec, nil
}

// VerifyDocument verifies a history digest and retains the original bytes.
// A jsonb-extracted value that cannot reproduce the old digest fails closed.
func VerifyDocument(data ports.JSONDocument, expected ports.SHA256) (ports.JSONDocument, error) {
	canonical, err := CanonicalJSON(data)
	if err != nil || !ValidSHA(expected) || SHA256(canonical) != expected {
		return nil, Error(ports.ErrStateCorrupt, nil)
	}
	return bytes.Clone(data), nil
}

// ReadFrozenParent verifies the authoritative digest before interpreting any
// child binding. Cluster documents retain their original capability objects.
func ReadFrozenParent(data ports.JSONDocument, expected ports.SHA256, repo ports.Repository) (ports.ParentDefinition, error) {
	return readFrozenParent(data, expected, repo, nil)
}

// ReadNodeParent decodes the node-specific reply to workflow_validate. The
// caller authenticates the node and obtains its authorized repository binding.
func ReadNodeParent(data ports.JSONDocument, repo ports.Repository, placement ports.ParentDefinition) (ports.ParentDefinition, error) {
	return readFrozenParent(data, "", repo, &placement)
}

func readFrozenParent(data ports.JSONDocument, expected ports.SHA256, repo ports.Repository, placement *ports.ParentDefinition) (ports.ParentDefinition, error) {
	var out ports.ParentDefinition
	raw, err := parseObject(data, ports.ErrStateCorrupt)
	if err != nil {
		return out, err
	}
	if !versionOne(raw["schema_version"]) {
		return out, Error(ports.ErrUnsupportedVersion, nil)
	}
	canonical, err := Encode(raw)
	bad := Error(ports.ErrStateCorrupt, nil)
	if err != nil || len(canonical) > MaxParentBytes {
		return out, bad
	}
	digest := SHA256(canonical)
	if placement == nil && digest != expected {
		return out, bad
	}
	required := []string{"schema_version", "repo_root", "repo_key", "base_commit", "parent", "max_parallel", "failure_policy", "order", "nodes"}
	_, cluster := raw["repo_alias"]
	if cluster && placement != nil {
		return out, bad
	}
	if cluster {
		required = append(required, "repo_alias", "integration_node_id", "final_node_id", "bindings", "capabilities")
	}
	items, ok := parentLimits(&out, raw, "nodes")
	order, ordered := textList(raw["order"], 64, ValidToken, true)
	base, _ := raw["base_commit"].(string)
	if !hasFields(raw, required, nil) || !ok || !ordered || len(items) != len(order) ||
		raw["failure_policy"] != "continue_independent" || !ValidOID(ports.GitOID(base)) {
		return out, bad
	}

	if cluster {
		out.Integration, out.FinalExecution, out.NodeRepositories, err = readSiteBindings(raw, repo.Alias)
		if err != nil {
			return ports.ParentDefinition{}, err
		}
		repo = out.NodeRepositories[*out.FinalExecution]
	} else {
		root, rootOK := raw["repo_root"].(string)
		key, keyOK := raw["repo_key"].(string)
		if !rootOK || !keyOK || root == "" || key == "" {
			return out, bad
		}
		if repo.Root != "" && (repo.Root != root || string(repo.Key) != key) {
			return out, Error(ports.ErrBindingChanged, nil)
		}
		repo.Root, repo.Key = root, ports.RepoKey(key)
	}
	out.Spec, err = readEmbeddedSpec(raw["parent"], repo, ports.GitOID(base))
	if err != nil {
		return ports.ParentDefinition{}, err
	}
	nodeRequired := []string{"id", "depends_on", "spec"}
	used := make(map[ports.NodeID]bool)
	if cluster {
		used[*out.Integration], used[*out.FinalExecution] = true, true
	} else if placement != nil {
		out.Integration, out.FinalExecution = placement.Integration, placement.FinalExecution
	}
	if cluster || placement != nil {
		nodeRequired = append(nodeRequired, "node_id")
	}
	for i, item := range items {
		n, _ := item.(object)
		deps, ok := textList(n["depends_on"], 64, ValidToken, true)
		if !ok || !slices.IsSorted(deps) || n["id"] != order[i] || !hasFields(n, nodeRequired, []string{"deliverables", "consumes"}) {
			return ports.ParentDefinition{}, bad
		}
		child := ports.ChildDefinition{Name: order[i], DependsOn: deps}
		if err := readChildDeliverables(n, &child, ports.ErrStateCorrupt); err != nil {
			return ports.ParentDefinition{}, err
		}
		childRepo := repo
		if cluster || placement != nil {
			child.Execution, ok = nodeID(n["node_id"])
			if !ok {
				return ports.ParentDefinition{}, bad
			}
		}
		if cluster {
			childRepo, ok = out.NodeRepositories[*child.Execution]
			if !ok {
				return ports.ParentDefinition{}, bad
			}
			used[*child.Execution] = true
		}
		child.Spec, err = readEmbeddedSpec(n["spec"], childRepo, ports.GitOID(base))
		if err != nil {
			return ports.ParentDefinition{}, err
		}
		out.Children = append(out.Children, child)
	}
	sorted, err := orderChildren(out.Children)
	if err != nil || len(used) != len(out.NodeRepositories) {
		return ports.ParentDefinition{}, bad
	}
	for i, child := range sorted {
		if child.Name != order[i] {
			return ports.ParentDefinition{}, bad
		}
	}
	if placement != nil && !sameParentPlan(out, *placement) {
		return ports.ParentDefinition{}, Error(ports.ErrBindingChanged, nil)
	}
	if err := validateParentCoverage(out, ports.ErrStateCorrupt); err != nil {
		return ports.ParentDefinition{}, err
	}
	out.Document, out.Digest = bytes.Clone(data), digest
	return out, nil
}

func hasParentCoverage(criteria []ports.Criterion) bool {
	return slices.ContainsFunc(criteria, func(c ports.Criterion) bool { return len(c.CoversParent) != 0 })
}

func hasFinalOnlyCriterion(criteria []ports.Criterion) bool {
	return slices.ContainsFunc(criteria, func(c ports.Criterion) bool { return c.FinalOnly })
}

func validateParentCoverage(parent ports.ParentDefinition, code ports.ErrorCode) error {
	if hasParentCoverage(parent.Spec.Contract.Acceptance) {
		return ErrorDetail(code, nil, "covers_parent is only valid in a child worker contract.")
	}
	ids := make(map[string]bool, len(parent.Spec.Contract.Acceptance))
	for _, criterion := range parent.Spec.Contract.Acceptance {
		ids[criterion.ID] = criterion.FinalOnly
	}
	for _, child := range parent.Children {
		for _, criterion := range child.Spec.Contract.Acceptance {
			if criterion.FinalOnly {
				return ErrorDetail(code, nil, "final_only is only valid in a parent worker contract.")
			}
			for _, ref := range criterion.CoversParent {
				finalOnly, exists := ids[ref]
				if !exists {
					return ErrorDetail(code, nil, "covers_parent references an unknown parent acceptance ID.")
				}
				if finalOnly {
					return ErrorDetail(code, nil, "covers_parent cannot reference a final_only parent acceptance ID.")
				}
			}
		}
	}
	return nil
}

func readSiteBindings(raw object, expectedAlias ports.RepoAlias) (*ports.NodeID, *ports.NodeID, map[ports.NodeID]ports.Repository, error) {
	bad := Error(ports.ErrStateCorrupt, nil)
	alias, ok := raw["repo_alias"].(string)
	if !ok || !ValidAlias(alias) || raw["repo_root"] != alias || raw["repo_key"] != alias {
		return nil, nil, nil, bad
	}
	if expectedAlias != "" && string(expectedAlias) != alias {
		return nil, nil, nil, Error(ports.ErrBindingChanged, nil)
	}
	integration, intOK := nodeID(raw["integration_node_id"])
	final, finalOK := nodeID(raw["final_node_id"])
	bindings, bindingsOK := raw["bindings"].(object)
	facts, factsOK := raw["capabilities"].(object)
	if !intOK || !finalOK || !bindingsOK || !factsOK || len(bindings) != len(facts) {
		return nil, nil, nil, bad
	}
	repos := make(map[ports.NodeID]ports.Repository, len(bindings))
	for node, value := range bindings {
		binding, _ := value.(object)
		root, rootOK := binding["root"].(string)
		key, keyOK := binding["key"].(string)
		_, known := facts[node].(object)
		if !ValidToken(node) || !rootOK || !keyOK || root == "" || key == "" || !known ||
			!hasFields(binding, []string{"root", "key"}, nil) {
			return nil, nil, nil, bad
		}
		repos[ports.NodeID(node)] = ports.Repository{Alias: ports.RepoAlias(alias), Root: root, Key: ports.RepoKey(key)}
	}
	if _, ok := repos[*integration]; !ok {
		return nil, nil, nil, bad
	}
	if _, ok := repos[*final]; !ok {
		return nil, nil, nil, bad
	}
	return integration, final, repos, nil
}

func readEmbeddedSpec(raw any, repo ports.Repository, base ports.GitOID) (ports.FrozenSpec, error) {
	fields, _ := raw.(object)
	spec, err := readFrozenTaskObject(fields, nil, "", repo, "")
	if err == nil && spec.Base != base {
		return ports.FrozenSpec{}, Error(ports.ErrBindingChanged, nil)
	}
	return spec, err
}

// ClusterParentPlacement derives the fixed commit and all requested sites
// from the submitted contract before requesting node-local normalization.
func ClusterParentPlacement(source ports.SpecSource) (ports.ParentDefinition, error) {
	var out ports.ParentDefinition
	raw, err := readSpecSource(source)
	if err != nil {
		return out, err
	}
	if source.RepoAlias == "" || !ValidAlias(string(source.RepoAlias)) {
		return out, Error(ports.ErrInvalidRepo, nil)
	}
	out, items, err := submittedParent(raw, true, false)
	if err != nil {
		return out, err
	}
	parentWorker, _ := raw["worker_contract"].(object)
	out.Spec.Contract.Acceptance, _, err = normalizeCriteria(parentWorker["acceptance"])
	if err != nil {
		return ports.ParentDefinition{}, err
	}
	err = finalizeParentChildren(&out, items, true, false, nil, func(child object, def *ports.ChildDefinition) error {
		worker, _ := child["worker_contract"].(object)
		criteria, _, err := normalizeCriteria(worker["acceptance"])
		if err != nil {
			return err
		}
		def.Spec.Contract.Acceptance = criteria
		return nil
	})
	if err != nil {
		return ports.ParentDefinition{}, err
	}
	return out, nil
}

// ValidAcceptanceNote checks the evidence required by a member acceptance.
func ValidAcceptanceNote(note []byte) bool {
	return len(note) <= MaxAcceptanceNoteBytes && utf8.Valid(note) && bytes.IndexByte(note, 0) < 0 &&
		strings.TrimSpace(string(note)) != ""
}
