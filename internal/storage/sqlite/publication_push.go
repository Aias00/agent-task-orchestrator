package sqlite

import (
	"context"
	"database/sql"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task/publication"
)

var _ ports.PublicationPushTx = (*Local)(nil)

type publicationSend struct {
	Push     ports.PublicationPush
	Inputs   publication.Input
	Owner    ports.OwnerID
	Revision ports.Revision
	Node     *ports.NodeBinding `json:",omitempty"`
	Lease    *ports.TaskLease   `json:",omitempty"`
	Settled  bool
}

// The send remains protected if the host exits with no decisive receipt.
func publicationSendPending(t taskRow) bool {
	return t.HostGit != nil && t.HostGit.PushPending
}

func (s *Local) BeginPublicationPush(ctx context.Context, c ports.GitCandidate, o ports.RunOutcome,
	prepare func(context.Context, ports.RunID) (ports.GitPublication, *ports.LandingPush, error),
) (ports.PublicationPush, bool, ports.Revision, error) {
	var intent ports.PublicationPush
	var start bool
	revision := o.ExpectedRevision
	if prepare == nil || !samePublicationRun(c.Run, o.Run) {
		return intent, false, 0, record.Error(ports.ErrBindingChanged)
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		t, h, err := s.checkCandidate(ctx, tx, c, o.ExpectedInputs)
		if err != nil {
			return err
		}
		var lease *ports.TaskLease
		if t.Origin.Kind == "cluster_host_git" {
			l, ok := record.ClusterPublicationLease(ctx, c.Run)
			if !ok {
				return record.Error(ports.ErrLeaseLost)
			}
			lease = &l
		}
		if h.Commit != c.Commit || h.Expected != c.Expected || h.Tree != c.Tree || t.Revision != revision || !t.Spec.PushEnabled() {
			return record.Error(ports.ErrBindingChanged)
		}
		input := publication.Input{Revision: o.ExpectedInputs.Revision, Digest: o.ExpectedInputs.Digest}
		if h.Send != nil && !h.Send.Settled {
			if h.Send.Inputs != input || !h.Send.acceptsLease(lease) || !validPublicationSend(t.Summary.Task, h) {
				return record.Error(ports.ErrBindingChanged)
			}
			intent = h.Send.Push
			return nil
		}
		legacy := h.LegacyPushRun
		if legacy == "" && !h.PushProtocol {
			legacy = h.Run
		}
		pub, push, err := prepare(ctx, legacy)
		if pub.State != ports.EffectRejected && err != nil {
			return err
		}
		if !samePublicationRun(pub.Candidate.Run, c.Run) || pub.Candidate.Product.ID != c.Product.ID ||
			pub.Candidate.Product.Base != c.Product.Base || pub.Candidate.Ref != c.Ref ||
			pub.Candidate.Expected != c.Expected || pub.Candidate.Commit != c.Commit || pub.Candidate.Tree != c.Tree {
			return record.Error(ports.ErrBindingChanged)
		}
		if push == nil {
			return s.finishPublication(ctx, tx, pub, o)
		}
		if pub.State != ports.EffectApplied || pub.RefHead == nil || *pub.RefHead != c.Commit ||
			c.Commit == c.Expected || !contract.ValidOID(push.Head) || !contract.ValidSHA(push.Remote) ||
			!contract.ValidLandingBranchRef(push.Target) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if h.Send != nil && h.Send.Push.LandingPush != *push {
			return record.Error(ports.ErrBindingChanged)
		}
		if s.inspector == nil {
			return record.Error(ports.ErrBindingChanged)
		}
		process, err := s.inspector.Identify(ctx, os.Getpid())
		if err != nil || process.PID != os.Getpid() || process.Birth == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		send := publicationSend{
			Push:   ports.PublicationPush{LandingPush: *push, Run: c.Run.RunID},
			Inputs: input, Owner: ports.OwnerID(process.Birth), Revision: t.Revision + 1,
			Node: c.Run.Task.Node, Lease: lease,
		}
		send.Push.ID, err = publicationSendID(c.Run.Task, h, send)
		if err != nil {
			return err
		}
		h.Send = &send
		p, err := productWithReceipt(*t.Product, h)
		if err != nil {
			return err
		}
		if err := s.savePublication(ctx, tx, t, p, h); err != nil {
			return err
		}
		intent, start, revision = send.Push, true, send.Revision
		return nil
	})
	if err != nil {
		return ports.PublicationPush{}, false, 0, err
	}
	return intent, start, revision, nil
}

func (s publicationSend) acceptsLease(lease *ports.TaskLease) bool {
	if s.Lease == nil || lease == nil {
		return s.Lease == nil && lease == nil
	}
	return s.Lease.TaskID == lease.TaskID &&
		(s.Lease.Epoch < lease.Epoch || s.Lease.Epoch == lease.Epoch && s.Lease.Owner == lease.Owner)
}

func publicationSendID(task ports.TaskBinding, h hostReceipt, send publicationSend) (ports.SHA256, error) {
	send.Push.ID, send.Settled = "", false
	binding, err := record.JSON(struct {
		Task                         ports.TaskID
		Repo                         ports.RepoKey
		Run                          ports.RunID
		Ref                          string
		Spec                         ports.SHA256
		Base, Expected, Tree, Commit ports.GitOID
		Product                      ports.ProductID
		Send                         publicationSend
	}{task.ID, task.Repository.Key, h.Verified, "refs/heads/" + h.Branch, h.Spec, h.Base, h.Expected, h.Tree, h.Commit, h.Product, send})
	if err != nil {
		return "", err
	}
	return record.Digest([]byte(binding)), nil
}

