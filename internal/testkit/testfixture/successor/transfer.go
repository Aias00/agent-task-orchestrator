package successor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
)

type transferAuthority struct {
	binding ports.TaskBinding
	site    ports.ExecutionSite
	policy  ports.SHA256
	history []ports.Participation
}

func (a transferAuthority) Authorize(_ context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	scope := map[ports.Operation]ports.Scope{ports.OpEvidence: ports.ScopeRead, ports.OpResume: ports.ScopeControl, ports.OpSubmit: ports.ScopeControl, ports.OpSetReviewer: ports.ScopeMaintain}
	return ports.AuthorizedScope{Principal: r.Caller.Principal, Scope: scope[r.Operation], Task: &a.binding, Repo: &a.binding.Repository, Node: a.binding.Node}, nil
}
func (a transferAuthority) History(context.Context, ports.TaskBinding, ports.SHA256) ([]ports.Participation, ports.SHA256, error) {
	return a.history, a.policy, nil
}
func (a transferAuthority) Grant(_ context.Context, _ ports.TaskBinding, slot ports.ParticipantSlot) (ports.RoleGrant, error) {
	return ports.RoleGrant{ParticipantSlot: slot, Principal: "runner", Site: a.site, Repository: a.binding.Repository.Key, Policy: a.policy}, nil
}
func (a transferAuthority) CheckPlacement(context.Context, ports.Caller, ports.TaskBinding, ports.FrozenSpec, ports.RoleGrant) (ports.SHA256, error) {
	return a.policy, nil
}

type authorizedIssue struct {
	selection task.HandoffSelection
	revoked   bool
	reads     int
}

func (a *authorizedIssue) AuthorizedLeaf(ctx context.Context, target ports.ExecutionLocation, recipient ports.RoleGrant, item task.HandoffSelection) (ports.SHA256, ports.SHA256, string, error) {
	a.reads++
	if a.revoked || item != a.selection || recipient.Recipient() != item.Recipient || recipient.Role != item.Role || recipient.Site != target.Site {
		return "", "", "", context.Canceled
	}
	return item.Ref.Content, item.Permission, "required change", nil
}

// ExerciseTransfer uses the same authority transaction as a future task/graph
// writer. A fault after both inserts must undo the new head and the frozen
// documents. A second connection can then commit and replay the same intent.
func ExerciseTransfer(t *testing.T, ctx context.Context, first, second ports.BudgetAuthority, site ports.ExecutionSite) {
	t.Helper()
	exerciseTransfer(t, ctx, first, second, site, "task-00000000000000000000000000000017", "task-00000000000000000000000000000018", false)
	t.Run("review_grant_at_transfer", func(t *testing.T) {
		exerciseTransfer(t, ctx, first, second, site, "task-00000000000000000000000000000019", "task-00000000000000000000000000000020", true)
	})
}

