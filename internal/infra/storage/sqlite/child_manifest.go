package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// CreateChildTask commits the task and its complete dependency receipt together.
// The DAG caller supplies the authorized manifest; this receipt does not grant
// launch authority or replace the parent's STOP/epoch/placement fence.
func (s *Local) CreateChildTask(ctx context.Context, task ports.TaskRecord, manifest ports.IntegrationManifest) (ports.TaskRecord, error) {
	if _, err := s.childManifestDocument(task, manifest); err != nil {
		return ports.TaskRecord{}, err
	}
	return s.createTask(ctx, ports.TaskCreation{Task: task}, &manifest)
}

func (s *Local) childManifestDocument(task ports.TaskRecord, manifest ports.IntegrationManifest) ([]byte, error) {
	return s.childAdmissionDocument(task, manifest, false)
}

// Admission and offline migration must derive the same checkout independently
// of the stored path and branch, which can both belong to a prior generation.
func childCheckoutMatches(parent ports.TaskID, name string, generation ports.Generation, path, ref string) bool {
	checkout := record.StableTaskID(parent, name)
	if generation > 0 {
		checkout = record.StableTaskID(parent, "execution/"+name+"/"+strconv.FormatInt(int64(generation), 10))
	}
	return filepath.Base(path) == string(checkout) && ports.BranchName(ref) == "ato/"+string(checkout)
}

