package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

var _ ports.RunCompareReader = (*Local)(nil)

// Event IDs order runs and their receipts even when timestamps tie. Use the
// earliest event of any later run, including when the next run has no events.
const runCompareRunWindows = `WITH run_starts AS (
		SELECT r.rowid AS seq,r.id,r.task_id,r.kind,r.phase,r.outcome,r.error_code,r.created_at,r.settled_at,
			(SELECT min(id) FROM events WHERE task_id=:task AND run_id=r.id) AS event_id
		FROM runs r WHERE r.task_id=:task
	), run_windows AS MATERIALIZED (
		SELECT *,min(event_id) OVER (ORDER BY seq ROWS BETWEEN 1 FOLLOWING AND UNBOUNDED FOLLOWING) AS next_event
		FROM run_starts
	)`

// A legacy advisory completion may have no run error code. Its final check
// outcome stays with the run when the task moves on to a recheck.
const runCompareLegacyAdvisory = `coalesce(
	(r.phase='settled' AND r.outcome='completed' AND (r.error_code='CHECKS_FAILED'
		OR (SELECT json_type(e.detail_json,'$.passed')='false' FROM events e
			WHERE e.task_id=r.task_id AND e.run_id=r.id AND e.kind='checks_finished'
				AND (r.next_event IS NULL OR e.id<r.next_event)
			ORDER BY e.id DESC LIMIT 1)))
	OR (t.active_run_id=r.id AND t.status='completed' AND t.reason='CHECKS_FAILED'),0)`

func (s *Local) SelectDefaultRunComparePair(ctx context.Context, task ports.TaskID) (pair ports.RunComparePair, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		pair, err = selectDefaultRunComparePair(ctx, tx, task)
		return err
	})
	return pair, err
}

func selectDefaultRunComparePair(ctx context.Context, tx *sql.Tx, task ports.TaskID) (pair ports.RunComparePair, err error) {
	// Run row order is creation order, including when timestamps tie.
	err = tx.QueryRowContext(ctx, runCompareRunWindows+`, baseline AS (
		SELECT r.id,r.seq FROM run_windows r JOIN tasks t ON t.id=r.task_id
		WHERE r.phase='settled' AND (r.outcome IN ('failed','blocked') OR `+runCompareLegacyAdvisory+`)
		ORDER BY r.seq DESC LIMIT 1
	) SELECT baseline.id,r.id FROM baseline JOIN run_windows r ON r.seq>baseline.seq
		JOIN tasks t ON t.id=r.task_id
		WHERE (r.kind IN ('resume','recheck')
			OR (r.phase='settled' AND r.outcome IN ('completed','passed') AND NOT `+runCompareLegacyAdvisory+`))
		ORDER BY r.seq DESC LIMIT 1`, sql.Named("task", task)).Scan(&pair.LeftRunID, &pair.RightRunID)
	return pair, err
}

func (s *Local) RunCompare(ctx context.Context, task ports.TaskID, pair ports.RunComparePair) (out ports.RunCompareView, err error) {
	useDefault := pair == (ports.RunComparePair{})
	if !useDefault && (pair.LeftRunID == pair.RightRunID ||
		!contract.ValidID(string(pair.LeftRunID), "run") || !contract.ValidID(string(pair.RightRunID), "run")) {
		return out, record.Error(ports.ErrUsage)
	}
	// Both sides and the default selection use the same database snapshot.
	var view ports.RunCompareView
	err = s.read(ctx, func(tx *sql.Tx) error {
		var err error
		if useDefault {
			pair, err = selectDefaultRunComparePair(ctx, tx, task)
			if err != nil {
				return err
			}
		}
		view.TaskID = task
		view.Left, err = s.readRunCompareSide(ctx, tx, task, pair.LeftRunID, true)
		if err != nil {
			return err
		}
		view.Right, err = s.readRunCompareSide(ctx, tx, task, pair.RightRunID, true)
		return err
	})
	if err != nil {
		return out, err
	}
	return view, nil
}

