package publication

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func TestMainlineCandidateAndHostCheckGate(t *testing.T) {
	f, r := fixture()
	a := f.Plan.Landing.Artifact
	acceptance := ports.RunBinding{
		Task:  ports.TaskBinding{ID: a.Task, Kind: ports.StandaloneTask, Repository: ports.Repository{Key: a.Repository}},
		RunID: a.AcceptanceRun, Attempt: 2,
	}
	execution := acceptance
	execution.RunID = f.Current.Run
	input := ports.InputSnapshot{Revision: a.Input.Revision, Digest: a.Input.Digest}

	// Adapted from internal/task/rules_test.go TestEvidenceAndHostCheckBinding.
	checkDigest, err := contract.ProductChecksDigest([]string{"receipt"})
	if err != nil {
		t.Fatal(err)
	}
	candidate := ports.GitCandidate{Run: execution, Expected: f.Plan.TaskRef.Expected,
		Ref: f.Plan.TaskRef.Ref, Tree: a.Tree, Commit: f.Plan.Landing.Candidate,
		Product: ports.Product{ID: a.Product, Base: a.Base, Run: acceptance, Tree: &a.Tree,
			ChecksSHA256: checkDigest, InputRevision: &input.Revision, InputSHA256: &input.Digest}}
	criteria := []ports.Criterion{{ID: "check", Kind: ports.CommandCriterion}}
	checks := ports.CheckSet{Passed: true, Receipts: []ports.CheckReceipt{{
		Criterion: "check", State: "passed", Proof: ports.ProofRef{Source: ports.ProofHostCheck,
			ReceiptID: "receipt", Binding: ports.ProofBinding{TaskID: a.Task, RunID: &acceptance.RunID,
				Attempt: &acceptance.Attempt, ProductID: &a.Product, Base: &a.Base, Input: &input}},
	}}}
	evidence := task.CriterionFacts{TaskID: a.Task, RunID: &acceptance.RunID, Attempt: &acceptance.Attempt,
		ProductID: &a.Product, Base: a.Base, Inputs: &input}
	normalized := Artifact{Scope: Scope{Repository: candidate.Product.Run.Task.Repository.Key, Task: candidate.Product.Run.Task.ID},
		Spec: a.Spec, Base: candidate.Product.Base, AcceptanceRun: candidate.Product.Run.RunID,
		Product: candidate.Product.ID, Tree: *candidate.Product.Tree,
		Input: Input{Revision: *candidate.Product.InputRevision, Digest: *candidate.Product.InputSHA256}}
	f.Plan.Landing.Artifact = normalized
	f.Plan.TaskRef = TaskRefEvidence{Artifact: normalized, Ref: candidate.Ref, Expected: candidate.Expected,
		Commit: candidate.Commit, Proof: Verified, Protocol: Fenced}

	applyExistingGate := func() error {
		err := task.ValidateHostCheckSet(criteria, checks, evidence, candidate.Product)
		f.Plan.Acceptance = AcceptanceEvidence{Artifact: normalized}
		if err == nil {
			f.Plan.Acceptance.Proof = Verified
		}
		return err
	}
	if err := applyExistingGate(); err != nil {
		t.Fatal(err)
	}
	got := expect(t, f, r, PrepareLanding, NewLanding)
	if got.Landing.AcceptanceRun != acceptance.RunID || got.Run != candidate.Run.RunID ||
		got.TaskExpected != candidate.Expected || got.Previous == candidate.Expected {
		t.Fatal("projection merged acceptance and execution runs or task and target CAS")
	}

	checks.Receipts[0].Proof.Binding.RunID = &execution.RunID
	if err := applyExistingGate(); err == nil {
		t.Fatal("mainline accepted a check from the wrong run")
	}
	expect(t, f, r, Deny, AcceptanceRequired)

	checks.Receipts[0].Proof.Binding.RunID = &acceptance.RunID
	if err := applyExistingGate(); err != nil {
		t.Fatal(err)
	}
	f.Plan.Acceptance.Artifact.AcceptanceRun = execution.RunID
	expect(t, f, r, Deny, AcceptanceRequired)
	f.Plan.Acceptance.Artifact = normalized
	f.Plan.TaskRef.Commit = oid("9")
	expect(t, f, r, Deny, AcceptanceRequired)
}

