package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type migrationDispatch struct {
	checkDispatch
	Round      *int                   `json:"round"`
	Member     *string                `json:"member_id"`
	Phase      *ports.ReviewPhase     `json:"phase"`
	Dispatch   ports.EventID          `json:"dispatch_id"`
	Reconciled ports.EventID          `json:"reconciled_event_id"`
	State      ports.EffectState      `json:"state"`
	Exit       ports.ErrorCode        `json:"exit_reason"`
	Passed     *bool                  `json:"passed"`
	Execution  string                 `json:"execution"`
	Executor   *ports.ProcessIdentity `json:"executor"`
	Child      *ports.ProcessIdentity `json:"child"`
	Process    *ports.ProcessIdentity `json:"process"`
}

// A dispatch can run several children in sequence. An exit must identify the
// child that started, even when the final receipt repeats the exit verbatim.
type migrationVerificationChild struct {
	process *ports.ProcessIdentity
	exited  bool
}

func (c *migrationVerificationChild) observe(kind string, process *ports.ProcessIdentity) bool {
	if process == nil || process.PID < 1 || process.Birth == "" {
		return false
	}
	if kind == "verification_child_started" {
		if c.process != nil && !c.exited {
			return false
		}
		c.process, c.exited = process, false
		return true
	}
	if c.exited || !record.Equal(c.process, process) {
		return false
	}
	c.exited = true
	return true
}

// Worker and R1 dispatches omit the owner fields. If present, the dispatch
// binding must also agree with the run, even when the result omits it.
func (o migrationDispatch) matchesRun(run ports.RunRecord, fields map[string]any) bool {
	if o.Owner == "" {
		_, hasOwner := fields["owner"]
		_, hasEpoch := fields["owner_epoch"]
		return !hasOwner && !hasEpoch
	}
	return run.Executor != nil && run.Executor.PID > 0 && run.Binding.Owner == o.Owner
}

// Results and operator recovery can omit the owner binding. When supplied,
// even an explicit null epoch must agree with the dispatch.
func (o migrationDispatch) matchesMetadata(r migrationDispatch, fields map[string]any) bool {
	if _, present := fields["source"]; present && r.Source != o.Source {
		return false
	}
	if _, present := fields["owner"]; present && r.Owner != o.Owner {
		return false
	}
	_, hasEpoch := fields["owner_epoch"]
	return !hasEpoch || record.Equal(o.Epoch, r.Epoch)
}

// Verification exit, check result and reviewer result carry different proofs.
// Never let a conflicting receipt fall through to another proof type.
func (o migrationDispatch) matchesVerification(r migrationDispatch) bool {
	if o.Source != r.Source {
		return false
	}
	if r.Exit != "" {
		return r.Passed == nil && r.Binding == nil &&
			r.Round == nil && r.Member == nil && r.Phase == nil &&
			o.matchesExit(r.Attempt, r.Owner, r.Epoch, r.Exit)
	}
	switch o.Source {
	case "checks":
		return r.Passed != nil && r.Round == nil && r.Member == nil && r.Phase == nil &&
			reflect.DeepEqual(o.Binding, r.Binding)
	case "reviewer":
		return r.Passed == nil && r.Binding == nil && r.Attempt == o.Attempt && o.Round != nil &&
			record.Equal(o.Round, r.Round) && record.Equal(o.Member, r.Member) && record.Equal(o.Phase, r.Phase)
	}
	return false
}

// All verification resolutions must agree with the same durable execution
// evidence. A historical PID must never be probed on the migration host.
func (o migrationDispatch) witnessedVerification(run *ports.RunRecord, child migrationVerificationChild, r migrationDispatch) bool {
	if run == nil || r.Process != nil {
		return false
	}
	// R1 dispatches had no owner or verification child events.
	if o.Owner == "" {
		if child.process != nil || r.Executor != nil || r.Child != nil {
			return false
		}
		return r.Exit == "" || run.Executor == nil
	}
	if r.Exit != "" {
		if !record.Equal(child.process, r.Child) {
			return false
		}
		return verificationExecutorMatches(*run, r.Executor, r.Owner, r.Epoch)
	}
	if r.Executor != nil || r.Child != nil {
		return false
	}
	// Recovery can reconcile an interrupted child. Ordinary results are
	// written only after cleanup of every child that actually started.
	return r.Reconciled != 0 || child.process == nil || child.exited
}

func (o migrationDispatch) protectedExitMatches(ctx context.Context, tx *sql.Tx, task string) (bool, error) {
	var repo ports.Repository
	var base ports.GitOID
	var digest ports.SHA256
	var spec string
	if err := tx.QueryRowContext(ctx, "SELECT repo_root,repo_key,base_commit,spec_sha256,spec_json FROM tasks WHERE id=?",
		task).Scan(&repo.Root, &repo.Key, &base, &digest, &spec); err != nil {
		return false, err
	}
	frozen, err := record.Frozen(contract.Codec{}, repo, base, digest, record.Document(spec))
	if err != nil {
		return false, err
	}
	return o.matchesProtectedFiles(frozen), nil
}

