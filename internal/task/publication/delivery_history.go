package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// Landing-scoped claims survive missing attempt fields and request changes.
// They can constrain a shared write without identifying a writable attempt.
type deliveryHistory struct {
	sends    deliveryBindings
	landings deliveryBindings
}

type deliveryBindings map[LandingID]deliveryClaims

type deliveryClaims struct {
	head       ports.GitOID
	remote     ports.SHA256
	conflict   bool
	incomplete bool
	unresolved bool
}

func (h deliveryBindings) add(d Delivery, incomplete bool) {
	h[d.LandingID] = h[d.LandingID].merge(deliveryClaims{head: d.Head, remote: d.Remote, incomplete: incomplete})
}

func (h deliveryBindings) retainUnresolved(id LandingID) {
	claim := h[id]
	claim.unresolved = true
	h[id] = claim
}

func (c deliveryClaims) merge(other deliveryClaims) deliveryClaims {
	c.conflict = c.conflict || other.conflict || differs(c.head, other.head) || differs(c.remote, other.remote)
	c.incomplete = c.incomplete || other.incomplete
	c.unresolved = c.unresolved || other.unresolved
	if c.head == "" || other.head != "" && other.head < c.head {
		c.head = other.head
	}
	if c.remote == "" || other.remote != "" && other.remote < c.remote {
		c.remote = other.remote
	}
	return c
}

func (h deliveryBindings) forLanding(d Delivery) deliveryClaims {
	claims := deliveryClaims{head: d.Head, remote: d.Remote}
	for id, fact := range h {
		relation := landingRelation(id, d.LandingID)
		if relation == excluded {
			continue
		}
		fact.incomplete = fact.incomplete || relation == possible
		claims = claims.merge(fact)
	}
	return claims
}

func deliveryDiffers(a, b Delivery) bool {
	return differs(a.Head, b.Head) || differs(a.Remote, b.Remote)
}

func (r RequestRecord) unboundDelivery() bool {
	return r.State == Archived && r.Result.Send != NotSent && !r.SettledAttempt.valid()
}

// An archive that lost its attempt can still establish a delivery on its
// original landing. A terminal source for that original request and landing
// can establish the historical delivery binding. It cannot attribute the
// archive's outcome to that attempt.
func (h deliveryBindings) addUnboundArchive(record RequestRecord, sends *sendProgress) {
	attempt := record.SettledAttempt
	claim := attempt.Delivery
	if record.Origin != (LandingID{}) {
		if landingRelation(claim.LandingID, record.Origin) == excluded {
			h.add(claim, true)
			h.add(Delivery{LandingID: record.Origin}, true)
			return
		}
		claim.LandingID = record.Origin
	}
	if (attempt == (AttemptID{}) || attempt.Request == record.ID) &&
		claim.LandingID.valid() && parseTerminal(record.Result) != 0 &&
		record.Proof == Verified && record.Writer == WriterExcluded {
		for id, fact := range sends.evidence {
			if id.Request == record.ID && id.Delivery.LandingID == claim.LandingID &&
				(fact.receipts.exact() != 0 || fact.closed != 0) && compatibleExecution(attempt, id) {
				h.add(claim, false)
				return
			}
		}
	}
	h.add(claim, true)
}

func compatibleExecution(sampled, exact AttemptID) bool {
	a, b := sampled.Holder, exact.Holder
	return !differs(sampled.Run, exact.Run) && (sampled.Sequence == 0 || sampled.Sequence == exact.Sequence) &&
		!differs(a.Owner, b.Owner) && (a.Epoch == 0 || a.Epoch == b.Epoch) &&
		!differs(a.Node.Cluster, b.Node.Cluster) && !differs(a.Node.Node, b.Node.Node) &&
		!differs(a.Node.Instance, b.Node.Instance)
}
