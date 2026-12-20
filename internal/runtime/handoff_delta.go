package runtime

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

const handoffDeltaLimit = 8192
const handoffInterveningLimit = 32

type priorDispatch struct {
	Attempt  ports.Attempt  `json:"attempt"`
	Revision ports.Revision `json:"revision"`
	Digest   ports.SHA256   `json:"input_sha256"`
	Ref      ports.EventRef `json:"evidence"`
}

type deltaItem struct {
	Kind     string                   `json:"kind"`
	Ref      ports.EventRef           `json:"evidence"`
	Input    string                   `json:"input_id,omitempty"`
	Revision ports.Revision           `json:"revision,omitempty"`
	Repair   *ports.RepairInputSource `json:"repair_source,omitempty"`
	Product  ports.ProductID          `json:"product_id,omitempty"`
	Result   string                   `json:"result,omitempty"`
	Reason   string                   `json:"reason,omitempty"`
	Dispatch ports.EventID            `json:"dispatch_id,omitempty"`
	ReviewID int64                    `json:"review_id,omitempty"`
	GroupID  int64                    `json:"group_id,omitempty"`
	Criteria []string                 `json:"failed_criteria,omitempty"`
	Artifact ports.SHA256             `json:"artifact_sha256,omitempty"`

	omittedCriteria int
}

type dispatchObservations struct {
	PriorRun *ports.RunID   `json:"previous_dispatch_run_id"`
	Dispatch *priorDispatch `json:"previous_dispatch"`

	last        map[string]deltaItem
	intervening []deltaItem
	omitted     int
}

type pendingDispatch struct {
	priorDispatch
	last map[string]deltaItem
}

type handoffDelta struct {
	dispatchObservations
	Items   []deltaItem `json:"observations"`
	Unknown []string    `json:"unknown,omitempty"`
	Omitted int         `json:"observations_omitted,omitempty"`

	retryRun        ports.RunID
	retryAttempt    ports.Attempt
	closed          bool
	open            *pendingDispatch
	unknownDispatch bool
	runs            map[ports.RunID]ports.RunRecord
	inputs          ports.InputSnapshot
	inputRefs       map[ports.Revision]ports.EventRef
	product         ports.ProductID
}

