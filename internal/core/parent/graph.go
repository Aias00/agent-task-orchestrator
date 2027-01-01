package parent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TeamFacts(p ports.ParentSnapshot, target ports.TeamTaskTarget) (ports.TeamTaskFacts, error) {
	f := ports.TeamTaskFacts{Target: target, GraphRevision: ports.Revision(len(p.Graph)), Epoch: p.Epoch, Stopped: p.Stop, State: string(p.Status)}
	if p.Task.ID != target.TaskID {
		return f, contract.Error(ports.ErrNotFound, nil)
	}
	c, err := load(p, nil)
	if err != nil {
		return f, err
	}
	name := Final
	if target.ChildTaskID == nil {
		if p.Status != "completed" && p.Status != "notifying" {
			return f, nil
		}
	} else {
		name = ""
		for _, n := range c.order {
			if c.child(n).Task.ID == *target.ChildTaskID {
				name = n
				break
			}
		}
		if name == "" {
			return f, contract.Error(ports.ErrNotFound, nil)
		}
	}
	ch := c.child(name)
	f.State, f.Generation, f.Run = ch.State, ch.Generation, ch.RunID
	if target.ChildTaskID != nil {
		f.Child = name
	}
	if ch.Artifact != nil {
		f.Product = ch.Artifact.ProductID
	}
	for _, check := range c.definitions[name].Spec.Contract.Acceptance {
		f.Criteria = append(f.Criteria, check.ID)
	}
	return f, nil
}

func (e *Engine) GraphRepairLocal(ctx context.Context, caller ports.Caller, key ports.RequestKey, req ports.GraphRepair, apply bool) (ports.GraphReceipt, error) {
	if !apply {
		return e.graphRepair(ctx, caller, key, req, false, nil)
	}
	l, err := e.LocalLeases.AcquireParentLease(ctx, req.Target.TaskID, true)
	if err != nil {
		return ports.GraphReceipt{}, err
	}
	defer l.Release()
	return e.graphRepair(ctx, caller, key, req, true, nil)
}

func (e *Engine) GraphRepairLeased(ctx context.Context, caller ports.Caller, key ports.RequestKey, req ports.GraphRepair, apply bool, lease *ports.TaskLease) (ports.GraphReceipt, error) {
	if apply && (lease == nil || lease.TaskID != req.Target.TaskID) {
		return ports.GraphReceipt{}, contract.Error(ports.ErrLeaseLost, nil)
	}
	return e.graphRepair(ctx, caller, key, req, apply, lease)
}