func exerciseTransfer(t *testing.T, ctx context.Context, first, second ports.BudgetAuthority, site ports.ExecutionSite, source, destination ports.TaskID, exhausted bool) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("../../../../testdata/compat/core/spec-current.golden.json")
	must(err)
	obj, err := contract.ParseObject(raw, ports.ErrInvalidJSON)
	must(err)
	reviewer, err := contract.NormalizeReviewerOverride(ports.JSONDocument(`{"agent":{"kind":"codex"},"allowed_kinds":["codex","claude","codex_acpx"],"max_review_rounds":2}`))
	must(err)
	obj["reviewer"] = reviewer.Document
	canonical, err := contract.Encode(obj)
	must(err)
	spec, err := contract.ReadFrozenTask(canonical, contract.SHA256(canonical), ports.Repository{}, "")
	must(err)
	h := Source(source, site)
	h.Contract = spec.Digest
	target := ports.TaskBinding{ID: h.Location.Key.Task, Kind: ports.StandaloneTask, Repository: spec.Repo, Owner: "operator"}
	target.Repository.Alias = "fixture"
	if site.Authority == ports.ClusterAuthority {
		target.Node = &site.Node
		target.LocalTaskID = &h.Location.Local
	}
	revision := ports.Revision(7)
	old := ports.TaskRecord{Summary: ports.TaskSummary{Task: target, State: "blocked"}, Spec: spec, Reviewer: spec.Reviewer, Revision: revision}
	policy, err := task.SuccessorBudgetPolicy(spec, spec.Reviewer)
	must(err)
	f := start(t, ctx, first, second, h, policy)
	f.round(1, "request_changes", false)
	if exhausted {
		f.round(2, "request_changes", false)
	}
	verdict := f.seq
	f.apply(f.event(ports.BudgetClose))
	snap := f.read()
	a := transferAuthority{binding: target, site: site, policy: Digest("policy")}
	prior := Digest("trace")
	for i, role := range []string{"author", "reviewer"} {
		a.history = append(a.history, ports.Participation{ParticipantSlot: ports.ParticipantSlot{Role: role, Config: spec.Digest},
			Source: h.Location, Run: f.run.Run, Attempt: 1, Dispatch: ports.EventID(10 + i), Phase: "initial",
			Product: Product("work"), Input: prior, Receipt: prior})
	}
	change := contract.SuccessorChange{Agent: ports.JSONDocument(`{"kind":"claude"}`), Reviewer: bytes.Replace(
		reviewer.Document, []byte(`"kind":"codex"`), []byte(`"kind":"codex_acpx"`), 1)}
	caller := ports.Caller{Authority: site.Authority, Principal: "operator", Origin: ports.OriginCLI}
	witness, err := task.FreezeSuccessor(ctx, a, a, caller, target, old, change, prior, a.policy)
	must(err)
	zero := ports.Revision(0)
	bound := task.StallBinding{Task: target.ID, Run: f.run.Run, Attempt: 1, Dispatch: 10, Base: spec.Base,
		Revision: &revision, InputRevision: &zero, InputDigest: prior}
	facts := task.StallFacts{StallEvidence: task.StallEvidence{Binding: bound, State: "blocked"}}
	ref := task.SourceRef{Source: h.Location, Run: bound.Run, Event: 19, Attempt: 1, Kind: "blocker", Field: "reason", Content: prior, Redaction: 1}
	v := task.SourceVersion{Revision: revision, LastEvent: 20, Run: prior, Stage: prior, Decisions: prior, Checks: prior, Reviews: prior, History: prior,
		Budget: snap.Cursor, Idle: prior, JournalCursor: 20, Placement: prior}
	evidence := task.TakeoverEvidence{Location: h.Location, Binding: bound, Version: v, State: "blocked", Spec: spec.Digest, Reviewer: policy.Reviewer,
		Identity: witness.Digest, Materials: prior, Policy: a.policy, References: []task.SourceRef{ref}, ProductStatus: "absent", AbsenceReason: "before_snapshot", AbsenceProof: 20}
	evidence.Participants, err = task.EvidenceDigest("successor_inventory/v1", a.history)
	must(err)
	public := map[string]any{"binding": bound, "state": facts.State}
	doc, err := json.Marshal(map[string]any{"stall_diagnosis": public, "takeover_brief": public, "exportable": true})
	must(err)
	read := task.StandaloneSuccessorRead{Record: old, Facts: facts, Evidence: evidence, Policy: a.policy,
		Projection: ports.EvidenceView{Target: target, Section: ports.EvidenceStallDiagnosis, Document: doc}}
	// Execution storage supplies neither a self-asserted identity nor a grant.
	read.Evidence.Identity, read.Evidence.Policy = "", ""
	expected, err := read.Preview(ctx, a, a, caller, change)
	must(err)
	initial, verified, err := read.Confirm(ctx, a, a, caller, change, expected)
	must(err)
	if verified.Digest != witness.Digest || initial.Digest != expected.Source {
		t.Fatal("confirmation changed the approved identity or source")
	}
	t.Run("standalone_preview", func(t *testing.T) {
		reject := func(r task.StandaloneSuccessorRead, authority transferAuthority, request contract.SuccessorChange, view task.SuccessorExpectation) {
			t.Helper()
			seal, w, err := r.Confirm(ctx, authority, authority, caller, request, view)
			if err == nil || w.Digest != "" || len(seal.Document) != 0 {
				t.Fatal("unexpected permission to use stale evidence")
			}
		}
		changed := read
		changed.Evidence.Version.Checks = Digest("another check")
		reject(changed, a, change, expected)
		changed = read
		changed.Projection.Target.Owner = "other"
		reject(changed, a, change, expected)
		changed = read
		changed.Evidence.Location.Site.Instance = "other"
		reject(changed, a, change, expected)
		changed = read
		changed.Record.Summary.State = "running"
		reject(changed, a, change, expected)
		changed = read
		changed.Facts.Uncertainty = ports.ErrInputDeliveryUnknown
		reject(changed, a, change, expected)
		changed = read
		changed.Policy = Digest("permission revision")
		reject(changed, a, change, expected)
		// Omitting an approved change requires its own preview, but
		// retaining the reviewer is authorized without a replacement.
		keep := contract.SuccessorChange{Agent: change.Agent}
		reject(read, a, keep, expected)
		retained, err := read.Preview(ctx, a, a, caller, keep)
		if err != nil {
			t.Fatal(err)
		}
		_, w, err := read.Confirm(ctx, a, a, caller, keep, retained)
		if err != nil || w.Contract.Reviewer.Digest != old.Reviewer.Digest {
			t.Fatalf("retaining a reviewer failed: %v", err)
		}
		forged := expected
		forged.Diff = Digest("other change")
		reject(read, a, change, forged)
		if _, err := read.Preview(ctx, a, nil, caller, change); err == nil {
			t.Fatal("missing access control accepted")
		}
	})
	next := f.next(destination)
	next.Contract = witness.Contract.Spec.Digest
	selected := task.HandoffSelection{Ref: ref, Recipient: witness.Author.Recipient(), Role: witness.Author.Role, ApprovedBy: caller.Principal, Permission: Digest("grant"), Projection: contract.SHA256([]byte("required change"))}
	sealed, err := task.BindSource(facts, evidence, ports.EvidenceView{Target: target, Section: ports.EvidenceStallDiagnosis, Document: doc}, []task.HandoffSelection{selected, selected})
	must(err)
	withHandoff := read
	withHandoff.Selections = []task.HandoffSelection{selected}
	if _, _, err := withHandoff.Confirm(ctx, a, a, caller, change, expected); err == nil {
		t.Fatal("unexpected handoff authorized")
	}
	withMaterial, err := withHandoff.Preview(ctx, a, a, caller, change)
	must(err)
	if withMaterial.Source != sealed.Digest || withMaterial.Diagnosis != expected.Diagnosis || withMaterial.Brief == expected.Brief {
		t.Fatal("projection and delivery commitments not separated")
	}
	reader := &authorizedIssue{selection: selected}
	intent := Digest("delivery")
	attachment, err := task.BindHandoff(ctx, reader, sealed, witness.Author, next.Location, witness, intent)
	must(err)
	leaves, err := task.DeliverHandoff(ctx, reader, sealed, witness.Author, next.Location, witness, intent, attachment)
	must(err)
	if reader.reads != 2 || len(leaves) != 1 || leaves[0].Text != "required change" {
		t.Fatal("handoff projection was not reauthorized")
	}
	moved := next.Location
	moved.Local, moved.Key.Task = "other", "other"
	if _, err = task.DeliverHandoff(ctx, reader, sealed, witness.Author, moved, witness, intent, attachment); err == nil {
		t.Fatal("destination drift accepted")
	}
	if _, err = task.DeliverHandoff(ctx, reader, sealed, witness.Reviewers[0], next.Location, witness, intent, attachment); err == nil {
		t.Fatal("recipient drift accepted")
	}
	reader.revoked = true
	if _, err = task.DeliverHandoff(ctx, reader, sealed, witness.Author, next.Location, witness, intent, attachment); err == nil || reader.reads != 3 {
		t.Fatal("revoked grant reused")
	}

	ev := ports.BudgetEvent{Run: ports.BudgetRun{Head: h}, Step: ports.BudgetAdvance, Receipt: 21, Next: &next, NextReviewer: witness.Contract.Reviewer.Digest}
	req := budget.FrozenTransfer{Intent: Digest("transfer-" + string(source)), Preview: initial, Current: initial, Old: old, Change: change, Witness: verified, ExpectedVersion: snap.Version}
	ev.Evidence, err = task.EvidenceDigest("execution_contract/v1", []any{req.Intent, initial.Digest, witness.Digest, witness.Contract.DiffSHA, &next, snap.Version})
	must(err)
	req.Transfer = ev
	f.reject(ev)
	transfer := func(store ports.BudgetAuthority, msg budget.FrozenTransfer, interrupt bool) (out ports.BudgetDecision, err error) {
		err = store.(budget.BudgetLedger).Run(ctx, true, func(q budget.BudgetQuery) error {
			var err error
			out, err = q.FreezeTransfer(msg)
			if err != nil {
				return err
			}
			if interrupt {
				return context.Canceled
			}
			return nil
		})
		return
	}
	for _, damage := range []func(*budget.FrozenTransfer){
		func(req *budget.FrozenTransfer) {
			missing := a
			missing.history = a.history[:1]
			req.Witness, err = task.FreezeSuccessor(ctx, missing, missing, caller, target, old, change, prior, a.policy)
			must(err)
			e := evidence
			e.Identity = req.Witness.Digest
			req.Current, err = task.BindSource(facts, e, ports.EvidenceView{Target: target, Section: ports.EvidenceStallDiagnosis, Document: doc}, nil)
			must(err)
			req.Preview = req.Current
			req.Transfer.Evidence, err = task.EvidenceDigest("execution_contract/v1", []any{req.Intent, req.Current.Digest, req.Witness.Digest, req.Witness.Contract.DiffSHA, &next, snap.Version})
			must(err)
			if req.Witness.MatchSource(task.TakeoverSource{Evidence: e, Version: 1, DiagnosisDigest: prior, BriefDigest: prior, HandoffDigest: prior}, old, site) == nil {
				t.Fatal("partial review inventory accepted")
			}
		},
		func(req *budget.FrozenTransfer) { req.Current.Digest = Digest("resumed") },
		func(req *budget.FrozenTransfer) { req.Witness.Author.Principal = "another-service" },
		func(req *budget.FrozenTransfer) { req.Change.Agent = ports.JSONDocument(`{"kind":"codex"}`) },
		func(req *budget.FrozenTransfer) { req.ExpectedVersion++ },
		func(req *budget.FrozenTransfer) { req.Intent = Digest("another request") },
	} {
		alternate := req
		damage(&alternate)
		if _, err = transfer(first, alternate, false); err == nil {
			t.Fatal("unsealed transfer")
		}
		if f.read().Cursor != snap.Cursor {
			t.Fatal("partial role delta")
		}
	}
	if exhausted {
		_, err := transfer(first, req, false)
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrBusy || f.read().Cursor != snap.Cursor {
			t.Fatalf("exhausted source transfer returned %v", err)
		}
		answer := f.event(ports.BudgetApprove)
		answer.Grant = &ports.BudgetApproval{Question: "extension", Kind: ports.ReviewBudgetQuestion, Answer: "3", Actor: "operator",
			Product: Product("work"), AnswerEvent: answer.Receipt, LastVerdict: verdict, Evidence: answer.Evidence}
		f.apply(answer)
		// The approval changes the cursor, so the authorized operation needs
		// a fresh read. Advancing the head must leave the grant pending.
		snap = f.read()
		evidence.Version.Budget = snap.Cursor
		read.Evidence.Version.Budget = snap.Cursor
		if _, _, err := read.Confirm(ctx, a, a, caller, change, expected); err == nil {
			t.Fatal("old preview survived a budget approval")
		}
		updated, err := read.Preview(ctx, a, a, caller, change)
		must(err)
		preview, fresh, err := read.Confirm(ctx, a, a, caller, change, updated)
		must(err)
		req.Witness = fresh
		req.Preview, req.Current, req.ExpectedVersion = preview, preview, snap.Version
		req.Transfer.Evidence, err = task.EvidenceDigest("execution_contract/v1", []any{req.Intent, preview.Digest, witness.Digest, witness.Contract.DiffSHA, &next, snap.Version})
		must(err)
	}
	if _, err = transfer(first, req, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("rollback returned %v", err)
	}
	if f.read().Cursor != snap.Cursor {
		t.Fatal("aborted head visible")
	}
	if _, err = second.ReadBudget(ctx, next.Location); err == nil {
		t.Fatal("aborted target exists")
	}
	saved, err := transfer(second, req, false)
	must(err)
	replay, err := transfer(first, req, false)
	must(err)
	if saved.Version != snap.Version+1 || saved.Cursor != replay.Cursor || saved.Head != next || saved.Group != snap.Group ||
		saved.Review.Used != snap.Review.Used || saved.Policy.Reviewer == policy.Reviewer || saved.Policy.Reviewer != ev.NextReviewer {
		t.Fatalf("transfer decision %+v", saved)
	}
	if len(saved.Policy.SingleFormat) != 1 || saved.Policy.SingleFormat[0] != "" {
		t.Fatal("replacement ACPX reviewer inherited format retries from the old adapter")
	}
	// The previous reviewer became author. Reopen on the replacement config
	// only, carrying the pending debit across the contract digest change.
	f.run = ports.BudgetRun{Head: next, Run: "next", Owner: "runner", OwnerEpoch: 2, Kind: ports.RunInitial}
	f.policy.Reviewer = ev.NextReviewer
	if exhausted {
		if saved.Pending != 3 || saved.Approved != 0 || saved.Review.Limit != 2 || saved.Review.Used != 2 {
			t.Fatal(saved)
		}
		d := f.apply(f.event(ports.BudgetPrepare))
		if d.GrantApplied != "extension" || d.Pending != 0 || d.Review.Limit != 5 || d.Review.Used != 2 {
			t.Fatal(d)
		}
		// A -> B -> C. B's native store knows only its own dispatch.
		// Both the complete ancestor history and B's local inventory must
		// match, even if A and B belong to separate execution databases.
		target.ID = destination
		if target.Node != nil {
			target.LocalTaskID = &next.Location.Local
		}
		old.Summary.Task, old.Spec, old.Reviewer = target, witness.Contract.Spec, witness.Contract.Reviewer
		bound.Task, bound.Run = destination, f.run.Run
		facts.Binding = bound
		evidence.Binding, evidence.Location = bound, next.Location
		evidence.References[0].Source, evidence.References[0].Run = next.Location, f.run.Run
		evidence.Spec, evidence.Reviewer = old.Spec.Digest, old.Reviewer.Digest
		snap = f.read()
		evidence.Version.Budget = snap.Cursor
		local := a.history[0]
		local.Source, local.Run, local.Config = next.Location, f.run.Run, old.Spec.Digest
		evidence.Participants, err = task.EvidenceDigest("successor_inventory/v1", []ports.Participation{local})
		must(err)
		public["binding"] = bound
		doc, err = json.Marshal(map[string]any{"stall_diagnosis": public, "takeover_brief": public, "exportable": true})
		must(err)
		// The second handoff retains the existing reviewer and uses the
		// same service principal for implementation and review.
		change = contract.SuccessorChange{Agent: ports.JSONDocument(`{"kind":"codex"}`)}
		follow := a
		follow.binding = target
		hop := func(history []ports.Participation) error {
			follow.history = history
			w, err := task.FreezeSuccessor(ctx, follow, follow, caller, target, old, change, prior, a.policy)
			if err != nil {
				return err
			}
			if len(w.Contract.Changes) != 1 || w.Contract.Reviewer.Digest != old.Reviewer.Digest ||
				w.Author.Principal != w.Reviewers[0].Principal || w.Author.Recipient() == w.Reviewers[0].Recipient() {
				t.Fatal("unchanged review configuration or delivery slots lost")
			}
			evidence.Identity = w.Digest
			pick := selected
			pick.Ref = evidence.References[0]
			pick.Recipient = w.Author.Recipient()
			seal, err := task.BindSource(facts, evidence, ports.EvidenceView{Target: target, Section: ports.EvidenceStallDiagnosis, Document: doc}, []task.HandoffSelection{pick})
			must(err)
			final := f.next("task-00000000000000000000000000000021")
			final.Contract = w.Contract.Spec.Digest
			ev := ports.BudgetEvent{Run: ports.BudgetRun{Head: next}, Step: ports.BudgetAdvance, Receipt: 33, Next: &final, NextReviewer: w.Contract.Reviewer.Digest}
			intent := Digest("second-transfer")
			ev.Evidence, err = task.EvidenceDigest("execution_contract/v1", []any{intent, seal.Digest, w.Digest, w.Contract.DiffSHA, &final, snap.Version})
			must(err)
			_, err = transfer(first, budget.FrozenTransfer{Intent: intent, Preview: seal, Current: seal, Old: old, Change: change, Witness: w, ExpectedVersion: snap.Version, Transfer: ev}, false)
			if err != nil {
				return err
			}
			// B's material is delivered to C. The grant covers the full
			// lineage, while the execution inventory covers B alone.
			access := &authorizedIssue{selection: pick}
			input, err := task.BindHandoff(ctx, access, seal, w.Author, final.Location, w, intent)
			if err != nil {
				t.Fatalf("second handoff: %v", err)
			}
			if _, err := task.DeliverHandoff(ctx, access, seal, w.Reviewers[0], final.Location, w, intent, input); err == nil {
				t.Fatal("reviewer read an author-only handoff")
			}
			items, err := task.DeliverHandoff(ctx, access, seal, w.Author, final.Location, w, intent, input)
			if err != nil || len(items) != 1 || items[0].Ref != pick.Ref {
				t.Fatalf("second delivery: %v", err)
			}
			return err
		}
		full := append(a.history, local)
		if err := hop(full); err == nil || f.read().Cursor != snap.Cursor {
			t.Fatal("advanced an unsettled run")
		}
		f.apply(f.event(ports.BudgetClose))
		snap = f.read()
		evidence.Version.Budget = snap.Cursor
		rebound := append([]ports.Participation(nil), full...)
		rebound[0].Receipt = Digest("unrelated-dispatch")
		if err := hop(rebound); err == nil {
			t.Fatal("substituted the original author's evidence")
		}
		if err := hop([]ports.Participation{local}); err == nil {
			t.Fatal("omitted ancestor dispatches from the receipt chain")
		}
		if err := hop(full[1:]); err == nil {
			t.Fatal("dropped ancestor")
		}
		if f.read().Cursor != snap.Cursor {
			t.Fatal("rejected handoff changed the budget")
		}
		must(hop(full))
		return
	}
	if d := f.apply(f.event(ports.BudgetPrepare)); d.Review.Used != snap.Review.Used {
		t.Fatal("replacement reset continuation")
	}
	f.round(1, "request_changes", false)
	if f.read().Review.Used != snap.Review.Used+1 {
		t.Fatal("replacement did not debit the same group")
	}
}