// Inspect each run in event order. A receipt can only close an earlier
// dispatch in that run. Recovery may instead cite its linked worker failure.
func inspectMigrationDispatches(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	rows, err := tx.QueryContext(ctx, `SELECT task_id, coalesce(run_id,''), id, kind, detail_json FROM events
		WHERE kind IN ('runtime_run_owner',?,'worker_dispatch_open','verification_dispatch_open','worker_failure_evidence',
			'worker_dispatch_resolved','verification_dispatch_resolved',
			'verification_child_started','verification_child_exited') ORDER BY task_id,run_id,id`, ports.RunEnvironmentSamplingEvent)
	if err != nil {
		return err
	}
	defer rows.Close()
	type pending struct {
		worker bool
		open   migrationDispatch
		child  migrationVerificationChild
	}
	open := make(map[ports.EventID]pending)
	failures := make(map[ports.EventID]ports.EventID)
	var task, run, blocked string
	var execution *ports.RunRecord
	var owner string
	var invalid, ownerConflict bool
	finish := func() {
		if (invalid || len(open) > 0) && blocked != task {
			out.Blockers = append(out.Blockers, record.MigrationBlocker{Kind: "open_dispatch", ID: task})
			blocked = task
		}
		clear(open)
		clear(failures)
		execution, owner, invalid, ownerConflict = nil, "", false, false
	}
	for rows.Next() {
		var t, r, kind string
		var id ports.EventID
		var raw []byte
		if err := rows.Scan(&t, &r, &id, &kind, &raw); err != nil {
			return err
		}
		if t != task || r != run {
			finish()
			task, run = t, r
		}
		switch kind {
		case "runtime_run_owner":
			if execution != nil {
				invalid = true
			}
			if _, err := contract.ParseObject(raw, ports.ErrInvalidEvidence); err != nil || owner != "" {
				ownerConflict = true
			}
			owner = string(raw)
			continue
		case ports.RunEnvironmentSamplingEvent:
			// ClaimRun writes the owner before sampling in the same transaction.
			// Older runs can lack both events, but sampling alone proves a lost claim.
			if owner == "" {
				ownerConflict = true
			}
			continue
		}
		var d migrationDispatch
		fields, err := contract.ParseObject(raw, ports.ErrInvalidEvidence)
		if err != nil || json.Unmarshal(raw, &d) != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		_, hasAttempt := fields["attempt"]
		_, hasState := fields["state"]
		switch kind {
		case "worker_dispatch_open", "verification_dispatch_open":
			// Bind at the first dispatch. A worker may settle the run without
			// ever reaching checks or review.
			if execution == nil {
				row, err := scanRun(tx.QueryRowContext(ctx, "SELECT "+runColumns+" FROM runs WHERE task_id=? AND id=?", task, run), taskRow{})
				if errors.Is(err, sql.ErrNoRows) {
					invalid = true
					continue
				}
				if err != nil {
					return err
				}
				execution = &row
				if ownerConflict || owner != "" && (row.Executor == nil || recordedOwner(owner, *row.Executor) == nil) {
					invalid = true
				}
			}
			// Conflicting execution evidence blocks the run independently of
			// which result, exit or reconciliation eventually cites this dispatch.
			if !d.matchesRun(*execution, fields) {
				invalid = true
			}
			open[id] = pending{worker: kind == "worker_dispatch_open", open: d}
		case "verification_child_started", "verification_child_exited":
			o, ok := open[d.Dispatch]
			if !ok || o.worker || !o.child.observe(kind, d.Process) {
				invalid = true
				continue
			}
			open[d.Dispatch] = o
		case "worker_failure_evidence":
			o, ok := open[d.Dispatch]
			if ok && o.worker && (fields["execution"] == nil || d.Execution == "unknown") && (!hasAttempt || d.Attempt == o.open.Attempt) {
				failures[id] = d.Dispatch
			}
		default:
			_, direct := fields["dispatch_id"]
			_, recovery := fields["reconciled_event_id"]
			if direct == recovery || run == "" {
				continue
			}
			target := d.Dispatch
			if recovery {
				// Recovery may include metadata, but cannot also claim a direct result.
				if hasState || d.Exit != "" || d.Passed != nil || d.Round != nil || d.Member != nil || d.Phase != nil || d.Binding != nil || d.Executor != nil || d.Child != nil {
					continue
				}
				target = d.Reconciled
				if original, ok := failures[target]; ok {
					target = original
				}
			}
			o, ok := open[target]
			if !ok || o.worker != (kind == "worker_dispatch_resolved") || (hasAttempt && d.Attempt != o.open.Attempt) {
				continue
			}
			if (recovery || !o.worker) && !o.open.matchesMetadata(d, fields) {
				continue
			}
			if o.worker {
				if !recovery && d.State != ports.EffectApplied && d.State != ports.EffectNotIssued && d.State != ports.EffectRejected {
					continue
				}
			} else {
				if !o.open.witnessedVerification(execution, o.child, d) || (!recovery && (hasState || !o.open.matchesVerification(d))) {
					continue
				}
				if integrityExit(d.Exit) {
					valid, err := o.open.protectedExitMatches(ctx, tx, task)
					if err != nil {
						return err
					}
					if !valid {
						continue
					}
				}
			}
			delete(open, target)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	finish()
	return nil
}
