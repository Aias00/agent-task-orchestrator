package budget

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

//go:embed successor_budget.sql
var SuccessorBudgetDDL string

func ClusterBudgetSQL(query string) string {
	query = strings.ReplaceAll(query, "budget_", "ato_cluster.budget_")
	var sql strings.Builder
	for n, part := range strings.Split(query, "?") {
		if n > 0 {
			fmt.Fprintf(&sql, "$%d", n)
		}
		sql.WriteString(part)
	}
	return sql.String()
}

type BudgetQuery struct {
	Instance ports.InstanceID
	Cluster  ports.ClusterID
	Workflow *bool
	Exec     func(string, ...any) (int64, error)
	Row      func(string, ...any) interface{ Scan(...any) error }
	// SQLite obtains the write lock at BEGIN IMMEDIATE. PG locks the
	// existing group before reading a receipt or any available dimension.
	Lock string
}

func (q BudgetQuery) change(query string, args ...any) error {
	n, err := q.Exec(query, args...)
	if err != nil {
		return err
	}
	if n != 1 {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

type BudgetLedger struct {
	Run func(context.Context, bool, func(BudgetQuery) error) error
}

var _ ports.BudgetAuthority = BudgetLedger{}

// BudgetTx can also be opened on an existing authority transaction. Returning
// an error aborts both business effects and ledger changes in that transaction.
type BudgetTx struct {
	importing bool
	BudgetQuery
	task.BudgetState
	key         ports.SHA256
	pending     *pendingGrant
	current     ports.BudgetRun
	closed      ports.BudgetRun
	watermark   ports.EventID
	repair      *repairGrant
	lastChange  *reviewChange
	activeRound ports.SHA256
}

type budgetRecord struct {
	Snapshot    ports.BudgetSnapshot
	Pending     *pendingGrant
	Current     ports.BudgetRun
	Closed      ports.BudgetRun
	Watermark   ports.EventID
	Repair      *repairGrant
	LastChange  *reviewChange
	ActiveRound ports.SHA256
}

func (b *BudgetTx) encode() (string, error) {
	return record.JSON(budgetRecord{b.BudgetSnapshot, b.pending, b.current, b.closed, b.watermark, b.repair, b.lastChange, b.activeRound})
}

func bindingKey(l ports.ExecutionLocation) (ports.SHA256, error) {
	if !task.ValidExecutionLocation(l) {
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	// Local IDs and instance changes must not create a second membership.
	authority := string(l.Site.Instance)
	if l.Site.Authority == ports.ClusterAuthority {
		authority = string(l.Site.Node.Cluster)
	}
	return task.EvidenceDigest("budget_binding/v1", []any{l.Site.Authority, authority, l.Key})
}

func (q BudgetQuery) checkAuthority(location ports.ExecutionLocation) error {
	if q.Cluster != "" {
		if location.Site.Authority == ports.ClusterAuthority && location.Site.Node.Cluster == q.Cluster {
			return nil
		}
	} else if q.Workflow != nil && location.Site.Authority == ports.LocalAuthority && *q.Workflow == (location.Key.Parent != "") && (q.Instance == "" || q.Instance == location.Site.Instance) {
		return nil
	}
	return record.Error(ports.ErrBindingChanged)
}

func (q BudgetQuery) ledger(site ports.ExecutionLocation, lock bool) (*BudgetTx, error) {
	if err := q.checkAuthority(site); err != nil {
		return nil, err
	}
	key, err := bindingKey(site)
	if err != nil {
		return nil, err
	}
	suffix := ""
	if lock {
		suffix = q.Lock
	}
	var group, head ports.SHA256
	var version int64
	var raw string
	err = q.Row(`SELECT group_id,head_key,ledger_version,snapshot FROM budget_group
        WHERE group_id=(SELECT group_id FROM budget_member WHERE binding_key=?)`+suffix, key).Scan(&group, &head, &version, &raw)
	if err != nil {
		return nil, err
	}
	r, err := record.Decode[budgetRecord](raw)
	if err != nil || r.Snapshot.Group != group || r.Snapshot.Version != version || r.Snapshot.Open < 0 || r.Snapshot.Uncertain < 0 || r.Snapshot.Uncertain > r.Snapshot.Open ||
		!contract.ValidSHA(r.Snapshot.Cursor) || !task.ValidBudgetHead(r.Snapshot.Head) {
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	// Old executions can replay exact receipts but cannot spend against a
	// different head. Validate the full original binding on both paths.
	var location string
	if err = q.Row("SELECT location FROM budget_member WHERE binding_key=? AND group_id=?", key, group).Scan(&location); err != nil {
		return nil, err
	}
	bound, err := record.Decode[ports.ExecutionLocation](location)
	if err != nil || bound != site {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	if actual, err := bindingKey(r.Snapshot.Head.Location); err != nil || actual != head {
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	return &BudgetTx{BudgetQuery: q, BudgetState: task.BudgetState{BudgetSnapshot: r.Snapshot, Issues: make(map[ports.VerificationIssueKey]ports.VerificationLedgerIssue)},
		key: key, pending: r.Pending, current: r.Current, closed: r.Closed, watermark: r.Watermark, repair: r.Repair, lastChange: r.LastChange, activeRound: r.ActiveRound}, nil
}

// LocalHead is called under the admission writer lock. A previous member
// still has a row and cannot take the legacy preparation path.
func (q BudgetQuery) LocalHead(id ports.TaskID) (*ports.BudgetSnapshot, error) {
	var raw string
	err := q.Row("SELECT location FROM budget_member WHERE task_id=? ORDER BY generation DESC LIMIT 1", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	loc, err := record.Decode[ports.ExecutionLocation](raw)
	if err != nil {
		return nil, err
	}
	b, err := q.ledger(loc, true)
	if err != nil {
		return nil, err
	}
	if b.Head.Location != loc || loc.Local != id {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	return &b.BudgetSnapshot, nil
}

// ClosedExecution resolves decisions that arrive after historical import,
// before the first new run has a delivery journal of its own.
func (q BudgetQuery) ClosedExecution(head ports.BudgetHead, run ports.RunID) (ports.BudgetRun, error) {
	b, err := q.ledger(head.Location, true)
	if err != nil {
		return ports.BudgetRun{}, err
	}
	if b.Head != head || b.current.Run != "" || b.closed.Run != run || b.closed.Head != head {
		return ports.BudgetRun{}, record.Error(ports.ErrBindingChanged)
	}
	return b.closed, nil
}

func (q BudgetQuery) LiveBudget(run ports.BudgetRun) (ports.BudgetSnapshot, error) {
	b, err := q.ledger(run.Head.Location, true)
	if err != nil {
		return ports.BudgetSnapshot{}, err
	}
	if err = b.checkRun(run); err != nil {
		return ports.BudgetSnapshot{}, err
	}
	return b.BudgetSnapshot, nil
}

func (s BudgetLedger) ReadBudget(ctx context.Context, location ports.ExecutionLocation) (out ports.BudgetSnapshot, err error) {
	err = s.Run(ctx, false, func(q BudgetQuery) error {
		b, err := q.ledger(location, false)
		if err != nil {
			return err
		}
		out = b.BudgetSnapshot
		return nil
	})
	return
}

func issueQualifier(k ports.VerificationIssueKey) (ports.SHA256, error) {
	if k.Criterion == "" || !contract.ValidSHA(k.Fingerprint) {
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	return contract.Digest([]any{k.Criterion, k.Fingerprint})
}

func (b *BudgetTx) loadIssue(k ports.VerificationIssueKey) error {
	qualifier, err := issueQualifier(k)
	if err != nil {
		return err
	}
	var raw string
	err = b.Row(`SELECT detail FROM budget_issue WHERE group_id=? AND qualifier=?`, b.Group, qualifier).Scan(&raw)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return err
	}
	var events, debits, dimensions, consumed int
	err = b.Row(`SELECT (SELECT count(*) FROM budget_event WHERE group_id=? AND dimension='fingerprint' AND qualifier=?),
		(SELECT coalesce(sum(delta),0) FROM budget_event WHERE group_id=? AND dimension='fingerprint' AND qualifier=? AND state='settled' AND units=1),
		(SELECT count(*) FROM budget_dimension WHERE group_id=? AND dimension='fingerprint' AND qualifier=?),
		(SELECT coalesce(sum(consumed),0) FROM budget_dimension WHERE group_id=? AND dimension='fingerprint' AND qualifier=? AND series=? AND reserved=0)`,
		b.Group, qualifier, b.Group, qualifier, b.Group, qualifier, b.Group, qualifier, b.Group).Scan(&events, &debits, &dimensions, &consumed)
	if err != nil {
		return err
	}
	if events != debits || debits != consumed || dimensions != min(1, debits) || missing && events > 0 {
		return record.Error(ports.ErrStateCorrupt)
	}
	var rechecks int
	if err = b.Row("SELECT count(*) FROM budget_recheck WHERE group_id=? AND qualifier=?", b.Group, qualifier).Scan(&rechecks); err != nil {
		return err
	}
	if missing {
		if rechecks != 0 {
			return record.Error(ports.ErrStateCorrupt)
		}
		return nil
	}
	v, err := record.Decode[ports.VerificationLedgerIssue](raw)
	if err != nil || v.VerificationIssueKey != k || v.AutoReworks != debits || v.EnvironmentRechecks != rechecks {
		return record.Error(ports.ErrStateCorrupt)
	}
	b.Issues[k] = v
	return nil
}

func (q BudgetQuery) issueHistory(loc ports.ExecutionLocation, k ports.VerificationIssueKey, lock bool) (ports.VerificationLedgerIssue, error) {
	var zero ports.VerificationLedgerIssue
	b, err := q.ledger(loc, lock)
	if err != nil {
		return zero, err
	}
	if err = b.loadIssue(k); err != nil {
		return zero, err
	}
	return b.Issues[k], nil
}

func (q BudgetQuery) IssueHistory(loc ports.ExecutionLocation, k ports.VerificationIssueKey) (ports.VerificationLedgerIssue, error) {
	return q.issueHistory(loc, k, true)
}

func (s BudgetLedger) BudgetIssueUsage(ctx context.Context, location ports.ExecutionLocation, k ports.VerificationIssueKey) (out ports.VerificationLedgerIssue, err error) {
	err = s.Run(ctx, false, func(q BudgetQuery) error {
		var readErr error
		out, readErr = q.issueHistory(location, k, false)
		return readErr
	})
	return
}

// IssuedBudgetPermit checks the actual action, not just the existence of
// some in-flight action. It deliberately reads the current phase instead
// of replaying the original issue receipt after a later settlement.
func (s BudgetLedger) IssuedBudgetPermit(ctx context.Context, run ports.BudgetRun, id ports.SHA256) (bool, error) {
	var issued bool
	err := s.Run(ctx, false, func(q BudgetQuery) error {
		var err error
		issued, err = q.IssuedBudgetPermit(run, id)
		return err
	})
	return issued && err == nil, err
}

func (q BudgetQuery) IssuedBudgetPermit(run ports.BudgetRun, id ports.SHA256) (bool, error) {
	if !task.BudgetRunValid(run) || !contract.ValidSHA(id) {
		return false, rejectBudget()
	}
	b, err := q.ledger(run.Head.Location, false)
	if err != nil {
		return false, err
	}
	if b.Head != run.Head || b.current != run || b.Open < 1 || b.Uncertain != 0 {
		return false, nil
	}
	a, phase, _, err := b.action(id)
	if err != nil {
		return false, err
	}
	if phase == "reserved" {
		return false, record.Error(ports.ErrBusy)
	}
	return phase == "issued" && a.Run == run, nil
}

func (s BudgetLedger) ApplyBudgetEvent(ctx context.Context, e ports.BudgetEvent) (out ports.BudgetDecision, err error) {
	err = s.Run(ctx, true, func(q BudgetQuery) error {
		var applyErr error
		out, applyErr = q.ApplyBudgetEvent(e)
		return applyErr
	})
	if err != nil {
		return ports.BudgetDecision{}, err
	}
	return
}

// ApplyBudgetEvent is the common group-locked write boundary, also usable by
// a local receipt writer or by a graph transaction that advances several heads.
func (q BudgetQuery) ApplyBudgetEvent(e ports.BudgetEvent) (ports.BudgetDecision, error) {
	// An ordinary graph rebuild may only rebind an identical execution
	// contract. Role changes are admitted exclusively by FreezeTransfer.
	if e.Step == ports.BudgetAdvance && (e.Next == nil || e.Next.Contract != e.Run.Head.Contract) {
		return ports.BudgetDecision{}, rejectBudget()
	}
	b, err := q.ledger(e.Run.Head.Location, true)
	if err != nil {
		return ports.BudgetDecision{}, err
	}
	if e.Step == ports.BudgetAdvance && b.Policy.Reviewer != e.NextReviewer {
		return ports.BudgetDecision{}, rejectBudget()
	}
	return b.apply(e)
}

func (b *BudgetTx) addMember(loc ports.ExecutionLocation, predecessor any) error {
	k := loc.Key
	key, err := bindingKey(loc)
	if err != nil {
		return err
	}
	doc, err := record.JSON(loc)
	if err != nil {
		return err
	}
	if err = b.change(`INSERT INTO budget_member(binding_key,group_id,predecessor,task_id,parent_id,child_key,generation,location)
        VALUES(?,?,?,?,?,?,?,?)`, key, b.Group, predecessor, k.Task, k.Parent, k.Child, k.Generation, doc); err != nil {
		return err
	}
	b.key = key
	return nil
}

func (s BudgetLedger) SeedBudget(ctx context.Context, history ports.BudgetHistory) (out ports.BudgetSnapshot, err error) {
	err = s.Run(ctx, true, func(q BudgetQuery) error {
		var seedErr error
		out, seedErr = q.SeedBudget(history)
		return seedErr
	})
	if err != nil {
		return ports.BudgetSnapshot{}, err
	}
	return
}

// SeedBudget imports the sealed events using the exact same classifier and
// constraints as live admissions. No externally supplied counters are accepted.
func (q BudgetQuery) SeedBudget(h ports.BudgetHistory) (ports.BudgetSnapshot, error) {
	var zero ports.BudgetSnapshot
	if err := q.checkAuthority(h.Source.Location); err != nil {
		return zero, err
	}
	if err := task.CheckBudgetHistory(h); err != nil {
		return zero, err
	}
	snap, err := task.BudgetOrigin(h.Source, h.Policy)
	if err != nil {
		return zero, err
	}
	snap.Cursor = h.Digest
	b := BudgetTx{BudgetQuery: q, BudgetState: task.BudgetState{BudgetSnapshot: snap, Issues: make(map[ports.VerificationIssueKey]ports.VerificationLedgerIssue)}}
	key, err := bindingKey(h.Source.Location)
	if err != nil {
		return zero, err
	}
	raw, err := record.JSON(h)
	if err != nil {
		return zero, err
	}
	snapshot, err := b.encode()
	if err != nil {
		return zero, err
	}
	n, err := q.Exec(`INSERT INTO budget_group(group_id,logical_key,head_key,ledger_version,source_cursor,history_sha,snapshot,history)
        VALUES(?,?,?,0,?,?,?,?) ON CONFLICT(group_id) DO NOTHING`, snap.Group, snap.Group, key, h.Digest, h.Digest, snapshot, raw)
	if err != nil {
		return zero, err
	}
	if n == 0 {
		prior, err := q.ledger(h.Source.Location, true)
		if err != nil {
			return zero, err
		}
		var seed string
		if err = q.Row("SELECT history_sha FROM budget_group WHERE group_id=?", snap.Group).Scan(&seed); err != nil {
			return zero, err
		}
		if seed != string(h.Digest) || prior.Group != snap.Group {
			return zero, record.Error(ports.ErrRequestConflict)
		}
		return prior.BudgetSnapshot, nil
	}
	if err = b.addMember(h.Source.Location, nil); err != nil {
		return zero, err
	}
	b.importing = true
	for _, run := range h.Runs {
		// Replay the actual archived slots before enabling the new binding.
		// Numeric windows, fingerprint usage and grants stay on the group.
		b.Policy = h.Policy
		if run.Prior != nil {
			b.Policy.Reviewer, b.Policy.SingleFormat = run.Prior.Reviewer, run.Prior.SingleFormat
		}
		for _, event := range run.Events {
			before := b.Version
			if _, err = b.apply(event); err != nil {
				return zero, err
			}
			if b.Version != before+1 {
				return zero, record.Error(ports.ErrInvalidEvidence)
			}
		}
		if b.Open != 0 || b.Execution.Reserved+b.Verification.Reserved+b.Review.Reserved != 0 {
			return zero, record.Error(ports.ErrExecutionUnknown)
		}
	}
	b.Policy = h.Policy
	// A sealed import proves that the last execution has already ended.
	b.closed, b.current = b.current, ports.BudgetRun{}
	b.repair = nil
	b.watermark = max(b.watermark, h.Runs[len(h.Runs)-1].Settled)
	closed, err := b.encode()
	if err != nil {
		return zero, err
	}
	if err = b.change("UPDATE budget_group SET snapshot=? WHERE group_id=? AND ledger_version=?", closed, b.Group, b.Version); err != nil {
		return zero, err
	}
	return b.BudgetSnapshot, nil
}

func (b *BudgetTx) requestKey(e ports.BudgetEvent) (ports.SHA256, error) {
	var id any
	switch e.Step {
	case ports.BudgetPrepare, ports.BudgetClose:
		id = e.Run.Run
	case ports.BudgetNewReview, ports.BudgetRecheck:
		id = e.Receipt
	case ports.BudgetApprove:
		if e.Grant == nil {
			return "", record.Error(ports.ErrInvalidEvidence)
		}
		id = e.Grant.Question
	case ports.BudgetAdvance:
		id = e.Run.Head
	case ports.BudgetReserve:
		id = []any{e.Run.Run, e.Action.Intent}
	case ports.BudgetIssue, ports.BudgetUnknown, ports.BudgetSettle:
		if !contract.ValidSHA(e.Permit) {
			return "", record.Error(ports.ErrInvalidEvidence)
		}
		id = e.Permit
	default:
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	return task.EvidenceDigest("budget_receipt/v1", []any{b.Group, b.key, e.Step, id})
}

func (b *BudgetTx) apply(e ports.BudgetEvent) (ports.BudgetDecision, error) {
	return b.applyEvent(e, false)
}

// Only GraphBudgets can finalize a template with a newly integrated base.
// Ordinary ledger requests may never change a contract in place.
func (b *BudgetTx) applyEvent(e ports.BudgetEvent, bindBase bool) (ports.BudgetDecision, error) {
	var d ports.BudgetDecision
	key, err := b.requestKey(e)
	if err != nil {
		return d, err
	}
	digest, err := task.EvidenceDigest("budget_request/v1", e)
	if err != nil {
		return d, err
	}
	var prior, decision string
	err = b.Row("SELECT request_sha,decision FROM budget_receipt WHERE receipt_key=?", key).Scan(&prior, &decision)
	if err == nil {
		if prior != string(digest) {
			return d, record.Error(ports.ErrRequestConflict)
		}
		return record.Decode[ports.BudgetDecision](decision)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	if e.Run.Head != b.Head {
		return d, record.Error(ports.ErrBindingChanged)
	}
	if !task.BudgetEventValid(e) {
		return d, record.Error(ports.ErrInvalidEvidence)
	}
	before := b.Version
	b.Version++
	switch e.Step {
	case ports.BudgetPrepare:
		err = b.prepare(e, key, &d)
	case ports.BudgetClose:
		if err = b.checkRun(e.Run); err == nil {
			if b.Open != 0 || b.Uncertain != 0 || e.Receipt <= b.watermark {
				return d, record.Error(ports.ErrBusy)
			}
			b.closed, b.current = b.current, ports.BudgetRun{}
			b.repair = nil
			d.Phase = "closed"
		}
	case ports.BudgetRecheck:
		err = b.observeRecheck(e)
	case ports.BudgetNewReview:
		if (!b.importing && (e.Run != b.closed || b.current.Run != "" || e.Receipt <= b.watermark)) || b.Open != 0 || b.pending != nil {
			return d, rejectBudget()
		}
		b.Review = ports.BudgetWindow{Limit: b.Policy.ReviewLimit, Total: b.Review.Total, Series: e.Evidence}
		b.lastChange = nil
		err = b.storeWindow("review", "", b.Review, key)
	case ports.BudgetApprove:
		err = b.approve(e)
	case ports.BudgetAdvance:
		if bindBase {
			if e.Next == nil || e.Next.Location != b.Head.Location || e.Next.Fence != b.Head.Fence+1 || e.NextReviewer != b.Policy.Reviewer || b.Head.Location.Key.Parent == "" || !task.ValidBudgetHead(*e.Next) {
				return d, rejectBudget()
			}
			b.Head = *e.Next
		} else {
			err = b.advance(e)
		}
	case ports.BudgetReserve:
		err = b.reserve(e, &d)
	default:
		err = b.transition(e, digest, &d)
	}
	if err != nil {
		return ports.BudgetDecision{}, err
	}
	if e.Step != ports.BudgetAdvance {
		b.watermark = max(b.watermark, e.Receipt)
	}
	b.Cursor, err = contract.Digest([]any{"budget_cursor/v1", b.Cursor, key, digest, b.Version})
	if err != nil {
		return d, err
	}
	d.BudgetSnapshot, d.Run, d.RequestSHA = b.BudgetSnapshot, e.Run, digest
	out, err := record.JSON(d)
	if err != nil {
		return d, err
	}
	data, err := record.JSON(e)
	if err != nil {
		return d, err
	}
	doc, err := b.encode()
	if err != nil {
		return d, err
	}
	if err = b.change(`INSERT INTO budget_receipt(group_id,version,receipt_key,request_sha,evidence,decision)
        VALUES(?,?,?,?,?,?)`, b.Group, b.Version, key, digest, data, out); err != nil {
		return d, err
	}
	err = b.change(`UPDATE budget_group SET head_key=?,ledger_version=?,source_cursor=?,snapshot=?
        WHERE group_id=? AND ledger_version=?`, b.key, b.Version, b.Cursor, doc, b.Group, before)
	return d, err
}

func (b *BudgetTx) advance(e ports.BudgetEvent) error {
	if e.Next == nil || !task.BudgetSuccessor(b.Head, *e.Next) || e.Run != (ports.BudgetRun{Head: b.Head}) ||
		b.Open != 0 || b.Execution.Reserved+b.Verification.Reserved+b.Review.Reserved != 0 || b.activeRound != "" {
		return record.Error(ports.ErrBindingChanged)
	}
	if b.Policy.Reviewer != "" && !contract.ValidSHA(e.NextReviewer) || b.Policy.Reviewer == "" && e.NextReviewer != "" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if err := b.checkAuthority(e.Next.Location); err != nil {
		return err
	}
	if err := b.addMember(e.Next.Location, b.key); err != nil {
		return err
	}
	b.Head = *e.Next
	b.Policy.Reviewer = e.NextReviewer
	b.current, b.closed = ports.BudgetRun{}, ports.BudgetRun{}
	b.watermark = 0
	b.repair = nil
	return nil
}

func (b *BudgetTx) checkRun(r ports.BudgetRun) error {
	if !task.BudgetRunValid(r) || r != b.current {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

// observeRecheck advances the original issue even if the source worker
// product belongs to an earlier execution. This is an observation only.
func (b *BudgetTx) observeRecheck(e ports.BudgetEvent) error {
	if err := b.checkRun(e.Run); err != nil {
		return err
	}
	r := e.Recheck
	if r == nil || e.Run.Kind != ports.RunRecheck || !e.Run.VerificationOnly || b.Open != 0 || r.Product == "" || len(r.Issues) == 0 {
		return rejectBudget()
	}
	for _, key := range r.Issues {
		if err := b.loadIssue(key); err != nil {
			return err
		}
		v, ok := b.Issues[key]
		if !ok || v.Attribution != ports.VerificationHostEnvironment || v.Event != r.FailureEvent || v.Product != r.Product {
			return rejectBudget()
		}
		q, err := issueQualifier(key)
		if err != nil {
			return err
		}
		if err = b.change("INSERT INTO budget_recheck(group_id,binding_key,qualifier,source_event,observation,proof) VALUES(?,?,?,?,?,?)",
			b.Group, b.key, q, r.FailureEvent, e.Receipt, e.Evidence); err != nil {
			return err
		}
		v.EnvironmentRechecks++
		b.Issues[key] = v
		raw, err := record.JSON(v)
		if err != nil {
			return err
		}
		if err = b.change("UPDATE budget_issue SET detail=? WHERE group_id=? AND qualifier=?", raw, b.Group, q); err != nil {
			return err
		}
	}
	return nil
}