func validPublicationSend(task ports.TaskBinding, h hostReceipt) bool {
	p := h.Send.Push
	if !contract.ValidID(string(p.Run), "run") || !contract.ValidOID(p.Head) ||
		!contract.ValidSHA(p.Remote) || !contract.ValidLandingBranchRef(p.Target) {
		return false
	}
	id, err := publicationSendID(task, h, *h.Send)
	return err == nil && p.ID == id
}

func matchesPublicationSend(task ports.TaskBinding, h hostReceipt, receipt *ports.LandingReceipt) bool {
	p := h.Send.Push
	return validPublicationSend(task, h) && receipt != nil &&
		receipt.Intent == p.ID && receipt.Target == p.Target && receipt.Head == p.Head
}

func completedLandingMatches(t taskRow, h hostReceipt) bool {
	receipt := h.Landing
	if receipt == nil {
		return h.Send == nil // Older publications used only the Git artifact.
	}
	if !t.Spec.PushEnabled() || h.Published == nil || *h.Published != h.Commit ||
		h.Product != t.Product.ID || h.Base != t.Product.Base || h.Spec != t.Spec.Digest ||
		!contract.ValidOID(receipt.Head) || receipt.NonFastForward {
		return false
	}
	if h.Send != nil {
		return h.Send.Settled && (receipt.Push == "pushed" || receipt.Push == "observed") &&
			matchesPublicationSend(t.Summary.Task, h, receipt)
	}
	if receipt.Intent != "" {
		return false
	}
	if receipt.Push == "skipped" && receipt.Target == "" {
		return receipt.Head == h.Commit
	}
	if h.LegacyPushRun != "" && !contract.ValidID(string(h.LegacyPushRun), "run") {
		return false
	}
	return contract.ValidLandingBranchRef(receipt.Target) && (receipt.Push == "skipped" || receipt.Push == "pushed")
}

// Project the SQLite host attempt only. The cluster command and lease are
// checked by their own authority before this local result can be settled.
// The claim revision is this host attempt's authority epoch and cursor.
func decidePushResult(t taskRow, h hostReceipt, c ports.GitCandidate, inputs ports.InputSnapshot, receipt *ports.LandingReceipt) (publication.Result, error) {
	send := h.Send
	p := send.Push
	if send.Inputs != (publication.Input{Revision: inputs.Revision, Digest: inputs.Digest}) ||
		!matchesPublicationSend(t.Summary.Task, h, receipt) || receipt.NonFastForward && receipt.Push != "failed" {
		return publication.Result{}, record.Error(ports.ErrInvalidEvidence)
	}
	scope := publication.Scope{Task: t.Summary.Task.ID, Repository: c.Run.Task.Repository.Key}
	request := publication.RequestID{Scope: scope, Actor: ports.PrincipalID(send.Owner), ID: string(p.Run), Digest: p.ID}
	artifact := publication.Artifact{
		Scope: scope, Spec: h.Spec, Base: h.Base, AcceptanceRun: h.Verified, Product: h.Product,
		Tree: h.Tree, Input: send.Inputs,
	}
	delivery := publication.Delivery{
		LandingID: publication.LandingID{Artifact: artifact, Candidate: h.Commit, Ref: p.Target},
		Head:      p.Head, Remote: p.Remote,
	}
	holder := publication.Holder{Owner: send.Owner, Epoch: ports.Epoch(send.Revision)}
	id := publication.AttemptID{Request: request, Delivery: delivery, Run: p.Run, Sequence: 1, Holder: holder}
	attempt := publication.Attempt{
		ID: id, State: publication.Claimed, Protocol: publication.Fenced, Proof: publication.Verified,
		Writer: publication.WriterExcluded, Cursor: publication.Cursor{Next: publication.HostAttempt, Version: uint64(send.Revision), Owner: holder},
	}
	result := publication.Result{Local: publication.LocalLanded}
	facts := publication.Facts{Access: publication.Access{
		Scope: scope, Actor: request.Actor, ReadRepository: true, ReadRequest: true, ObserveBinding: true,
	}}
	switch receipt.Push {
	case "observed":
		result.Send = publication.TargetSatisfied
	case "pushed":
		result.Send = publication.Sent
	case "not_sent":
		result.Send = publication.NotSent
	case "failed":
		result.Send, result.Rejection = publication.Rejected, publication.OtherRejection
		if receipt.NonFastForward {
			result.Rejection = publication.NonFastForward
		}
	default:
		return publication.Result{}, record.Error(ports.ErrRequestUnresolved)
	}
	if !contract.ValidRemoteDeliveryRef(p.Target) {
		// The decision package has a narrower ref language. The bound receipt
		// still identifies the exact Git ref and this claim's terminal result.
		return result, nil
	}
	if result.Send == publication.TargetSatisfied {
		attempt.Observation = publication.RemoteObservation{
			Delivery: delivery, Proof: publication.Verified, State: publication.RemoteContains, StableHistory: true,
		}
	} else {
		facts.Receipts = []publication.Receipt{{ID: id, Protocol: publication.Fenced, Proof: publication.Verified,
			Send: result.Send, Rejected: result.Rejection}}
	}
	facts.Attempts = []publication.Attempt{attempt}
	d := publication.Decide(facts, publication.Request{Intent: publication.Observe, Request: request})
	if observed, ok := d.Step().(publication.Observing); ok && observed.Evidence.Attempt == id {
		if result, known := observed.Outcome.Result(); known {
			return result, nil
		}
	}
	return publication.Result{}, record.Error(ports.ErrRequestUnresolved)
}
