package publication

// terminal is the checked form of a raw Result. A rejection reason exists
// only in the three rejection encodings.
type terminal uint8

const (
	unsent terminal = iota + 1
	landedUnsent
	emptyUnsent
	sent
	satisfied
	rejectedOther
	rejectedNonFastForward
	rejectedFetchFirst
)

func parseTerminal(r Result) terminal {
	switch r.Send {
	case NotSent:
		if r.Rejection == NoRejection && r.Local <= LocalEmpty {
			return unsent + terminal(r.Local)
		}
	case Sent:
		if r.Local == LocalLanded && r.Rejection == NoRejection {
			return sent
		}
	case TargetSatisfied:
		if r.Local == LocalLanded && r.Rejection == NoRejection {
			return satisfied
		}
	case Rejected:
		if r.Local == LocalLanded && r.Rejection >= OtherRejection && r.Rejection <= FetchFirst {
			return rejectedOther + terminal(r.Rejection-OtherRejection)
		}
	}
	return 0
}

func (t terminal) result() (Result, bool) {
	switch t {
	case unsent, landedUnsent, emptyUnsent:
		return Result{Local: LocalResult(t - unsent), Send: NotSent}, true
	case sent:
		return Result{Local: LocalLanded, Send: Sent}, true
	case satisfied:
		return Result{Local: LocalLanded, Send: TargetSatisfied}, true
	case rejectedOther, rejectedNonFastForward, rejectedFetchFirst:
		return Result{Local: LocalLanded, Send: Rejected, Rejection: OtherRejection + Rejection(t-rejectedOther)}, true
	default:
		return Result{}, false
	}
}

func (t terminal) disputes(receipt terminal) bool {
	return receipt != 0 && t != satisfied && t != receipt
}
