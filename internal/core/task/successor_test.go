package task

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type participantFixture struct {
	target          ports.TaskBinding
	policy          ports.SHA256
	allow           map[ports.Operation]ports.Scope
	people          map[string]string
	site            ports.ExecutionSite
	prior           []ports.Participation
	drift, unplaced bool
	revokeRunner    bool
	foreignHistory  string
}

func (f *participantFixture) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	p := ports.AuthorizedScope{Principal: req.Caller.Principal, Scope: f.allow[req.Operation], Repo: &f.target.Repository}
	if req.Operation == ports.OpSubmit && f.revokeRunner && req.Caller.Principal == "runner" {
		return p, successorDenied()
	}
	if req.Operation == ports.OpSubmit {
		if req.Repo == nil && (req.Task == nil || req.Task.TaskID != f.target.ID) {
			return p, successorDenied()
		}
		if f.target.Node != nil && (req.Execution == nil || !ports.Equal(req.Execution.LocalTaskID, f.target.LocalTaskID) ||
			!ports.Equal(req.Execution.Generation, f.target.Generation) || !ports.Equal(req.Execution.Node, f.target.Node)) {
			return p, staleSuccessor()
		}
		p.Node = f.target.Node
	}
	if req.Task != nil {
		bound := f.target
		if f.target.ParentID != nil && req.Task.TaskID == *f.target.ParentID {
			bound = ports.TaskBinding{ID: *f.target.ParentID, Kind: ports.ParentTask, Owner: f.target.Owner}
		}
		if bound.Kind == ports.ChildTask {
			bound.Node, bound.LocalTaskID = nil, nil
		}
		p.Task = &bound
	}
	return p, nil
}

func (f *participantFixture) History(context.Context, ports.TaskBinding, ports.SHA256) ([]ports.Participation, ports.SHA256, error) {
	return f.prior, f.policy, nil
}

func (f *participantFixture) proof(slot ports.ParticipantSlot, id string) ports.ParticipantProof {
	return ports.ParticipantProof{ParticipantSlot: slot, Domain: "canonical", Issuer: "witness", Subject: f.people[id], Principal: "runner",
		Evidence: f.policy, Policy: f.policy, Binding: f.policy, Site: f.site, Repository: f.target.Repository.Key}
}

func (f *participantFixture) Witness(ctx context.Context, p ports.Participation) (ports.ParticipantProof, error) {
	proof := f.proof(p.ParticipantSlot, p.Role)
	if p.Role == f.foreignHistory {
		proof.Repository = "different-repository"
	}
	return proof, nil
}
func (f *participantFixture) Launch(ctx context.Context, target ports.TaskBinding, slot ports.ParticipantSlot) (ports.ParticipantProof, error) {
	key := "next-" + slot.Role
	if slot.Member != "" {
		key += "/" + slot.Member
	}
	proof := f.proof(slot, key)
	if f.drift {
		proof.Site.Node.Instance = "another"
	}
	return proof, nil
}
func (f *participantFixture) CheckPlacement(context.Context, ports.Caller, ports.TaskBinding, ports.FrozenSpec, ports.ParticipantProof) (ports.SHA256, error) {
	if f.unplaced {
		return "", nil
	}
	return f.policy, nil
}

