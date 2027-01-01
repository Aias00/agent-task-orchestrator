package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// TakeoverRead is the execution-side portion of a source, before graph,
// placement, authorization, identity and budget witnesses are joined. The
// display history in StallSnapshot may be bounded; the evidence watermarks
// below always cover the entire producer ledger.
type TakeoverRead struct {
	Snapshot  StallSnapshot
	Task      ports.TaskRecord
	Evidence  task.TakeoverEvidence
	Inventory []ports.Participation
	selected  *task.SourceRef
	leaf      string
}

func (s *Local) ReadTakeoverSource(ctx context.Context, target ports.TaskBinding) (out TakeoverRead, err error) {
	return s.ReadPlacedTakeoverSource(ctx, target, ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: s.instance})
}

// ReadPlacedTakeoverSource takes the current placement from the trusted host.
// The node registration and SQLite evidence producer have independent IDs.
func (s *Local) ReadPlacedTakeoverSource(ctx context.Context, target ports.TaskBinding, placement ports.ExecutionSite) (TakeoverRead, error) {
	return s.readTakeoverSource(ctx, target, placement, nil)
}

// HandoffAccess reads the source afresh for every field. Policy is the host's
// current evidence grant and redaction service. It must authorize the exact
// source, destination, subject and slot before returning a redacted projection.
type HandoffAccess struct {
	Store     *Local
	Origin    ports.TaskBinding
	Placement ports.ExecutionSite
	Policy    func(context.Context, ports.ExecutionLocation, ports.RoleGrant, task.HandoffSelection, string) (ports.SHA256, string, error)
}

func (r HandoffAccess) AuthorizedLeaf(ctx context.Context, target ports.ExecutionLocation, recipient ports.RoleGrant, sel task.HandoffSelection) (ports.SHA256, ports.SHA256, string, error) {
	ref := sel.Ref
	if r.Store == nil || r.Policy == nil || !task.ExecutionSuccessor(ref.Source, target) || recipient.Site != target.Site ||
		recipient.Recipient() != sel.Recipient || recipient.Role != sel.Role || sel.ApprovedBy == "" || ref.Redaction != 1 {
		return "", "", "", record.Error(ports.ErrForbidden)
	}
	current, permission, projection, err := r.projectLeaf(ctx, target, recipient, sel)
	if err != nil {
		return "", "", "", err
	}
	if permission != sel.Permission || contract.SHA256([]byte(projection)) != sel.Projection {
		return "", "", "", record.Error(ports.ErrForbidden)
	}
	return current, permission, projection, nil
}

// ProjectLeaf obtains a sanitized candidate before the recipient-specific
// hash is known. It never returns raw input outside the supplied policy.
func (r HandoffAccess) ProjectLeaf(ctx context.Context, recipient ports.RoleGrant, sel task.HandoffSelection) (ports.SHA256, ports.SHA256, string, error) {
	return r.projectLeaf(ctx, sel.Ref.Source, recipient, sel)
}
func (r HandoffAccess) projectLeaf(ctx context.Context, target ports.ExecutionLocation, recipient ports.RoleGrant, sel task.HandoffSelection) (ports.SHA256, ports.SHA256, string, error) {
	ref := sel.Ref
	if r.Store == nil || r.Policy == nil || recipient.Recipient() != sel.Recipient || recipient.Role != sel.Role || ref.Redaction != 1 {
		return "", "", "", record.Error(ports.ErrForbidden)
	}
	placement := r.Placement
	if placement == (ports.ExecutionSite{}) && r.Origin.Node == nil {
		placement = ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: r.Store.instance}
	}
	var src TakeoverRead
	var err error
	if ref.Source.Key.Parent != "" && target != ref.Source {
		src, err = r.Store.archivedMemberLeaf(ctx, r.Origin, placement, target, ref)
	} else {
		src, err = r.Store.readTakeoverSource(ctx, r.Origin, placement, &ref)
	}
	if err != nil {
		return "", "", "", err
	}
	if src.Evidence.Location != ref.Source || src.leaf == "" || !slices.Contains(src.Evidence.References, ref) {
		return "", "", "", record.Error(ports.ErrBindingChanged)
	}
	grant, projection, err := r.Policy(ctx, target, recipient, sel, src.leaf)
	if err != nil {
		return "", "", "", err
	}
	if projection == "" {
		return "", "", "", record.Error(ports.ErrForbidden)
	}
	return ref.Content, grant, projection, nil
}

