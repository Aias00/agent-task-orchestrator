package publication

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"
	"testing/quick"
)

// These probes use only the candidate's public decisions and its original test fixtures.
// Build a fresh snapshot per mutation. Never reuse mutated slices across cases.
func auditEffect(a Action) bool {
	switch a {
	case PrepareLanding, UpdateTarget, RegisterSend, ClaimAndStart, Reaccept:
		return true
	}
	return false
}

func auditSendHistory() (Facts, Request) {
	f, r := recoveryFixture()
	l := &f.Landings[0]
	l.Checkout.State, l.Checkout.Marker = CheckoutSynced, ""
	a := attempt(&f, Closed)
	a.ID.Delivery.LandingID = l.ID
	a.Cursor.Next = Done
	a.Result = Result{Local: LocalLanded, Send: Sent}
	f.Plan = Plan{} // recovery must work without a new plan
	return f, r
}

// A missing field on an otherwise related historical send cannot prove non-dispatch.
// Neither a precise settlement for the attempt itself nor read-only replay is a retry.
func auditLost(id *AttemptID, index uint8) string {
	type leaf struct {
		name  string
		value reflect.Value
	}
	var items []leaf
	var visit func(string, reflect.Value)
	visit = func(prefix string, v reflect.Value) {
		if v.Kind() == reflect.Struct {
			for i := 0; i < v.NumField(); i++ {
				visit(prefix+"."+v.Type().Field(i).Name, v.Field(i))
			}
		} else if !v.IsZero() {
			items = append(items, leaf{prefix, v})
		}
	}
	visit("ID", reflect.ValueOf(id).Elem())
	if index == 0 {
		return "complete"
	}
	if int(index) > len(items) {
		return ""
	}
	field := items[index-1]
	field.value.SetZero()
	return field.name
}

func auditHistoryCase(t *testing.T, field uint8, variant uint8) {
	t.Helper()
	f, r := auditSendHistory()
	// Vary an irrelevant detail of a known send, leaving the original reservation fixed.
	f.Attempts[0].ID.Sequence += uint64(variant)
	cut := auditLost(&f.Attempts[0].ID, field)
	if cut == "" {
		t.Fatal("outside the fixture's fields")
	}
	d := inspectDecision(f, r)
	if (d.Action == Settle && d.Result.Send == NotSent) || auditEffect(d.Action) || !d.Protection.TaskBusy {
		t.Fatalf("erase=%s sequence=%d action=%s stage=%d notSent=%v busy=%v", cut, 1+int(variant), d.Action, d.Stage, d.Result.Send == NotSent, d.Protection.TaskBusy)
	}
}

func FuzzAuditHistory(f *testing.F) {
	choices := uint8(auditLeaves() + 1)
	f.Add(uint8(0), uint8(0))
	f.Add(uint8(0), uint8(1))
	f.Fuzz(func(t *testing.T, field, variant uint8) {
		auditHistoryCase(t, field%choices, variant)
	})
}

func auditLeaves() int {
	f, _ := auditSendHistory()
	for i := 1; i < 255; i++ {
		id := f.Attempts[0].ID
		if auditLost(&id, uint8(i)) == "" {
			return i - 1
		}
	}
	panic("too many fields")
}

func TestAuditHistory(t *testing.T) {
	f, r := auditSendHistory()
	f.Attempts = nil
	d := inspectDecision(f, r)
	if d.Action != Settle || d.Stage != HostRequest || d.Result != (Result{Local: LocalLanded, Send: NotSent}) {
		t.Fatalf("invalid positive control %s", d.Action)
	}
	for i, n := 0, auditLeaves(); i <= n; i++ {
		id := auditOriginalID()
		name := auditLost(&id, uint8(i))
		t.Run(name, func(t *testing.T) { auditHistoryCase(t, uint8(i), 0) })
	}
}

func auditOriginalID() AttemptID {
	f, _ := auditSendHistory()
	return f.Attempts[0].ID
}