func (s *Local) childAdmissionDocument(task ports.TaskRecord, manifest ports.IntegrationManifest, readmitted bool) ([]byte, error) {
	b := task.Summary.Task
	if s.codec == nil || b.ParentID == nil || b.Generation == nil || *b.Generation < 0 || b.ChildName == "" ||
		(b.Kind != ports.ChildTask && b.Kind != ports.FinalTask) || task.Origin.Kind != "child_task" ||
		!taskIDPattern.MatchString(string(*b.ParentID)) || b.ID != record.StableTaskID(*b.ParentID, b.ChildName) ||
		task.Worktree == nil || task.Spec.Digest == "" || task.Spec.Base == "" || manifest.Base == "" || manifest.Digest == "" {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	if !childCheckoutMatches(*b.ParentID, b.ChildName, *b.Generation, task.Worktree.Path, task.Worktree.Ref) ||
		task.Worktree.Base != task.Spec.Base || b.Kind != ports.FinalTask && task.Spec.Base != manifest.Base {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	canonical, err := s.codec.CanonicalJSON(manifest.Document)
	if err != nil {
		return nil, err
	}
	fields, err := record.Decode[record.Object](string(canonical))
	if err != nil || fields == nil || record.Digest(canonical) != manifest.Digest ||
		record.Get[ports.GitOID](fields, "base_commit") != manifest.Base ||
		!record.Equal(record.Get[*ports.GitOID](fields, "input_tree"), manifest.InputTree) {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	producer := "parent_admission"
	if readmitted {
		producer = "parent_readmission"
	}
	doc, err := record.JSON(map[string]any{
		"version": 1, "producer": producer, "task_id": b.ID, "parent_task_id": b.ParentID,
		"child_name": b.ChildName, "generation": b.Generation, "spec_sha256": task.Spec.Digest,
		"base_commit": task.Spec.Base, "integrated_base": manifest.Base, "input_tree": manifest.InputTree,
		"input_digest": manifest.Digest, "manifest": ports.JSONDocument(canonical),
		"repo_key": b.Repository.Key, "repo_root": b.Repository.Root, "worktree": task.Worktree.Path,
	})
	if err != nil {
		return nil, err
	}
	return s.codec.CanonicalJSON(record.Document(doc))
}

func (s *Local) appendChildManifest(ctx context.Context, tx *sql.Tx, task ports.TaskRecord, manifest ports.IntegrationManifest) error {
	doc, err := s.childManifestDocument(task, manifest)
	if err != nil {
		return err
	}
	_, err = s.event(ctx, tx, task.Summary.Task.ID, nil, "dependency_manifest", ports.JSONDocument(doc))
	return err
}

func (s *Local) VerifyChildManifest(ctx context.Context, task ports.TaskRecord, manifest ports.IntegrationManifest) error {
	missing, err := s.ChildManifestMissing(ctx, task, manifest)
	if missing && err == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return err
}

// ChildManifestMissing distinguishes a historical absence from a conflicting receipt.
func (s *Local) ChildManifestMissing(ctx context.Context, task ports.TaskRecord, manifest ports.IntegrationManifest) (missing bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		current, err := s.task(ctx, tx, task.Summary.Task.ID)
		if err != nil {
			return err
		}
		if current.Revision != task.Revision || !taskBindingMatches(current.Summary.Task, task.Summary.Task) ||
			current.Origin.Kind != "child_task" || current.Spec.Digest != task.Spec.Digest || current.Spec.Base != task.Spec.Base ||
			current.Worktree == nil || task.Worktree == nil || current.Worktree.Path != task.Worktree.Path || current.Worktree.Ref != task.Worktree.Ref {
			return record.Error(ports.ErrBindingChanged)
		}
		missing, err = s.childManifestMissing(ctx, tx, task, manifest)
		return err
	})
	return
}

func (s *Local) verifyChildManifest(ctx context.Context, tx *sql.Tx, task ports.TaskRecord, manifest ports.IntegrationManifest) error {
	missing, err := s.childManifestMissing(ctx, tx, task, manifest)
	if missing && err == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return err
}

const childManifestGenerationMatch = `(json_extract(detail_json,'$.generation')=? OR json_type(detail_json,'$.generation') IS NOT 'integer')`

func (s *Local) childManifestMissing(ctx context.Context, tx *sql.Tx, task ports.TaskRecord, manifest ports.IntegrationManifest) (bool, error) {
	expected, err := s.childManifestDocument(task, manifest)
	if err != nil {
		return false, err
	}
	readmission, err := s.childAdmissionDocument(task, manifest, true)
	if err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT run_id,detail_json FROM events WHERE task_id=? AND kind='dependency_manifest'
		AND `+childManifestGenerationMatch+` ORDER BY id`,
		task.Summary.Task.ID, *task.Summary.Task.Generation)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var raw string
		var run *ports.RunID
		if err := rows.Scan(&run, &raw); err != nil {
			return false, err
		}
		canonical, err := s.codec.CanonicalJSON(record.Document(raw))
		if err != nil || run != nil || (!bytes.Equal(canonical, expected) && !bytes.Equal(canonical, readmission)) {
			return false, record.Error(ports.ErrInvalidEvidence)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if count > 1 {
		return false, record.Error(ports.ErrInvalidEvidence)
	}
	return count == 0, nil
}

// PrepareReadmittedChildRun commits the new admission and run together. Its
// caller holds the current local or PostgreSQL parent launch fence.
func (s *Local) PrepareReadmittedChildRun(ctx context.Context, p ports.RunPreparation, manifest ports.IntegrationManifest, prior *ports.RunID) (out ports.RunRecord, err error) {
	maintenance, err := lock(ctx, s.path+".maintenance.lock", false, true)
	if err != nil {
		return out, err
	}
	defer maintenance.Release()
	lease, err := s.worktreeLock(ctx, p.Task.ID)
	if err != nil {
		return out, err
	}
	defer lease.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, p.Task.ID)
		if err != nil {
			return err
		}
		if !t.present || !taskBindingMatches(t.Summary.Task, p.Task) || t.Revision != p.ExpectedRowRevision ||
			t.Spec.Digest != p.Frozen.Digest || p.Worktree == nil || t.Worktree.Path != p.Worktree.Path ||
			ports.BranchName(t.Worktree.Ref) != ports.BranchName(p.Worktree.Ref) || !record.Equal(t.active, prior) ||
			(p.Kind == ports.RunInitial) != (prior == nil) ||
			p.Kind != ports.RunInitial && p.Kind != ports.RunResume && p.Kind != ports.RunRecheck {
			return record.Error(ports.ErrBindingChanged)
		}
		t.Summary.Task = p.Task
		missing, err := s.childManifestMissing(ctx, tx, t.TaskRecord, manifest)
		if err != nil {
			return err
		}
		if !missing {
			return record.Error(ports.ErrBindingChanged)
		}
		var unsafe bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND
			(phase<>'settled' OR (? IS NULL AND ?=0)))`, p.Task.ID, prior, p.Task.Generation).Scan(&unsafe)
		if err != nil {
			return err
		}
		if unsafe || prior != nil && *prior == p.RunID {
			return record.Error(ports.ErrExecutionUnknown)
		}
		doc, err := s.childAdmissionDocument(t.TaskRecord, manifest, true)
		if err != nil {
			return err
		}
		out, err = s.prepareRun(ctx, tx, p)
		if err != nil {
			return err
		}
		_, err = s.event(ctx, tx, p.Task.ID, nil, "dependency_manifest", ports.JSONDocument(doc))
		return err
	})
	if err != nil {
		return ports.RunRecord{}, err
	}
	return
}