// Inventory contains references only. During a delivery read, keep one
// explicitly selected scalar in memory, never the containing event or batch.
func (out *TakeoverRead) offer(ref task.SourceRef, kind, field, leaf string) error {
	if leaf == "" {
		return nil
	}
	ref.Kind, ref.Field = kind, field
	var err error
	ref.Content, err = task.EvidenceDigest("takeover_leaf/v1", []any{ref.Run, ref.Attempt, ref.Event, kind, field, leaf})
	if err != nil {
		return err
	}
	out.Evidence.References = append(out.Evidence.References, ref)
	if out.selected != nil && out.selected.Run == ref.Run && out.selected.Event == ref.Event && out.selected.Field == ref.Field && out.selected.Kind == ref.Kind {
		out.leaf = leaf
	}
	return nil
}

func (s *Local) readTakeoverSource(ctx context.Context, target ports.TaskBinding, placement ports.ExecutionSite, selected *task.SourceRef) (out TakeoverRead, err error) {
	out.selected = selected
	key, err := task.ExecutionLocation(target, s.instance)
	if err != nil {
		return out, err
	}
	local := target
	local.ID = key.Local
	if key.Site.Authority == ports.ClusterAuthority {
		ptr := local.ID
		local.LocalTaskID = &ptr
	}
	if placement != key.Site {
		return out, record.Error(ports.ErrBindingChanged)
	}
	snap, err := s.ReadStallSnapshot(ctx, local, nil)
	if err != nil {
		return out, err
	}
	out.Snapshot = snap
	err = s.read(ctx, func(tx *sql.Tx) error {
		return s.bindTakeoverRead(ctx, tx, local, target, key, &out)
	})
	if err != nil {
		return TakeoverRead{}, err
	}
	return out, nil
}