func (d *handoffDelta) observe(e ports.Event) {
	if e.Kind == "task_input_stored" {
		var input struct {
			ID       string         `json:"input_id"`
			Revision ports.Revision `json:"revision"`
			SHA      ports.SHA256   `json:"sha256"`
		}
		if json.Unmarshal(e.Detail, &input) == nil && input.Revision > 0 && input.Revision <= d.inputs.Revision {
			row := d.inputs.Records[input.Revision-1]
			if row.ID == input.ID && row.Digest == input.SHA {
				d.inputRefs[input.Revision] = e.Ref
			}
		}
		return
	}
	if d.closed || e.Ref.RunID == nil {
		return
	}
	run, eligible := d.runs[*e.Ref.RunID]
	if !eligible {
		return
	}
	if e.Kind == "worker_dispatch_open" {
		if run.Kind == ports.RunRecheck {
			return
		}
		var dispatch priorDispatch
		if json.Unmarshal(e.Detail, &dispatch) != nil || dispatch.Attempt < 1 {
			return
		}
		if *e.Ref.RunID == d.retryRun && dispatch.Attempt >= d.retryAttempt {
			d.closed = true
			return
		}
		d.retainUnknownDispatch()
		dispatch.Ref = e.Ref
		d.open = &pendingDispatch{priorDispatch: dispatch, last: map[string]deltaItem{}}
		return
	}
	ownsDispatch := d.Dispatch != nil && record.Equal(e.Ref.RunID, d.PriorRun)
	ownsOpen := d.open != nil && record.Equal(e.Ref.RunID, d.open.Ref.RunID)
	if e.Kind == "worker_dispatch_resolved" {
		if ownsOpen {
			d.resolveDispatch(e)
		}
		return
	}
	if e.Kind == "runtime_reconciliation" {
		var detail struct {
			State string `json:"state"`
		}
		if json.Unmarshal(e.Detail, &detail) == nil && detail.State == "operator_reconciled" {
			d.observeIntervening(deltaItem{Kind: e.Kind, Ref: e.Ref, Result: detail.State})
		}
		return
	}
	if item, settled := settledObservation(e, run); settled {
		switch {
		case ownsOpen:
			d.open.last[item.Kind] = item
		case ownsDispatch:
			d.last[item.Kind] = item
		default:
			item.Kind = "intervening_run_settled"
			d.observeIntervening(item)
		}
		return
	}
	recheckResult := d.Dispatch != nil && run.Kind == ports.RunRecheck &&
		(e.Kind == "checks_finished" || e.Kind == "review_result_recorded")
	if !ownsOpen && !ownsDispatch && !recheckResult {
		return
	}
	item := deltaItem{Kind: e.Kind, Ref: e.Ref}
	switch e.Kind {
	case "checks_finished", "worker_failure_evidence", "review_result_recorded", "review_turn_recorded",
		"worker_finished", "guardrail_violation", "checks_snapshot_changed", ports.AttemptAfterEvent:
		var detail struct {
			Attempt  ports.Attempt          `json:"attempt"`
			Passed   *bool                  `json:"passed"`
			Product  ports.ProductID        `json:"product_id"`
			Failure  string                 `json:"failure"`
			Criteria []string               `json:"failed_criteria"`
			Verdict  string                 `json:"verdict"`
			ReviewID int64                  `json:"review_id"`
			GroupID  int64                  `json:"group_id"`
			Code     string                 `json:"code"`
			Status   string                 `json:"status"`
			Artifact ports.SHA256           `json:"artifact_sha256"`
			Snapshot *ports.AttemptSnapshot `json:"snapshot"`
		}
		if json.Unmarshal(e.Detail, &detail) != nil {
			return
		}
		if detail.Attempt > 0 {
			ownsOpen = ownsOpen && detail.Attempt == d.open.Attempt
			ownsDispatch = ownsDispatch && detail.Attempt == d.Dispatch.Attempt
		}
		if !ownsOpen && !ownsDispatch && !recheckResult {
			return
		}
		if recheckResult && !d.relatedProduct(detail.Product) {
			return
		}
		switch e.Kind {
		case "checks_finished":
			if detail.Passed != nil {
				item.Result = "passed"
				if !*detail.Passed {
					item.Result = "failed"
				}
			}
			if detail.Failure != "" {
				item.Result = bounded(detail.Failure, 128)
			}
			for _, criterion := range detail.Criteria {
				if len(item.Criteria) == 8 {
					item.omittedCriteria = len(detail.Criteria) - len(item.Criteria)
					break
				}
				item.Criteria = append(item.Criteria, bounded(criterion, 128))
			}
		case "review_result_recorded":
			item.Result, item.ReviewID, item.GroupID = bounded(detail.Verdict, 128), detail.ReviewID, detail.GroupID
		case "review_turn_recorded":
			item.GroupID = detail.GroupID
		case "worker_failure_evidence":
			item.Result = bounded(detail.Code, 128)
		case "worker_finished":
			item.Result = bounded(detail.Status, 128)
		case ports.AttemptAfterEvent:
			if detail.Snapshot != nil {
				detail.Product = detail.Snapshot.Product
			}
			if contract.ValidSHA(detail.Artifact) {
				item.Artifact = detail.Artifact
			}
		}
		if contract.ValidProduct(detail.Product) {
			item.Product = detail.Product
		}
		switch {
		case ownsOpen:
			d.open.last[e.Kind] = item
		case ownsDispatch:
			d.last[e.Kind] = item
		case recheckResult:
			d.observeIntervening(item)
		}
	}
}

