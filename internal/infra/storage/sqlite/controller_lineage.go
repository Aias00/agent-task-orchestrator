package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Only the enrolled host can supply execution witnesses for a local link.
// The controller owns placement, ordering, and both ends of each relation.
func (s *Controller) BindLocalExecution(local *Local, instance ports.InstanceID, version string) {
	s.execution = local
	s.executionInstance = instance
	s.runtimeVersion = version
}

func (s *Controller) localSource(tx controllerTx, id ports.TaskID, repo ports.Repository) (controlTask, error) {
	var empty controlTask
	if s.embedded == "" || s.execution == nil || s.runtimeVersion == "" {
		return empty, record.Error(ports.ErrUnsupportedCapability)
	}
	t, e := s.task(tx, id)
	if e != nil {
		return empty, e
	}
	b := t.Placement.Node
	if b.Node != s.embedded || b.Instance != s.executionInstance || t.Placement.LocalTaskID != id || t.Task.Repository.Key != repo.Key || t.Task.Repository.Root != repo.Root {
		return empty, record.Error(ports.ErrBindingChanged)
	}
	return t, nil
}

func (s *Controller) validateReplacement(tx controllerTx, spec ports.FrozenSpec, from ports.RetrySource) error {
	if !contract.ValidID(string(from.Task), "task") || !contract.ValidID(string(from.Run), "run") || from.Commit != "" && !contract.ValidOID(from.Commit) {
		return record.Error(ports.ErrUsage)
	}
	if from.Commit != "" && from.Commit != spec.Base {
		return record.Error(ports.ErrBindingChanged)
	}
	if _, e := s.localSource(tx, from.Task, spec.Repo); e != nil {
		return e
	}
	return s.execution.read(tx.ctx, func(raw *sql.Tx) error {
		return s.execution.checkRetryWitness(tx.ctx, raw, spec.Repo, from, true)
	})
}

func (s *Controller) ValidateReplacement(ctx context.Context, spec ports.FrozenSpec, from ports.RetrySource) error {
	return s.transaction(ctx, false, func(tx controllerTx) error { return s.validateReplacement(tx, spec, from) })
}

func (s *Controller) bindLocalLink(tx controllerTx, a ports.ClusterAdmission, t *controlTask) error {
	if a.After == "" && a.RetryFrom == nil {
		return nil
	}
	c := a.Request.Caller
	if a.Kind != ports.CommandSubmit || c.Principal != "@local" || c.Origin != ports.OriginCLI || c.Authority != ports.ClusterAuthority || t.Placement.Node.Node != s.embedded || s.execution == nil || t.Placement.Node.Instance != s.executionInstance || t.Placement.LocalTaskID != t.Task.ID || t.Spec.Base == contract.WorkspaceBase {
		return record.Error(ports.ErrForbidden)
	}
	if a.RetryFrom != nil {
		if a.After != "" {
			return record.Error(ports.ErrUsage)
		}
		if err := s.validateReplacement(tx, t.Spec, *a.RetryFrom); err != nil {
			return err
		}
		t.RetryFrom = a.RetryFrom
		return nil
	}
	if !contract.ValidID(string(a.After), "task") {
		return record.Error(ports.ErrUsage)
	}
	if _, e := s.localSource(tx, a.After, t.Task.Repository); e != nil {
		return e
	}
	t.Followup = &ports.FollowupStatus{After: a.After}
	t.QueuedVersion = s.runtimeVersion
	t.Placement.Reserved = false
	return nil
}

func (s *Controller) waitReason(tx controllerTx, t controlTask) (string, error) {
	reason, err := s.followupReady(tx, t)
	// A stale local binding blocks only this queue, not other repositories.
	if ports.Is(err, ports.ErrBindingChanged) || ports.Is(err, ports.ErrNotFound) {
		return "PREDECESSOR_UNVERIFIED", nil
	}
	return reason, err
}

