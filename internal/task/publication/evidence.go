package publication

import (
	"cmp"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (s Scope) valid() bool {
	return s.Repository != "" && contract.ValidID(string(s.Task), "task")
}

func (i Input) valid() bool { return i.Revision >= 0 && contract.ValidSHA(i.Digest) }

func (a Artifact) valid() bool {
	return a.Scope.valid() && contract.ValidSHA(a.Spec) && contract.ValidOID(a.Base) &&
		validRun(a.AcceptanceRun) && contract.ValidProduct(a.Product) && contract.ValidOID(a.Tree) &&
		(a.Input.valid() || a.Input == (Input{}))
}

func validRun(run ports.RunID) bool { return contract.ValidID(string(run), "run") }

func validRef(ref string) bool {
	return strings.HasPrefix(ref, "refs/heads/") && contract.ValidRemoteDeliveryRef(ref)
}

func (a Artifact) validCandidateRef(ref string) bool {
	task := string(a.Task)
	return ref == "refs/heads/ato/"+task ||
		ref == "refs/ato/workflow-products/"+task+"/"+string(a.Product)
}

func (l LandingID) valid() bool {
	return l.Artifact.valid() && contract.ValidOID(l.Candidate) && validRef(l.Ref)
}

func (d Delivery) valid() bool {
	return d.LandingID.valid() && contract.ValidOID(d.Head) && contract.ValidSHA(d.Remote)
}

func (r RequestID) valid() bool {
	return r.Scope.valid() && r.Actor != "" && r.ID != "" && contract.ValidSHA(r.Digest) &&
		(r.Key == "" || contract.ValidRequestKey(string(r.Key)))
}

func (h Holder) valid() bool {
	return h.Owner != "" && h.Epoch > 0 && (h.Node == (ports.NodeBinding{}) ||
		h.Node.Cluster != "" && h.Node.Node != "" && h.Node.Instance != "")
}

func (a AttemptID) valid() bool {
	return a.Request.valid() && a.Delivery.valid() && a.Request.Scope == a.Delivery.Scope &&
		validRun(a.Run) && a.Sequence > 0 && a.Holder.valid() &&
		(a.Holder.Node == (ports.NodeBinding{}) || a.Request.Command != "")
}

func (a Absence) proves() bool {
	return a.gaps() == 0
}

func (a Absence) disputesRecord() bool {
	return a.Record != Unreadable && a.Record != Verified
}

func (m Mode) valid() bool { return m == LocalOnly || m == Push }

func (a Absence) gaps() AbsenceGap {
	var missing AbsenceGap
	if a.Record != Missing {
		missing |= MissingRecordSample
	}
	if !a.Continuous {
		missing |= MissingContinuity
	}
	if !a.IntentBeforeIO {
		missing |= MissingPriorIntent
	}
	if !a.Exclusive {
		missing |= MissingExclusion
	}
	if !a.WriterExcluded {
		missing |= MissingWriterFence
	}
	return missing
}

func (c Cursor) valid() bool {
	return c.Next >= HostAttempt && c.Next <= Done && c.Version > 0 && c.Owner.valid()
}

func (l Landing) validRecord() bool {
	return l.Proof == Verified && l.ID.valid() && l.Origin.valid() && l.Origin.Scope == l.ID.Scope &&
		validProtocol(l.Protocol) && l.Row > 0 && validRun(l.Run) && contract.ValidOID(l.Previous) &&
		(l.Remote == "" || contract.ValidSHA(l.Remote)) && (l.State == Prepared || l.State == Updated)
}

func (l Landing) witnessed() bool {
	return l.State == Updated && l.Witness == Verified && contract.ValidOID(l.Head) &&
		contract.ValidOID(l.Previous) && l.Shape >= FastForward && l.Shape <= Equivalent &&
		(l.Shape != FastForward || l.Head == l.ID.Candidate) &&
		(l.Shape != Equivalent || l.Head == l.Previous)
}

func (l Landing) beforeCAS() bool {
	return l.State == Prepared && l.Protocol == Fenced && l.CASNotApplied &&
		l.Writer == WriterExcluded && l.Head == "" && (l.Witness == Unreadable || l.Witness == Missing) &&
		l.Checkout.State == 0 && l.Checkout.Marker == "" && !l.Checkout.Overlap &&
		(l.Checkout.Proof == Unreadable || l.Checkout.Proof == Missing || l.Checkout.Proof == Verified)
}

func (c Checkout) complete() bool {
	return c.Proof == Verified && c.Marker == "" && !c.Overlap &&
		(c.State == CheckoutSynced && c.bound() || c.State == CheckoutUnneeded)
}

func (c Checkout) bound() bool {
	return c.ID != "" && contract.ValidOID(c.Base) && contract.ValidOID(c.OldTree) && contract.ValidOID(c.NewTree)
}

func validProtocol(p Protocol) bool { return p == Legacy || p == Fenced }

func (r Receipt) terminal() terminal {
	if r.Proof == Verified && r.Protocol == Fenced && r.Send != TargetSatisfied {
		return parseTerminal(Result{Local: LocalLanded, Send: r.Send, Rejection: r.Rejected})
	}
	return 0
}

func sameRequestSlot(a, b RequestID) bool {
	return a.Scope == b.Scope && a.Actor == b.Actor && a.ID == b.ID
}

type settlement struct {
	request RequestID
	attempt AttemptID
	landing landingBinding
	head    ports.GitOID
	cursor  Cursor
	outcome terminal
}

func (s settlement) less(other settlement) bool {
	return other.cursor.Next == 0 || cmp.Or(
		cmp.Compare(s.cursor.Next, other.cursor.Next),
		cmp.Compare(s.request.Actor, other.request.Actor),
		cmp.Compare(s.request.ID, other.request.ID),
		cmp.Compare(s.attempt.Run, other.attempt.Run),
		cmp.Compare(s.attempt.Sequence, other.attempt.Sequence),
	) < 0
}
