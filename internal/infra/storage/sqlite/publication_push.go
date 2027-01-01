package sqlite

import (
	"context"
	"database/sql"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.PublicationPushTx = (*Local)(nil)

// Keep the persisted input fields stable because publicationSendID hashes them.
type publicationInput struct {
	Revision ports.Revision
	Digest   ports.SHA256
}

type publicationSend struct {
	Push     ports.PublicationPush
	Inputs   publicationInput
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
		input := publicationInput{Revision: o.ExpectedInputs.Revision, Digest: o.ExpectedInputs.Digest}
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
	if h.Published == nil || *h.Published != h.Commit ||
		h.Product != t.Product.ID || h.Base != t.Product.Base || h.Spec != t.Spec.Digest ||
		!contract.ValidOID(receipt.Head) || receipt.NonFastForward {
		return false
	}
	if !t.Spec.PushEnabled() {
		return h.Send == nil && receipt.Intent == "" && receipt.Push == "" && h.Commit != h.Expected && contract.ValidLandingBranchRef(receipt.Target)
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

// publicationPushFailure classifies a receipt bound to the persisted send intent.
// The cluster command and lease are checked separately before settlement.
func publicationPushFailure(task ports.TaskBinding, h hostReceipt, inputs ports.InputSnapshot, receipt *ports.LandingReceipt) (ports.ErrorCode, error) {
	if h.Send.Inputs != (publicationInput{Revision: inputs.Revision, Digest: inputs.Digest}) ||
		!matchesPublicationSend(task, h, receipt) || receipt.NonFastForward && receipt.Push != "failed" {
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	switch receipt.Push {
	case "observed", "pushed":
		return "", nil
	case "not_sent":
		return ports.ErrHostPushFailed, nil
	case "failed":
		if receipt.NonFastForward {
			return ports.ErrLandingRepairRequired, nil
		}
		return ports.ErrHostPushFailed, nil
	default:
		return "", record.Error(ports.ErrRequestUnresolved)
	}
}
