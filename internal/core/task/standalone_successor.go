package task

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// StandaloneSuccessorRead is an authority read, never a request body. The
// host obtains fresh evidence and permissions for the requested selections.
// No caller-provided identity, grant or full source is accepted.
type StandaloneSuccessorRead struct {
	Record     ports.TaskRecord
	Facts      StallFacts
	Evidence   TakeoverEvidence
	Projection ports.EvidenceView
	Selections []HandoffSelection
	Policy     ports.SHA256
}

// SuccessorExpectation contains only public bindings and commitments. Source
// also covers internal watermarks, placement, absence proofs and permissions.
// Copy revisions by value so later mutations cannot rewrite the preview.
type SuccessorExpectation struct {
	Task                                  ports.TaskID
	Run                                   ports.RunID
	Attempt                               ports.Attempt
	Dispatch                              ports.EventID
	Revision, InputRevision               ports.Revision
	Product                               ports.ProductID
	Input, Spec, Reviewer, Diff, Identity ports.SHA256
	Diagnosis, Brief, Handoff, Source     ports.SHA256
}

func (r StandaloneSuccessorRead) Preview(ctx context.Context, auth ports.Authorizer, resolver ports.ParticipantResolver,
	caller ports.Caller, change contract.SuccessorChange) (SuccessorExpectation, error) {
	expected, _, _, err := r.bind(ctx, auth, resolver, caller, change)
	return expected, err
}

// Confirm runs on a new read under the source fence. Authority writers still
// check the immutable ancestor prefix and budget head in the transfer transaction.
func (r StandaloneSuccessorRead) Confirm(ctx context.Context, auth ports.Authorizer, resolver ports.ParticipantResolver,
	caller ports.Caller, change contract.SuccessorChange, expected SuccessorExpectation) (TakeoverSeal, SuccessorWitness, error) {
	current, seal, witness, err := r.bind(ctx, auth, resolver, caller, change)
	if err != nil {
		return TakeoverSeal{}, SuccessorWitness{}, err
	}
	if current != expected {
		return TakeoverSeal{}, SuccessorWitness{}, staleSuccessor()
	}
	return seal, witness, nil
}

func (r StandaloneSuccessorRead) bind(ctx context.Context, auth ports.Authorizer, resolver ports.ParticipantResolver,
	caller ports.Caller, change contract.SuccessorChange) (SuccessorExpectation, TakeoverSeal, SuccessorWitness, error) {
	var empty SuccessorExpectation
	target, e := r.Record.Summary.Task, r.Evidence
	location, err := ExecutionLocation(target, e.Location.Site.Instance)
	if err != nil || target.Kind != ports.StandaloneTask || location != e.Location ||
		!reflect.DeepEqual(r.Projection.Target, target) || e.Spec != r.Record.Spec.Digest {
		return empty, TakeoverSeal{}, SuccessorWitness{}, invalidSuccessor()
	}
	w, err := FreezeSuccessor(ctx, auth, resolver, caller, target, r.Record, change, e.Version.History, r.Policy)
	if err != nil {
		return empty, TakeoverSeal{}, SuccessorWitness{}, err
	}
	if w.Contract.PreviousReviewer != e.Reviewer || e.Identity != "" && e.Identity != w.Digest || e.Policy != "" && e.Policy != w.PolicySHA {
		return empty, TakeoverSeal{}, SuccessorWitness{}, staleSuccessor()
	}
	e.Identity, e.Policy = w.Digest, w.PolicySHA
	seal, err := BindSource(r.Facts, e, r.Projection, r.Selections)
	if err != nil {
		return empty, TakeoverSeal{}, SuccessorWitness{}, err
	}
	var source TakeoverSource
	if err = json.Unmarshal(seal.Document, &source); err != nil {
		return empty, TakeoverSeal{}, SuccessorWitness{}, invalidSuccessor()
	}
	if err = w.MatchSource(source, r.Record, w.Author.Site); err != nil {
		return empty, TakeoverSeal{}, SuccessorWitness{}, err
	}
	b := e.Binding
	return SuccessorExpectation{
		Task: b.Task, Run: b.Run, Attempt: b.Attempt, Dispatch: b.Dispatch,
		Revision: *b.Revision, InputRevision: *b.InputRevision, Product: b.Product,
		Input: b.InputDigest, Spec: e.Spec, Reviewer: e.Reviewer, Diff: w.Contract.DiffSHA,
		Identity: w.Digest, Diagnosis: source.DiagnosisDigest, Brief: source.BriefDigest,
		Handoff: source.HandoffDigest, Source: seal.Digest,
	}, seal, w, nil
}
