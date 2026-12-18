package publication

import "testing"

func TestAuditConstruction(t *testing.T) {
	f, r := fixture()
	r.Intent = Recover
	archive := &f.Requests[0]
	archive.State, archive.Cursor.Next = Archived, Done
	for _, result := range []Result{
		{Local: LocalUnknown, Send: NotSent},
		{Local: LocalEmpty, Send: NotSent},
		{Local: LocalLanded, Send: NotSent},
		{Local: LocalLanded, Send: Sent},
		{Local: LocalLanded, Send: TargetSatisfied},
		{Local: LocalLanded, Send: Rejected, Rejection: OtherRejection},
		{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward},
		{Local: LocalLanded, Send: Rejected, Rejection: FetchFirst},
	} {
		archive.Result = result
		d := Decide(f, r)
		replay, ok := d.Step().(ReplayResult)
		got, available := replay.Outcome.Result()
		if !ok || !available || got != result || replay.Request != r.Request {
			t.Fatalf("valid archive %+v lost its original outcome in %s", result, d.Action())
		}
	}
	for _, incomplete := range []Result{{}, {Send: Sent}, {Local: LocalLanded, Send: Rejected}} {
		archive.Result = incomplete
		if d := Decide(f, r); d.Action() != Wait || !d.Protection().TaskBusy {
			t.Fatalf("incomplete archive %+v gained action %s", incomplete, d.Action())
		}
	}
	if d := (Decision{}); d.Step() != nil || d.Action() != Deny {
		t.Fatal("zero decision has an actionable payload")
	}
}

func TestAuditStopSurface(t *testing.T) {
	f, r := fixture()
	q := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
	q.ID.ID, q.ID.Key, q.ID.Digest = "stop-request", "stop-key", sha("9")
	idleVersions := f.Current.Versions
	if got := DecideStop(f, idleVersions, q, StopRecord{}); got.Action != StopUseTaskRules {
		t.Fatalf("verified idle sample: %s", got.Action)
	}
	landed(&f, r)
	attempt(&f, Claimed).Writer = WriterMayAct
	f.Current.Control++
	if got := DecideStop(f, f.Current.Versions, q, StopRecord{}); got.Action != StopRetrySameKey {
		t.Fatalf("verified busy sample: %s", got.Action)
	}
	row := StopRecord{StopRequest: q, Proof: Verified, Row: Cursor{ControlCommand, 35, f.Current.Holder}}
	if got := DecideStop(f, f.Current.Versions, q, row); got.Action != StopRecordBusy {
		t.Fatalf("busy sample with registered STOP: %s", got.Action)
	}
	if got := DecideStop(f, idleVersions, q, row); got.Action != StopDenied || got.Reason != CurrentAuthority {
		t.Fatalf("earlier idle authority gave STOP action %s/%s", got.Action, got.Reason)
	}

	for _, tc := range []struct {
		name   string
		change func(*Facts)
	}{
		{"zero", func(f *Facts) { *f = Facts{} }},
		{"wrong task", func(f *Facts) { f.Access.Task = taskID("2") }},
		{"wrong actor", func(f *Facts) { f.Access.Actor = "other-operator" }},
		{"lost read grant", func(f *Facts) { f.Access.ReadRepository = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modified := f
			tc.change(&modified)
			for _, row := range []StopRecord{{}, row} {
				if got := DecideStop(modified, f.Current.Versions, q, row); got.Action != StopDenied {
					t.Fatalf("unusable sample gave STOP action %s", got.Action)
				}
			}
		})
	}
	assembled := Facts{Access: f.Access, Current: f.Current}
	if got := DecideStop(assembled, f.Current.Versions, q, StopRecord{}); got.Action != StopRetrySameKey {
		t.Fatalf("unknown inventory gave STOP action %s", got.Action)
	}

	for _, change := range []func(*Current){
		func(c *Current) { c.Task++ },
		func(c *Current) { c.Control++ },
		func(c *Current) { c.Lease++ },
		func(c *Current) { c.Holder.Epoch++ },
		func(c *Current) { c.Run = run("8") },
	} {
		modified := f
		change(&modified.Current)
		if got := DecideStop(modified, f.Current.Versions, q, row); got.Action != StopDenied || got.Reason != CurrentAuthority {
			t.Fatalf("STOP accepted protection for a changed authority: %+v", got)
		}
	}
	q.ExpectedRun = run("8")
	if got := DecideStop(f, f.Current.Versions, q, StopRecord{}); got.Action != StopDenied {
		t.Fatalf("STOP for a different run gave %s", got.Action)
	}
}

func TestStopResamplesProtectionAtSameVersions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Facts, Request)
	}{
		{"attempt", func(f *Facts, r Request) {
			landed(f, r)
			attempt(f, Claimed).Writer = WriterMayAct
		}},
		{"request", func(f *Facts, _ Request) {
			f.Requests[0].State = Reservation
		}},
		{"checkout", func(f *Facts, r Request) {
			landed(f, r)
			f.Landings[0].Checkout = Checkout{
				State: CheckoutPending, Proof: Verified, Marker: "pending-sync",
				ID: f.CheckoutID, Base: oid("1"), OldTree: oid("2"), NewTree: oid("3"), LockOwner: f.Current.Holder,
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			q := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
			q.ID.ID, q.ID.Key, q.ID.Digest = "stop-request", "stop-key", sha("9")
			idle := Decide(f, r)
			current := f.Current
			if idle.Protection().TaskBusy || DecideStop(f, current.Versions, q, StopRecord{}).Action != StopUseTaskRules {
				t.Fatal("idle control could not use task rules")
			}
			tc.change(&f, r)
			if f.Current != current || !Decide(f, r).Protection().TaskBusy {
				t.Fatal("test did not change protection independently of current authority")
			}
			if got := DecideStop(f, current.Versions, q, StopRecord{}); got.Action != StopRetrySameKey {
				t.Fatalf("STOP reused the earlier idle state: %s", got.Action)
			}
			row := StopRecord{StopRequest: q, Proof: Verified, Row: Cursor{ControlCommand, 35, f.Current.Holder}}
			if got := DecideStop(f, current.Versions, q, row); got.Action != StopRecordBusy || got.Original != q {
				t.Fatalf("busy STOP did not retain the original request: %+v", got)
			}
			row.Busy = true
			idleFacts, _ := fixture()
			if got := DecideStop(idleFacts, current.Versions, q, row); got.Action != StopReplayBusy || got.Original != q {
				t.Fatalf("archived STOP did not replay after protection cleared: %+v", got)
			}
		})
	}
}