func (e *Engine) graphRepair(ctx context.Context, caller ports.Caller, key ports.RequestKey, req ports.GraphRepair, apply bool, lease *ports.TaskLease) (out ports.GraphReceipt, err error) {
	id := req.Target.TaskID
	if caller.Principal == "" || !contract.ValidRequestKey(string(key)) || req.Target.ChildTaskID == nil ||
		!utf8.ValidString(req.Reason) || strings.TrimSpace(req.Reason) == "" || strings.ContainsRune(req.Reason, 0) || len(req.Reason) > 4096 ||
		!contract.ValidAttemptReview(req) || req.RepairChild != "" && (!contract.ValidToken(req.RepairChild) || req.RepairChild == Final) {
		return out, contract.Error(ports.ErrUsage, &id)
	}
	if e.RejectMaterial != nil && e.RejectMaterial([]byte(req.Reason)) {
		return out, contract.Error(ports.ErrInvalidEvidence, &id)
	}
	c, err := e.checkpoint(ctx, id, lease)
	if err != nil {
		return out, err
	}
	if apply && c.snapshot.Task.Owner != caller.Principal {
		return out, contract.Error(ports.ErrForbidden, &id)
	}
	for _, prior := range c.snapshot.Graph {
		if prior.Actor == caller.Principal && prior.Key == key {
			a, err := json.Marshal(prior.Request)
			if err != nil {
				return out, err
			}
			b, err := json.Marshal(req)
			if err != nil {
				return out, err
			}
			if string(a) != string(b) {
				return out, contract.Error(ports.ErrRequestConflict, &id)
			}
			return prior.Receipt, nil
		}
	}
	if c.snapshot.Stop {
		return out, contract.Error(ports.ErrStopped, &id)
	}
	if c.hasCurrentCleanup() {
		return out, contract.Error(ports.ErrCleanupBlocked, &id)
	}
	if c.snapshot.Status == "notifying" || len(c.snapshot.Graph) >= 256 {
		return out, contract.Error(ports.ErrBusy, &id)
	}
	f, err := TeamFacts(c.snapshot, req.Target)
	if err != nil {
		return out, err
	}
	if f.GraphRevision != req.Expected || f.Epoch != req.Epoch || f.Generation != req.Generation || !ports.Equal(f.Run, req.Run) || f.Product != req.Product {
		return out, contract.Error(ports.ErrStaleRequest, &id)
	}
	switch f.State {
	case "passed", "awaiting_acceptance", "blocked", "integration_conflict", "invalidated":
	default:
		return out, contract.Error(ports.ErrNotResumable, req.Target.ChildTaskID)
	}
	if req.Criterion != "" && !slices.Contains(f.Criteria, req.Criterion) {
		return out, contract.Error(ports.ErrInvalidEvidence, req.Target.ChildTaskID)
	}
	var name string
	for _, n := range c.order {
		if c.child(n).Task.ID == *req.Target.ChildTaskID {
			name = n
			break
		}
	}
	affected := c.descendants(name)
	var blockers []ports.GraphBlocker
	for _, n := range affected {
		child := c.child(n)
		if child.Generation >= maxGeneration {
			return out, contract.Error(ports.ErrNotResumable, &child.Task.ID)
		}
		if occupies(child.State) || child.State == "waiting_input" {
			if apply {
				if child.State == "unknown" && (req.RepairChild == "" || req.Final != nil) {
					return out, contract.Error(ports.ErrRequestUnresolved, &child.Task.ID)
				}
				return out, contract.Error(ports.ErrBusy, &child.Task.ID)
			}
			blockers = append(blockers, ports.GraphBlocker{Child: n, State: child.State})
		}
	}
	children, err := record.RepairGraph(c.snapshot.Definition.Children, name, req.RepairChild)
	if err != nil {
		return out, err
	}
	def := c.definitions[name]
	out = ports.GraphReceipt{Revision: req.Expected + 1, PriorDigest: record.GraphDigest(c.snapshot.Definition.Children), Digest: record.GraphDigest(children), Child: name,
		Dependencies: slices.Clone(def.DependsOn), Placement: def.Execution, Contract: def.Spec.Digest, Invalidated: affected, Blocked: blockers, Retained: []ports.GraphProduct{}, Withdrawn: []ports.GraphProduct{}}
	if req.RepairChild != "" {
		task := record.StableTaskID(id, req.RepairChild)
		out.RepairTask = &task
	}
	for _, n := range c.order {
		child := c.child(n)
		if req.Final != nil && slices.Contains(affected, n) {
			state := ports.GraphMember{Child: n, Task: child.Task.ID, State: child.State, Generation: child.Generation, Run: child.RunID,
				Stored: child.Input.Stored, Covered: child.Input.Covered}
			if child.Manifest != nil {
				state.Manifest = child.Manifest.Digest
			}
			out.Affected = append(out.Affected, state)
		}
		if child.Artifact == nil || child.Manifest == nil {
			continue
		}
		a := child.Artifact
		product := ports.GraphProduct{Child: n, Task: a.TaskID, Generation: child.Generation, Run: a.RunID, Product: a.ProductID, Commit: a.Commit, Input: child.Manifest.Digest, Approved: child.Approval != nil}
		if slices.Contains(affected, n) {
			out.Withdrawn = append(out.Withdrawn, product)
		} else if child.State == "passed" {
			out.Retained = append(out.Retained, product)
		}
	}
	var evidence ports.SHA256
	if req.Final != nil {
		evidence, err = e.verifyRepairSource(ctx, caller, c.snapshot, *req.Final, affected)
		if err != nil {
			if apply && ports.Is(err, ports.ErrInvalidEvidence) {
				return out, contract.Error(ports.ErrStaleRequest, &id)
			}
			return out, err
		}
	}
	out.Impact, err = repairImpact(c, req, out, evidence)
	if err != nil {
		return out, err
	}
	if !apply {
		return out, nil
	}
	if (req.Final != nil || req.Impact != "") && req.Impact != out.Impact {
		return out, contract.Error(ports.ErrStaleRequest, &id)
	}
	if err = c.rebuild(name); err != nil {
		return out, err
	}
	for _, child := range affected {
		if err = c.nodes[child].Set("graph_revision", out.Revision); err != nil {
			return out, err
		}
	}
	materialTarget := name
	if out.RepairTask != nil {
		materialTarget = req.RepairChild
		node := record.Object{}
		for k, v := range map[string]any{"task_id": *out.RepairTask, "state": "pending", "generation": 0, "graph_revision": out.Revision, "history": []any{}} {
			if err = node.Set(k, v); err != nil {
				return out, err
			}
		}
		c.nodes[materialTarget] = node
	}
	input, err := repairMaterial(c.nodes[materialTarget], caller, key, req)
	if err != nil {
		return out, err
	}
	out.InputID, out.InputRevision = input.ID, input.Revision
	revisions := append(slices.Clone(c.snapshot.Graph), ports.GraphRevision{Actor: caller.Principal, Key: key, Request: req, Receipt: out})
	if err = c.state.Set("graph_revisions", revisions); err != nil {
		return out, err
	}
	c.graphChange = true
	return out, c.save(ctx, e.Authority, false)
}