func (s *Controller) followupReady(tx controllerTx, t controlTask) (string, error) {
	if t.Followup == nil {
		return "", record.Error(ports.ErrStateCorrupt)
	}
	if s.runtimeVersion != t.QueuedVersion {
		return "RUNTIME_MISMATCH", nil
	}
	prev, err := s.localSource(tx, t.Followup.After, t.Task.Repository)
	if err != nil {
		return "", err
	}
	if prev.Desired == "stop" {
		return "PREDECESSOR_STOPPED", nil
	}
	if prev.Status != "completed" && prev.Status != "awaiting_acceptance" {
		return "PREDECESSOR_" + strings.ToUpper(string(prev.Status)), nil
	}
	var obs record.ClusterObservation
	if prev.Placement.Reserved || prev.Lease != nil || prev.PublishRun != nil || prev.Fault != nil || json.Unmarshal(prev.snapshot(), &obs) != nil || !obs.Execution.Verified || obs.Execution.State != "idle" || obs.Execution.Run == nil {
		return "PREDECESSOR_UNVERIFIED", nil
	}
	if p, e := tx.pending(prev.Task.ID); e != nil || p != nil {
		return "PREDECESSOR_UNSETTLED", e
	}
	var earlier, busy bool
	err = tx.QueryRowContext(tx.ctx, `SELECT
 EXISTS(SELECT 1 FROM tasks WHERE node=?1 AND json_extract(document,'$.Task.Repository.Key')=?2 AND json_extract(document,'$.queued_version') IS NOT NULL AND json_extract(document,'$.followup.sequence')<?3),
 EXISTS(SELECT 1 FROM tasks WHERE node=?1 AND json_extract(document,'$.Task.Repository.Key')=?2 AND reserved AND id<>?4)`,
		s.embedded, t.Task.Repository.Key, t.Followup.Sequence, t.Task.ID).Scan(&earlier, &busy)
	if err != nil {
		return "", err
	}
	if earlier {
		return "EARLIER_FOLLOWUP", nil
	}
	if busy {
		return "REPOSITORY_BUSY", nil
	}
	var reason string
	err = s.execution.read(tx.ctx, func(raw *sql.Tx) error {
		row, e := s.execution.task(tx.ctx, raw, prev.Task.ID)
		if e != nil {
			return e
		}
		if !record.Equal(row.active, obs.Execution.Run) || row.Summary.Task.Repository.Key != t.Task.Repository.Key || row.Summary.Task.Repository.Root != t.Task.Repository.Root {
			return record.Error(ports.ErrBindingChanged)
		}
		reason, e = s.execution.predecessorReady(tx.ctx, raw, row)
		if e != nil || reason != "" {
			return e
		}
		reason, e = s.execution.followupPeers(tx.ctx, raw, t.Task.Repository.Key, t.Task.ID, prev.Task.ID)
		return e
	})
	return reason, err
}

// A waiting submit has no reservation. Only the controller writer may
// activate it. All schedulers, including a restarted daemon, use this gate.
func (s *Controller) promoteFollowup(tx controllerTx, id *ports.TaskID) error {
	if s.embedded == "" || s.execution == nil {
		return nil
	}
	rows, e := tx.QueryContext(tx.ctx, `SELECT id FROM tasks WHERE node=? AND reserved=0 AND (? IS NULL OR id=?)
 AND EXISTS (SELECT 1 FROM commands WHERE task=tasks.id AND state='pending' AND kind='submit')
 AND json_extract(document,'$.queued_version') IS NOT NULL ORDER BY json_extract(document,'$.followup.sequence')`, s.embedded, id, id)
	if e != nil {
		return e
	}
	var ids []ports.TaskID
	for rows.Next() {
		var key ports.TaskID
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, key)
	}
	if e = rows.Close(); e != nil {
		return e
	}
	if e = rows.Err(); e != nil {
		return e
	}
	for _, key := range ids {
		t, e := s.task(tx, key)
		if e != nil {
			return e
		}
		if t.Followup == nil || t.Status != "queued" || t.Desired != "run" {
			return record.Error(ports.ErrStateCorrupt)
		}
		reason, e := s.waitReason(tx, t)
		if e != nil {
			return e
		}
		if reason != "" {
			continue
		}
		if e = tx.requireAdmission(); e != nil {
			if ports.Is(e, ports.ErrRuntimeDraining) {
				return nil
			}
			return e
		}
		if _, e = s.capacity(tx, t.Placement.Node); e != nil {
			if ports.Is(e, ports.ErrNodeCapacity) || ports.Is(e, ports.ErrNodeUnavailable) {
				return nil
			}
			return e
		}
		t.Placement.Reserved = true
		return tx.save(t)
	}
	return nil
}

