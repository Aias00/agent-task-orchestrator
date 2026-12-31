package budget

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type repairGrant struct {
	Run            ports.BudgetRun
	Source, Permit ports.SHA256
	Product        ports.ProductID
	Input          ports.SHA256
	Receipt        ports.EventID
	After          ports.Attempt
}

type budgetAction struct {
	Last     ports.EventID
	Issued   ports.EventID
	Run      ports.BudgetRun
	Intent   ports.BudgetAction
	Reserved bool
	Round    reviewProgress
}

type reviewProgress struct {
	Next              int
	Pending, Previous ports.SHA256
	Format            int
	Failed            bool
}

func rejectBudget() error { return record.Error(ports.ErrInvalidEvidence) }

func (b *BudgetTx) action(id ports.SHA256) (budgetAction, string, int64, error) {
	var a budgetAction
	var phase, raw string
	var version int64
	err := b.Row("SELECT phase,action_doc,version FROM budget_action WHERE group_id=? AND binding_key=? AND permit_id=?", b.Group, b.key, id).Scan(&phase, &raw, &version)
	if err != nil {
		return a, "", 0, err
	}
	a, err = record.Decode[budgetAction](raw)
	if err != nil {
		return a, "", 0, err
	}
	expected, err := task.BudgetPermit(b.Group, a.Run, a.Intent)
	if err != nil || expected != id || a.Run != b.current {
		return a, "", 0, record.Error(ports.ErrBindingChanged)
	}
	return a, phase, version, nil
}

func (b *BudgetTx) reserve(e ports.BudgetEvent, d *ports.BudgetDecision) error {
	if b.Uncertain != 0 {
		return record.Error(ports.ErrExecutionUnknown)
	}
	if err := b.checkRun(e.Run); err != nil {
		return err
	}
	r, a := e.Run, e.Action
	permit, err := task.BudgetPermit(b.Group, r, a)
	if err != nil {
		return err
	}
	window, err := task.BudgetRisk(&b.BudgetSnapshot, r, a)
	if err != nil {
		return err
	}
	if b.activeRound != "" && a.Stage != ports.BudgetReviewCall {
		return record.Error(ports.ErrBusy)
	}
	var round any
	if a.Stage == ports.BudgetReviewCall {
		if err = b.reviewCall(e, permit, false); err != nil {
			return err
		}
		round = a.RoundPermit
	}
	if a.Stage == ports.BudgetReview {
		if b.Open > 0 {
			return record.Error(ports.ErrBusy)
		}
		b.activeRound = permit
	}
	if a.Stage == ports.BudgetGuardrail && r.VerificationOnly && window != nil {
		return rejectBudget()
	}
	// A fresh dispatch event cannot turn the same worker attempt, round or
	// review slot into a new action. Check reruns have their own batch intent.
	slot, err := task.EvidenceDigest("budget_slot/v1", []any{b.Group, b.key, r.Run, a.Attempt, a.Stage, a.Round, a.Member, a.Phase, a.FormatAttempt})
	if err != nil {
		return err
	}
	if a.Stage == ports.BudgetChecks {
		slot = permit
	}
	if a.Stage == ports.BudgetReview {
		slot, err = task.EvidenceDigest("budget_round/v1", []any{b.Group, b.key, r.Run, a.Round})
		if err != nil {
			return err
		}
	}
	doc, err := record.JSON(budgetAction{Run: r, Intent: a, Reserved: window != nil, Last: a.Intent})
	if err != nil {
		return err
	}
	if err = b.change(`INSERT INTO budget_action(permit_id,group_id,binding_key,run_id,attempt,stage,intent_id,slot_key,round_permit,
        payload_sha,phase,version,action_doc) VALUES(?,?,?,?,?,?,?,?,?,?,'reserved',?,?)`,
		permit, b.Group, b.key, r.Run, a.Attempt, a.Stage, a.Intent, slot, round, a.Payload, b.Version, doc); err != nil {
		return err
	}
	if a.Stage == ports.BudgetWorker {
		if err = b.claimRepair(e.Run, a, permit); err != nil {
			return err
		}
	}
	if window != nil {
		window.Reserved++
	}
	if a.Stage != ports.BudgetReviewCall {
		if err = b.reserveEvent(r, a, window, permit); err != nil {
			return err
		}
	}
	b.Open++
	d.Phase, d.Permit = "reserved", permit
	return nil
}