// VerifyStandaloneRead joins two native execution reads to the normal
// diagnosis projection. Execution grants and authorization are simulated.
func VerifyStandaloneRead(t *testing.T, ctx context.Context,
	load func() (ports.TaskRecord, task.StallObservation, task.TakeoverEvidence, []ports.Participation)) task.SuccessorExpectation {
	t.Helper()
	current := func() (task.StandaloneSuccessorRead, transferAuthority) {
		old, observation, evidence, history := load()
		target := old.Summary.Task
		a := transferAuthority{binding: target, policy: Digest("policy"), site: evidence.Location.Site, history: history}
		projection, err := presentation.StallView(target, observation, nil)
		if err != nil {
			t.Fatal(err)
		}
		return task.StandaloneSuccessorRead{Record: old, Facts: observation.Facts, Projection: projection, Evidence: evidence, Policy: a.policy}, a
	}
	read, a := current()
	caller := ports.Caller{Authority: a.site.Authority, Principal: "operator", Origin: ports.OriginCLI}
	change := contract.SuccessorChange{Agent: ports.JSONDocument(`{"kind":"claude"}`)}
	expected, err := read.Preview(ctx, a, a, caller, change)
	if err != nil {
		t.Fatalf("preview: %v, gaps: %+v", err, read.Facts.Missing)
	}
	fresh, b := current()
	seal, _, err := fresh.Confirm(ctx, b, b, caller, change, expected)
	if err != nil || seal.Digest != expected.Source {
		t.Fatalf("confirm: %v", err)
	}
	return expected
}