func (s *Local) readRunCompareSide(ctx context.Context, tx *sql.Tx, taskID ports.TaskID, run ports.RunID, compare bool) (side ports.RunCompareSide, err error) {
	side.RunID = run
	facts := task.CriterionFacts{TaskID: taskID, RunID: &run}
	var phase ports.RunState
	var created float64
	var settled *float64

	// Prefer the run's frozen input snapshot to attempt evidence. Reviewer
	// dispatches carry a digest without an input revision.
	err = tx.QueryRowContext(ctx, runCompareRunWindows+`, selected_run AS (
		SELECT * FROM run_windows WHERE id=:run
	), evidence AS (
		SELECT e.id,e.kind,e.detail_json AS d,json_extract(e.detail_json,'$.attempt') AS attempt
		FROM events e JOIN selected_run r ON e.run_id=r.id AND e.task_id=r.task_id
		WHERE (r.next_event IS NULL OR e.id<r.next_event) AND e.kind IN
			('run_prepared','task_input_snapshot','worker_started','worker_dispatch_open','verification_dispatch_open','checks_finished','guardrail_violation')
	), selected AS (
		SELECT max(attempt) AS attempt FROM (
			SELECT attempt FROM evidence WHERE kind IN ('worker_started','worker_dispatch_open','verification_dispatch_open','checks_finished','guardrail_violation')
				AND json_type(d,'$.attempt')='integer'
			UNION ALL SELECT attempt FROM checks WHERE task_id=:task AND run_id=:run
		) WHERE typeof(attempt)='integer' AND attempt>0
	), finished AS (
		SELECT id,d,nullif(json_extract(d,'$.product_id'),'') AS product_id
		FROM evidence WHERE kind='checks_finished' AND attempt IS (SELECT attempt FROM selected)
		ORDER BY id DESC LIMIT 1
	), check_dispatch AS (
		SELECT e.id,e.d,nullif(json_extract(e.d,'$.product_id'),'') AS product_id
		FROM evidence e LEFT JOIN finished f ON true
		WHERE e.kind='verification_dispatch_open' AND json_extract(e.d,'$.source')='checks'
			AND (f.id IS NULL OR e.id<f.id)
			AND (e.id=json_extract(f.d,'$.dispatch_id')
				OR (json_type(e.d,'$.attempt')='integer' AND e.attempt=(SELECT attempt FROM selected)))
		ORDER BY coalesce(e.id=json_extract(f.d,'$.dispatch_id'),0) DESC,e.id DESC LIMIT 1
	), guardrail AS (
		SELECT id,d FROM evidence WHERE kind='guardrail_violation'
			AND json_type(d,'$.attempt')='integer' AND attempt=(SELECT attempt FROM selected)
			AND json_type(d,'$.product_id')='text' AND json_extract(d,'$.product_id')<>''
		ORDER BY id DESC LIMIT 1
	), input AS (
		SELECT d FROM evidence WHERE (kind='task_input_snapshot'
			OR (kind='worker_dispatch_open' AND attempt IS (SELECT attempt FROM selected))
			OR id=(SELECT id FROM check_dispatch)
			OR id=(SELECT id FROM finished)
			OR id=(SELECT id FROM guardrail))
			AND coalesce(json_extract(d,'$.revision'),json_extract(d,'$.input_revision'),
				json_extract(d,'$.sha256'),json_extract(d,'$.input_sha256')) IS NOT NULL
		ORDER BY CASE kind WHEN 'task_input_snapshot' THEN 0 WHEN 'worker_dispatch_open' THEN 1
			WHEN 'verification_dispatch_open' THEN 2 WHEN 'checks_finished' THEN 3 ELSE 4 END,id DESC LIMIT 1
	) SELECT r.kind,r.phase,coalesce(r.outcome,r.phase),r.created_at,r.settled_at,`+runCompareLegacyAdvisory+`,
		(SELECT coalesce(json_extract(d,'$.revision'),json_extract(d,'$.input_revision')) FROM input),
		(SELECT coalesce(json_extract(d,'$.sha256'),json_extract(d,'$.input_sha256')) FROM input),
		(SELECT id FROM finished),(SELECT json_extract(d,'$.passed') FROM finished),(SELECT json_extract(d,'$.failure') FROM finished),
		(SELECT attempt FROM selected),
		CASE WHEN EXISTS(SELECT 1 FROM finished)
			THEN coalesce((SELECT product_id FROM finished),(SELECT product_id FROM check_dispatch))
		WHEN (r.kind='recheck' OR (
			SELECT json_type(d,'$.verification_only')='true' FROM evidence
			WHERE kind='run_prepared' ORDER BY id DESC LIMIT 1
		)) THEN coalesce((SELECT product_id FROM check_dispatch),(SELECT json_extract(d,'$.product_id') FROM guardrail)) END,
		(SELECT json_extract(d,'$.generation') FROM evidence WHERE kind IN ('run_prepared','task_input_snapshot')
			AND json_type(d,'$.generation')='integer' ORDER BY (kind='run_prepared') DESC,id DESC LIMIT 1)
		FROM selected_run r JOIN tasks t ON t.id=r.task_id`, sql.Named("task", taskID), sql.Named("run", run)).
		Scan(&side.Kind, &phase, &side.State, &created, &settled, &facts.LegacyAdvisory,
			&side.InputRevision, &side.InputSHA256, &side.ChecksEventID, &side.ChecksPassed, &side.ChecksFailure,
			&facts.Attempt, &side.ProductID, &facts.Generation)
	if err != nil {
		return side, err
	}
	if facts.LegacyAdvisory {
		side.State = "blocked"
	}
	if phase == ports.RunSettled && settled != nil {
		if elapsed := *settled - created; elapsed >= 0 && !math.IsInf(elapsed, 0) {
			side.DurationSeconds = ports.RunMeasurement[float64]{Value: &elapsed, Scope: "run_lifecycle", Basis: "actual"}
		}
	}
	if compare {
		if err = readRunCompareUsage(ctx, tx, taskID, &side, phase == ports.RunSettled); err != nil {
			return side, err
		}
	}
	t, err := s.task(ctx, tx, taskID)
	if err != nil {
		return side, err
	}
	facts.CheckFilesSHA256 = t.Spec.CheckFilesDigest()
	if t.Spec.CheckFiles != nil {
		if err := s.readProtectedRunCompareChecks(ctx, tx, taskID, &side, facts.Attempt, t.Spec); err != nil {
			return side, err
		}
	} else if side.Checks, err = s.readRunCompareChecks(ctx, tx, taskID, run, facts.Attempt); err != nil {
		return side, err
	}
	completed := phase == ports.RunSettled && (side.State == "completed" || side.State == "passed")
	if err = readRunCompareProduct(ctx, tx, taskID, &side, facts.Attempt, settled, completed); err != nil {
		return side, err
	}
	if !compare {
		return side, nil
	}
	facts.ProductID = side.ProductID
	if side.InputRevision != nil && side.InputSHA256 != nil && *side.InputSHA256 != "" {
		facts.Inputs = &ports.InputSnapshot{Revision: *side.InputRevision, Digest: *side.InputSHA256}
	}
	err = s.readRunCompareCriteria(ctx, tx, &side, facts)
	return side, err
}

func (s *Local) readProtectedRunCompareChecks(ctx context.Context, tx *sql.Tx, task ports.TaskID, side *ports.RunCompareSide, attempt *ports.Attempt, spec ports.FrozenSpec) error {
	side.Checks = []ports.RunCompareCheck{}
	if side.ChecksEventID == nil {
		return nil
	}
	batch, err := s.readProtectedCheckBatch(ctx, tx, spec, task, side.RunID, *side.ChecksEventID)
	if err != nil {
		return err
	}
	if batch == nil || !record.Equal(&batch.attempt, attempt) {
		side.ChecksEventID, side.ChecksPassed, side.ChecksFailure = nil, nil, nil
		return nil
	}
	side.ChecksPassed, side.ChecksFailure = &batch.result.Passed, batch.result.Failure
	if batch.result.Failure != nil {
		return nil
	}
	times, err := readRows(ctx, tx, func(row scanner) (at *float64, err error) {
		err = row.Scan(&at)
		return
	}, `SELECT created_at FROM checks WHERE task_id=? AND run_id=? AND attempt=? ORDER BY id`, task, side.RunID, batch.attempt)
	if err != nil {
		return err
	}
	for i, check := range batch.receipts {
		side.Checks = append(side.Checks, ports.RunCompareCheck{RecordedAt: times[i], CriterionID: check.Criterion,
			State: check.State, Receipt: check.Proof, CheckFilesSHA256: check.CheckFilesSHA256})
	}
	return nil
}

func (s *Local) readRunCompareChecks(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID, attempt *ports.Attempt) ([]ports.RunCompareCheck, error) {
	// Keep legacy run-bound rows visible without assigning them an attempt.
	var times []*float64
	checks, err := readRows(ctx, tx, func(row scanner) (c ports.CheckReceipt, err error) {
		c.Proof = ports.ProofRef{Source: ports.ProofHostCheck, Instance: s.instance,
			Binding: ports.ProofBinding{TaskID: task, RunID: &run}}
		var at *float64
		err = row.Scan(&c.Proof.RowID, &c.Proof.Binding.Attempt, &c.Criterion, &c.State,
			&c.Proof.ReceiptID, &c.Proof.Binding.ProductID, &c.Proof.Binding.Base, &at)
		times = append(times, at)
		return
	}, `SELECT id,attempt,criterion_id,state,receipt_id,product_id,base_commit,created_at FROM checks
		WHERE task_id=? AND run_id=? AND (attempt IS NULL OR attempt=?) ORDER BY id`, task, run, attempt)
	if err != nil {
		return nil, err
	}
	if err = s.bindCheckSources(ctx, tx, checks); err != nil {
		return nil, err
	}
	out := make([]ports.RunCompareCheck, 0, len(checks))
	for i, check := range checks {
		out = append(out, ports.RunCompareCheck{RecordedAt: times[i], CriterionID: check.Criterion, State: check.State,
			Receipt: check.Proof})
	}
	return out, nil
}