func (s *Controller) ScheduleFollowup(ctx context.Context, id ports.TaskID) error {
	return s.transaction(ctx, true, func(tx controllerTx) error { return s.promoteFollowup(tx, &id) })
}

// LocalFollowups augments only the authorized page of a trusted CLI list.
// Read the small set of linked rows by primary key, without a reverse retry lookup.
func (s *Controller) LocalFollowups(ctx context.Context, page []ports.TaskSummary) error {
	indices := make(map[ports.TaskID]int)
	var ids []ports.TaskID
	for i, row := range page {
		b := row.Task
		if b.Kind == ports.StandaloneTask && b.Node != nil && b.Node.Node == s.embedded {
			indices[b.ID] = i
			ids = append(ids, b.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return s.transaction(ctx, false, func(tx controllerTx) error {
		rows, e := tx.QueryContext(ctx, "SELECT "+controllerTaskColumns+" FROM tasks WHERE id IN (SELECT value FROM json_each(?)) AND json_extract(document,'$.followup') IS NOT NULL", string(data))
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			t, e := s.scanTask(rows)
			if e != nil {
				return e
			}
			f, e := s.localFollowup(tx, t)
			if e != nil {
				return e
			}
			page[indices[t.Task.ID]].Followup = f
		}
		return rows.Err()
	})
}

func (s *Controller) localFollowup(tx controllerTx, t controlTask) (*ports.FollowupStatus, error) {
	if t.QueuedVersion == "" || t.Placement.Reserved {
		return t.Followup, nil
	}
	if t.Followup == nil {
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	reason, e := s.waitReason(tx, t)
	t.Followup.Reason = reason
	return t.Followup, e
}

// Called only for trusted local CLI status, after controller authorization.
func (s *Controller) LocalLinks(ctx context.Context, id ports.TaskID) (after *ports.FollowupStatus, retry *ports.RetryLineage, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		t, e := s.task(tx, id)
		if e != nil {
			return e
		}
		after, e = s.localFollowup(tx, t)
		if e != nil {
			return e
		}
		var links ports.RetryLineage
		if t.RetryFrom != nil {
			links.Predecessor = &ports.RetryRelation{Source: *t.RetryFrom, Replacement: id}
		}
		rows, e := tx.QueryContext(ctx, `SELECT id,json_extract(document,'$.retry_from') FROM tasks WHERE json_extract(document,'$.retry_from.task_id')=? ORDER BY rowid`, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var link ports.RetryRelation
			var data []byte
			if e = rows.Scan(&link.Replacement, &data); e != nil {
				return e
			}
			if json.Unmarshal(data, &link.Source) != nil || link.Source.Task != id {
				return record.Error(ports.ErrStateCorrupt)
			}
			links.Replacements = append(links.Replacements, link)
		}
		if links.Predecessor != nil || len(links.Replacements) > 0 {
			retry = &links
		}
		return rows.Err()
	})
	return
}

// Only an explicit local resume may retry dispatch. Automatic and run-bound
// requests must never attach to a task that has no run yet.
func (s *Controller) resumeFollowup(tx controllerTx, a ports.ClusterAdmission, t controlTask) (controlTask, json.RawMessage, error) {
	c := a.Request.Caller
	var args struct {
		Automatic bool                 `json:"automatic"`
		Expected  *ports.ResumeBinding `json:"expected_binding"`
	}
	if c.Principal != "@local" || c.Origin != ports.OriginCLI || c.Authority != ports.ClusterAuthority || a.Task.Node == nil || *a.Task.Node != t.Placement.Node || t.Placement.Node.Node != s.embedded || json.Unmarshal(a.Request.Arguments, &args) != nil || args.Automatic || args.Expected != nil {
		return controlTask{}, nil, record.Error(ports.ErrBusy)
	}
	if err := s.promoteFollowup(tx, &t.Task.ID); err != nil {
		return controlTask{}, nil, err
	}
	current, err := s.task(tx, t.Task.ID)
	if err == nil && !current.Placement.Reserved {
		err = record.Error(ports.ErrBusy)
	}
	return current, nil, err
}