func TestMainlineLegacyPushReceiptCannotReportAttemptOutcome(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	a := attempt(&f, Claimed)
	// Frozen mainline's .push receipt has ref and L, but no remote identity,
	// request, authorization generation or attempt sequence.
	old := ports.LandingReceipt{Target: a.ID.Delivery.Ref, Head: a.ID.Delivery.Head, Push: "failed", NonFastForward: true}
	id := a.ID
	id.Delivery.Ref, id.Delivery.Head = old.Target, old.Head
	id.Delivery.Remote, id.Sequence = "", 0
	a.Receipts = []Receipt{{ID: id, Proof: Verified, Protocol: Legacy, Send: SendUnknown}}
	expect(t, f, r, Wait, EvidenceUnknown)
	a.Receipts = append(a.Receipts, rejected(a.ID, NonFastForward))
	if d := expect(t, f, r, Settle, OriginalOutcome); d.Attempt != a.ID || d.Result.Rejection != NonFastForward {
		t.Fatal("only the complete sample could reconcile the original attempt")
	}
}

func TestClusterAttemptAndSettlementAuthority(t *testing.T) {
	f, r := fixture()
	holder := f.Current.Holder
	holder.Node = ports.NodeBinding{Cluster: "cluster", Node: "node", Instance: "incarnation-1"}
	f.Current.Holder, f.Plan.Owner, f.Plan.NextAttempt.Holder = holder, holder, holder
	r.Request.Command = "command-1"
	f.Requests[0].ID, f.Requests[0].Cursor.Owner, f.Plan.NextAttempt.Request = r.Request, holder, r.Request
	landed(&f, r)
	a := attempt(&f, Unclaimed)
	expect(t, f, r, ClaimAndStart, UnclaimedAttempt)
	f.Access.WriteNode = false
	expect(t, f, r, Deny, Unauthorized)

	f.Access.WriteNode = true
	older := a.ID
	older.Holder.Node.Instance = "older-incarnation"
	older.Holder.Epoch--
	a.Receipts = []Receipt{rejected(older, NonFastForward)}
	expect(t, f, r, Deny, EvidenceConflict)
	older.Sequence, a.ID.Sequence = 1, 2
	f.Plan.NextAttempt = a.ID
	a.State = Claimed
	a.Receipts = []Receipt{rejected(older, NonFastForward)}
	expect(t, f, r, Wait, EvidenceUnknown)

	a.Observation = contains(a.ID.Delivery)
	f.Current.Holder.Node.Instance = "incarnation-2"
	expect(t, f, r, Deny, CurrentAuthority)
	a.Cursor.Owner = f.Current.Holder
	a.Cursor.Version++
	if got := expect(t, f, r, Settle, OriginalOutcome); got.Attempt != a.ID ||
		got.Result.Send != TargetSatisfied || got.Versions.Holder != f.Current.Holder ||
		got.Attempt.Holder == got.Versions.Holder {
		t.Fatal("authorized replacement lost distinction from original sending node")
	}
}