// A historical receipt can establish presence but cannot prove that every
// criterion of the run is known.
func (s *Local) readRunCompareCriteria(ctx context.Context, tx *sql.Tx, side *ports.RunCompareSide, facts task.CriterionFacts) error {
	criteria, base, err := readRunCompareContract(ctx, tx, facts.TaskID, side.RunID, facts.Attempt)
	if err != nil {
		return err
	}
	facts.Base = base
	side.CriteriaKnown = criteria != nil
	byID := make(map[string]ports.RunCompareCriterion, len(criteria))
	for id := range criteria {
		byID[id] = ports.RunCompareCriterion{CriterionID: id, State: "pending"}
	}
	for _, check := range side.Checks {
		id := check.CriterionID
		if !compareCriterionMatches(criteria, id, ports.CommandCriterion) {
			continue
		}
		proof := check.Receipt
		if facts.Attempt != nil && proof.Binding.Attempt == nil {
			// A run-only receipt cannot replace evidence for the selected attempt.
			if _, exists := byID[id]; !exists {
				byID[id] = ports.RunCompareCriterion{CriterionID: id, State: "pending"}
			}
			continue
		}
		facts.Checks = []ports.CheckReceipt{{Criterion: id, State: check.State, Proof: proof, CheckFilesSHA256: check.CheckFilesSHA256}}
		byID[id] = evaluateRunCompareCriterion(id, ports.CommandCriterion, facts)
	}
	accepted, err := s.readRunCompareAcceptances(ctx, tx, facts.TaskID, side)
	if err != nil {
		return err
	}
	facts.Checks = nil
	for _, acceptance := range accepted {
		facts.Acceptance, facts.Accepted, facts.AcceptedIDs = &acceptance.proof, true, acceptance.ids
		for _, id := range acceptance.ids {
			if compareCriterionMatches(criteria, id, ports.ManualCriterion) {
				byID[id] = evaluateRunCompareCriterion(id, ports.ManualCriterion, facts)
			}
		}
	}
	side.Criteria = make([]ports.RunCompareCriterion, 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		side.Criteria = append(side.Criteria, byID[id])
	}
	return nil
}

func evaluateRunCompareCriterion(id string, kind ports.CriterionKind, facts task.CriterionFacts) ports.RunCompareCriterion {
	evidence := task.CriterionEvidence([]ports.Criterion{{ID: id, Kind: kind}}, facts)[0]
	row := ports.RunCompareCriterion{CriterionID: id, State: evidence.State}
	if evidence.State != "pending" {
		row.Receipt = evidence.Source
	}
	return row
}

func compareCriterionMatches(criteria map[string]ports.CriterionKind, id string, kind ports.CriterionKind) bool {
	frozenKind, known := criteria[id]
	return id != "" && (criteria == nil || known && (frozenKind == "" || frozenKind == kind))
}

func readRunCompareContract(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID, attempt *ports.Attempt) (map[string]ports.CriterionKind, ports.GitOID, error) {
	var raw string
	var currentSHA ports.SHA256
	var runSHA, criteriaSHA *ports.SHA256
	var currentBase, dispatchBase ports.GitOID
	var currentGeneration bool
	err := tx.QueryRowContext(ctx, `WITH witnessed AS (
		SELECT id,coalesce(nullif(json_extract(detail_json,'$.spec_sha256'),''),json_extract(detail_json,'$.check_binding.spec_sha256')) AS sha
		FROM events WHERE task_id=?1 AND run_id=?2
			AND kind IN ('worker_dispatch_open','verification_dispatch_open','run_launch_reserved','host_git_finalization')
	), worker AS (
		SELECT json_extract(detail_json,'$.criteria_sha256') AS sha FROM events
		WHERE task_id=?1 AND run_id=?2 AND kind='worker_dispatch_open' ORDER BY id DESC LIMIT 1
	) SELECT spec_json,spec_sha256,(SELECT sha FROM witnessed WHERE sha IS NOT NULL ORDER BY id DESC LIMIT 1),(SELECT sha FROM worker),base_commit,
		coalesce((SELECT json_extract(detail_json,'$.base_commit') FROM events
			WHERE task_id=?1 AND run_id=?2 AND kind='verification_dispatch_open'
			AND json_extract(detail_json,'$.source')='checks' AND json_extract(detail_json,'$.attempt')=?3
			ORDER BY id DESC LIMIT 1),''),
		NOT EXISTS(SELECT 1 FROM events g WHERE g.task_id=?1 AND g.kind='task_generation'
			AND g.id>coalesce((SELECT min(id) FROM events WHERE task_id=?1 AND run_id=?2 AND kind='run_prepared'),0))
		FROM tasks WHERE id=?1`, task, run, attempt).
		Scan(&raw, &currentSHA, &runSHA, &criteriaSHA, &currentBase, &dispatchBase, &currentGeneration)
	if err != nil {
		return nil, "", err
	}
	// A replaced task generation has a different frozen base. Use a witness
	// from the selected run in that case.
	base := dispatchBase
	if currentGeneration {
		base = currentBase
	}
	var spec struct {
		Worker *struct {
			Criteria json.RawMessage `json:"acceptance"`
		} `json:"worker_contract"`
	}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return nil, "", record.Error(ports.ErrStateCorrupt)
	}
	var criteria map[string]ports.CriterionKind
	if spec.Worker != nil {
		doc := spec.Worker.Criteria
		if len(doc) == 0 {
			doc = json.RawMessage("[]")
		}
		digest, err := contract.Digest(doc)
		if err != nil {
			return nil, "", err
		}
		if runSHA != nil && *runSHA == currentSHA ||
			criteriaSHA != nil && *criteriaSHA == digest ||
			runSHA == nil && criteriaSHA == nil && currentGeneration {
			var entries []ports.Criterion
			if json.Unmarshal(doc, &entries) != nil {
				return nil, "", record.Error(ports.ErrStateCorrupt)
			}
			criteria = make(map[string]ports.CriterionKind, len(entries))
			for _, entry := range entries {
				criteria[entry.ID] = entry.Kind
			}
		}
	}
	if criteria == nil || base == "" {
		handoffCriteria, handoffBase, err := readRunCompareHandoffCriteria(ctx, tx, task, run)
		if err != nil {
			return nil, "", err
		}
		if criteria == nil {
			criteria = handoffCriteria
		}
		if base == "" {
			base = handoffBase
		}
	}
	return criteria, base, nil
}

