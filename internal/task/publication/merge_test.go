package publication

import (
	"fmt"
	"slices"
	"testing"
)

func TestHistoryMergeAcrossSources(t *testing.T) {
	for _, result := range []Result{
		{Local: LocalLanded, Send: Sent},
		{Local: LocalLanded, Send: NotSent},
		{Local: LocalLanded, Send: Rejected, Rejection: FetchFirst},
	} {
		for sources := 1; sources < 8; sources++ {
			for copies := 1; copies <= 2; copies++ {
				t.Run(fmt.Sprintf("send%d/sources%d/copies%d", result.Send, sources, copies), func(t *testing.T) {
					f, r := fixture()
					landed(&f, r)
					a := *attempt(&f, Claimed)
					r.Intent = Recover
					receipt := Receipt{ID: a.ID, Proof: Verified, Protocol: Fenced, Send: result.Send, Rejected: result.Rejection}
					f.Receipts = []Receipt{receipt}
					control := Decide(f, r)
					want, _ := control.Step().(AttemptSettlement)
					if got, ok := want.Outcome.Result(); !ok || got != result || want.Attempt != a.ID {
						t.Fatal("exact detached receipt did not settle its attempt")
					}

					f.Receipts = nil
					carrier := receiptCarrier(f)
					for i := 0; i < copies; i++ {
						if sources&1 != 0 {
							a.Receipts = append(a.Receipts, receipt)
						}
						if sources&2 != 0 {
							carrier.Receipts = append(carrier.Receipts, receipt)
						}
						if sources&4 != 0 {
							f.Receipts = append(f.Receipts, receipt)
						}
					}
					f.Attempts = []Attempt{a, carrier, a}
					f.Landings = append(f.Landings, f.Landings[0])
					f.Requests = append(f.Requests, historicalArchive(f), f.Requests[0])
					for i := 0; i < 2; i++ {
						if got := Decide(f, r); got != control {
							t.Fatalf("row order or duplicate source changed %s to %s/%s", control.Action(), got.Action(), got.Reason())
						}
						slices.Reverse(f.Attempts)
						slices.Reverse(f.Landings)
						slices.Reverse(f.Requests)
					}
					contradiction := receipt
					contradiction.Send, contradiction.Rejected = Rejected, OtherRejection
					f.Receipts = append(f.Receipts, contradiction)
					for i := 0; i < 2; i++ {
						if got := Decide(f, r); got.Action() != Deny || got.Reason() != EvidenceConflict || !got.Protection().TaskBusy {
							t.Fatalf("conflicting source resolved to %s/%s", got.Action(), got.Reason())
						}
						slices.Reverse(f.Receipts)
						slices.Reverse(f.Attempts)
					}
				})
			}
		}
	}
}

// Exercise shared settlement after a terminal attempt with different sources of
// ambiguity. The precise receipt remains useful at the original host row.
func TestPossibleBindingsHoldSharedSettlement(t *testing.T) {
	for _, stage := range []Stage{HostRequest, NodeLog, ControlCommand} {
		for _, mutation := range []struct {
			name   string
			change func(*Facts, AttemptID)
		}{
			{"weak request row", func(f *Facts, _ AttemptID) {
				extra := f.Requests[0]
				extra.ID.Actor, extra.Cursor.Version = "", 0
				f.Requests = append(f.Requests, extra)
			}},
			{"weak attempt row", func(f *Facts, id AttemptID) {
				extra := f.Attempts[0]
				extra.ID.Sequence, extra.ID.Request.Task = id.Sequence+1, ""
				f.Attempts = append(f.Attempts, extra)
			}},
			{"weak landing row", func(f *Facts, _ AttemptID) {
				extra := f.Landings[0]
				extra.ID.Scope, extra.Head = Scope{}, oid("9")
				f.Landings = append(f.Landings, extra)
			}},
			{"weak receipt", func(f *Facts, id AttemptID) {
				id.Sequence++
				id.Request.ID = ""
				f.Receipts = []Receipt{{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}}
			}},
		} {
			t.Run(fmt.Sprintf("stage%d/%s", stage, mutation.name), func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				id := f.Plan.NextAttempt
				r.Intent, f.Plan = Recover, Plan{}
				cursor := f.Requests[0].Cursor
				cursor.Next = stage
				outcome := Result{Local: LocalLanded, Send: Sent}
				f.Attempts = []Attempt{{ID: id, Proof: Verified, Protocol: Fenced, Writer: WriterExcluded, State: Closed, Cursor: cursor, Result: outcome}}
				row := &f.Requests[0]
				row.Cursor = cursor
				if stage != HostRequest {
					row.State, row.Result, row.SettledAttempt = Archived, outcome, id
				}
				if step, ok := Decide(f, r).Step().(SharedSettlement); !ok || step.Stage() != stage || step.Attempt != id {
					t.Fatal("shared row could not advance with complete evidence")
				}
				mutation.change(&f, id)
				blocked := Decide(f, r)
				if blocked.Action() == Settle || !blocked.Protection().TaskBusy {
					t.Fatalf("uncertain original binding gave %s", blocked.Action())
				}
				f.Attempts[0].State, f.Attempts[0].Cursor.Next, f.Attempts[0].Result = Claimed, HostAttempt, Result{}
				f.Receipts = append(f.Receipts, Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent})
				exact, ok := Decide(f, r).Step().(AttemptSettlement)
				if !ok || exact.Attempt != id || exact.Row != cursor.Version {
					t.Fatal("uncertain shared row prevented accounting for the exact attempt")
				}
			})
		}
	}
}

func TestUnresolvedOlderDeliveryRetainsProtection(t *testing.T) {
	for _, stage := range []Action{RegisterSend, ClaimAndStart, Reaccept} {
		t.Run(string(stage), func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			switch stage {
			case ClaimAndStart:
				attempt(&f, Unclaimed)
			case Reaccept:
				auditRejected(&f)
			}
			if d := Decide(f, r); d.Action() != stage {
				t.Fatalf("complete evidence gave %s", d.Action())
			}
			id := f.Plan.NextAttempt
			id.Request.ID, id.Request.Key = "old-request", "old-key"
			f.Receipts = []Receipt{{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}}
			if d := Decide(f, r); d.Action() != stage {
				t.Fatalf("terminal evidence for separate request gave %s", d.Action())
			}
			f.Receipts[0].Proof = Unreadable
			if d := Decide(f, r); auditEffect(d.Action()) || !d.Protection().TaskBusy {
				t.Fatalf("unresolved send for same delivery gave %s", d.Action())
			}
			f.Receipts[0].ID.Delivery.Ref = "refs/heads/other"
			if d := Decide(f, r); d.Action() != stage {
				t.Fatalf("provably separate delivery affected %s", d.Action())
			}
		})
	}
}
