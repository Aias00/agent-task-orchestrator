package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// SaveClusterMirror records the node runner's local STOP and placement cache.
// The caller holds the original PostgreSQL parent fence and node task flock.
func (s *Parents) SaveClusterMirror(ctx context.Context, snapshot ports.ParentSnapshot, node ports.NodeBinding, repo ports.Repository, requestDigest ports.SHA256) error {
	if s.codec == nil || snapshot.Task.Kind != ports.ParentTask || node.Cluster == "" || node.Node == "" || node.Instance == "" ||
		repo.Root == "" || repo.Key == "" || requestDigest == "" {
		return record.Error(ports.ErrBindingChanged)
	}
	spec, e := record.Decode[record.Object](string(snapshot.Definition.Document))
	if e != nil {
		return e
	}
	bindings := record.Get[map[ports.NodeID]record.Object](spec, "bindings")
	pinned := bindings[node.Node]
	if record.Get[string](pinned, "root") != repo.Root || record.Get[ports.RepoKey](pinned, "key") != repo.Key {
		return record.Error(ports.ErrBindingChanged)
	}
	if e = spec.Set("repo_root", repo.Root); e != nil {
		return e
	}
	if e = spec.Set("repo_key", repo.Key); e != nil {
		return e
	}
	raw, e := record.JSON(spec)
	if e != nil {
		return e
	}
	doc, e := s.codec.CanonicalJSON(record.Document(raw))
	if e != nil {
		return e
	}
	// Validate contract overlays against the controller's frozen definition
	// before substituting the local mirror owner and repository projection.
	p, e := record.DecodeParent(snapshot.Task.ID, snapshot.Task.Owner, string(snapshot.Definition.Document), snapshot.Definition.Digest, string(snapshot.Document), snapshot.Stop, snapshot.Epoch, record.Now())
	if e != nil {
		return e
	}
	if p.Cluster != node.Cluster || p.Backend != "cluster" || p.Mirror {
		return record.Error(ports.ErrBindingChanged)
	}
	if len(p.Graph) > 0 {
		if e = p.Prepare(s.codec); e != nil {
			return e
		}
		if e = p.State.Set("mirror_parent_digest", p.SpecDigest); e != nil {
			return e
		}
		if e = p.State.Set("mirror_parent_owner", p.Task.Owner); e != nil {
			return e
		}
	}
	delete(p.State, "task_inputs")
	delete(p.State, "receipt_outbox")
	for _, child := range p.Nodes {
		delete(child, "task_inputs")
	}
	for k, v := range map[string]any{"cluster_mirror": true, "mirror_node_id": node.Node, "mirror_instance_id": node.Instance, "nodes": p.Nodes} {
		if e = p.State.Set(k, v); e != nil {
			return e
		}
	}
	state, e := record.JSON(p.State)
	if e != nil {
		return e
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		prior, e := s.parent(ctx, tx, p.Task.ID)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if e == nil {
			if !prior.Mirror || prior.Cluster != node.Cluster || record.Get[ports.NodeID](prior.State, "mirror_node_id") != node.Node {
				return record.Error(ports.ErrTaskIDCollision)
			}
			savedInstance := record.Get[ports.InstanceID](prior.State, "mirror_instance_id")
			if savedInstance != "" && savedInstance != node.Instance {
				return record.Error(ports.ErrBindingChanged)
			}
			if snapshot.Epoch < prior.Epoch {
				return record.Error(ports.ErrLeaseLost)
			}
			for child, old := range prior.Nodes {
				next := p.Nodes[child]
				if record.Get[ports.TaskID](old, "task_id") != record.Get[ports.TaskID](next, "task_id") ||
					record.Get[ports.Generation](old, "generation") > record.Get[ports.Generation](next, "generation") {
					return record.Error(ports.ErrBindingChanged)
				}
			}
		} else {
			local, e := open(ctx, s.taskDB, ports.LocalSchemaVersion, ports.ErrLocalSchemaMismatch, true)
			if e != nil {
				return e
			}
			defer local.Close()
			e = local.read(ctx, func(taskTx *sql.Tx) error {
				ids := []ports.TaskID{p.Task.ID}
				for _, c := range p.Nodes {
					ids = append(ids, record.Get[ports.TaskID](c, "task_id"))
				}
				for _, id := range ids {
					var exists bool
					if e := taskTx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE id=?)", id).Scan(&exists); e != nil {
						return e
					}
					if exists {
						return record.Error(ports.ErrTaskIDCollision)
					}
				}
				return nil
			})
			if e != nil {
				return e
			}
		}
		now := record.Now()
		if e = affectedRow(tx, ctx, ports.ErrLeaseLost, `INSERT INTO workflows(id,owner,request_key,request_digest,spec_json,spec_digest,state_json,
			stop_requested,control_epoch,created_at,updated_at,status) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET spec_json=excluded.spec_json,spec_digest=excluded.spec_digest,state_json=excluded.state_json,
			stop_requested=excluded.stop_requested,control_epoch=excluded.control_epoch,updated_at=excluded.updated_at,status=excluded.status
			WHERE workflows.control_epoch<=excluded.control_epoch`, p.Task.ID, "cluster-mirror", p.Task.ID, requestDigest, string(doc), record.Digest(doc), state,
			p.Stop, p.Epoch, now, now, p.Status); e != nil {
			return e
		}
		for _, child := range p.Nodes {
			id := record.Get[ports.TaskID](child, "task_id")
			var collides bool
			if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE id=?)", id).Scan(&collides); e != nil {
				return e
			}
			if collides {
				return record.Error(ports.ErrTaskIDCollision)
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO workflow_tasks(task_id,workflow_id) VALUES(?,?) ON CONFLICT(task_id) DO NOTHING", id, p.Task.ID); e != nil {
				return e
			}
			var owner ports.TaskID
			if e = tx.QueryRowContext(ctx, "SELECT workflow_id FROM workflow_tasks WHERE task_id=?", id).Scan(&owner); e != nil {
				return e
			}
			if owner != p.Task.ID {
				return record.Error(ports.ErrTaskIDCollision)
			}
		}
		return nil
	})
}