func readRunCompareHandoffCriteria(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID) (map[string]ports.CriterionKind, ports.GitOID, error) {
	// Replaced child generations may only retain the criterion IDs in their
	// dispatch-bound handoff. The handoff carries no criterion kinds.
	var raw string
	var attempt ports.Attempt
	var spec ports.SHA256
	err := tx.QueryRowContext(ctx, `WITH dispatch AS (
		SELECT id,detail_json AS d FROM events WHERE task_id=?1 AND run_id=?2 AND kind='worker_dispatch_open'
		ORDER BY id DESC LIMIT 1
	) SELECT h.detail_json,json_extract(dispatch.d,'$.attempt'),json_extract(dispatch.d,'$.spec_sha256')
		FROM dispatch JOIN events h ON h.id=json_extract(dispatch.d,'$.handoff.ID') AND h.id<dispatch.id
		WHERE h.task_id=?1 AND h.run_id=?2 AND h.kind='worker_handoff'
			AND json_type(dispatch.d,'$.attempt')='integer' AND json_type(dispatch.d,'$.spec_sha256')='text'`, task, run).
		Scan(&raw, &attempt, &spec)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var handoff struct {
		Version  int             `json:"version"`
		Producer string          `json:"producer"`
		Subtype  string          `json:"subtype"`
		Status   string          `json:"status"`
		Digest   ports.SHA256    `json:"facts_sha256"`
		Facts    json.RawMessage `json:"facts"`
	}
	if json.Unmarshal([]byte(raw), &handoff) != nil || handoff.Version != 1 || handoff.Producer != "runtime" ||
		handoff.Subtype != "worker_attempt" || handoff.Status != "prepared" {
		return nil, "", nil
	}
	digest, err := contract.Digest(handoff.Facts)
	if err != nil || digest != handoff.Digest {
		return nil, "", nil
	}
	var facts struct {
		Binding struct {
			Task    ports.TaskID  `json:"task_id"`
			Run     ports.RunID   `json:"run_id"`
			Attempt ports.Attempt `json:"attempt"`
			Spec    ports.SHA256  `json:"spec_sha256"`
			Base    ports.GitOID  `json:"base_commit"`
		} `json:"binding"`
		Criteria []string `json:"criteria_to_verify"`
	}
	if json.Unmarshal(handoff.Facts, &facts) != nil || facts.Binding.Task != task || facts.Binding.Run != run ||
		facts.Binding.Attempt != attempt || attempt < 1 || facts.Binding.Spec != spec || !contract.ValidSHA(spec) || facts.Criteria == nil {
		return nil, "", nil
	}
	criteria := make(map[string]ports.CriterionKind, len(facts.Criteria))
	for _, id := range facts.Criteria {
		criteria[id] = ""
	}
	return criteria, facts.Binding.Base, nil
}

type runCompareAcceptance struct {
	proof ports.ProofRef
	ids   []string
}

func (s *Local) readRunCompareAcceptances(ctx context.Context, tx *sql.Tx, task ports.TaskID, side *ports.RunCompareSide) ([]runCompareAcceptance, error) {
	if side.ProductID == nil || *side.ProductID == "" {
		return nil, nil
	}
	return readRows(ctx, tx, func(row scanner) (a runCompareAcceptance, err error) {
		run := side.RunID
		ref := ports.EventRef{SourceInstance: s.instance, TaskID: task, RunID: &run}
		a.proof = ports.ProofRef{Source: ports.ProofHuman, Instance: s.instance, Event: &ref,
			Binding: ports.ProofBinding{TaskID: task, RunID: &run}}
		var raw string
		err = row.Scan(&ref.ID, &a.proof.ReceiptID, &a.proof.Binding.ProductID, &a.proof.Binding.Base, &raw)
		if err == nil {
			err = json.Unmarshal([]byte(raw), &a.ids)
		}
		return
	}, `WITH decisions AS (
		SELECT e.id, e.detail_json AS event, coalesce(json_extract(e.detail_json,'$.acceptance'),
			json_extract(e.detail_json,'$.decision_result'),
			CASE WHEN json_extract(t.acceptance_json,'$.receipt_id')=json_extract(e.detail_json,'$.receipt_id')
				THEN t.acceptance_json END, e.detail_json) AS d
		FROM events e JOIN tasks t ON t.id=e.task_id
		WHERE e.task_id=?1 AND e.run_id=?2 AND e.kind='acceptance_recorded'
	) SELECT id, coalesce(json_extract(d,'$.receipt_id'),json_extract(event,'$.receipt_id')),
		coalesce(json_extract(d,'$.product_id'),json_extract(event,'$.product_id')),
		coalesce(json_extract(d,'$.base_commit'),json_extract(event,'$.base_commit')),json_extract(d,'$.criteria')
		FROM decisions WHERE json_type(d,'$.criteria')='array'
			AND coalesce(json_extract(d,'$.run_id'),?2)=?2
			AND coalesce(json_extract(d,'$.disposition'),'accepted')='accepted'
			AND coalesce(json_extract(d,'$.product_id'),json_extract(event,'$.product_id'))=?3
			AND coalesce(json_extract(d,'$.receipt_id'),json_extract(event,'$.receipt_id'),'')<>''
			AND coalesce(json_extract(event,'$.receipt_id')=json_extract(d,'$.receipt_id'),1)
			AND coalesce(json_extract(event,'$.product_id')=json_extract(d,'$.product_id'),1)
		ORDER BY id`, task, side.RunID, side.ProductID)
}