// A repair is an entitlement for the next eligible dispatch of this
// disposition, not a reusable allowance on any execution of the group.
func (b *BudgetTx) claimRepair(r ports.BudgetRun, a ports.BudgetAction, permit ports.SHA256) error {
	g := b.repair
	if g == nil {
		if a.RepairPermit != "" {
			return rejectBudget()
		}
		return nil
	}
	if r != g.Run || a.RepairPermit != g.Permit || a.RepairProduct != g.Product || a.Input != g.Input ||
		a.RepairReceipt != g.Receipt || a.Attempt != g.After+1 || a.Intent <= g.Receipt {
		return rejectBudget()
	}
	return b.change(`UPDATE budget_repair SET claimed_by=? WHERE repair_id=? AND group_id=? AND input_sha=? AND product_id=? AND permit_id=?
		AND claimed_by IS NULL AND EXISTS(SELECT 1 FROM budget_action WHERE permit_id=? AND binding_key=? AND run_id=? AND phase='settled' AND outcome_ref=?)`,
		permit, g.Permit, b.Group, g.Input, g.Product, g.Source, g.Source, b.key, r.Run, g.Receipt)
}

func (b *BudgetTx) transition(e ports.BudgetEvent, digest ports.SHA256, d *ports.BudgetDecision) error {
	if err := b.checkRun(e.Run); err != nil {
		return err
	}
	permit := e.Permit
	saved, phase, v, err := b.action(permit)
	if err != nil {
		return err
	}
	a := saved.Intent
	if e.Receipt <= saved.Last || saved.Run != e.Run {
		return rejectBudget()
	}
	d.Permit = permit
	switch e.Step {
	case ports.BudgetIssue:
		if phase != "reserved" || b.Uncertain != 0 {
			return record.Error(ports.ErrBindingChanged)
		}
		d.Phase = "issued"
		saved.Issued = e.Receipt
	case ports.BudgetUnknown:
		if phase != "issued" && phase != "reserved" {
			return record.Error(ports.ErrBindingChanged)
		}
		b.Uncertain++
		d.Phase = "unknown"
	case ports.BudgetSettle:
		// A guardrail observation has no provider effect. Its native terminal
		// diagnosis is also the witness of the internal observation.
		immediate := phase == "reserved" && (e.Result.Effect == ports.EffectNotIssued || a.Stage == ports.BudgetGuardrail && e.Result.Effect == ports.EffectApplied)
		if phase != "issued" && phase != "unknown" && !immediate {
			return record.Error(ports.ErrBindingChanged)
		}
		if saved.Issued == 0 && !immediate && e.Result.Effect != ports.EffectNotIssued {
			return rejectBudget()
		}
		if phase == "unknown" {
			if b.Uncertain < 1 {
				return record.Error(ports.ErrStateCorrupt)
			}
			b.Uncertain--
		}
		if err = b.settle(e, saved, digest, d); err != nil {
			return err
		}
		return b.change(`UPDATE budget_action SET phase='settled',outcome_ref=?,result_sha=?,version=?
            WHERE permit_id=? AND group_id=? AND phase=? AND version=? AND outcome_ref IS NULL`,
			e.Receipt, digest, b.Version, permit, b.Group, phase, v)
	default:
		return rejectBudget()
	}
	saved.Last = e.Receipt
	doc, err := record.JSON(saved)
	if err != nil {
		return err
	}
	if err = b.change(`UPDATE budget_action SET action_doc=?,phase=?,version=? WHERE permit_id=? AND group_id=? AND phase=? AND version=?`,
		doc, d.Phase, b.Version, permit, b.Group, phase, v); err != nil {
		return err
	}
	if a.Stage == ports.BudgetReviewCall {
		return nil
	}
	return b.change(`UPDATE budget_event SET state=?,version=? WHERE group_id=? AND permit_id=? AND state=? AND outcome_ref IS NULL`,
		d.Phase, b.Version, b.Group, permit, phase)
}

