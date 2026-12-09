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

// A legacy advisory completion may have no run error code. Its final check
// outcome stays with the run when the task moves on to a recheck.
const runCompareLegacyAdvisory = `coalesce(
	(r.phase='settled' AND r.outcome='completed' AND (r.error_code='CHECKS_FAILED'
		OR (SELECT json_type(e.detail_json,'$.passed')='false' FROM events e
			WHERE e.task_id=r.task_id AND e.run_id=r.id AND e.kind='checks_finished'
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
	err = tx.QueryRowContext(ctx, `WITH baseline AS (
		SELECT r.id,r.rowid AS seq FROM runs r JOIN tasks t ON t.id=r.task_id
		WHERE r.task_id=?1 AND r.phase='settled' AND (r.outcome IN ('failed','blocked') OR `+runCompareLegacyAdvisory+`)
		ORDER BY r.rowid DESC LIMIT 1
	) SELECT baseline.id,r.id FROM baseline JOIN runs r ON r.rowid>baseline.seq
		JOIN tasks t ON t.id=r.task_id
		WHERE r.task_id=?1 AND (r.kind IN ('resume','recheck')
			OR (r.phase='settled' AND r.outcome IN ('completed','passed') AND NOT `+runCompareLegacyAdvisory+`))
		ORDER BY r.rowid DESC LIMIT 1`, task).Scan(&pair.LeftRunID, &pair.RightRunID)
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
		view.Left, err = s.readRunCompareSide(ctx, tx, task, pair.LeftRunID)
		if err != nil {
			return err
		}
		view.Right, err = s.readRunCompareSide(ctx, tx, task, pair.RightRunID)
		return err
	})
	if err != nil {
		return out, err
	}
	return view, nil
}

func (s *Local) readRunCompareSide(ctx context.Context, tx *sql.Tx, taskID ports.TaskID, run ports.RunID) (side ports.RunCompareSide, err error) {
	side.RunID = run
	facts := task.CriterionFacts{TaskID: taskID, RunID: &run}
	var phase ports.RunState
	var created float64
	var settled *float64
	if err = tx.QueryRowContext(ctx, `SELECT r.kind,r.phase,coalesce(r.outcome,r.phase),r.created_at,r.settled_at,`+runCompareLegacyAdvisory+`
		FROM runs r JOIN tasks t ON t.id=r.task_id WHERE r.task_id=? AND r.id=?`, taskID, run).
		Scan(&side.Kind, &phase, &side.State, &created, &settled, &facts.LegacyAdvisory); err != nil {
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
	if err = readRunCompareUsage(ctx, tx, taskID, &side, phase == ports.RunSettled); err != nil {
		return side, err
	}

	// Prefer the run's frozen input snapshot to attempt evidence. Reviewer
	// dispatches carry a digest without an input revision.
	err = tx.QueryRowContext(ctx, `WITH evidence AS (
		SELECT id,kind,detail_json AS d,json_extract(detail_json,'$.attempt') AS attempt
		FROM events WHERE task_id=?1 AND run_id=?2 AND kind IN
			('run_prepared','task_input_snapshot','worker_started','worker_dispatch_open','verification_dispatch_open','checks_finished','guardrail_violation')
	), selected AS (
		SELECT max(attempt) AS attempt FROM (
			SELECT attempt FROM evidence WHERE kind IN ('worker_started','worker_dispatch_open','verification_dispatch_open','checks_finished','guardrail_violation')
				AND json_type(d,'$.attempt')='integer'
			UNION ALL SELECT attempt FROM checks WHERE task_id=?1 AND run_id=?2
		) WHERE typeof(attempt)='integer' AND attempt>0
	), finished AS (
		SELECT id,d FROM evidence WHERE kind='checks_finished' AND attempt IS (SELECT attempt FROM selected)
		ORDER BY id DESC LIMIT 1
	), check_dispatch AS (
		SELECT id,d FROM evidence WHERE kind='verification_dispatch_open' AND json_extract(d,'$.source')='checks'
			AND json_type(d,'$.attempt')='integer' AND attempt=(SELECT attempt FROM selected)
		ORDER BY id DESC LIMIT 1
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
	) SELECT (SELECT coalesce(json_extract(d,'$.revision'),json_extract(d,'$.input_revision')) FROM input),
		(SELECT coalesce(json_extract(d,'$.sha256'),json_extract(d,'$.input_sha256')) FROM input),
		(SELECT id FROM finished),(SELECT json_extract(d,'$.passed') FROM finished),(SELECT json_extract(d,'$.failure') FROM finished),
		(SELECT attempt FROM selected),
		CASE WHEN NOT EXISTS(SELECT 1 FROM finished) AND (?3='recheck' OR (
			SELECT json_type(d,'$.verification_only')='true' FROM evidence
			WHERE kind='run_prepared' ORDER BY id DESC LIMIT 1
		)) THEN coalesce((SELECT nullif(json_extract(d,'$.product_id'),'') FROM check_dispatch),
			(SELECT json_extract(d,'$.product_id') FROM guardrail))
		ELSE (SELECT json_extract(d,'$.product_id') FROM finished) END,
		(SELECT json_extract(d,'$.generation') FROM evidence WHERE kind IN ('run_prepared','task_input_snapshot')
			AND json_type(d,'$.generation')='integer' ORDER BY (kind='run_prepared') DESC,id DESC LIMIT 1)`, taskID, run, side.Kind).
		Scan(&side.InputRevision, &side.InputSHA256, &side.ChecksEventID, &side.ChecksPassed, &side.ChecksFailure,
			&facts.Attempt, &side.ProductID, &facts.Generation)
	if err != nil {
		return side, err
	}
	if side.Checks, err = s.readRunCompareChecks(ctx, tx, taskID, run, facts.Attempt); err != nil {
		return side, err
	}
	if err = readRunCompareProduct(ctx, tx, taskID, &side, facts.Attempt); err != nil {
		return side, err
	}
	facts.ProductID = side.ProductID
	if side.InputRevision != nil && side.InputSHA256 != nil && *side.InputSHA256 != "" {
		facts.Inputs = &ports.InputSnapshot{Revision: *side.InputRevision, Digest: *side.InputSHA256}
	}
	err = s.readRunCompareCriteria(ctx, tx, &side, facts)
	return side, err
}

func (s *Local) readRunCompareChecks(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID, attempt *ports.Attempt) ([]ports.RunCompareCheck, error) {
	// Keep legacy run-bound rows visible without assigning them an attempt.
	checks, err := readRows(ctx, tx, func(row scanner) (c ports.CheckReceipt, err error) {
		c.Proof = ports.ProofRef{Source: ports.ProofHostCheck, Instance: s.instance,
			Binding: ports.ProofBinding{TaskID: task, RunID: &run}}
		err = row.Scan(&c.Proof.RowID, &c.Proof.Binding.Attempt, &c.Criterion, &c.State,
			&c.Proof.ReceiptID, &c.Proof.Binding.ProductID, &c.Proof.Binding.Base)
		return
	}, `SELECT id,attempt,criterion_id,state,receipt_id,product_id,base_commit FROM checks
		WHERE task_id=? AND run_id=? AND (attempt IS NULL OR attempt=?) ORDER BY id`, task, run, attempt)
	if err != nil {
		return nil, err
	}
	if err = s.bindCheckSources(ctx, tx, checks); err != nil {
		return nil, err
	}
	out := make([]ports.RunCompareCheck, 0, len(checks))
	for _, check := range checks {
		out = append(out, ports.RunCompareCheck{CriterionID: check.Criterion, State: check.State, Receipt: check.Proof})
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
		facts.Checks = []ports.CheckReceipt{{Criterion: id, State: check.State, Proof: proof}}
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

func readRunCompareProduct(ctx context.Context, tx *sql.Tx, task ports.TaskID, side *ports.RunCompareSide, attempt *ports.Attempt) error {
	var retained, finalizationProduct *ports.ProductID
	var retainedCommit, publishedCommit *ports.GitOID
	var retainedRevision *ports.Revision
	var retainedSHA *ports.SHA256
	// A task only retains its current product. Historical commits require a
	// run-bound publication witness and must match the selected product.
	// Successful rechecks can copy a product document with the original
	// producing attempt, even when that document has no producing_run_id.
	// Python child products bind through the active run's input and worktree.
	verifiedRecheck := side.Kind == ports.RunRecheck && side.ChecksPassed != nil && *side.ChecksPassed &&
		side.ProductID != nil && *side.ProductID != ""
	// A host-finalization retry has its own receipt, while the retained product
	// document still names the producing run. Only completed receipts certify publication.
	err := tx.QueryRowContext(ctx, `WITH finalization AS (
		SELECT json_extract(detail_json,'$.product_id') AS product_id,
			CASE WHEN json_extract(detail_json,'$.state')='completed'
				THEN nullif(json_extract(detail_json,'$.commit'),'') END AS commit_oid
		FROM events WHERE task_id=?1 AND kind='host_git_finalization'
			AND nullif(json_extract(detail_json,'$.product_id'),'') IS NOT NULL
			AND (?3 IS NULL OR json_extract(detail_json,'$.product_id')=?3)
			AND CASE WHEN ?6='host_finalize' THEN run_id=?2
				AND json_extract(detail_json,'$.state') IN ('pending','blocked','completed')
			ELSE (run_id=?2 OR json_extract(detail_json,'$.verified_run_id')=?2)
				AND json_extract(detail_json,'$.state')='completed'
				AND nullif(json_extract(detail_json,'$.commit'),'') IS NOT NULL END
		ORDER BY id DESC LIMIT 1
	), retained AS (
		SELECT product_json AS d,json_extract(product_json,'$.host_finalization') AS h,
			json_extract(product_json,'$.task_input') AS input
		FROM tasks WHERE id=?1
			AND (json_extract(product_json,'$.run_id')=?2
				OR (coalesce(json_extract(product_json,'$.run_id'),'')='' AND origin_kind='child_task'
					AND active_run_id=?2 AND json_extract(product_json,'$.task_input.run_id')=?2
					AND json_extract(product_json,'$.worktree')=worktree_path))
			AND (?3 IS NULL OR json_extract(product_json,'$.product_id')=?3)
			AND (?6<>'host_finalize' OR NOT EXISTS(SELECT 1 FROM finalization)
				OR json_extract(product_json,'$.product_id')=(SELECT product_id FROM finalization))
			AND (?5 OR ?4 IS NULL OR json_extract(product_json,'$.attempt') IS NULL
				OR json_extract(product_json,'$.attempt')=?4 OR nullif(json_extract(product_json,'$.producing_run_id'),'')<>?2)
	) SELECT (SELECT nullif(json_extract(d,'$.product_id'),'') FROM retained),
		(SELECT coalesce(CASE WHEN json_extract(h,'$.state')='completed'
				AND json_extract(h,'$.product_id')=json_extract(d,'$.product_id')
				AND coalesce(json_extract(h,'$.candidate_commit')=json_extract(h,'$.commit'),1)
			THEN nullif(json_extract(h,'$.commit'),'') END,
			nullif(json_extract(d,'$.commit'),''),nullif(json_extract(d,'$.retained_commit'),'')) FROM retained),
		(SELECT product_id FROM finalization), (SELECT commit_oid FROM finalization),
		(SELECT json_extract(input,'$.revision') FROM retained WHERE json_extract(input,'$.run_id')=?2
			AND json_type(input,'$.revision')='integer'),
		(SELECT json_extract(input,'$.sha256') FROM retained WHERE json_extract(input,'$.run_id')=?2
			AND json_type(input,'$.sha256')='text')`, task, side.RunID, side.ProductID, attempt, verifiedRecheck, side.Kind).
		Scan(&retained, &retainedCommit, &finalizationProduct, &publishedCommit, &retainedRevision, &retainedSHA)
	if err != nil {
		return err
	}
	if retained != nil {
		side.ProductID, side.Commit = retained, retainedCommit
		if side.InputRevision == nil && side.InputSHA256 == nil &&
			retainedRevision != nil && *retainedRevision >= 0 && retainedSHA != nil && contract.ValidSHA(*retainedSHA) {
			side.InputRevision, side.InputSHA256 = retainedRevision, retainedSHA
		}
	}
	if finalizationProduct != nil && (side.ProductID == nil || *side.ProductID == *finalizationProduct) {
		side.ProductID, side.Commit = finalizationProduct, publishedCommit
	}
	if side.ProductID == nil {
		// Older check rows can identify a product even without checks_finished.
		for _, check := range side.Checks {
			if !record.Equal(check.Receipt.Binding.Attempt, attempt) {
				continue
			}
			product := check.Receipt.Binding.ProductID
			if product == nil || side.ProductID != nil && *side.ProductID != *product {
				side.ProductID = nil
				break
			}
			side.ProductID = product
		}
	}
	if side.ProductID == nil && attempt != nil {
		side.ProductID, err = readRunCompareObservedProduct(ctx, tx, task, side.RunID, *attempt)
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