const runComparePublicationBoundary = runCompareRunWindows + `, run_anchor AS (
		SELECT * FROM run_windows WHERE id=:run
	), owner_evidence AS (
		SELECT r.*,
			r.phase='settled' AND r.outcome IN ('completed','passed') AND NOT ` + runCompareLegacyAdvisory + ` AS completed,
			(SELECT min(id) FROM events e WHERE e.task_id=:task AND e.run_id=r.id AND e.kind='run_settled'
				AND (r.next_event IS NULL OR e.id<r.next_event)) AS settlement_id,
			CASE WHEN r.id=:run THEN :checks_event ELSE (
				SELECT max(id) FROM events e WHERE e.task_id=:task AND e.run_id=r.id AND e.kind='checks_finished'
					AND (r.next_event IS NULL OR e.id<r.next_event)
			) END AS checks_id
		FROM run_windows r JOIN tasks t ON t.id=r.task_id
		WHERE r.id=:run OR EXISTS(SELECT 1 FROM publication_receipts p WHERE p.run_id=r.id)
	), owner_checks AS (
		SELECT r.*,c.created_at AS checks_at,json_extract(c.detail_json,'$.passed') AS checks_passed,
			json_extract(c.detail_json,'$.attempt') AS checks_attempt,
			coalesce(CASE WHEN r.id=:run THEN :product END,nullif(json_extract(c.detail_json,'$.product_id'),''),
				nullif(json_extract(d.detail_json,'$.product_id'),'')) AS explicit_product,
			coalesce(nullif(json_extract(c.detail_json,'$.product_id'),'')<>nullif(json_extract(d.detail_json,'$.product_id'),''),0) AS dispatch_conflict,
			CASE WHEN json_type(l.detail_json,'$.product_id')='text' THEN nullif(json_extract(l.detail_json,'$.product_id'),'') END AS legacy_product
		FROM owner_evidence r LEFT JOIN events c ON c.id=r.checks_id
		LEFT JOIN events d ON d.id=(
			SELECT coalesce(max(e.id) FILTER (WHERE e.id=json_extract(c.detail_json,'$.dispatch_id')),
				max(e.id) FILTER (WHERE json_type(e.detail_json,'$.attempt')='integer'
					AND json_extract(e.detail_json,'$.attempt')=json_extract(c.detail_json,'$.attempt')))
			FROM events e WHERE e.task_id=:task AND e.run_id=r.id AND e.kind='verification_dispatch_open'
				AND e.id<c.id AND json_extract(e.detail_json,'$.source')='checks'
		)
		-- The Python writer put the product on host_checks_started. Its
		-- completion and manual-only checks supply no other product ID.
		LEFT JOIN events l ON l.id=(
			SELECT max(e.id) FROM events e WHERE e.task_id=:task AND e.run_id=r.id AND e.kind='host_checks_started'
				AND e.id<c.id AND json_type(c.detail_json,'$.passed')='true'
				AND json_type(e.detail_json,'$.attempt')='integer' AND json_type(c.detail_json,'$.attempt')='integer'
				AND json_extract(e.detail_json,'$.attempt')=json_extract(c.detail_json,'$.attempt')
		)
	), owner_boundaries AS MATERIALIZED (
		SELECT r.*,b.id AS boundary_id,b.kind AS boundary_kind,b.detail_json AS boundary_detail,b.created_at AS boundary_at,
			json_extract(b.detail_json,'$.outcome') AS boundary_outcome,
			coalesce(r.explicit_product,r.legacy_product) AS checked_product,
			r.dispatch_conflict OR (r.legacy_product IS NOT NULL AND (
				coalesce(r.explicit_product<>r.legacy_product,0) OR EXISTS(SELECT 1 FROM checks c
					WHERE c.task_id=:task AND c.run_id=r.id AND c.attempt=r.checks_attempt
						AND nullif(c.product_id,'')<>r.legacy_product))) AS product_conflict
		FROM owner_checks r
		LEFT JOIN events b ON b.id=coalesce(CASE WHEN r.kind='recheck' THEN (
			SELECT min(id) FROM events e WHERE e.task_id=:task AND e.run_id=r.id AND e.kind='recheck_completed'
				AND e.id>r.checks_id AND (r.settlement_id IS NULL OR e.id<r.settlement_id)
				AND (r.next_event IS NULL OR e.id<r.next_event)
		) END,r.settlement_id)
	), product_binding AS MATERIALIZED (
		SELECT boundary_id,boundary_kind,boundary_at,boundary_detail,legacy_product,product_conflict,
			coalesce(:product,CASE WHEN :recheck_settled AND boundary_kind='recheck_completed'
				AND json_extract(boundary_detail,'$.passed')=1 AND json_type(boundary_detail,'$.product_id')='text'
				THEN nullif(json_extract(boundary_detail,'$.product_id'),'') END,legacy_product) AS product_id
		FROM owner_boundaries WHERE id=:run
	), publication_cutoff AS (
		SELECT b.boundary_id AS id,coalesce(b.boundary_at,:settled_at) AS settled_at,c.id AS checks_id,c.created_at AS checks_at,
			:recheck_settled AND NOT b.product_conflict AND CASE
				WHEN b.boundary_id IS NULL THEN c.created_at<=:settled_at
				WHEN b.boundary_kind='recheck_completed' THEN json_extract(b.boundary_detail,'$.passed')=1
					AND json_extract(b.boundary_detail,'$.checks_passed') IS NOT 0
					AND (json_type(b.boundary_detail,'$.product_id') IS NULL OR json_extract(b.boundary_detail,'$.product_id')=b.product_id)
				ELSE b.boundary_id>c.id AND json_extract(b.boundary_detail,'$.outcome') IN ('completed','passed')
			END AS successful
		FROM product_binding b LEFT JOIN events c ON c.id=:checks_event
	)`

const runComparePublicationReceipts = `
	, task_product AS (
		SELECT product_json AS d,json_extract(product_json,'$.host_finalization') AS h,
			json_extract(product_json,'$.task_input') AS input,origin_kind,active_run_id,worktree_path
		FROM tasks WHERE id=:task
	), receipts AS (
		SELECT id,run_id,created_at,detail_json AS d
		FROM events WHERE task_id=:task AND kind='host_git_finalization'
			AND coalesce(nullif(json_extract(detail_json,'$.run_id'),''),run_id)=run_id
		UNION ALL
		SELECT NULL,json_extract(h,'$.run_id'),NULL,h FROM task_product
		WHERE json_extract(h,'$.product_id')=json_extract(d,'$.product_id')
	), publication_receipts AS MATERIALIZED (
		SELECT id,run_id,created_at,nullif(json_extract(d,'$.product_id'),'') AS product_id,
			json_extract(d,'$.verified_run_id') AS verified_run_id,nullif(json_extract(d,'$.commit'),'') AS recorded_commit,
			json_extract(d,'$.state') AS state,nullif(json_extract(d,'$.candidate_commit'),'') AS candidate_commit,
			CASE WHEN json_extract(d,'$.state')='completed'
				AND coalesce(json_extract(d,'$.candidate_commit')=json_extract(d,'$.commit'),1)
				THEN nullif(json_extract(d,'$.commit'),'') END AS commit_oid
		FROM receipts
		WHERE json_extract(d,'$.state') IN ('pending','blocked','completed')
			AND nullif(json_extract(d,'$.product_id'),'') IS NOT NULL
	)`