func (b *BudgetTx) settle(e ports.BudgetEvent, saved budgetAction, digest ports.SHA256, d *ports.BudgetDecision) error {
	a, res := saved.Intent, e.Result
	if b.Open < 1 || res == nil {
		return rejectBudget()
	}
	if res.PriorCalls != nil {
		if !b.importing || a.Stage != ports.BudgetReview || res.Effect != ports.EffectApplied && res.Effect != ports.EffectRejected ||
			saved.Round != (reviewProgress{}) || !b.provenReviewSlots(a, res) {
			return rejectBudget()
		}
		if res.Effect == ports.EffectApplied {
			saved.Round.Next = b.reviewSlots()
		}
	}
	if a.Stage == ports.BudgetReviewCall {
		e.Action = a
		if err := b.reviewCall(e, e.Permit, true); err != nil {
			return err
		}
	}
	if a.Stage == ports.BudgetReview {
		p := saved.Round
		if b.activeRound != e.Permit || p.Pending != "" || p.Format != 0 && res.Effect == ports.EffectApplied ||
			(p.Failed || p.Next != b.reviewSlots()) && res.Effect == ports.EffectApplied || p.Next > 0 && res.Effect == ports.EffectNotIssued {
			return rejectBudget()
		}
		b.activeRound = ""
	}
	if res.Checks != nil {
		if a.Stage != ports.BudgetChecks && a.Stage != ports.BudgetGuardrail {
			return rejectBudget()
		}
		for _, issue := range res.Checks.Issues {
			if err := b.loadIssue(issue.VerificationIssueKey); err != nil {
				return err
			}
		}
	}
	if a.Stage == ports.BudgetWorker && a.RepairPermit != "" && b.repair != nil && b.repair.Permit == a.RepairPermit {
		if res.Effect == ports.EffectNotIssued {
			if err := b.change("UPDATE budget_repair SET claimed_by=NULL WHERE repair_id=? AND group_id=? AND claimed_by=?", a.RepairPermit, b.Group, e.Permit); err != nil {
				return err
			}
			b.repair.After = a.Attempt
		} else {
			b.repair = nil
		}
	}
	before := b.BudgetSnapshot
	if err := b.SettleBudget(e.Run, a, *res, saved.Reserved, d); err != nil {
		return err
	}
	if b.importing && res.Checks != nil && len(res.Checks.Issues) > 0 {
		// Replaying a disposition must give the original classification and
		// the original absolute issue counters, including observation-only.
		if (d.Action == "worker_rework") != res.Checks.RepairEligible {
			return rejectBudget()
		}
		for _, reported := range res.Checks.Issues {
			actual := b.Issues[reported.VerificationIssueKey]
			if reported.AutoReworks != actual.AutoReworks || reported.EnvironmentRechecks != actual.EnvironmentRechecks {
				return rejectBudget()
			}
		}
	}
	if a.Stage == ports.BudgetReview && saved.Reserved && res.Effect == ports.EffectApplied {
		if res.Verdict == "request_changes" {
			b.lastChange = &reviewChange{e.Run, a.Product, res.Receipt, a.Config}
		} else if res.Verdict == "approve" {
			b.lastChange = nil
		}
	}
	if a.Stage != ports.BudgetReviewCall {
		if err := b.settleEvent(e.Run, a, before, *res, digest, d); err != nil {
			return err
		}
	}
	b.Open--
	d.Phase = "settled"
	return nil
}

// A sealed legacy aggregate is admissible only with a complete, ordered
// dispatch/resolve chain, including any formatting retries at the same slot.
func (b *BudgetTx) provenReviewSlots(a ports.BudgetAction, res *ports.BudgetResult) bool {
	var end ports.EventID
	next, format := 0, 1
	for i, c := range res.PriorCalls {
		if c.Open <= end || i == 0 && c.Open != a.Intent || c.Resolved <= c.Open || c.Resolved >= res.Receipt ||
			!contract.ValidSHA(c.Evidence) || !contract.ValidSHA(c.Config) || c.FormatAttempt < 1 || c.FormatAttempt > 3 || c.FormatAttempt > 1 && slices.Contains(b.Policy.SingleFormat, c.Member) {
			return false
		}
		if c.FormatAttempt == 1 {
			next++
			format = 1
		} else {
			if next == 0 || c.FormatAttempt != format+1 || c.Config != res.PriorCalls[i-1].Config {
				return false
			}
			format++
		}
		if next > b.reviewSlots() {
			return false
		}
		var member string
		phase := ports.ReviewInitial
		if len(b.Policy.Members) > 0 {
			member = b.Policy.Members[(next-1)%len(b.Policy.Members)]
			if next > len(b.Policy.Members) {
				phase = ports.ReviewResponse
			}
		} else if c.Config != a.Config {
			return false
		}
		if member != c.Member || c.Phase != phase {
			return false
		}
		end = c.Resolved
	}
	// A proved interruption can end a prefix. Only a complete aggregate
	// allows a verdict or a review debit.
	return next == b.reviewSlots() || res.Effect == ports.EffectRejected && next > 0
}