type archivedExecution struct {
	Task       ports.TaskID
	Parent     ports.TaskID
	Child      string
	Generation ports.Generation `json:"generation"`
	Instance   ports.InstanceID
	Spec       ports.SHA256
	Document   ports.JSONDocument
	Reviewer   *ports.ReviewerConfig
	Approvals  map[ports.RequestID]ports.SHA256 `json:"approvals,omitempty"`
}

// ReplaceChildGeneration updates the existing local task identity and leaves
// the previous run, worktree, event and proof rows available as history.
func (s *Local) ReplaceChildGeneration(ctx context.Context, current ports.TaskRecord, next ports.TaskRecord, manifest ports.IntegrationManifest) (out ports.TaskRecord, err error) {
	b := next.Summary.Task
	if b.ParentID == nil || b.ChildName == "" || b.Generation == nil || *b.Generation < 1 ||
		b.ID != current.Summary.Task.ID || next.Worktree == nil || manifest.Digest == "" ||
		!json.Valid(next.Spec.Document) || next.Spec.Digest == "" || next.Spec.Base == "" {
		return out, record.Error(ports.ErrBindingChanged)
	}
	generation := record.StableTaskID(*b.ParentID, "execution/"+b.ChildName+"/"+strconv.FormatInt(int64(*b.Generation), 10))
	if filepath.Base(next.Worktree.Path) != string(generation) || ports.BranchName(next.Worktree.Ref) != "ato/"+string(generation) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	l, e := s.worktreeLock(ctx, b.ID)
	if e != nil {
		return out, e
	}
	defer l.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, b.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, b) || t.Origin.Kind != "child_task" {
			return record.Error(ports.ErrTaskIDCollision)
		}
		if t.Worktree != nil && t.Worktree.Path == next.Worktree.Path && t.Spec.Digest == next.Spec.Digest {
			out = t.TaskRecord
			out.Summary.Task = b
			return s.verifyChildManifest(ctx, tx, next, manifest)
		}
		if t.Revision != current.Revision {
			return record.Error(ports.ErrBusy)
		}
		if e = s.idle(ctx, tx, t); e != nil {
			return e
		}
		old, err := watchdogBinding(ctx, tx, t)
		if err != nil {
			return err
		}
		if old.Generation != nil {
			if old.ParentID == nil || *old.ParentID != *b.ParentID || old.ChildName != b.ChildName || *old.Generation+1 != *b.Generation ||
				current.Spec.Digest != t.Spec.Digest {
				return record.Error(ports.ErrBindingChanged)
			}
			archive := archivedExecution{Task: old.ID, Parent: *old.ParentID, Child: old.ChildName, Generation: *old.Generation,
				Instance: s.instance, Spec: t.Spec.Digest, Document: t.Spec.Document, Reviewer: t.Reviewer}
			// Question rows are superseded below, including recorded answers.
			// Seal only approvals still effective at the generation boundary.
			archive.Approvals, err = sealReviewApprovals(ctx, tx, old.ID)
			if err != nil {
				return err
			}
			proof, err := record.JSON(archive)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO execution_archive(task_id,generation,previous_run,evidence,digest) VALUES(?,?,?,?,?)",
				b.ID, *old.Generation, t.active, proof, record.Digest([]byte(proof))); err != nil {
				return err
			}
		}
		cfg := next.Reviewer
		if cfg == nil {
			cfg = next.Spec.Reviewer
		}
		var reviewer any
		if cfg != nil {
			if !json.Valid(cfg.Document) {
				return record.Error(ports.ErrInvalidJSON)
			}
			reviewer = string(cfg.Document)
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET base_commit=?,branch=?,worktree_path=?,worktree_state='present',
			spec_json=?,spec_sha256=?,reviewer_json=?,product_json=NULL,acceptance_json=NULL,stage_json=NULL,active_run_id=NULL,
			stop_requested=0,status='queued',reason=NULL,next_step=NULL,revision=revision+1,updated_at=? WHERE id=? AND revision=?`,
			next.Spec.Base, ports.BranchName(next.Worktree.Ref), next.Worktree.Path, string(next.Spec.Document), next.Spec.Digest, reviewer, record.Now(), b.ID, t.Revision); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE questions SET state='superseded' WHERE task_id=? AND state IN ('open','answered')", b.ID); e != nil {
			return e
		}
		var previous *string
		if t.Worktree != nil {
			previous = &t.Worktree.Path
		}
		if _, e = s.event(ctx, tx, b.ID, nil, "task_generation", map[string]any{"parent_task_id": b.ParentID, "generation": b.Generation,
			"previous_worktree": previous, "worktree": next.Worktree.Path, "input_digest": manifest.Digest}); e != nil {
			return e
		}
		if e = s.appendChildManifest(ctx, tx, next, manifest); e != nil {
			return e
		}
		if e = s.markBoardPhase(ctx, tx, b.ID); e != nil {
			return e
		}
		saved, e := s.task(ctx, tx, b.ID)
		out = saved.TaskRecord
		out.Summary.Task = b
		return e
	})
	if err != nil {
		return ports.TaskRecord{}, err
	}
	return
}