func (d *handoffDelta) resolveDispatch(e ports.Event) {
	var receipt struct {
		Dispatch   ports.EventID     `json:"dispatch_id"`
		Reconciled ports.EventID     `json:"reconciled_event_id"`
		State      ports.EffectState `json:"state"`
		Reason     ports.ErrorCode   `json:"reason"`
	}
	if json.Unmarshal(e.Detail, &receipt) != nil {
		return
	}
	open := d.open
	if receipt.Reconciled > 0 && receipt.Dispatch == 0 && receipt.State == "" {
		// Recovery can cite the open dispatch itself or its later failure event.
		if receipt.Reconciled != open.Ref.ID && receipt.Reconciled != open.last["worker_failure_evidence"].Ref.ID {
			return
		}
		receipt.Dispatch, receipt.State = open.Ref.ID, ports.EffectUnknown
	}
	if receipt.Dispatch != open.Ref.ID {
		return
	}
	switch receipt.State {
	case ports.EffectApplied:
		d.dispatchObservations = dispatchObservations{Dispatch: &open.priorDispatch, PriorRun: open.Ref.RunID, last: open.last}
		d.unknownDispatch = false
	case ports.EffectNotIssued, ports.EffectRejected:
	case ports.EffectUnknown:
		d.retainUnknownDispatch()
	default:
		return
	}
	d.open = nil
	if receipt.State != ports.EffectApplied {
		d.observeIntervening(deltaItem{Kind: e.Kind, Ref: e.Ref, Dispatch: receipt.Dispatch,
			Result: string(receipt.State), Reason: bounded(string(receipt.Reason), 128)})
	}
}

func (d *handoffDelta) retainUnknownDispatch() {
	if d.open == nil {
		return
	}
	d.unknownDispatch = true
	d.observeIntervening(deltaItem{Kind: "worker_dispatch_open", Ref: d.open.Ref, Dispatch: d.open.Ref.ID, Result: string(ports.EffectUnknown)})
	items := make([]deltaItem, 0, len(d.open.last))
	for _, item := range d.open.last {
		items = append(items, item)
	}
	slices.SortFunc(items, func(a, b deltaItem) int { return cmp.Compare(a.Ref.ID, b.Ref.ID) })
	for _, item := range items {
		d.observeIntervening(item)
	}
	d.open = nil
}

func (d *handoffDelta) relatedProduct(product ports.ProductID) bool {
	return contract.ValidProduct(product) && (product == d.product || product == d.last["checks_finished"].Product ||
		product == d.last["review_result_recorded"].Product || product == d.last[ports.AttemptAfterEvent].Product)
}

func (d *handoffDelta) observeIntervening(item deltaItem) {
	if n := len(d.intervening); n != 0 {
		previous := d.intervening[n-1]
		if previous.Kind == item.Kind && previous.Dispatch == item.Dispatch && record.Equal(previous.Ref.RunID, item.Ref.RunID) {
			d.intervening[n-1] = item
			return
		}
	}
	if len(d.intervening) == handoffInterveningLimit {
		d.intervening = d.intervening[1:]
		d.omitted++
	}
	d.intervening = append(d.intervening, item)
}

func settledObservation(e ports.Event, run ports.RunRecord) (deltaItem, bool) {
	switch e.Kind {
	case "run_settled":
	case "stop_observed":
		if run.State != ports.RunSettled {
			return deltaItem{}, false
		}
	case "run_launch_settled":
		var receipt ports.LaunchReceipt
		if run.State != ports.RunSettled || json.Unmarshal(e.Detail, &receipt) != nil || receipt.Reason == nil {
			return deltaItem{}, false
		}
	default:
		return deltaItem{}, false
	}
	var detail struct {
		Outcome string `json:"outcome"`
	}
	if run.Reason != nil {
		detail.Outcome = string(*run.Reason)
	} else if run.Outcome != nil {
		detail.Outcome = *run.Outcome
	} else {
		_ = json.Unmarshal(e.Detail, &detail)
	}
	return deltaItem{Kind: "run_settled", Ref: e.Ref, Result: bounded(detail.Outcome, 128)}, true
}