func (b *BudgetTx) reviewSlots() int {
	n := max(1, len(b.Policy.Members))
	if b.Policy.CrossReview {
		return n * 2
	}
	return n
}

// Slots advance on protocol-validated receipts only. A formatting retry links
// the exact invalid receipt. Cross responses cannot run before every initial.
func (b *BudgetTx) reviewCall(e ports.BudgetEvent, permit ports.SHA256, finish bool) error {
	a := e.Action
	if !contract.ValidSHA(a.RoundPermit) || a.RoundPermit != b.activeRound {
		return rejectBudget()
	}
	parent, phase, v, err := b.action(a.RoundPermit)
	if err != nil {
		return err
	}
	p := &parent.Round
	r := parent.Intent
	if phase != "issued" && !(finish && phase == "unknown") || r.Stage != ports.BudgetReview || r.Product != a.Product || r.Input != a.Input ||
		r.Attempt != a.Attempt || r.Config != a.Config || r.Round != a.Round || p.Failed || p.Next >= b.reviewSlots() ||
		a.FormatAttempt != p.Format+1 || p.Previous != a.Previous || a.FormatAttempt > 3 ||
		a.FormatAttempt > 1 && slices.Contains(b.Policy.SingleFormat, a.Member) {
		return rejectBudget()
	}
	wantPhase := ports.ReviewInitial
	if len(b.Policy.Members) == 0 {
		if a.Member != "" {
			return rejectBudget()
		}
	} else {
		if p.Next >= len(b.Policy.Members) {
			wantPhase = ports.ReviewResponse
		}
		if a.Member != b.Policy.Members[p.Next%len(b.Policy.Members)] {
			return rejectBudget()
		}
	}
	if a.Phase != wantPhase {
		return rejectBudget()
	}
	if !finish {
		if p.Pending != "" {
			return record.Error(ports.ErrBusy)
		}
		p.Pending = permit
	} else {
		if p.Pending != permit {
			return rejectBudget()
		}
		p.Pending = ""
		p.Previous = e.Evidence
		switch e.Result.CallStatus {
		case "valid":
			p.Next++
			p.Format = 0
		case "INVALID_PROTOCOL":
			p.Format++
		default:
			p.Failed = true
		}
	}
	doc, err := record.JSON(parent)
	if err != nil {
		return err
	}
	return b.change(`UPDATE budget_action SET action_doc=?,version=? WHERE permit_id=? AND phase=? AND version=?`,
		doc, b.Version, a.RoundPermit, phase, v)
}

func (b *BudgetTx) storeWindow(name, qualifier string, w ports.BudgetWindow, event ports.SHA256) error {
	var cap any = w.Limit
	if w.Limit == 0 {
		cap = nil
	}
	return b.change(`INSERT INTO budget_dimension(group_id,dimension,qualifier,series,cap,consumed,reserved,version,last_event)
        VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(group_id,dimension,qualifier,series) DO UPDATE
        SET cap=excluded.cap,consumed=excluded.consumed,reserved=excluded.reserved,version=excluded.version,last_event=excluded.last_event
        WHERE budget_dimension.version<excluded.version AND (excluded.cap IS NULL OR excluded.consumed+excluded.reserved<=excluded.cap)`,
		b.Group, name, qualifier, w.Series, cap, w.Used, w.Reserved, b.Version, event)
}

func actionWindow(s ports.BudgetSnapshot, stage ports.BudgetStage) (string, ports.BudgetWindow) {
	switch stage {
	case ports.BudgetWorker:
		return "execution_failures", s.Execution
	case ports.BudgetReview:
		return "review", s.Review
	default:
		return "verification_failures", s.Verification
	}
}