func readRunCompareProduct(ctx context.Context, tx *sql.Tx, task ports.TaskID, side *ports.RunCompareSide, attempt *ports.Attempt, settledAt *float64, completed bool) error {
	var checkProduct *ports.ProductID
	if side.ProductID == nil {
		// Legacy completion events can omit the product. Only use check rows
		// that agree on the product and belong to the selected attempt.
		for _, check := range side.Checks {
			if !record.Equal(check.Receipt.Binding.Attempt, attempt) {
				continue
			}
			product := check.Receipt.Binding.ProductID
			if product == nil || *product == "" || checkProduct != nil && *checkProduct != *product {
				checkProduct = nil
				break
			}
			checkProduct = product
		}
	}
	isRecheck := side.Kind == ports.RunRecheck
	recheckPassed := isRecheck && side.ChecksPassed != nil && *side.ChecksPassed
	recheckSettled := recheckPassed && completed
	if recheckSettled && side.ProductID == nil {
		side.ProductID = checkProduct
	}

	var boundProduct, retained, finalizationProduct *ports.ProductID
	var retainedCommit, publishedCommit *ports.GitOID
	var publishedEvent *ports.EventID
	var publishedAt *float64
	var retentionOnly bool
	var retainedRevision *ports.Revision
	var retainedSHA *ports.SHA256
	var productConflict bool
	scope := []any{
		sql.Named("task", task), sql.Named("run", side.RunID), sql.Named("product", side.ProductID),
		sql.Named("is_recheck", isRecheck), sql.Named("recheck_settled", recheckSettled),
		sql.Named("checks_event", side.ChecksEventID), sql.Named("settled_at", settledAt),
	}
	args := append(scope, sql.Named("attempt", attempt), sql.Named("recheck_passed", recheckPassed),
		sql.Named("host_retry", side.Kind == ports.RunHostGit), sql.Named("run_completed", completed),
		sql.Named("checks_passed", side.ChecksPassed))
	err := tx.QueryRowContext(ctx, runComparePublicationBoundary+runComparePublicationReceipts+`
	, generation AS (
		SELECT max(id) FILTER (WHERE before_run) AS started, min(id) FILTER (WHERE NOT before_run) AS replaced
		FROM (
			SELECT g.id,CASE WHEN a.event_id IS NULL THEN g.created_at<=a.created_at ELSE g.id<a.event_id END AS before_run
			FROM events g CROSS JOIN run_anchor a WHERE g.task_id=:task AND g.kind='task_generation'
		)
	), retained AS (
		SELECT d,input FROM task_product CROSS JOIN product_binding b
		WHERE (json_extract(d,'$.run_id')=:run
				OR (coalesce(json_extract(d,'$.run_id'),'')='' AND origin_kind='child_task'
					AND active_run_id=:run AND json_extract(input,'$.run_id')=:run
					AND json_extract(d,'$.worktree')=worktree_path))
			AND (b.product_id IS NULL OR json_extract(d,'$.product_id')=b.product_id)
			AND ((:recheck_passed AND b.product_id IS NOT NULL) OR :attempt IS NULL OR json_extract(d,'$.attempt') IS NULL
				OR json_extract(d,'$.attempt')=:attempt OR nullif(json_extract(d,'$.producing_run_id'),'')<>:run)
	), bounded_receipts AS MATERIALIZED (
		SELECT p.* FROM publication_receipts p JOIN owner_boundaries r ON r.id=p.run_id
		WHERE p.id>=r.event_id AND (r.next_event IS NULL OR p.id<r.next_event)
	), finalization_ends AS (
		-- The publisher settles the run immediately before appending its receipt.
		-- Use the first matching completion, including when a recovery has no
		-- preliminary settlement event. Later events cannot extend this window.
		SELECT r.id AS run_id,min(p.id) AS event_id
		FROM owner_boundaries r JOIN bounded_receipts p ON p.run_id=r.id
		WHERE r.completed AND NOT coalesce(r.product_conflict,0) AND p.commit_oid IS NOT NULL
			AND (r.checked_product IS NULL OR p.product_id=r.checked_product)
			AND (r.boundary_outcome='blocked' AND p.id>r.boundary_id
				OR r.boundary_id IS NULL AND (r.kind IN ('initial','resume','recheck') OR r.kind='host_finalize' AND p.created_at>r.settled_at))
			AND (r.kind='host_finalize' OR r.checks_passed=1 AND p.id>r.checks_id
				AND (r.boundary_id IS NULL OR r.boundary_id>r.checks_id))
			AND (r.kind<>'recheck' OR p.verified_run_id=r.id)
			-- Prefer the candidate OpenPublication records after preliminary
			-- settlement. The opening pending receipt also works when passing
			-- checks survived but the candidate is missing.
			AND (SELECT coalesce(p.commit_oid=q.candidate_commit,r.kind<>'host_finalize' OR p.created_at<=r.settled_at)
				FROM bounded_receipts q
				WHERE q.run_id=r.id AND q.product_id=p.product_id AND q.state='pending' AND q.id<p.id
					AND q.created_at<=r.settled_at
					AND (r.kind='host_finalize' OR q.id>r.checks_id)
					AND (r.kind<>'recheck' OR q.verified_run_id=r.id)
					AND (r.boundary_id IS NULL OR q.id<r.boundary_id OR q.candidate_commit IS NOT NULL)
				ORDER BY (q.candidate_commit IS NOT NULL) DESC,q.id DESC LIMIT 1)
		GROUP BY r.id
	), receipt_owners AS (
		SELECT p.*,r.kind AS owner_kind,r.seq AS owner_seq,r.created_at AS owner_created_at,e.id IS NOT NULL AS in_owner_window,
			r.event_id AS owner_event,r.completed AS owner_completed,
			CASE WHEN r.boundary_kind='recheck_completed' OR r.boundary_outcome IN ('completed','passed')
				THEN r.boundary_id END AS owner_success_event,
			CASE WHEN r.boundary_kind='recheck_completed' OR r.boundary_outcome IN ('completed','passed')
				THEN r.boundary_at ELSE r.settled_at END AS owner_settled_at,
			CASE
				WHEN NOT coalesce(r.completed,0) THEN 0
				WHEN r.product_conflict THEN 0
				WHEN r.kind<>'host_finalize' AND r.checked_product<>p.product_id THEN 0
				WHEN r.kind='recheck' AND (r.checks_passed IS NOT 1
					OR (r.boundary_id IS NOT NULL AND r.boundary_id<=r.checks_id)
					OR (r.boundary_kind='recheck_completed' AND
						(json_extract(r.boundary_detail,'$.passed') IS NOT 1
							OR json_extract(r.boundary_detail,'$.product_id') IS NOT p.product_id))) THEN 0
				-- A documented completion with an event uses that event's
				-- eligibility. Only a genuinely nested-only receipt can stand alone.
				WHEN p.id IS NULL THEN (r.kind<>'recheck' OR p.verified_run_id=r.id)
					AND NOT EXISTS(SELECT 1 FROM publication_receipts e
						WHERE e.id IS NOT NULL AND e.run_id=p.run_id AND e.product_id=p.product_id
							AND e.state='completed' AND e.recorded_commit=p.recorded_commit)
				WHEN e.id IS NULL THEN 0
				WHEN f.event_id IS NOT NULL THEN p.id<=f.event_id
				WHEN r.boundary_outcome='blocked' THEN p.state<>'completed' AND p.created_at<=r.settled_at
				WHEN r.boundary_id IS NOT NULL THEN p.id<r.boundary_id
				WHEN r.kind='recheck' AND EXISTS(SELECT 1 FROM bounded_receipts q
					WHERE q.run_id=r.id AND q.product_id=p.product_id AND q.state='pending'
						AND q.id>r.checks_id AND q.created_at<=r.settled_at AND q.verified_run_id=r.id)
					THEN p.state<>'completed' AND p.created_at<=r.settled_at
				WHEN r.kind='recheck' THEN p.created_at<r.settled_at
					OR (p.created_at=r.settled_at AND r.checks_at=r.settled_at AND p.id<r.checks_id)
				ELSE p.created_at<=r.settled_at
			END AS owner_eligible
		FROM publication_receipts p LEFT JOIN owner_boundaries r ON r.id=p.run_id
		LEFT JOIN bounded_receipts e ON e.id=p.id LEFT JOIN finalization_ends f ON f.run_id=p.run_id
	), applicable_publications AS (
		SELECT p.* FROM receipt_owners p CROSS JOIN generation g
		LEFT JOIN events started ON started.id=g.started LEFT JOIN events replaced ON replaced.id=g.replaced
		WHERE p.run_id=:run OR CASE
			WHEN p.id IS NOT NULL THEN p.id>coalesce(g.started,0) AND (g.replaced IS NULL OR p.id<g.replaced)
				AND coalesce(p.owner_event>coalesce(g.started,0),1)
				AND (:is_recheck OR p.verified_run_id=:run)
			WHEN :is_recheck AND p.owner_seq IS NOT NULL THEN CASE WHEN p.owner_event IS NOT NULL
				THEN p.owner_event>coalesce(g.started,0) AND (g.replaced IS NULL OR p.owner_event<g.replaced)
				ELSE (g.started IS NULL OR p.owner_created_at>=started.created_at)
					AND (g.replaced IS NULL OR p.owner_created_at<=replaced.created_at) END
			ELSE EXISTS(SELECT 1 FROM retained)
		END
	), publication_eligibility AS MATERIALIZED (
		SELECT p.*,p.owner_eligible AND CASE
			WHEN p.run_id=:run THEN :run_completed AND (NOT :is_recheck OR :recheck_settled)
			WHEN NOT w.successful OR p.owner_seq>=a.seq THEN 0
			WHEN w.id IS NOT NULL AND coalesce(p.id,p.owner_success_event) IS NOT NULL
				THEN coalesce(p.id,p.owner_success_event)<w.id
			ELSE coalesce(p.created_at,p.owner_settled_at)<w.settled_at
				OR (coalesce(p.created_at,p.owner_settled_at)=w.settled_at
					AND w.checks_at=w.settled_at AND coalesce(p.id,p.owner_success_event)<w.checks_id)
		END AS can_publish
		FROM applicable_publications p CROSS JOIN publication_cutoff w CROSS JOIN run_anchor a
	), owner_history AS (
		-- A nested completion can advance matching pending-only history within
		-- the selected boundary. Use the latest eligible event across products.
		SELECT p.*,
			first_value(CASE WHEN can_publish THEN id END) OVER owner AS latest_id,
			first_value(state) OVER owner AS latest_state,
			first_value(product_id) OVER owner AS latest_product,
			first_value(candidate_commit) OVER owner AS latest_candidate,
			count(*) FILTER (WHERE id IS NOT NULL AND can_publish AND state<>'pending')
				OVER (PARTITION BY run_id,product_id) AS terminal_count
		FROM publication_eligibility p
		WINDOW owner AS (PARTITION BY run_id ORDER BY CASE WHEN can_publish THEN id END DESC)
	), receipts_with_order AS (
		SELECT p.*,p.id IS NULL AND p.can_publish AND p.commit_oid IS NOT NULL AS nested_completion
		FROM owner_history p WHERE p.id IS NOT NULL OR p.latest_id IS NULL OR (
			p.owner_completed AND p.commit_oid IS NOT NULL AND p.latest_state='pending'
			AND p.latest_product=p.product_id AND (p.latest_candidate IS NULL OR p.latest_candidate=p.commit_oid)
			AND p.terminal_count=0
		)
	), owned AS (
		-- Prefer evidence available at settlement. Keep an ineligible receipt
		-- only to bind the product and prevent an unproven commit fallback.
		SELECT p.id,p.created_at,p.product_id,CASE WHEN p.can_publish THEN p.commit_oid END AS commit_oid,coalesce(p.can_publish,0) AS eligible
		FROM receipts_with_order p CROSS JOIN product_binding b WHERE p.run_id=:run
			AND (b.product_id IS NULL OR p.product_id=b.product_id OR (:host_retry AND p.id IS NOT NULL))
		ORDER BY coalesce(p.can_publish,0) DESC,p.nested_completion DESC,p.in_owner_window DESC,p.id IS NOT NULL,p.id DESC LIMIT 1
	), historical_receipts AS (
		SELECT p.*,row_number() OVER (PARTITION BY p.run_id ORDER BY p.nested_completion DESC,p.id IS NOT NULL,p.id DESC) AS newest
		FROM receipts_with_order p CROSS JOIN product_binding b
		WHERE :is_recheck AND p.can_publish AND p.owner_seq IS NOT NULL AND p.run_id<>:run
			AND (p.product_id=b.product_id OR p.owner_kind='host_finalize')
	), inherited AS (
		SELECT p.id,p.created_at,p.product_id,p.commit_oid FROM historical_receipts p
		WHERE p.newest=1 AND p.product_id=(SELECT product_id FROM product_binding) AND p.commit_oid IS NOT NULL
		ORDER BY p.id DESC,p.owner_settled_at DESC LIMIT 1
	) SELECT b.product_id,(SELECT nullif(json_extract(d,'$.product_id'),'') FROM retained),
		-- Document commits can describe cleanup. A relevant host receipt must
		-- govern these too, even if it is pending, blocked, or too late.
		(SELECT coalesce(nullif(json_extract(d,'$.commit'),''),nullif(json_extract(d,'$.retained_commit'),''))
			FROM retained WHERE (NOT :host_retry OR :run_completed)
				AND (NOT :is_recheck OR :run_completed AND coalesce(:checks_passed,1))
				AND NOT EXISTS(SELECT 1 FROM applicable_publications p
				WHERE p.product_id=json_extract(retained.d,'$.product_id'))),
		-- Late owned receipts can bind identity when no timely evidence exists.
		CASE WHEN o.eligible OR i.product_id IS NULL THEN o.product_id ELSE i.product_id END,
		CASE WHEN o.eligible OR i.product_id IS NULL THEN o.commit_oid ELSE i.commit_oid END,
		CASE WHEN o.eligible OR i.product_id IS NULL THEN o.id ELSE i.id END,
		CASE WHEN o.eligible OR i.product_id IS NULL THEN o.created_at ELSE i.created_at END,
		EXISTS(SELECT 1 FROM retained WHERE nullif(json_extract(d,'$.commit'),'') IS NULL),
		(SELECT json_extract(input,'$.revision') FROM retained WHERE json_extract(input,'$.run_id')=:run
			AND json_type(input,'$.revision')='integer'),
		(SELECT json_extract(input,'$.sha256') FROM retained WHERE json_extract(input,'$.run_id')=:run
			AND json_type(input,'$.sha256')='text'),
		b.product_conflict OR coalesce(b.boundary_kind='recheck_completed' AND b.boundary_id>:checks_event
			AND (json_type(b.boundary_detail,'$.passed')='false' OR json_type(b.boundary_detail,'$.checks_passed')='false'
				OR nullif(json_extract(b.boundary_detail,'$.product_id'),'')<>b.product_id
				OR nullif(json_extract(b.boundary_detail,'$.product_id'),'')<>b.legacy_product),0)
	FROM product_binding b LEFT JOIN owned o ON true LEFT JOIN inherited i ON true`, args...).
		Scan(&boundProduct, &retained, &retainedCommit, &finalizationProduct, &publishedCommit, &publishedEvent, &publishedAt, &retentionOnly, &retainedRevision, &retainedSHA, &productConflict)
	if err != nil {
		return err
	}
	side.ProductSource = "run_product_binding"
	side.ProductID = boundProduct
	if retained != nil && (side.Kind != ports.RunHostGit || finalizationProduct == nil || *retained == *finalizationProduct) {
		side.ProductSource, side.RetentionOnly = "task_product", retentionOnly
		side.ProductID, side.Commit = retained, retainedCommit
		if side.InputRevision == nil && side.InputSHA256 == nil &&
			retainedRevision != nil && *retainedRevision >= 0 && retainedSHA != nil && contract.ValidSHA(*retainedSHA) {
			side.InputRevision, side.InputSHA256 = retainedRevision, retainedSHA
		}
	}
	if finalizationProduct != nil && (side.ProductID == nil || *side.ProductID == *finalizationProduct) {
		side.ProductSource, side.RetentionOnly = "host_git_finalization", false
		side.ProductEventID, side.ProductAt = publishedEvent, publishedAt
		side.ProductID, side.Commit = finalizationProduct, publishedCommit
	}
	if side.ProductID == nil {
		side.ProductID = checkProduct
	}
	if side.ProductID == nil && attempt != nil {
		side.ProductID, err = readRunCompareObservedProduct(ctx, tx, task, side.RunID, *attempt)
	}
	if productConflict {
		side.Commit = nil
	}
	return err
}