func TestSuccessorIdentityAndAuthority(t *testing.T) {
	doc, err := os.ReadFile("../../../testdata/compat/core/spec-current.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := contract.ParseObject(doc, ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	config, err := contract.NormalizeReviewerOverride(ports.JSONDocument(`{"agent":{"kind":"codex"},"allowed_kinds":["codex","claude"]}`))
	if err != nil {
		t.Fatal(err)
	}
	raw["reviewer"] = config.Document
	canonical, err := contract.Encode(raw)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := contract.ReadFrozenTask(canonical, contract.SHA256(canonical), ports.Repository{Alias: "fixture"}, ports.GitOID(strings.Repeat("b", 40)))
	if err != nil {
		t.Fatal(err)
	}
	target := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask, Repository: spec.Repo, Owner: "operator"}
	source := ports.TaskRecord{Spec: spec, Reviewer: spec.Reviewer, Summary: ports.TaskSummary{Task: target}}
	location, err := ExecutionLocation(target, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	policy := contract.SHA256([]byte("scope"))
	f := participantFixture{target: target, site: location.Site, policy: policy,
		allow:  map[ports.Operation]ports.Scope{ports.OpEvidence: ports.ScopeRead, ports.OpResume: ports.ScopeControl, ports.OpSubmit: ports.ScopeControl, ports.OpSetReviewer: ports.ScopeMaintain},
		people: map[string]string{"author": "A", "reviewer": "R", "next-author": "R", "next-reviewer": "T"}}
	for i, role := range []string{"author", "reviewer"} {
		f.prior = append(f.prior, ports.Participation{ParticipantSlot: ports.ParticipantSlot{Role: role, Config: policy},
			Source: location, Run: "source", Attempt: 1, Dispatch: ports.EventID(10 + i), Phase: "initial", Product: ports.ProductID("product-" + string(policy)), Input: policy, Receipt: policy})
	}
	caller := ports.Caller{Authority: ports.LocalAuthority, Principal: "operator", Origin: ports.OriginCLI}
	repl := bytes.Replace(config.Document, []byte(`"kind":"codex"`), []byte(`"kind":"claude"`), 1)
	freeze := func(reviewer ports.JSONDocument) (SuccessorWitness, error) {
		return FreezeSuccessor(t.Context(), &f, &f, caller, target, source, contract.SuccessorChange{
			Agent: ports.JSONDocument(`{"kind":"claude"}`), Reviewer: reviewer}, policy, policy)
	}
	witness, err := freeze(repl)
	if err != nil {
		t.Fatal(err)
	}
	if witness.Author.Subject != "R" || len(witness.Reviewers) != 1 || witness.Reviewers[0].Subject != "T" ||
		len(witness.Contract.Changes) != 2 || !contract.ValidSHA(witness.Digest) {
		t.Fatalf("wrong assignments %+v", witness)
	}
	if err = witness.CheckLaunchParticipant(witness.Reviewers[0]); err != nil {
		t.Fatal(err)
	}
	if err = witness.RecheckInvocation(t.Context(), &f, &f, caller, witness.Author); err != nil {
		t.Fatal(err)
	}
	// The old contract is valid in isolation, but the new assignment did
	// not authorize it. Check all slots even if only one is being launched.
	for _, tc := range []struct {
		name   string
		change func(*contract.SuccessorContract)
	}{
		{"base tree rebound", func(c *contract.SuccessorContract) { c.Spec.BaseTree = ports.GitOID(strings.Repeat("a", 40)) }},
		{"repository alias rebound", func(c *contract.SuccessorContract) { c.Spec.Repo.Alias = "other" }},
		{"author contract rollback", func(c *contract.SuccessorContract) { c.Spec = source.Spec }},
		{"reviewer rollback", func(c *contract.SuccessorContract) { c.Reviewer = source.Reviewer }},
		{"missing reviewer", func(c *contract.SuccessorContract) { c.Reviewer = nil }},
		{"reviewer fields changed", func(c *contract.SuccessorContract) {
			other := *c.Reviewer
			other.Agent.Kind = ports.ProviderCodex
			c.Reviewer = &other
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := witness
			tc.change(&changed.Contract)
			for _, slot := range []ports.ParticipantProof{witness.Author, witness.Reviewers[0]} {
				if changed.CheckLaunchParticipant(slot) == nil {
					t.Errorf("accepted %s with mismatched slot", slot.Role)
				}
				if changed.RecheckInvocation(t.Context(), &f, &f, caller, slot) == nil {
					t.Errorf("accepted %s with altered execution contract", slot.Role)
				}
			}
		})
	}
	t.Run("effective panel override", func(t *testing.T) {
		panel, err := contract.NormalizeReviewerOverride(ports.JSONDocument(`{"members":[
			{"id":"left","agent":{"kind":"codex"},"allowed_kinds":["codex","claude"],"timeout_seconds":30},
			{"id":"right","agent":{"kind":"codex"},"allowed_kinds":["codex","claude"],"timeout_seconds":30}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		old := source
		old.Reviewer = panel
		f.people["next-reviewer/left"] = "T"
		f.people["next-reviewer/right"] = "S"
		replacement := bytes.Replace(panel.Document, []byte(`"kind":"codex"`), []byte(`"kind":"claude"`), 1)
		current, err := FreezeSuccessor(t.Context(), &f, &f, caller, target, old, contract.SuccessorChange{
			Agent: ports.JSONDocument(`{"kind":"claude"}`), Reviewer: replacement}, policy, policy)
		if err != nil {
			t.Fatal(err)
		}
		if len(current.Reviewers) != 2 || current.Contract.Spec.Reviewer.Digest == current.Contract.Reviewer.Digest {
			t.Fatal("expected a distinct effective panel")
		}
		for _, slot := range current.Reviewers {
			if err := current.RecheckInvocation(t.Context(), &f, &f, caller, slot); err != nil {
				t.Fatal(err)
			}
		}
		current.Contract.Reviewer = panel
		if current.CheckLaunchParticipant(current.Reviewers[1]) == nil {
			t.Fatal("unchanged panel member accepted rollback of the other member")
		}
	})
	f.revokeRunner = true
	if _, err = freeze(repl); err == nil {
		t.Fatal("revoked local runner admitted at freeze")
	}
	if witness.RecheckInvocation(t.Context(), &f, &f, caller, witness.Author) == nil {
		t.Fatal("revoked local runner admitted at dispatch")
	}
	f.revokeRunner = false
	// Execution rows use the repository root and key even if the original
	// alias is absent. Require the runner's grant for that exact task.
	withoutAlias := target
	withoutAlias.Repository.Alias = ""
	f.target = withoutAlias
	if err = checkSubmitGrant(t.Context(), &f, caller, withoutAlias); err != nil {
		t.Fatal(err)
	}
	rebound := withoutAlias
	rebound.Repository.Key = "another"
	if checkSubmitGrant(t.Context(), &f, caller, rebound) == nil {
		t.Fatal("submission grant detached from the execution repository")
	}
	f.target = target
	f.people["next-reviewer"] = "R"
	if witness.RecheckInvocation(t.Context(), &f, &f, caller, witness.Reviewers[0]) == nil {
		t.Fatal("role drift before reviewer retry")
	}
	f.people["next-reviewer"] = "T"
	f.unplaced = true
	if witness.RecheckInvocation(t.Context(), &f, &f, caller, witness.Author) == nil {
		t.Fatal("revoked placement before dispatch")
	}
	f.unplaced = false
	spoof := witness.Reviewers[0]
	spoof.Subject = "R"
	if witness.CheckLaunchParticipant(spoof) == nil {
		t.Fatal("substituted launch identity")
	}
	if _, err = freeze(nil); err == nil {
		t.Fatal("reviewer took over without concurrent replacement")
	}
	for _, op := range []ports.Operation{ports.OpSubmit, ports.OpResume, ports.OpEvidence, ports.OpSetReviewer} {
		scope := f.allow[op]
		f.allow[op] = ports.ScopeHuman
		if _, err = freeze(repl); err == nil {
			t.Errorf("scope bypass %s", op)
		}
		f.allow[op] = scope
	}
	for _, subject := range []string{"R", "A", ""} {
		f.people["next-reviewer"] = subject
		if _, err = freeze(repl); err == nil {
			t.Errorf("accepted reviewer %q", subject)
		}
	}
	f.people["next-reviewer"] = "T"
	f.people["author"] = ""
	if _, err = freeze(repl); err == nil {
		t.Fatal("historical author missing")
	}
	f.people["author"] = "A"
	for _, role := range []string{"author", "reviewer"} {
		f.foreignHistory = role
		if _, err = freeze(repl); err == nil {
			t.Errorf("accepted %s history from another repository", role)
		}
	}
	f.foreignHistory = ""
	f.drift = true
	if _, err = freeze(repl); err == nil {
		t.Fatal("instance drift")
	}
	f.drift = false
	f.unplaced = true
	if _, err = freeze(repl); err == nil {
		t.Fatal("no host grant")
	}
	f.unplaced = false
	parent := ports.TaskID("task-00000000000000000000000000000002")
	generation := ports.Generation(0)
	target.ParentID, target.Kind, target.Generation, target.ChildName = &parent, ports.ChildTask, &generation, "child"
	source.Summary.Task, f.target = target, target
	here, err := ExecutionLocation(target, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.prior {
		f.prior[i].Source = here
	}
	if _, err = freeze(repl); err != nil {
		t.Fatal("local member", err)
	}
	placement := ports.NodeBinding{Cluster: "cluster", Node: "target", Instance: "registered"}
	key := target.ID
	target.Node, target.LocalTaskID = &placement, &key
	source.Summary.Task, f.target = target, target
	caller.Authority = ports.ClusterAuthority
	placed, err := ExecutionLocation(target, "execution-db")
	if err != nil {
		t.Fatal(err)
	}
	f.site = placed.Site
	for i := range f.prior {
		f.prior[i].Source = placed
	}
	if _, err = freeze(repl); err != nil {
		t.Fatal("member grant plus placement", err)
	}
	f.site.Node.Instance = "changed"
	if _, err = freeze(repl); err == nil {
		t.Fatal("wrong cluster instance")
	}
	f.site = placed.Site
	f.target.ChildName = "other"
	if _, err = freeze(repl); err == nil {
		t.Fatal("wrong parent member")
	}
	f.target = target
	f.prior = nil
	if _, err = freeze(repl); err == nil {
		t.Fatal("unproven inventory")
	}
}

func TestSuccessorEvidenceSeal(t *testing.T) {
	id := ports.TaskID("task-00000000000000000000000000000001")
	h := contract.SHA256([]byte("receipt"))
	revision := ports.Revision(3)
	zero := ports.Revision(0)
	bound := StallBinding{Task: id, Run: "settled", Attempt: 1, Dispatch: 1, Base: ports.GitOID(strings.Repeat("1", 40)), Revision: &revision, InputRevision: &zero, InputDigest: h}
	target := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}
	loc, err := ExecutionLocation(target, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	facts := StallFacts{StallEvidence: StallEvidence{Binding: bound, State: "blocked"}}
	ref := SourceRef{Source: loc, Run: bound.Run, Attempt: 1, Event: 2, Kind: "failed_criterion", Field: "description", Content: h, Redaction: 1}
	e := TakeoverEvidence{Location: loc, Binding: bound, State: "blocked", Version: SourceVersion{Revision: revision, LastEvent: 5,
		Run: h, Stage: h, Decisions: h, Checks: h, Reviews: h, History: h, Budget: h, Idle: h}, Materials: h, Spec: h, Policy: h, Identity: h, Participants: h,
		References: []SourceRef{ref}, AbsenceProof: 5, AbsenceReason: "before_snapshot", ProductStatus: "absent"}
	public := map[string]any{"binding": bound, "state": facts.State}
	doc, err := json.Marshal(map[string]any{"stall_diagnosis": public, "takeover_brief": public, "exportable": true, "takeover_text": "copied"})
	if err != nil {
		t.Fatal(err)
	}
	view := ports.EvidenceView{Target: target, Section: ports.EvidenceStallDiagnosis, Document: doc}
	selection := HandoffSelection{Ref: ref, ApprovedBy: "operator", Role: "author", Recipient: "B", Projection: h, Permission: h}
	seal, err := BindSource(facts, e, view, []HandoffSelection{selection, selection})
	if err != nil {
		t.Fatal(err)
	}
	var src TakeoverSource
	if json.Unmarshal(seal.Document, &src) != nil || len(src.Handoff) != 1 || bytes.Contains(seal.Document, []byte("copied")) {
		t.Fatal("copy or duplicate in seal")
	}
	next, err := BindSource(facts, e, view, []HandoffSelection{selection})
	if err != nil || RevalidateSource(seal, next) != nil {
		t.Fatalf("seal replay %v", err)
	}
	for _, mutate := range []func(*TakeoverEvidence){
		func(e *TakeoverEvidence) { e.Participants = "" },
		func(e *TakeoverEvidence) { e.Version.Decisions = contract.SHA256(nil) },
		func(e *TakeoverEvidence) { e.Version.LastEvent++ },
		func(e *TakeoverEvidence) { e.AbsenceProof = 0 },
		func(e *TakeoverEvidence) { e.ProductStatus = "unknown" },
		func(e *TakeoverEvidence) { e.Location.Site.Instance = "other" },
		func(e *TakeoverEvidence) { e.State = "running" },
		func(e *TakeoverEvidence) { e.Version.History = "" },
		func(e *TakeoverEvidence) { e.Version.Budget = contract.SHA256(nil) },
	} {
		changed := e
		mutate(&changed)
		current, err := BindSource(facts, changed, view, []HandoffSelection{selection})
		if err == nil && RevalidateSource(seal, current) == nil {
			t.Fatal("stale seal accepted")
		}
	}
	selection.Ref.Field = "raw"
	if _, err := BindSource(facts, e, view, []HandoffSelection{selection}); err == nil {
		t.Fatal("field substitution")
	}
	facts.Historical = true
	if _, err := BindSource(facts, e, view, nil); err == nil {
		t.Fatal("historical snapshot")
	}
	e.Binding.Dispatch, e.NoDispatchProof = 0, e.AbsenceProof
	e.Participants, err = EvidenceDigest("successor_inventory/v1", []ports.Participation{})
	if err != nil || !validSourceEvidence(e) {
		t.Fatalf("verified empty inventory rejected: %v", err)
	}
	e.Participants = ""
	if validSourceEvidence(e) {
		t.Fatal("proof of no current dispatch hid missing participation history")
	}
}