// hashTakeoverRows binds private evidence without exposing it as worker input.
// Each query has a deterministic primary-key order and an explicit projection.
// Include the row count and the table domain, also for a proven empty set.
func hashTakeoverRows(ctx context.Context, tx *sql.Tx, id ports.TaskID, domain, statement string) (ports.SHA256, error) {
	rows, err := tx.QueryContext(ctx, statement, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	chain, err := contract.Digest([]any{"takeover_rows/v1", domain, cols})
	if err != nil {
		return "", err
	}
	n := 0
	for rows.Next() {
		fields := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range fields {
			dest[i] = &fields[i]
		}
		if err = rows.Scan(dest...); err != nil {
			return "", err
		}
		n++
		chain, err = task.EvidenceDigest("takeover_row/v1", []any{chain, n, fields})
		if err != nil {
			return "", err
		}
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	return contract.Digest([]any{"takeover_set/v1", domain, n, chain})
}

func (s *Local) readTakeoverVersion(ctx context.Context, tx *sql.Tx, target ports.TaskBinding, out *TakeoverRead) error {
	t, err := s.task(ctx, tx, target.ID)
	if err != nil {
		return err
	}
	v, err := stallVersion(ctx, tx, t)
	if err != nil {
		return err
	}
	snap := out.Snapshot
	r := snap.Execution
	if !reflect.DeepEqual(v, snap.Version) || v.Run == nil || r == nil || r.Binding.RunID != *v.Run ||
		r.State != ports.RunSettled || r.Child != nil || r.FinishedAt == nil || r.Outcome == nil ||
		ports.TaskState(*r.Outcome) != t.Summary.State && t.Summary.State != "stopped" && !provenNoLaunch(*r) || t.Summary.State != "blocked" && t.Summary.State != "stopped" ||
		t.Summary.ForegroundClosure != nil || t.Acceptance != nil || snap.Facts.Uncertainty != "" ||
		snap.Facts.Question != nil && !snap.Facts.Question.Closed {
		return record.Error(ports.ErrBindingChanged)
	}
	if err = s.idle(ctx, tx, t); err != nil {
		return err
	}
	if publicationSendPending(t) {
		return record.Error(ports.ErrBusy)
	}
	// Compare run preparation (including generation) and owner settlement with
	// the first read, rather than taking the visibility of a run as idleness.
	current, err := s.run(ctx, tx, t, r.Binding.RunID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, *r) {
		return record.Error(ports.ErrBindingChanged)
	}
	native, err := watchdogBinding(ctx, tx, t)
	if err != nil {
		return err
	}
	if target.Kind != native.Kind && !(target.Kind == ports.ChildTask && native.ParentID != nil) || target.Repository.Key != native.Repository.Key || target.Repository.Root != native.Repository.Root ||
		target.Kind == ports.ChildTask && (native.ParentID == nil || !record.Equal(native.Generation, target.Generation) ||
			!record.Equal(native.ParentID, target.ParentID) || native.ChildName != target.ChildName ||
			t.Origin.Kind != "child_task") {
		return record.Error(ports.ErrBindingChanged)
	}
	source := target
	if target.Node != nil {
		if target.LocalTaskID == nil || *target.LocalTaskID != target.ID {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	e := &out.Evidence
	e.Location, err = task.ExecutionLocation(source, s.instance)
	if err != nil {
		return err
	}
	out.Task = t.TaskRecord
	e.Binding, e.State, e.Spec = snap.Facts.Binding, t.Summary.State, t.Spec.Digest
	if t.Reviewer != nil {
		e.Reviewer = t.Reviewer.Digest
	}
	version := &e.Version
	version.Revision, version.LastEvent = t.Revision, v.Latest
	version.Run, err = task.EvidenceDigest("run_snapshot/v1", current)
	if err != nil {
		return err
	}
	version.Stage, err = task.EvidenceDigest("run_stage/v1", current.Stage)
	if err != nil {
		return err
	}
	rows, err := inputs(ctx, tx, target.ID)
	if err != nil {
		return err
	}
	e.Materials, err = s.inputSnapshotDigest(rows)
	if err != nil {
		return err
	}
	var snapshot ports.InputSnapshot
	if provenNoLaunch(current) {
		// No executor could have frozen a prefix. Only the empty sequence
		// can be established without relying on a task_input_snapshot row.
		var activity bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=?
            AND kind IN ('runtime_run_owner','worker_dispatch_open','verification_dispatch_open','task_input_snapshot','worker_started'))`, target.ID, current.Binding.RunID).Scan(&activity); err != nil {
			return err
		}
		if activity || len(rows) != 0 {
			return record.Error(ports.ErrInvalidEvidence)
		}
		snapshot.Digest = e.Materials
	} else {
		snapshot, err = s.snapshot(ctx, tx, current.Binding, rows, false)
		if err != nil {
			return err
		}
	}
	if snapshot.Revision != ports.Revision(len(rows)) || snapshot.Digest != e.Materials ||
		e.Binding.InputRevision != nil && *e.Binding.InputRevision != snapshot.Revision ||
		e.Binding.InputDigest != "" && e.Binding.InputDigest != snapshot.Digest {
		return record.Error(ports.ErrInputPending)
	}
	e.Binding.InputRevision, e.Binding.InputDigest = &snapshot.Revision, snapshot.Digest
	out.Snapshot.Facts.Binding = e.Binding
	if e.Binding.Dispatch == 0 {
		out.Snapshot.Facts.Missing = slices.DeleteFunc(out.Snapshot.Facts.Missing, func(g task.StallGap) bool {
			return g.Scope == "binding" && g.Reason == "input_identity_unavailable"
		})
	}
	for _, set := range []struct {
		name, query string
		digest      *ports.SHA256
	}{
		{"events", "SELECT id,run_id,kind,detail_json FROM events WHERE task_id=? ORDER BY id", &version.History},
		{"decisions", "SELECT id,kind,state,answer,answered_at FROM questions WHERE task_id=? ORDER BY id", &version.Decisions},
		{"checks", "SELECT id,run_id,attempt,criterion_id,state,receipt_id,diagnostic_json,product_id FROM checks WHERE task_id=? ORDER BY id", &version.Checks},
		{"reviews", "SELECT id,run_id,round,reviewer_sha256,product_id,verdict,verdict_json FROM reviews WHERE task_id=? ORDER BY id", &version.Reviews},
	} {
		*set.digest, err = hashTakeoverRows(ctx, tx, target.ID, set.name, set.query)
		if err != nil {
			return err
		}
	}
	panel, err := hashTakeoverRows(ctx, tx, target.ID, "panel", `SELECT g.id,g.run_id,g.round,g.config_sha256,g.product_id,g.state,g.verdict_json,
        m.member_id,m.position,m.config_sha256,m.state,m.verdict_json,r.state,r.receipt_json
        FROM review_groups g JOIN review_members m ON m.group_id=g.id LEFT JOIN review_responses r
        ON r.group_id=g.id AND r.member_id=m.member_id WHERE g.task_id=? ORDER BY g.id,m.position`)
	if err != nil {
		return err
	}
	version.Reviews, err = task.EvidenceDigest("takeover_reviews/v1", []any{version.Reviews, panel})
	if err != nil {
		return err
	}
	version.Idle, err = task.EvidenceDigest("execution_idle/v1", []any{s.instance, v, current.State, current.FinishedAt, t.WorktreeState, t.Stop})
	if err != nil {
		return err
	}
	return s.takeoverTail(ctx, tx, t, out)
}

func (s *Local) takeoverTail(ctx context.Context, tx *sql.Tx, t taskRow, out *TakeoverRead) error {
	e := &out.Evidence
	b := e.Binding
	id := t.Summary.Task.ID
	var last ports.EventID
	var err error
	last, err = settlementProof(ctx, tx, *out.Snapshot.Execution, e.State)
	if err != nil {
		return fmt.Errorf("settlement proof: %w", err)
	}
	var dispatch ports.EventID
	var attempt ports.Attempt
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id),0),coalesce(json_extract(detail_json,'$.attempt'),0)
        FROM events WHERE task_id=? AND run_id=? AND kind='worker_dispatch_open'`, id, b.Run).Scan(&dispatch, &attempt); err != nil {
		return err
	}
	if dispatch > 0 && provenNoLaunch(*out.Snapshot.Execution) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if dispatch > last || b.Dispatch != dispatch || dispatch > 0 && b.Attempt != attempt {
		return record.Error(ports.ErrBindingChanged)
	}
	if dispatch == 0 {
		e.NoDispatchProof = last
	}
	var producer ports.RunID
	if t.Product != nil && t.Product.ID == b.Product {
		p := t.Product
		producer = p.ProducingRun
		if producer == "" {
			producer = p.Run.RunID
		}
		origin := out.Snapshot.ProducerDispatch
		if producer == b.Run {
			origin = b.Dispatch
		}
		if origin == 0 && producer != b.Run {
			if err := tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='worker_dispatch_open' AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.input_sha256')=?`, id, producer, p.ProducingAttempt, b.InputDigest).Scan(&origin); err != nil {
				return err
			}
		}
		if origin <= 0 || p.ProducingAttempt < 1 || len(p.Document) == 0 || p.Base != b.Base ||
			shaValue(p.InputSHA256) != b.InputDigest || !record.Equal(p.InputRevision, b.InputRevision) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		doc, err := contract.CanonicalJSON(p.Document)
		if err != nil {
			return err
		}
		e.ProductStatus = "present"
		e.Product = &task.TakeoverProduct{ID: p.ID, Producer: producer, Attempt: p.ProducingAttempt, Dispatch: origin,
			Manifest: contract.SHA256(doc)}
		if p.Tree != nil {
			e.Product.Tree = *p.Tree
		}
		if p.Commit != nil {
			e.Product.Commit = *p.Commit
		}
	} else {
		if t.Product != nil || b.ProductStatus == "unknown" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		var tails int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE task_id=? AND run_id=? AND kind=? AND id>? AND id<?", id, b.Run, ports.AttemptAfterEvent, dispatch, last).Scan(&tails); err != nil {
			return err
		}
		if tails > 0 || b.Product != "" {
			if tails != 1 || dispatch == 0 {
				return record.Error(ports.ErrInvalidEvidence)
			}
			diff, err := readAttemptDiff(ctx, tx, id, ports.AttemptSelector{Run: b.Run, Attempt: b.Attempt})
			if err != nil || diff.After == nil || diff.Dispatch != dispatch || diff.After.Base != b.Base ||
				!record.Equal(diff.Generation, b.Generation) || !contract.ValidProduct(diff.After.Product) || b.Product != diff.After.Product {
				return record.Error(ports.ErrInvalidEvidence)
			}
			content, err := task.EvidenceDigest("takeover_snapshot/v1", diff)
			if err != nil {
				return err
			}
			e.ProductStatus = "present"
			e.Product = &task.TakeoverProduct{SnapshotOnly: true, ID: b.Product, Producer: b.Run, Attempt: b.Attempt, Dispatch: dispatch, Tree: diff.After.Tree, Commit: diff.After.Head, Manifest: content}
		} else {

			var observed bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND
            (kind IN ('product_recorded','product_created','checks_finished','review_result_recorded')
            OR json_extract(detail_json,'$.product_id') IS NOT NULL OR json_extract(detail_json,'$.snapshot.product_id') IS NOT NULL))`, id, b.Run).Scan(&observed)
			if err != nil {
				return err
			}
			if observed {
				return record.Error(ports.ErrInvalidEvidence)
			}
			reason := "settled_without_product"
			if provenNoLaunch(*out.Snapshot.Execution) {
				reason = "launch_not_issued"
			} else if dispatch == 0 {
				reason = "no_worker_dispatch"
			}
			e.ProductStatus, e.AbsenceReason, e.AbsenceProof = "absent", reason, last
		}
	}
	if e.Product != nil {
		p := e.Product
		if !p.SnapshotOnly && (p.Dispatch <= 0 || p.Producer == b.Run && b.Dispatch != p.Dispatch) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		diff, err := readAttemptDiff(ctx, tx, id, ports.AttemptSelector{Run: p.Producer, Attempt: p.Attempt})
		if err != nil || diff.After == nil || diff.After.Product != p.ID || diff.Dispatch != p.Dispatch ||
			!record.Equal(diff.Generation, b.Generation) || diff.After.Base != b.Base {
			return record.Error(ports.ErrInvalidEvidence)
		}
		// A dirty candidate records only its manifest. The witnessed tail
		// tree identifies the visible diff and need not equal a retained
		// tree (for example, a submodule checkout can differ).
		if p.Tree == "" {
			p.Tree = diff.After.Tree
		}
		digest, err := task.EvidenceDigest("takeover_diff/v1", diff)
		if err != nil {
			return err
		}
		e.References = append(e.References, task.SourceRef{Source: e.Location, Run: p.Producer, Attempt: p.Attempt, Event: p.Dispatch,
			Kind: "diff_ref", Field: "snapshot", Content: digest, Redaction: 1})
		if out.selected != nil && out.selected.Kind == "diff_ref" {
			out.leaf = string(digest)
		}
	}
	if err := s.takeoverInventory(ctx, tx, t, out); err != nil {
		return err
	}
	ref := task.SourceRef{Source: e.Location, Run: b.Run, Event: last, Kind: "blocker", Field: "outcome", Content: e.Version.Run, Redaction: 1}
	if e.Location.Key.Parent != "" {
		if err = out.offer(ref, "blocker", "outcome", string(e.State)); err != nil {
			return err
		}
	} else {
		e.References = append(e.References, ref)
		if out.selected != nil && out.selected.Kind == ref.Kind && out.selected.Field == ref.Field {
			out.leaf = string(e.State)
		}
	}
	if dispatch > 0 {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND id=? AND kind='worker_dispatch_open'`,
			id, b.Run, dispatch).Scan(&raw); err != nil {
			return err
		}
		var fact struct {
			Attempt ports.Attempt `json:"attempt"`
			Input   ports.SHA256  `json:"input_sha256"`
			Spec    ports.SHA256  `json:"spec_sha256"`
		}
		if json.Unmarshal([]byte(raw), &fact) != nil || fact.Attempt != b.Attempt || fact.Input != b.InputDigest || fact.Spec != e.Spec {
			return record.Error(ports.ErrInvalidEvidence)
		}
		ref.Event, ref.Attempt, ref.Kind, ref.Field, ref.Content = dispatch, b.Attempt, "worker_dispatch_open", "binding", record.Digest([]byte(raw))
		e.References = append(e.References, ref)
	}
	return nil
}