// The same task, product, ref and candidate remain. Missing input cannot prove
// that the send was for an unrelated landing, even with another request key.
func TestAuditLanding(t *testing.T) {
	for _, stage := range []Action{PrepareLanding, UpdateTarget, Reaccept} {
		for _, cut := range []string{"complete", "missingInput", "missingDigest", "missingCandidate", "differentRef"} {
			t.Run(string(stage)+"/"+cut, func(t *testing.T) {
				f, r := fixture()
				if stage != PrepareLanding {
					prepared(&f, r)
				}
				if stage == Reaccept {
					f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
				}
				before := inspectDecision(f, r)
				if before.Action != stage {
					t.Fatalf("invalid control: %s", before.Action)
				}
				id := f.Plan.NextAttempt
				id.Request.ID, id.Request.Key = "receipt-request", "receipt-key"
				switch cut {
				case "missingInput":
					id.Delivery.Input = Input{}
				case "missingDigest":
					id.Delivery.Input.Digest = ""
				case "missingCandidate":
					id.Delivery.Candidate = ""
				case "differentRef":
					id.Delivery.Ref = "refs/heads/other"
				}
				f.Attempts = []Attempt{receiptCarrier(f, Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent})}
				d := inspectDecision(f, r)
				if cut == "differentRef" {
					if d.Action != stage {
						t.Fatalf("unrelated ref blocked: %s", d.Action)
					}
				} else if auditEffect(d.Action) || !d.Protection.TaskBusy {
					t.Fatalf("action=%s busy=%v", d.Action, d.Protection.TaskBusy)
				}
			})
		}
	}
}

// The known OID or remote mismatch survives loss of unrelated metadata.
// Check both the shared-row restriction and progress on an independent exact receipt.
func TestAuditShared(t *testing.T) {
	for _, stage := range []Stage{HostRequest, NodeLog, ControlCommand} {
		for _, clash := range []string{"head", "remote"} {
			for _, cut := range []string{"none", "row", "run", "protocol", "previous", "originID"} {
				t.Run(fmt.Sprintf("stage%d/%s/%s", stage, clash, cut), func(t *testing.T) {
					f, r := fixture()
					landed(&f, r)
					a := attempt(&f, Closed)
					l, q := &f.Landings[0], &f.Requests[0]
					l.Remote = a.ID.Delivery.Remote
					q.Cursor.Next = stage
					a.Cursor, a.Result = q.Cursor, Result{Local: LocalLanded, Send: Sent}
					if stage != HostRequest {
						q.State, q.Result, q.SettledAttempt = Archived, a.Result, a.ID
					}
					f.Plan, r.Intent, r.Continue = Plan{}, Recover, false
					if d := inspectDecision(f, r); d.Action != Settle || d.Stage != stage {
						t.Fatalf("invalid control %s stage=%d", d.Action, d.Stage)
					}
					if clash == "head" {
						a.ID.Delivery.Head = oid("9")
					} else {
						a.ID.Delivery.Remote = sha("9")
					}
					if stage != HostRequest {
						q.SettledAttempt = a.ID
					}
					switch cut {
					case "row":
						l.Row = 0
					case "run":
						l.Run = ""
					case "protocol":
						l.Protocol = UnknownProtocol
					case "previous":
						l.Previous = ""
					case "originID":
						l.Origin.ID = ""
					}
					d := inspectDecision(f, r)
					if (d.Action == Settle && d.Stage != HostAttempt) || !d.Protection.TaskBusy || auditEffect(d.Action) {
						t.Errorf("action=%s stage=%d busy=%v", d.Action, d.Stage, d.Protection.TaskBusy)
					}
					a.State, a.Cursor.Next, a.Result = Claimed, HostAttempt, Result{}
					a.Receipts = []Receipt{{ID: a.ID, Proof: Verified, Protocol: Fenced, Send: Sent}}
					d = inspectDecision(f, r)
					if d.Action != Settle || d.Stage != HostAttempt || d.Attempt != a.ID || d.Result.Send != Sent || !d.Protection.TaskBusy {
						t.Errorf("exact receipt for its own attempt was blocked: %s stage=%d", d.Action, d.Stage)
					}
				})
			}
		}
	}
}

