package publication

import (
	"fmt"
	"slices"
	"testing"
)

func TestPartialIndependentReceiptPreservesDeliveryDrift(t *testing.T) {
	for _, action := range []Action{RegisterSend, ClaimAndStart, Reaccept} {
		for _, cut := range []string{"none", "run", "sequence", "holder"} {
			t.Run(string(action)+"/"+cut, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				switch action {
				case ClaimAndStart:
					attempt(&f, Unclaimed)
				case Reaccept:
					auditRejected(&f)
				}
				id := f.Plan.NextAttempt
				id.Request.ID, id.Request.Key = "independent-request", "independent-key"
				switch cut {
				case "run":
					id.Run = ""
				case "sequence":
					id.Sequence = 0
				case "holder":
					id.Holder = Holder{}
				}
				f.Receipts = []Receipt{{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}}
				if d := Decide(f, r); d.Action() != action {
					t.Fatalf("compatible historical delivery gave %s/%s", d.Action(), d.Reason())
				}
				f.Receipts[0].ID.Delivery.Head = oid("9")
				if d := Decide(f, r); auditEffect(d.Action()) {
					t.Fatalf("known head drift gave %s", d.Action())
				}
				f.Receipts[0].ID.Delivery.Head, f.Receipts[0].ID.Delivery.Remote = id.Delivery.Head, sha("9")
				if d := Decide(f, r); auditEffect(d.Action()) {
					t.Fatalf("known remote drift gave %s", d.Action())
				}
				f.Receipts[0].ID.Delivery.Ref = "refs/heads/independent"
				if d := Decide(f, r); d.Action() != action {
					t.Fatalf("independent branch gave %s/%s", d.Action(), d.Reason())
				}
			})
		}
	}
}

func TestArchiveOutcomePrecedesUnclaimedInference(t *testing.T) {
	for _, result := range []Result{
		{Local: LocalLanded, Send: Sent},
		{Local: LocalLanded, Send: Rejected, Rejection: FetchFirst},
		{Local: LocalLanded, Send: NotSent},
	} {
		t.Run(fmt.Sprint(result), func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			id := attempt(&f, Unclaimed).ID
			r.Intent, f.Plan = Recover, Plan{}
			if d := inspectDecision(f, r); d.Action != Settle || d.Stage != HostAttempt || d.Result.Send != NotSent {
				t.Fatal("unclaimed recovery control did not infer an unsent attempt")
			}
			record := &f.Requests[0]
			record.State, record.Cursor.Next, record.SettledAttempt, record.Result = Archived, NodeLog, id, result
			control := Decide(f, r)
			for copies := 0; copies < 3; copies++ {
				if d := Decide(f, r); d != control || !d.Protection().TaskBusy {
					t.Fatalf("duplicate archive changed decision to %s/%s", d.Action(), d.Reason())
				}
				if control.Action() == Settle {
					t.Fatalf("archive for %v authorized settlement from the unclaimed row", result)
				}
				f.Requests = append(f.Requests, *record)
			}
			// An archive may dispute an inference. An exact receipt independently
			// settles a compatible host attempt.
			f.Receipts = []Receipt{{ID: id, Proof: Verified, Protocol: Fenced, Send: result.Send, Rejected: result.Rejection}}
			d := inspectDecision(f, r)
			if result.Send == NotSent {
				if d.Action != Settle || d.Stage != HostAttempt || d.Result != result {
					t.Fatal("exact unsent receipt lost the host settlement")
				}
			} else if d.Action == Settle {
				t.Fatal("unclaimed row advanced with a sent or rejected receipt")
			}
			if result.Send != NotSent {
				f.Receipts, f.Requests = nil, []RequestRecord{*record}
				f.Requests[0].SettledAttempt = AttemptID{}
				if d := Decide(f, r); d.Action() == Settle || !d.Protection().TaskBusy {
					t.Fatalf("unbound archive for %v authorized settlement from the unclaimed row", result)
				}
			}
		})
	}
}

func TestSharedSettlementChecksEarlierDelivery(t *testing.T) {
	for _, stage := range []Stage{HostRequest, NodeLog, ControlCommand} {
		for _, source := range []string{"attempt", "receipt", "both"} {
			for _, mismatch := range []string{"head", "remote"} {
				t.Run(fmt.Sprintf("%d/%s/%s", stage, source, mismatch), func(t *testing.T) {
					f, r := fixture()
					landed(&f, r)
					a := attempt(&f, Closed)
					a.ID.Sequence = 2
					record := &f.Requests[0]
					record.Cursor.Next = stage
					a.Cursor, a.Result = record.Cursor, Result{Local: LocalLanded, Send: Sent}
					if stage != HostRequest {
						record.State, record.SettledAttempt, record.Result = Archived, a.ID, a.Result
					}
					original := *a
					f.Landings[0].Remote = a.ID.Delivery.Remote
					r.Intent, f.Plan = Recover, Plan{}
					older := original
					older.ID.Sequence, older.Cursor.Next = 1, Done
					setHistory := func() {
						f.Attempts, f.Receipts = []Attempt{original}, nil
						if source != "receipt" {
							f.Attempts = append(f.Attempts, older, older)
						}
						if source != "attempt" {
							receipt := Receipt{ID: older.ID, Proof: Verified, Protocol: Fenced, Send: Sent}
							f.Receipts = []Receipt{receipt, receipt}
						}
					}
					setHistory()
					if d := inspectDecision(f, r); d.Action != Settle || d.Stage != stage {
						t.Fatalf("compatible prior delivery failed to advance stage %d: %s/%s", stage, d.Action, d.Reason)
					}
					switch mismatch {
					case "head":
						older.ID.Delivery.Head = oid("9")
					case "remote":
						older.ID.Delivery.Remote = sha("9")
						// The original landing record may not yet bind the remote.
						// The two known delivery bindings still disagree.
						f.Landings[0].Remote = ""
					}
					setHistory()
					for i := 0; i < 2; i++ {
						if d := inspectDecision(f, r); d.Action == Settle || !d.Protection.TaskBusy {
							t.Fatalf("conflicting earlier delivery gave %s/%s", d.Action, d.Reason)
						}
						slices.Reverse(f.Attempts)
						slices.Reverse(f.Receipts)
					}
					f.Attempts[0].State, f.Attempts[0].Cursor.Next, f.Attempts[0].Result = Claimed, HostAttempt, Result{}
					f.Receipts = append(f.Receipts, Receipt{ID: original.ID, Proof: Verified, Protocol: Fenced, Send: Sent})
					if d := inspectDecision(f, r); d.Action != Settle || d.Stage != HostAttempt || d.Attempt != original.ID {
						t.Fatalf("conflict held independent precise receipt: %s/%s", d.Action, d.Reason)
					}
				})
			}
		}
	}
}