// Inventory all attempts, partial panels, format retries and cross-responses
// independently of the public stall timeline. Provider configuration selects
// the host witness to retrieve. It never supplies the participant's identity.
func (s *Local) takeoverInventory(ctx context.Context, tx *sql.Tx, t taskRow, out *TakeoverRead) error {
	e := &out.Evidence
	out.Inventory = []ports.Participation{}
	rows, err := tx.QueryContext(ctx, `SELECT e.run_id,e.id,e.kind,e.detail_json,p.detail_json
        FROM events e LEFT JOIN events p ON p.task_id=e.task_id AND p.run_id=e.run_id AND p.kind='run_prepared'
        WHERE e.task_id=? AND (e.kind='worker_dispatch_open' OR e.kind='verification_dispatch_open' AND
        json_extract(e.detail_json,'$.source')='reviewer' OR e.run_id=? AND e.kind IN
        ('checks_finished','worker_finished','review_result_recorded','guardrail_violation'))
        ORDER BY e.id`, e.Location.Local, e.Binding.Run)
	if err != nil {
		return err
	}
	defer rows.Close()
	var last ports.EventID
	for rows.Next() {
		var run ports.RunID
		var event ports.EventID
		var kind, raw string
		var prep sql.NullString
		if err = rows.Scan(&run, &event, &kind, &raw, &prep); err != nil {
			return err
		}
		if run == "" || !prep.Valid || event <= last || event > e.Version.LastEvent {
			return record.Error(ports.ErrInvalidEvidence)
		}
		last = event
		mode, err := record.Decode[ports.RunPreparationMode](prep.String)
		if err != nil {
			return err
		}
		site := e.Location
		spec := t.Spec.Digest
		reviewer := t.Reviewer
		if !record.Equal(mode.Generation, e.Binding.Generation) {
			if mode.Generation == nil || e.Binding.Generation == nil || *mode.Generation >= *e.Binding.Generation {
				return record.Error(ports.ErrBindingChanged)
			}
			proof, err := s.historicContract(ctx, tx, site, *mode.Generation)
			if err != nil {
				return err
			}
			site.Key.Generation = proof.Generation
			spec = proof.Spec
			reviewer = proof.Reviewer
		}
		if !task.ValidExecutionLocation(site) {
			return record.Error(ports.ErrBindingChanged)
		}
		doc, err := record.Decode[record.Object](raw)
		if err != nil {
			return err
		}
		attempt := record.Get[ports.Attempt](doc, "attempt")
		ref := task.SourceRef{Source: e.Location, Run: run, Attempt: attempt, Event: event, Redaction: 1}
		switch kind {
		case "worker_dispatch_open", "verification_dispatch_open":
			p := ports.Participation{Source: site, Run: run, Attempt: attempt, Dispatch: event, Input: record.Get[ports.SHA256](doc, "input_sha256")}
			if kind == "worker_dispatch_open" {
				p.Role, p.Config = "author", record.Get[ports.SHA256](doc, "spec_sha256")
				if p.Config != spec {
					return record.Error(ports.ErrBindingChanged)
				}
				if e.Product != nil && event == e.Product.Dispatch {
					p.Product = e.Product.ID
				}
			} else {
				p.Role, p.Config = "reviewer", record.Get[ports.SHA256](doc, "config_sha256")
				p.Member, p.Phase = record.Get[string](doc, "member_id"), record.Get[string](doc, "phase")
				p.Product = record.Get[ports.ProductID](doc, "product_id")
				if reviewer == nil {
					return record.Error(ports.ErrInvalidEvidence)
				}
				config := reviewer.Digest
				if p.Member != "" {
					slot := slices.IndexFunc(reviewer.Members, func(m ports.ReviewMemberConfig) bool { return m.ID == p.Member })
					if slot < 0 {
						return record.Error(ports.ErrBindingChanged)
					}
					_, config, err = s.effectiveReviewMember(reviewer, slot, p.Member)
					if err != nil {
						return err
					}
				}
				if !contract.ValidProduct(p.Product) || p.Phase == "" || p.Config != config || e.Product != nil && p.Product == e.Product.ID && p.Input != e.Binding.InputDigest {
					return record.Error(ports.ErrInvalidEvidence)
				}
			}
			if p.Attempt < 1 || !contract.ValidSHA(p.Input) || !contract.ValidSHA(p.Config) {
				return record.Error(ports.ErrInvalidEvidence)
			}
			p.Receipt, err = task.EvidenceDigest("dispatch_fact/v1", []any{p, ports.JSONDocument(raw)})
			if err != nil {
				return err
			}
			out.Inventory = append(out.Inventory, p)
			continue
		default:
			if err = s.offerResult(ctx, tx, t.Spec, out, kind, doc, ref); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

func (s *Local) historicContract(ctx context.Context, tx *sql.Tx, site ports.ExecutionLocation, generation ports.Generation) (archivedExecution, error) {
	var raw string
	var expected ports.SHA256
	var zero archivedExecution
	if err := tx.QueryRowContext(ctx, "SELECT evidence,digest FROM execution_archive WHERE task_id=? AND generation=?", site.Local, generation).Scan(&raw, &expected); err != nil {
		return zero, err
	}
	proof, err := record.Decode[archivedExecution](raw)
	if err != nil || record.Digest([]byte(raw)) != expected || proof.Generation != generation || proof.Task != site.Local || proof.Parent != site.Key.Parent ||
		proof.Child != site.Key.Child || proof.Instance != s.instance || record.Digest(proof.Document) != proof.Spec ||
		proof.Reviewer != nil && record.Digest(proof.Reviewer.Document) != proof.Reviewer.Digest {
		return zero, record.Error(ports.ErrInvalidEvidence)
	}
	return proof, nil
}

func (s *Local) bindTakeoverRead(ctx context.Context, tx *sql.Tx, local, target ports.TaskBinding, key ports.ExecutionLocation, out *TakeoverRead) error {
	if err := s.readTakeoverVersion(ctx, tx, local, out); err != nil {
		return err
	}
	e := &out.Evidence
	if e.Location.Local != key.Local || e.Location.Site != key.Site {
		return record.Error(ports.ErrBindingChanged)
	}
	e.Location = key
	if key.Key.Parent == "" {
		e.Binding.Task = target.ID
	} else {
		e.Binding.Task, e.Binding.Child = key.Key.Parent, target.ID
	}
	for i := range e.References {
		e.References[i].Source = key
	}
	for i := range out.Inventory {
		out.Inventory[i].Source.Key.Task = key.Key.Task
	}
	var err error
	e.Participants, err = task.EvidenceDigest("successor_inventory/v1", out.Inventory)
	if err != nil {
		return err
	}
	out.Task.Summary.Task = target
	out.Snapshot.Facts.Binding = e.Binding
	return nil
}

// TakeoverSite uses the execution database's own identity, not the node's
// registration ID or any identity supplied by a caller.
func (s *Local) TakeoverSite(binding ports.NodeBinding) ports.ExecutionSite {
	return ports.ExecutionSite{Instance: s.instance, Authority: ports.ClusterAuthority, Node: binding}
}

// ProjectTakeoverRef keeps the selected field at its execution site. Only the
// digest can be sent back for the controller to bind to the approved recipient.
func (s *Local) ProjectTakeoverRef(ctx context.Context, b ports.TaskBinding, site ports.ExecutionSite, ref task.SourceRef, allow func(string) bool) (ports.SHA256, error) {
	src, err := s.readTakeoverSource(ctx, b, site, &ref)
	if err != nil {
		return "", err
	}
	if ref.Source != src.Evidence.Location || !slices.Contains(src.Evidence.References, ref) || src.leaf == "" || allow == nil || !allow(src.leaf) {
		return "", record.Error(ports.ErrForbidden)
	}
	return contract.SHA256([]byte(src.leaf)), nil
}

// Both admission and delivery resolve only the same allowlisted scalar.
func (s *Local) offerResult(ctx context.Context, tx *sql.Tx, spec ports.FrozenSpec, out *TakeoverRead, kind string, doc record.Object, ref task.SourceRef) error {
	e := &out.Evidence
	attempt, run, event := ref.Attempt, ref.Run, ref.Event
	var err error
	switch kind {
	case "worker_finished":
		if attempt != e.Binding.Attempt || record.Get[ports.EventID](doc, "dispatch_id") != e.Binding.Dispatch ||
			record.Get[ports.WorkerStatus](doc, "status") != ports.WorkerBlocked {
			return nil
		}
		if err = out.offer(ref, "blocker", "status", string(ports.WorkerBlocked)); err != nil {
			return err
		}
		if details := record.Get[*ports.WorkerBlockerDetails](doc, "blocker_details"); details != nil {
			for i, text := range details.Missing {
				if err = out.offer(ref, "blocker", fmt.Sprintf("blocker_details.missing[%d]", i), text); err != nil {
					return err
				}
			}
		}
	case "checks_finished":
		if record.Get[bool](doc, "passed") || attempt != e.Binding.Attempt || record.Get[ports.ProductID](doc, "product_id") != e.Binding.Product {
			return nil
		}
		batch, err := s.readNativeCheckBatch(ctx, tx, spec, e.Location.Local, run, event)
		if err != nil {
			return err
		}
		if batch == nil || batch.attempt != attempt {
			return record.Error(ports.ErrInvalidEvidence)
		}
		for index, criterion := range record.Get[[]string](doc, "failed_criteria") {
			if criterion == "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if err = out.offer(ref, "failed_criterion", fmt.Sprintf("failed_criteria[%d]", index), criterion); err != nil {
				return err
			}
		}
		for i, receipt := range batch.receipts {
			for j, cmd := range receipt.Invocations {
				if cmd.Passed {
					continue
				}
				// Command references identify the criterion and ordinal.
				// Never forward argv, a transcript, or diagnostic output.
				field := fmt.Sprintf("check_row_ids[%d].invocations[%d]", i, j)
				if err = out.offer(ref, "failed_command", field, fmt.Sprintf("%s[%d]", receipt.Criterion, j)); err != nil {
					return err
				}
			}
		}
	case "review_result_recorded":
		if record.Get[string](doc, "verdict") != "request_changes" || record.Get[ports.ProductID](doc, "product_id") != e.Binding.Product || attempt != e.Binding.Attempt {
			return nil
		}
		var wire string
		if err = tx.QueryRowContext(ctx, `SELECT verdict_json FROM reviews WHERE task_id=? AND run_id=? AND product_id=? AND round=? AND reviewer_sha256=? AND verdict='request_changes' AND
              (id=? OR (? > 0 AND reviewer_kind='panel'))`, e.Location.Local, run, e.Binding.Product, record.Get[int](doc, "round"), e.Reviewer,
			record.Get[int64](doc, "review_id"), record.Get[int64](doc, "group_id")).Scan(&wire); err != nil {
			return err
		}
		verdict, err := decodeVerdict(&wire)
		if err != nil {
			return err
		}
		if verdict == nil || verdict.Verdict != "request_changes" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		for i, f := range verdict.Findings {
			if f.Severity != "blocker" {
				continue
			}
			if err = out.offer(ref, "blocker", fmt.Sprintf("findings[%d].required_fix", i), f.RequiredFix); err != nil {
				return err
			}
		}
	case "guardrail_violation":
		if attempt != e.Binding.Attempt {
			return nil
		}
		for i, leaf := range record.Get[[]json.RawMessage](doc, "violations") {
			if err = out.offer(ref, "blocker", fmt.Sprintf("violations[%d]", i), string(leaf)); err != nil {
				return err
			}
		}
	default:
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}