func TestAuditWriter(t *testing.T) {
	for _, cut := range []string{"complete", "task", "repository", "actor", "id", "foreign"} {
		t.Run(cut, func(t *testing.T) {
			f, r := fixture()
			old := f.Requests[0]
			old.State, old.Phase, old.Writer = Reservation, InProgress, WriterMayAct
			switch cut {
			case "task":
				old.ID.Task = ""
			case "repository":
				old.ID.Repository = ""
			case "actor":
				old.ID.Actor = ""
			case "id":
				old.ID.ID = ""
			case "foreign":
				old.ID.Task = taskID("2")
			}
			f.Requests = append(f.Requests, old)
			d := inspectDecision(f, r)
			stopID := r.Request
			stopID.ID, stopID.Key, stopID.Digest = "stop-request", "stop-key", sha("9")
			stop := DecideStop(f, f.Current.Versions, StopRequest{ID: stopID, ExpectedRun: f.Current.Run}, StopRecord{})
			if cut == "foreign" {
				if d.Protection.TaskBusy || d.Action != PrepareLanding || stop.Action != StopUseTaskRules {
					t.Fatal("foreign task blocked")
				}
			} else if !d.Protection.TaskBusy || auditEffect(d.Action) || stop.Action != StopRetrySameKey {
				t.Fatalf("action=%s busy=%v stop=%s", d.Action, d.Protection.TaskBusy, stop.Action)
			}
		})
	}
}

// This input combines two claims about *the same* non-equivalent local operation.
func TestAuditCAS(t *testing.T) {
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
			if d := inspectDecision(f, r); d.Action != stage {
				t.Fatalf("invalid control: %s", d.Action)
			}
			f.Landings[0].CASNotApplied = true
			d := inspectDecision(f, r)
			if auditEffect(d.Action) {
				t.Fatalf("Updated, witnessed, CASNotApplied => %s", d.Action)
			}
		})
	}
}

func auditRejected(f *Facts) *Attempt {
	a := attempt(f, Closed)
	a.ID.Sequence = 2
	a.Cursor.Next = Done
	a.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
	a.Receipts = []Receipt{rejected(a.ID, NonFastForward)}
	f.Plan.Repair.Rejection = a.ID
	f.Plan.Preflight.State, f.Plan.Preflight.Head = PreflightRepairableAdvance, oid("9")
	return a
}

// Exact receipts can be retained with different rows. Test only the binding,
// result and protection; a different diagnostic alone is not a failure.
func TestAuditCarrier(t *testing.T) {
	for _, send := range []SendResult{Sent, Rejected, NotSent} {
		for _, placement := range []string{"own", "other", "both"} {
			for _, reverse := range []bool{false, true} {
				t.Run(fmt.Sprintf("send%d/%s/reverse%v", send, placement, reverse), func(t *testing.T) {
					f, r := fixture()
					landed(&f, r)
					a := attempt(&f, Claimed)
					id := a.ID
					rec := Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: send}
					if send == Rejected {
						rec.Rejected = FetchFirst
					}
					carrier := receiptCarrier(f)
					if placement != "other" {
						a.Receipts = []Receipt{rec}
					}
					if placement != "own" {
						carrier.Receipts = []Receipt{rec}
					}
					f.Attempts = append(f.Attempts, carrier)
					if reverse {
						slices.Reverse(f.Attempts)
					}
					r.Intent, r.Continue = Recover, false
					d := inspectDecision(f, r)
					if d.Action != Settle || d.Stage != HostAttempt || d.Attempt != id || d.Result != (Result{Local: LocalLanded, Send: send, Rejection: rec.Rejected}) || !d.Protection.TaskBusy {
						t.Fatalf("action=%s stage=%d send=%d busy=%v", d.Action, d.Stage, d.Result.Send, d.Protection.TaskBusy)
					}
				})
			}
		}
	}
}