func TestEarlierUnresolvedReceiptRetainsProtection(t *testing.T) {
	for _, differentRequest := range []bool{false, true} {
		t.Run(fmt.Sprint(differentRequest), func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			auditRejected(&f)
			id := f.Plan.NextAttempt
			if differentRequest {
				id.Request.ID, id.Request.Key = "old-request", "old-key"
			}
			receipt := Receipt{ID: id, Proof: Unreadable, Protocol: Fenced}
			f.Receipts = []Receipt{receipt}
			if d := Decide(f, r); auditEffect(d.Action()) || !d.Protection().TaskBusy {
				t.Fatalf("unresolved attempt gave %s with protection %+v", d.Action(), d.Protection())
			}
			q := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
			q.ID.ID, q.ID.Key, q.ID.Digest = "stop-request", "stop-key", sha("9")
			if d := DecideStop(f, f.Current.Versions, q, StopRecord{}); d.Action != StopRetrySameKey {
				t.Fatalf("unresolved earlier attempt gave STOP action %s", d.Action)
			}
			exact := receipt
			exact.Proof, exact.Send = Verified, NotSent
			f.Receipts = append(f.Receipts, exact)
			if d := Decide(f, r); d.Action() != Reaccept || d.Protection().TaskBusy {
				t.Fatalf("verified outcome did not release protections: %s/%s", d.Action(), d.Reason())
			}
			if d := DecideStop(f, f.Current.Versions, q, StopRecord{}); d.Action != StopUseTaskRules {
				t.Fatalf("verified outcome still held STOP: %s", d.Action)
			}
			slices.Reverse(f.Receipts)
			if d := Decide(f, r); d.Action() != Reaccept || d.Protection().TaskBusy {
				t.Fatalf("reordered evidence changed recovered outcome: %s/%s", d.Action(), d.Reason())
			}

			f.Receipts = []Receipt{receipt}
			old := Attempt{ID: id, Proof: Verified, Protocol: Fenced, State: Closed,
				Cursor: Cursor{Done, 32, f.Current.Holder}, Result: Result{Local: LocalLanded, Send: NotSent}}
			f.Attempts = append(f.Attempts, old)
			if d := Decide(f, r); auditEffect(d.Action()) || !d.Protection().TaskBusy {
				t.Fatalf("closed history without a writer fence gave %s", d.Action())
			}
			f.Attempts[len(f.Attempts)-1].Writer = WriterExcluded
			if d := Decide(f, r); d.Action() != Reaccept || d.Protection().TaskBusy {
				t.Fatalf("closed history with an excluded writer gave %s/%s", d.Action(), d.Reason())
			}
		})
	}
}

func TestSkipChecksOriginalSendHistory(t *testing.T) {
	for _, local := range []string{"updated", "empty flag", "equivalent"} {
		for _, send := range []SendResult{SendUnknown, NotSent, Sent, Rejected, TargetSatisfied} {
			for _, source := range []string{"attempt", "receipt"} {
				t.Run(fmt.Sprintf("%s/%d/%s", local, send, source), func(t *testing.T) {
					f, r := fixture()
					r.Mode, f.Requests[0].Mode = LocalOnly, LocalOnly
					landed(&f, r)
					switch local {
					case "empty flag":
						f.Plan.Empty = true
					case "equivalent":
						l := &f.Landings[0]
						l.Shape, l.Head = Equivalent, l.Previous
						f.Plan.Preflight.Delivery.Head, f.Plan.NextAttempt.Delivery.Head = l.Head, l.Head
					}
					if d := Decide(f, r); d.Action() != Skip {
						t.Fatalf("no-send control gave %s/%s", d.Action(), d.Reason())
					}
					var rejection Rejection
					if send == Rejected {
						rejection = FetchFirst
					}
					f.Plan.MissingAttempt = Absence{}
					if source == "receipt" {
						f.Receipts = []Receipt{{ID: f.Plan.NextAttempt, Proof: Verified, Protocol: Fenced, Send: send, Rejected: rejection}}
					} else {
						a := attempt(&f, Closed)
						a.ID.Sequence++
						a.Cursor.Next, a.Result = Done, Result{Local: LocalLanded, Send: send, Rejection: rejection}
					}
					d := inspectDecision(f, r)
					if local == "updated" && send == NotSent {
						if d.Action != Skip || d.Result != (Result{Local: LocalLanded, Send: NotSent}) {
							t.Fatalf("verified unsent outcome gave %s/%s", d.Action, d.Reason)
						}
					} else if d.Action == Skip {
						t.Fatalf("history for %s with outcome %d incorrectly gave skip with %v", local, send, d.Result)
					}
				})
			}
		}
	}
}