func (b *BudgetTx) writeEvent(r ports.BudgetRun, a ports.BudgetAction, permit ports.SHA256, dimension, qualifier string, w ports.BudgetWindow,
	units, delta int, state string, ref any, digest ports.SHA256) error {
	key, err := task.BudgetEventKey(b.Group, r, a, dimension, qualifier)
	if err != nil {
		return err
	}
	if err = b.storeWindow(dimension, qualifier, w, key); err != nil {
		return err
	}
	return b.change(`INSERT INTO budget_event(event_key,group_id,binding_key,run_id,attempt,instance,intent_id,permit_id,
        dimension,qualifier,series,units,delta,state,payload_sha,outcome_ref,version) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key, b.Group, b.key, r.Run, a.Attempt, b.Head.Location.Site.Instance, a.Intent, permit, dimension, qualifier, w.Series,
		units, delta, state, digest, ref, b.Version)
}

func (b *BudgetTx) reserveEvent(r ports.BudgetRun, a ports.BudgetAction, risk *ports.BudgetWindow, permit ports.SHA256) error {
	name, w := actionWindow(b.BudgetSnapshot, a.Stage)
	units := 0
	if risk != nil {
		units = 1
	}
	return b.writeEvent(r, a, permit, name, "", w, units, 0, "reserved", nil, a.Payload)
}

func (b *BudgetTx) settleEvent(r ports.BudgetRun, a ports.BudgetAction, before ports.BudgetSnapshot, res ports.BudgetResult, sha ports.SHA256, d *ports.BudgetDecision) error {
	dimension, old := actionWindow(before, a.Stage)
	_, now := actionWindow(b.BudgetSnapshot, a.Stage)
	delta := now.Total - old.Total
	window := now
	if old.Series != now.Series {
		window = old
		// All outstanding risk carries into the new active series. The
		// originating series is closed, with no duplicate reservations.
		window.Reserved = 0
	}
	if err := b.storeWindow(dimension, "", window, sha); err != nil {
		return err
	}
	if old.Series != now.Series {
		if err := b.storeWindow(dimension, "", now, sha); err != nil {
			return err
		}
	}
	// A permit retains its admission series across a concurrent pass.
	// Its charge follows the actual terminal order in the current series.
	var origin ports.SHA256
	if err := b.Row("SELECT series FROM budget_event WHERE group_id=? AND permit_id=? AND dimension=? AND qualifier=''", b.Group, d.Permit, dimension).Scan(&origin); err != nil {
		return err
	}
	if err := b.change(`UPDATE budget_event SET state='settled',outcome_ref=?,delta=?,version=?,settled_series=?
        WHERE group_id=? AND permit_id=? AND dimension=? AND qualifier='' AND series=? AND version<?
        AND payload_sha=? AND outcome_ref IS NULL AND state IN ('reserved','issued','unknown')`,
		res.Receipt, delta, b.Version, old.Series, b.Group, d.Permit, dimension, origin, b.Version, a.Payload); err != nil {
		return err
	}
	if a.Stage != ports.BudgetChecks && a.Stage != ports.BudgetGuardrail {
		return nil
	}
	for _, issue := range d.Issues {
		if err := b.saveIssue(r, a, res, d, issue); err != nil {
			return err
		}
	}
	b.repair = nil
	if d.RepairPermit != "" {
		b.repair = &repairGrant{Run: r, Source: d.Permit, Permit: d.RepairPermit, Input: a.Input, Product: a.Product, Receipt: res.Receipt, After: a.Attempt}
		return b.change(`INSERT INTO budget_repair(repair_id,group_id,permit_id,product_id,input_sha) VALUES(?,?,?,?,?)`,
			d.RepairPermit, b.Group, d.Permit, a.Product, a.Input)
	}
	return nil
}

func (b *BudgetTx) saveIssue(r ports.BudgetRun, a ports.BudgetAction, res ports.BudgetResult, d *ports.BudgetDecision, issue ports.VerificationIssue) error {
	k := issue.VerificationIssueKey
	qualifier, err := issueQualifier(k)
	if err != nil {
		return err
	}
	raw, err := record.JSON(b.Issues[k])
	if err != nil {
		return err
	}
	if err = b.change(`INSERT INTO budget_issue(group_id,qualifier,detail) VALUES(?,?,?)
        ON CONFLICT(group_id,qualifier) DO UPDATE SET detail=excluded.detail`, b.Group, qualifier, raw); err != nil {
		return err
	}
	if d.RepairPermit == "" {
		return nil
	}
	w := ports.BudgetWindow{Series: b.Group, Used: issue.AutoReworks}
	if b.Policy.Verification == ports.VerificationFingerprintV1 {
		w.Limit = 1
	}
	return b.writeEvent(r, a, d.Permit, "fingerprint", string(qualifier), w, 1, 1, "settled", res.Receipt, d.RepairPermit)
}