// Include the proposed change, not the request key or the preview's own
// digest. Unpublished members can change run, material, or actual inputs
// without contributing anything to Withdrawn.
func repairImpact(c *checkpoint, req ports.GraphRepair, out ports.GraphReceipt, evidence ports.SHA256) (ports.SHA256, error) {
	// Keep the existing digest for ordinary repairs so an upgrade cannot
	// invalidate an in-flight proposal unrelated to final acceptance.
	if req.Final == nil {
		withdrawn, err := json.Marshal(out.Withdrawn)
		if err != nil {
			return "", err
		}
		raw, err := contract.Encode([]any{out.PriorDigest, out.Digest, out.Invalidated, json.RawMessage(withdrawn)})
		if err != nil {
			return "", err
		}
		return contract.SHA256(raw), nil
	}
	req.Impact = ""
	members := make([]any, 0, len(c.order))
	for _, name := range c.order {
		member := c.child(name)
		if !slices.Contains(out.Invalidated, name) && member.State != "passed" {
			continue
		}
		node := c.nodes[name]
		members = append(members, []any{name, c.definitions[name].Spec.Digest, member.Input, member.Manifest,
			member.Artifact, member.Approval, member.ConflictRepair, node["task_inputs"], node["input_material_sha256"],
			node["acceptance"], node["acceptance_candidate"], node["run_outcome"], node["observed_product_id"], node["error"]})
	}
	raw, err := json.Marshal([]any{"graph-repair-v2", c.snapshot.Definition.Digest, c.state["task_inputs"], req, out, members, evidence})
	if err != nil {
		return "", err
	}
	return contract.SHA256(raw), nil
}

func repairMaterial(node record.Object, caller ports.Caller, key ports.RequestKey, req ports.GraphRepair) (ports.InputRecord, error) {
	rows, err := record.ParentInputs(node)
	if err != nil {
		return ports.InputRecord{}, err
	}
	materialKey := ports.RequestKey("repair-" + string(contract.SHA256([]byte(key))))
	reason := "Return for repair: " + req.Reason + contract.RepairReviewMaterial(req.Review)
	if req.Criterion != "" {
		reason += "\nAcceptance criterion: " + req.Criterion
	}
	if req.Final != nil {
		if req.Final.ParentCriterion != "" {
			reason += "\nParent acceptance criterion: " + req.Final.ParentCriterion
		}
		if req.Final.ReceiptID != "" {
			reason += "\nCheck receipt: " + req.Final.ReceiptID
		}
		if req.Final.ReviewID != "" {
			reason += "\nReview: " + req.Final.ReviewID
		}
		if req.Final.GroupID != "" {
			reason += "\nReview group: " + req.Final.GroupID
		}
		if req.Final.FindingID != "" {
			reason += "\nReview finding: " + req.Final.FindingID
		}
	}
	source := &ports.RepairInputSource{Task: *req.Target.ChildTaskID, Generation: &req.Generation, Final: req.Final}
	if contract.ValidProduct(req.Product) {
		source.Product = req.Product
	}
	if req.Run != nil && contract.ValidID(string(*req.Run), "run") {
		source.Run = *req.Run
	}
	material := ports.InputAddRequest{Mutation: ports.Mutation{Key: &materialKey}, Text: reason, RepairSource: source}
	input, created, err := record.AppendInput(contract.Codec{}, rows, record.Get[ports.TaskID](node, "task_id"), caller.Principal, caller.Origin, material, func() error { return nil })
	if err != nil || !created {
		return input, err
	}
	doc, err := record.EncodeInput(input)
	if err != nil {
		return ports.InputRecord{}, err
	}
	return input, node.Set("task_inputs", append(record.Get[[]json.RawMessage](node, "task_inputs"), record.Document(doc)))
}