func readRunCompareObservedProduct(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID, attempt ports.Attempt) (*ports.ProductID, error) {
	var raw string
	var dispatch ports.EventID
	err := tx.QueryRowContext(ctx, `WITH latest AS (
		SELECT id FROM events
		WHERE task_id=?1 AND run_id=?2 AND kind='worker_dispatch_open'
			AND json_type(detail_json,'$.attempt')='integer' AND json_extract(detail_json,'$.attempt')=?4
		ORDER BY id DESC LIMIT 1
	) SELECT e.detail_json,latest.id FROM latest JOIN events e
		ON e.id>latest.id AND json_extract(e.detail_json,'$.dispatch_id')=latest.id
		WHERE e.task_id=?1 AND e.run_id=?2 AND e.kind=?3
			AND json_extract(e.detail_json,'$.attempt')=?4
		ORDER BY e.id DESC LIMIT 1`, task, run, ports.AttemptAfterEvent, attempt).Scan(&raw, &dispatch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var after ports.AttemptBoundary
	if json.Unmarshal([]byte(raw), &after) != nil || after.Task != task ||
		after.AttemptSelector != (ports.AttemptSelector{Run: run, Attempt: attempt}) || after.Dispatch != dispatch {
		return nil, nil
	}
	snapshot := after.Snapshot
	if snapshot == nil || !contract.ValidOID(snapshot.Base) || !contract.ValidOID(snapshot.Tree) ||
		!contract.ValidOID(snapshot.Head) || !contract.ValidProduct(snapshot.Product) {
		return nil, nil
	}
	return &snapshot.Product, nil
}

func readRunCompareUsage(ctx context.Context, tx *sql.Tx, task ports.TaskID, side *ports.RunCompareSide, settled bool) error {
	var complete bool
	var provider, source, scope string
	var actual, estimated *float64
	// Use the set of attempts witnessed by both historical starts and dispatches.
	err := tx.QueryRowContext(ctx, effectiveUsage+`, attempts AS (
		SELECT DISTINCT CASE WHEN json_type(detail_json,'$.attempt')='integer' AND json_extract(detail_json,'$.attempt')>0
			THEN json_extract(detail_json,'$.attempt') END AS attempt FROM events
		WHERE task_id=?1 AND run_id=?2 AND kind IN ('worker_started','worker_dispatch_open')
	), measured AS (
		SELECT d,CASE WHEN json_type(d,'$.attempt')='integer' THEN json_extract(d,'$.attempt') END AS attempt,
			json_extract(d,'$.provider') AS provider,
			json_extract(d,'$.source') AS source,json_extract(d,'$.scope') AS scope FROM effective WHERE run_id=?2
	) SELECT count(*)>0 AND NOT EXISTS(SELECT 1 FROM attempts a WHERE NOT EXISTS(SELECT 1 FROM measured m WHERE m.attempt=a.attempt))
		AND NOT EXISTS(SELECT 1 FROM measured m WHERE NOT EXISTS(SELECT 1 FROM attempts a WHERE a.attempt=m.attempt)),
		CASE WHEN count(DISTINCT json_array(provider,source,scope))=1 THEN coalesce(min(provider),'') ELSE '' END,
		coalesce(min(source),''),coalesce(min(scope),''),
		CASE WHEN count(CASE WHEN json_type(d,'$.input_tokens')='integer' AND json_extract(d,'$.input_tokens')>=0 THEN 1 END)=count(*)
			THEN sum(json_extract(d,'$.input_tokens')) END,
		CASE WHEN count(CASE WHEN json_type(d,'$.output_tokens')='integer' AND json_extract(d,'$.output_tokens')>=0 THEN 1 END)=count(*)
			THEN sum(json_extract(d,'$.output_tokens')) END,
		CASE WHEN count(CASE WHEN json_type(d,'$.total_tokens')='integer' AND json_extract(d,'$.total_tokens')>=0 THEN 1 END)=count(*)
			THEN sum(json_extract(d,'$.total_tokens')) END,
		CASE WHEN count(CASE WHEN json_type(d,'$.native_cost') IN ('real','integer') AND json_extract(d,'$.native_cost')>=0
			AND json_extract(d,'$.currency')='USD' THEN 1 END)=count(*) THEN sum(json_extract(d,'$.native_cost')) END,
		CASE WHEN count(CASE WHEN json_type(d,'$.estimated_cost') IN ('real','integer') AND json_extract(d,'$.estimated_cost')>=0
			AND json_extract(d,'$.estimated_currency')='USD' THEN 1 END)=count(*) THEN sum(json_extract(d,'$.estimated_cost')) END
		FROM measured`, task, side.RunID).
		Scan(&complete, &provider, &source, &scope, &side.InputTokens.Value, &side.OutputTokens.Value, &side.TotalTokens.Value, &actual, &estimated)
	if err != nil {
		return err
	}
	compareScope := ""
	if contract.ValidAlias(provider) && contract.ValidAlias(source) && contract.ValidAlias(scope) {
		compareScope = "worker_invocations:" + provider + ":" + source + ":" + scope
	}
	partial := !settled || !complete
	for _, metric := range []*ports.RunMeasurement[int64]{&side.InputTokens, &side.OutputTokens, &side.TotalTokens} {
		if metric.Value != nil {
			metric.Scope, metric.Basis, metric.Partial = compareScope, "actual", partial
		}
	}
	switch {
	case actual != nil && !math.IsInf(*actual, 0):
		side.CostUSD = ports.RunMeasurement[float64]{Value: actual, Scope: compareScope, Basis: "actual", Partial: partial}
	case estimated != nil && !math.IsInf(*estimated, 0):
		side.CostUSD = ports.RunMeasurement[float64]{Value: estimated, Scope: compareScope, Basis: "estimated", Partial: partial}
	}
	return nil
}