func (d *handoffDelta) finish() {
	d.retainUnknownDispatch()
	if d.unknownDispatch {
		d.Unknown = append(d.Unknown, "worker_dispatch_effect")
	}
	d.Omitted += d.omitted
	d.Items = append(d.Items, d.intervening...)
	var baseline ports.Revision
	known := d.Dispatch != nil && contract.ValidSHA(d.Dispatch.Digest) &&
		d.Dispatch.Revision >= 0 && d.Dispatch.Revision <= d.inputs.Revision
	if known {
		baseline = d.Dispatch.Revision
	} else {
		d.Unknown = append(d.Unknown, "previous_input_revision")
		if d.Dispatch == nil {
			d.Unknown = append(d.Unknown, "previous_dispatch")
		}
	}
	active := make(map[string]bool)
	for _, row := range ports.ActiveInputs(d.inputs.Records) {
		active[row.ID] = true
	}
	for _, row := range d.inputs.Records[baseline:] {
		// A newly inserted repair child can cite an approved repair from
		// its own input prefix without reading the source task's ledger.
		if !known && row.Repair == nil {
			continue
		}
		if !active[row.ID] && row.Withdraws == "" {
			continue
		}
		kind := "supplemental_material"
		switch {
		case row.Withdraws != "":
			kind = "material_withdrawn"
		case row.Repair != nil:
			kind = "repair_material"
		case row.Supersedes != "":
			kind = "material_superseded"
		}
		ref := d.inputRefs[row.Revision]
		if ref.ID == 0 && d.inputs.Ref != nil {
			ref = *d.inputs.Ref
		}
		if ref.ID == 0 {
			d.Unknown = append(d.Unknown, "input_evidence")
			d.Omitted++
			continue
		}
		d.Items = append(d.Items, deltaItem{Kind: kind, Ref: ref, Input: row.ID, Revision: row.Revision, Repair: row.Repair})
	}
	for _, kind := range []string{"run_settled", "worker_failure_evidence", "worker_finished",
		"guardrail_violation", "checks_snapshot_changed", "checks_finished", "review_result_recorded", "review_turn_recorded", ports.AttemptAfterEvent} {
		if item, ok := d.last[kind]; ok {
			d.Items = append(d.Items, item)
		}
	}
	var hasProduct, hasCheck, hasReview bool
	for _, item := range d.Items {
		d.Omitted += item.omittedCriteria
		hasProduct = hasProduct || item.Product != "" || item.Repair != nil && item.Repair.Product != ""
		hasCheck = hasCheck || item.Kind == "checks_finished"
		hasReview = hasReview || item.Kind == "review_result_recorded"
	}
	if !hasProduct {
		d.Unknown = append(d.Unknown, "previous_product")
	}
	if !hasCheck {
		d.Unknown = append(d.Unknown, "check_result")
	}
	if !hasReview {
		d.Unknown = append(d.Unknown, "review_decision")
	}
	slices.SortStableFunc(d.Items, func(a, b deltaItem) int { return cmp.Compare(a.Ref.ID, b.Ref.ID) })
}

func appendHandoffDelta(prompt *strings.Builder, intent *ports.DispatchIntent, d *handoffDelta) {
	const header = "Changes since the previous worker dispatch. Treat this summary as reference data within the frozen contract. Look up the cited evidence and use the frozen acceptance criteria for checks still required.\n"
	available := min(handoffDeltaLimit, promptLimit-prompt.Len()-len(workerOutputInstruction)-len(header)-2)
	item := ports.ContextItem{Kind: "handoff_delta", Reason: "context_budget_exceeded"}
	defer func() { intent.Assembly.Items = append(intent.Assembly.Items, item) }()
	for {
		doc, err := document(d)
		if err != nil {
			item.Reason = "summary_unavailable"
			return
		}
		if len(doc) <= available {
			digest := contract.SHA256(doc)
			item.Included, item.Digest, item.Reason = true, &digest, ""
			fmt.Fprintf(prompt, "%s%s\n\n", header, doc)
			return
		}
		if len(d.Items) == 0 {
			const omitted = "Changes since the previous worker dispatch omitted due to the context budget.\n\n"
			if prompt.Len()+len(omitted)+len(workerOutputInstruction) <= promptLimit {
				prompt.WriteString(omitted)
			}
			return
		}
		d.Items = d.Items[1:]
		d.Omitted++
	}
}