func TestWeakerEvidenceCannotAdvance(t *testing.T) {
	for _, stage := range []Action{PrepareLanding, UpdateTarget, RegisterSend, ClaimAndStart, Reaccept} {
		for _, gate := range []struct {
			name   string
			weaken func(*Facts)
		}{
			{"reader removed", func(f *Facts) { f.Access.ReadRepository = false }},
			{"task writer removed", func(f *Facts) { f.Access.WriteTask = false }},
			{"repository writer removed", func(f *Facts) { f.Access.WriteRepository = false }},
			{"ownership removed", func(f *Facts) { f.Current.Exclusive = false }},
			{"inventory unreadable", func(f *Facts) { f.Inventory = Unreadable }},
			{"check decision missing", func(f *Facts) { f.Plan.Acceptance.Proof = Missing }},
			{"task ref binding unproven", func(f *Facts) { f.Plan.TaskRef.Proof = Unreadable }},
			{"checkout identity unproven", func(f *Facts) { f.Plan.Checkout = Unreadable }},
		} {
			t.Run(string(stage)+"/"+gate.name, func(t *testing.T) {
				f, r := fixture()
				switch stage {
				case UpdateTarget:
					prepared(&f, r)
				case RegisterSend:
					landed(&f, r)
				case ClaimAndStart:
					landed(&f, r)
					attempt(&f, Unclaimed)
				case Reaccept:
					prepared(&f, r)
					f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
				}
				if d := inspectDecision(f, r); d.Action != stage {
					t.Fatalf("baseline action = %s, want %s", d.Action, stage)
				}
				gate.weaken(&f)
				d := inspectDecision(f, r)
				if d.Action != Deny && d.Action != Wait {
					t.Fatalf("weaker sample advanced with %s/%s", d.Action, d.Reason)
				}
			})
		}
	}
}

func TestReviewOverrideKeepsOtherGates(t *testing.T) {
	f, r := fixture()
	key := r.Request.Key
	wire := ports.LandRequest{TaskID: r.Request.Task, Push: true, ForceReview: true, Key: &key}
	digest, err := contract.Digest(wire.Arguments())
	if err != nil {
		t.Fatal(err)
	}
	r.Request.Digest = digest
	f.Requests[0].ID, f.Plan.NextAttempt.Request = r.Request, r.Request
	f.Plan.TaskRef.Ref = "refs/ato/workflow-products/" + string(wire.TaskID) + "/" + string(f.Plan.Landing.Product)
	// The existing authority supplies its verdict after applying the review
	// override. The model still requires it to cover this exact artifact.
	expect(t, f, r, PrepareLanding, NewLanding)
	f.Plan.Acceptance.Proof = Unreadable
	expect(t, f, r, Deny, AcceptanceRequired)
	f.Plan.Acceptance.Proof = Verified
	f.Current.Input.Revision++
	expect(t, f, r, Deny, CurrentInput)
}

func TestReadAndSettleUseOriginalAuthority(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	a := attempt(&f, Claimed)
	a.Receipts = []Receipt{rejected(a.ID, FetchFirst)}
	f.Access.WriteTask, f.Access.WriteRepository, f.Access.WriteNode = false, false, false
	f.Current.Exclusive = false

	r.Intent = Observe
	d := expect(t, f, r, Watch, OriginalOutcome)
	if d.Attempt != a.ID || d.Result.Rejection != FetchFirst || d.Versions != (Versions{}) {
		t.Fatal("read failed to preserve the original result as an observation")
	}
	r.Intent = Recover
	expect(t, f, r, Settle, OriginalOutcome)
	f.Access.Settle = false
	expect(t, f, r, Deny, Unauthorized)
}

func TestMissingOldInputDoesNotAuthorizeSending(t *testing.T) {
	f, r := fixture()
	f.Plan.Landing.Input = Input{}
	f.Plan.TaskRef.Artifact, f.Plan.Acceptance.Artifact = f.Plan.Landing.Artifact, f.Plan.Landing.Artifact
	landed(&f, r)
	expect(t, f, r, Deny, CurrentInput)
}

func TestUnverifiedCheckoutCompletionCannotAuthorizeSending(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	expect(t, f, r, RegisterSend, NewAttempt)
	f.Landings[0].Checkout.Proof = Unreadable
	if d := expect(t, f, r, Wait, EvidenceUnknown); !d.Protection.TaskBusy {
		t.Fatal("unknown checkout completion released the task")
	}
}
