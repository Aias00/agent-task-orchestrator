package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
	b := task.Summary.Task
	if s.codec == nil || b.ParentID == nil || b.Generation == nil || *b.Generation < 0 || b.ChildName == "" ||
		(b.Kind != ports.ChildTask && b.Kind != ports.FinalTask) || task.Origin.Kind != "child_task" ||
		!taskIDPattern.MatchString(string(*b.ParentID)) || b.ID != record.StableTaskID(*b.ParentID, b.ChildName) ||
		task.Worktree == nil || task.Spec.Digest == "" || task.Spec.Base == "" || manifest.Base == "" || manifest.Digest == "" {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	checkout := b.ID
	if *b.Generation > 0 {
		checkout = record.StableTaskID(*b.ParentID, "execution/"+b.ChildName+"/"+strconv.FormatInt(int64(*b.Generation), 10))
	}
	if filepath.Base(task.Worktree.Path) != string(checkout) || branchName(task.Worktree.Ref) != "ato/"+string(checkout) ||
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
	doc, err := record.JSON(map[string]any{
		"version": 1, "producer": "parent_admission", "task_id": b.ID, "parent_task_id": b.ParentID,
		"child_name": b.ChildName, "generation": b.Generation, "spec_sha256": task.Spec.Digest,
		"base_commit": task.Spec.Base, "integrated_base": manifest.Base, "input_tree": manifest.InputTree,
		"input_digest": manifest.Digest, "manifest": record.Document(canonical),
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
	_, err = s.event(ctx, tx, task.Summary.Task.ID, nil, "dependency_manifest", record.Document(doc))
	return err
}

// VerifyChildManifest is read-only and cannot backfill evidence for an old run.
// A missing receipt requires explicit reconciliation, never a synthetic success.
func (s *Local) VerifyChildManifest(ctx context.Context, task ports.TaskRecord, manifest ports.IntegrationManifest) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		current, err := s.task(ctx, tx, task.Summary.Task.ID)
		if err != nil {
			return err
		}
		if current.Revision != task.Revision || !taskBindingMatches(current.Summary.Task, task.Summary.Task) ||
			current.Origin.Kind != "child_task" || current.Spec.Digest != task.Spec.Digest || current.Spec.Base != task.Spec.Base ||
			current.Worktree == nil || task.Worktree == nil || current.Worktree.Path != task.Worktree.Path || current.Worktree.Ref != task.Worktree.Ref {
			return record.Error(ports.ErrBindingChanged)
		}
		return s.verifyChildManifest(ctx, tx, task, manifest)
	})
}

func (s *Local) verifyChildManifest(ctx context.Context, tx *sql.Tx, task ports.TaskRecord, manifest ports.IntegrationManifest) error {
	expected, err := s.childManifestDocument(task, manifest)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND kind='dependency_manifest'
		AND json_extract(detail_json,'$.generation')=? ORDER BY id`, task.Summary.Task.ID, *task.Summary.Task.Generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		canonical, err := s.codec.CanonicalJSON(record.Document(raw))
		if err != nil || !bytes.Equal(canonical, expected) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != 1 {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}