func (c *checkpoint) memberImpact(name string, affected []string) (ports.GraphReceipt, error) {
	p := c.snapshot
	digest := record.GraphDigest(p.Definition.Children)
	def := c.definitions[name]
	out := ports.GraphReceipt{Revision: ports.Revision(len(p.Graph) + 1), PriorDigest: digest, Digest: digest, Child: name, Dependencies: slices.Clone(def.DependsOn), Placement: def.Execution, Contract: def.Spec.Digest, Invalidated: affected, Retained: []ports.GraphProduct{}, Withdrawn: []ports.GraphProduct{}}
	for _, n := range c.order {
		child := c.child(n)
		if slices.Contains(affected, n) {
			if child.Generation >= maxGeneration || occupies(child.State) || child.State == "waiting_input" || child.State == "integration_conflict" {
				return out, contract.Error(ports.ErrBusy, &child.Task.ID)
			}
			member := ports.GraphMember{Child: n, Task: child.Task.ID, State: child.State, Generation: child.Generation, Run: child.RunID, Stored: child.Input.Stored, Covered: child.Input.Covered}
			if child.Manifest != nil {
				member.Manifest = child.Manifest.Digest
			}
			out.Affected = append(out.Affected, member)
		}
		if child.Artifact == nil || child.Manifest == nil {
			continue
		}
		a := child.Artifact
		product := ports.GraphProduct{Child: n, Task: a.TaskID, Generation: child.Generation, Run: a.RunID, Product: a.ProductID, Commit: a.Commit, Input: child.Manifest.Digest, Approved: child.Approval != nil}
		if slices.Contains(affected, n) {
			out.Withdrawn = append(out.Withdrawn, product)
		} else if child.State == "passed" {
			out.Retained = append(out.Retained, product)
		}
	}
	raw, err := json.Marshal([]any{"member_impact/v1", p.Definition.Digest, p.Epoch, p.Stop, p.Document, out})
	if err != nil {
		return out, err
	}
	raw, err = contract.CanonicalJSON(raw)
	if err != nil {
		return out, err
	}
	out.Impact = contract.SHA256(raw)
	return out, nil
}

func (c *checkpoint) replaceMember(rev ports.GraphRevision) (ports.ParentTransition, error) {
	var m ports.ParentTransition
	p := c.snapshot
	prefix, err := record.GraphPrefix(p.Graph)
	if err != nil {
		return m, err
	}
	rev.Successor.Prefix = prefix
	rev.Successor.Digest, err = record.MemberRevisionDigest(rev)
	if err != nil {
		return m, err
	}
	if err = c.rebuild(rev.Receipt.Child); err != nil {
		return m, err
	}
	for _, n := range rev.Receipt.Invalidated {
		if err = c.nodes[n].Set("graph_revision", rev.Receipt.Revision); err != nil {
			return m, err
		}
		if p.Stop {
			c.set(n, "pending", "")
		}
	}
	if p.Stop {
		if err = c.state.Set("successor_suspended", true); err != nil {
			return m, err
		}
		c.status("stopped", nil)
	}
	if err = c.state.Set("nodes", c.nodes); err != nil {
		return m, err
	}
	if err = c.state.Set("graph_revisions", append(slices.Clone(p.Graph), rev)); err != nil {
		return m, err
	}
	after := p
	after.Document, err = contract.Encode(c.state)
	if err != nil {
		return m, err
	}
	return ports.ParentTransition{Before: p, After: after, GraphChange: true, Lease: c.lease}, nil
}