func TestAuditRepairHistory(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, copies := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("reverse%v/copies%d", reverse, copies), func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				earlier := *auditRejected(&f)
				if inspectDecision(f, r).Action != Reaccept {
					t.Fatal("repair control blocked")
				}
				earlier.ID.Sequence, earlier.ID.Delivery.Ref = 1, "refs/heads/other"
				earlier.Result, earlier.Receipts = Result{Local: LocalLanded, Send: Sent}, nil
				for i := 0; i < copies; i++ {
					earlier.Receipts = append(earlier.Receipts, Receipt{ID: earlier.ID, Proof: Verified, Protocol: Fenced, Send: Sent})
				}
				f.Attempts = append(f.Attempts, earlier)
				if reverse {
					slices.Reverse(f.Attempts)
				}
				d := inspectDecision(f, r)
				if auditEffect(d.Action) || !d.Protection.TaskBusy {
					t.Fatalf("action=%s busy=%v", d.Action, d.Protection.TaskBusy)
				}
			})
		}
	}
}

// Independent positive and negative checks for each missing-record boundary.
// Vary all four positive facts with each possible quality, not only one at a time.
func TestAuditAbsence(t *testing.T) {
	for _, boundary := range []string{"landing", "send", "reservation", "start"} {
		for quality := Unreadable; quality <= Contradictory; quality++ {
			for mask := 0; mask < 16; mask++ {
				t.Run(fmt.Sprintf("%s/q%d-%02d", boundary, quality, mask), func(t *testing.T) {
					f, r := fixture()
					proof := Absence{Record: quality, Continuous: mask&1 != 0, IntentBeforeIO: mask&2 != 0, Exclusive: mask&4 != 0, WriterExcluded: mask&8 != 0}
					want := PrepareLanding
					switch boundary {
					case "landing":
						f.Plan.MissingLanding = proof
					case "send":
						landed(&f, r)
						f.Plan.MissingAttempt = proof
						want = RegisterSend
					case "reservation", "start":
						r.Intent, r.Continue, f.Plan = Recover, false, Plan{}
						q := &f.Requests[0]
						q.Phase = 0
						if boundary == "reservation" {
							q.State, q.MissingSend = Reservation, proof
						} else {
							q.MissingStart = proof
						}
						want = Settle
					}
					d := inspectDecision(f, r)
					if quality == Missing && mask == 15 {
						if d.Action != want || want == Settle && (d.Stage != HostRequest || d.Result.Send != NotSent) {
							t.Fatalf("complete proof: action=%s", d.Action)
						}
					} else if auditEffect(d.Action) || d.Action == Settle || d.Action == SyncCheckout {
						t.Fatalf("partial proof: action=%s", d.Action)
					}
				})
			}
		}
	}
}

// Keep an entire generation domain where a valid effect is known to be reachable.
// Any combination of missing write grants, STOP or observation-only intent must veto new effects.
func TestAuditQuick(t *testing.T) {
	check := func(stage, mask uint8) bool {
		f, r := fixture()
		want := []Action{PrepareLanding, UpdateTarget, RegisterSend, ClaimAndStart, Reaccept}[stage%5]
		switch want {
		case UpdateTarget:
			prepared(&f, r)
		case RegisterSend:
			landed(&f, r)
		case ClaimAndStart:
			landed(&f, r)
			attempt(&f, Unclaimed)
		case Reaccept:
			landed(&f, r)
			auditRejected(&f)
		}
		if inspectDecision(f, r).Action != want {
			return false
		}
		if mask&1 != 0 {
			f.Access.WriteTask = false
		}
		if mask&2 != 0 {
			f.Access.WriteRepository = false
		}
		if mask&4 != 0 {
			f.Current.Stop = true
		}
		if mask&8 != 0 {
			r.Intent = Observe
		}
		if mask&16 != 0 {
			f.Current.Exclusive = false
		}
		if mask&32 != 0 {
			f.Current.Lease = 0
		}
		if mask&64 != 0 {
			f.Current.FencedProtocol = false
		}
		if mask&128 != 0 {
			f.Current.Input.Digest = ""
		}
		d := inspectDecision(f, r)
		if mask == 0 {
			return d.Action == want
		}
		return !auditEffect(d.Action) && d.Action != SyncCheckout && d.Action != Settle
	}
	if err := quick.Check(check, &quick.Config{MaxCount: 2000, Rand: rand.New(rand.NewSource(234))}); err != nil {
		t.Fatal(err)
	}
}
