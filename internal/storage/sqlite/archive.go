package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type archiveMember struct {
	Parent   ports.TaskID
	Epoch    ports.Epoch
	Snapshot ports.ChildSnapshot
	Frozen   ports.FrozenSpec
	Checkout ports.TaskID
}

type archiveBinding struct {
	Task       ports.TaskID      `json:"task_id"`
	Parent     *ports.TaskID     `json:"parent_task_id,omitempty"`
	Epoch      *ports.Epoch      `json:"parent_epoch,omitempty"`
	Generation *ports.Generation `json:"generation,omitempty"`
	Run        *ports.RunID      `json:"run_id,omitempty"`
	Path       string            `json:"path"`
	Ref        string            `json:"ref"`
	Spec       ports.SHA256      `json:"spec_sha256"`
	Base       ports.GitOID      `json:"base"`
	Repo       ports.RepoKey     `json:"repo_key"`
	Root       string            `json:"repo_root"`
}

type archiveRecord struct {
	Version  int                   `json:"version"`
	Actor    ports.PrincipalID     `json:"actor"`
	Binding  archiveBinding        `json:"binding"`
	Revision ports.Revision        `json:"revision"`
	Location ports.ArchiveLocation `json:"location"`
	EndedRun *ports.RunID          `json:"external_execution_ended_run_id,omitempty"`
	Evidence ports.SHA256          `json:"external_execution_evidence_sha256,omitempty"`
}

// OpenArchiveLocal accepts the prior local schemas (7, 6 and 5) without migrating
// them. Archive uses columns and events shared across these formats.
func OpenArchiveLocal(ctx context.Context, path string, codec ports.ContractCodec, inspector ports.ProcessInspector) (*Local, error) {
	return openCompatibleLocal(ctx, path, codec, false, inspector)
}

func openCompatibleLocal(ctx context.Context, path string, codec ports.ContractCodec, readonly bool, inspector ports.ProcessInspector) (*Local, error) {
	s, err := OpenLocal(ctx, path, codec, "local", readonly, inspector)
	if !record.Is(err, ports.ErrLocalSchemaMismatch) {
		return s, err
	}
	for _, legacy := range []int{7, notificationRollbackSchema, 5} {
		db, err := open(ctx, path, legacy, ports.ErrLocalSchemaMismatch, readonly)
		if err == nil {
			return &Local{database: db, codec: codec, instance: "local", inspector: inspector}, nil
		}
		if !record.Is(err, ports.ErrLocalSchemaMismatch) {
			return nil, err
		}
	}
	return nil, record.Error(ports.ErrLocalSchemaMismatch)
}

func OpenArchiveParents(ctx context.Context, taskDB string, codec ports.ContractCodec) (*Parents, error) {
	s, err := OpenParents(ctx, taskDB, codec, false)
	if !record.Is(err, ports.ErrUnsupportedVersion) {
		return s, err
	}
	db, err := open(ctx, ParentPath(taskDB), 2, ports.ErrUnsupportedVersion, false)
	if err != nil {
		return nil, err
	}
	return &Parents{database: db, taskDB: taskDB, codec: codec}, nil
}

// ArchiveWorktree is a maintenance path shared by legacy and current local
// task ledgers. Filesystem effects are protected by the task worktree lock
// and, for members of completed workflows, the parent lease.
func (s *Local) ArchiveWorktree(ctx context.Context, parents *Parents, req ports.WorktreeArchiveRequest, fs ports.ArchiveWorktrees) (out ports.ArchiveReceipt, err error) {
	if !req.Confirm || !taskIDPattern.MatchString(string(req.TaskID)) || fs == nil ||
		req.Child != nil && !taskIDPattern.MatchString(string(*req.Child)) || req.Restore && req.ExecutionEnded != nil {
		return out, record.Error(ports.ErrUsage)
	}
	maintenance, err := lock(ctx, s.path+".maintenance.lock", false, false)
	if err != nil {
		return out, err
	}
	defer maintenance.Release()
	if req.Child != nil {
		if parents == nil {
			return out, record.Error(ports.ErrNotFound)
		}
		lease, err := parents.AcquireParentLease(ctx, req.TaskID, false)
		if err != nil {
			return out, err
		}
		defer lease.Release()
		var member archiveMember
		err = parents.write(ctx, func(tx *sql.Tx) error {
			member, err = parents.archiveMember(ctx, tx, req.TaskID, *req.Child)
			return err
		})
		if err != nil {
			return out, err
		}
		return s.archiveTask(ctx, *req.Child, &member, req, fs)
	}
	if parents == nil {
		return s.archiveTask(ctx, req.TaskID, nil, req, fs)
	}
	err = parents.write(ctx, func(tx *sql.Tx) error {
		var parentOrChild bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflows WHERE id=? UNION ALL
			SELECT 1 FROM workflow_tasks WHERE task_id=?)`, req.TaskID, req.TaskID).Scan(&parentOrChild); err != nil {
			return err
		}
		if parentOrChild {
			return record.Error(ports.ErrParentTaskControl)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	return s.archiveTask(ctx, req.TaskID, nil, req, fs)
}

func (s *Parents) archiveMember(ctx context.Context, tx *sql.Tx, id, member ports.TaskID) (out archiveMember, err error) {
	p, err := s.parent(ctx, tx, id)
	if err != nil {
		return out, err
	}
	var status string
	if err := tx.QueryRowContext(ctx, "SELECT status FROM workflows WHERE id=?", id).Scan(&status); err != nil {
		return out, err
	}
	if p.Backend != "local" || p.Mirror || p.Cluster != "" || p.Definition.Integration != nil || p.Definition.FinalExecution != nil {
		return out, record.Error(ports.ErrForbidden)
	}
	if p.Status != "completed" || status != "completed" || p.Stop {
		return out, record.Error(ports.ErrCleanupBlocked)
	}
	var parent ports.TaskID
	if err := tx.QueryRowContext(ctx, "SELECT workflow_id FROM workflow_tasks WHERE task_id=?", member).Scan(&parent); err != nil {
		return out, err
	}
	if parent != id {
		return out, record.Error(ports.ErrBindingChanged)
	}
	for _, ch := range append(p.Children, p.Final) {
		if ch.Task.ID != member {
			continue
		}
		name := ch.Task.ChildName
		generation := record.Get[*ports.Generation](p.Nodes[name], "generation")
		if ch.State != "passed" || generation == nil || *generation < 0 || ch.RunID == nil ||
			!contract.ValidID(string(*ch.RunID), "run") || ch.Manifest == nil || !contract.ValidOID(ch.Manifest.Base) || member != record.StableTaskID(id, name) ||
			record.Get[*ports.NodeID](p.Nodes[name], "node_id") != nil {
			return out, record.Error(ports.ErrBindingChanged)
		}
		out = archiveMember{Parent: id, Epoch: p.Epoch, Snapshot: ch, Checkout: member}
		if *generation > 0 {
			out.Checkout = record.StableTaskID(id, "execution/"+name+"/"+strconv.FormatInt(int64(*generation), 10))
		}
		if ch.Task.Kind == ports.FinalTask {
			out.Frozen = p.Definition.Spec
			return out, nil
		}
		for _, d := range p.Definition.Children {
			if d.Name == name && d.Execution == nil {
				out.Frozen, err = contract.RebaseTask(d.Spec, ch.Manifest.Base, "")
				return out, err
			}
		}
		return out, record.Error(ports.ErrBindingChanged)
	}
	return out, record.Error(ports.ErrBindingChanged)
}

func (s *Local) archiveTaskBinding(ctx context.Context, tx *sql.Tx, t taskRow, member *archiveMember) (ports.Worktree, archiveBinding, error) {
	b := t.Summary.Task
	if t.Worktree == nil || t.Summary.State != "completed" && (member != nil || t.Summary.ForegroundClosure == nil) {
		return ports.Worktree{}, archiveBinding{}, record.Error(ports.ErrCleanupBlocked)
	}
	if _, err := contract.VerifyDocument(t.Spec.Document, t.Spec.Digest); err != nil {
		return ports.Worktree{}, archiveBinding{}, err
	}
	wt := *t.Worktree
	wt.Ref = branchName(wt.Ref)
	binding := archiveBinding{Task: b.ID, Run: t.active, Path: wt.Path, Ref: t.Worktree.Ref,
		Repo: b.Repository.Key, Root: b.Repository.Root, Base: t.Spec.Base, Spec: t.Spec.Digest}
	checkout := b.ID
	if member != nil {
		ch := member.Snapshot
		if t.Origin.Kind != "child_task" || b.ID != ch.Task.ID || !record.Equal(t.active, ch.RunID) ||
			t.Spec.Digest != member.Frozen.Digest || t.Spec.Base != member.Frozen.Base ||
			b.Repository.Root != ch.Task.Repository.Root || b.Repository.Key != ch.Task.Repository.Key {
			return wt, binding, record.Error(ports.ErrBindingChanged)
		}
		checkout, wt.Task = member.Checkout, ch.Task
		binding.Parent, binding.Epoch, binding.Generation = &member.Parent, &member.Epoch, &ch.Generation
		t.Summary.Task = ch.Task
		// Historical Python rows predate the standalone admission event.
		// When an event exists for this generation it must match exactly.
		if _, err := s.childManifestMissing(ctx, tx, t.TaskRecord, *ch.Manifest); err != nil {
			return wt, binding, err
		}
	} else if b.Kind != ports.StandaloneTask || t.Origin.Kind == "cluster" || t.Origin.Kind == "cluster_host_git" {
		return wt, binding, record.Error(ports.ErrForbidden)
	}
	if wt.Ref != "ato/"+string(checkout) || filepath.Base(wt.Path) != string(checkout) {
		return wt, binding, record.Error(ports.ErrBindingChanged)
	}
	wt.Task.LocalTaskID = &checkout
	return wt, binding, nil
}

func readArchive(ctx context.Context, tx *sql.Tx, id ports.TaskID) (saved archiveRecord, event string, err error) {
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT kind,detail_json FROM events WHERE task_id=?
		AND kind IN (?,?,?,?) ORDER BY id DESC LIMIT 1`, id, ports.WorktreeArchiveIntentEvent, ports.WorktreeArchivedEvent, ports.WorktreeRestoreIntentEvent, ports.WorktreeRestoredEvent).Scan(&event, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return saved, "", nil
	}
	if err != nil {
		return saved, "", err
	}
	saved, err = record.Decode[archiveRecord](raw)
	if err == nil && (saved.Version != 1 || saved.Actor != "@local") {
		err = record.Error(ports.ErrStateCorrupt)
	}
	return saved, event, err
}

func (s *Local) archiveTask(ctx context.Context, id ports.TaskID, member *archiveMember, req ports.WorktreeArchiveRequest, fs ports.ArchiveWorktrees) (out ports.ArchiveReceipt, err error) {
	if req.ExecutionEnded != nil && !validArchiveEvidence(id, req.ExecutionEnded) {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	lease, err := s.worktreeLock(ctx, id)
	if err != nil {
		return out, err
	}
	defer lease.Release()
	var saved archiveRecord
	var wt ports.Worktree
	var pending, intent, finished, start, end string
	if req.Restore {
		start, pending, finished, end = "archived", "restoring", ports.WorktreeRestoredEvent, "present"
		intent = ports.WorktreeRestoreIntentEvent
	} else {
		start, pending, finished, end = "present", "archiving", ports.WorktreeArchivedEvent, "archived"
		intent = ports.WorktreeArchiveIntentEvent
	}
	load := func(ctx context.Context, tx *sql.Tx) (taskRow, archiveBinding, error) {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return t, archiveBinding{}, err
		}
		current, binding, err := s.archiveTaskBinding(ctx, tx, t, member)
		if err == nil {
			wt = current
		}
		return t, binding, err
	}
	var prepare, alreadyDone bool
	var prepareRevision ports.Revision
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, binding, err := load(ctx, tx)
		if err != nil {
			return err
		}
		var event string
		saved, event, err = readArchive(ctx, tx, id)
		if err != nil {
			return err
		}
		if event == finished || t.WorktreeState == pending || req.Restore {
			if !sameArchiveBinding(saved.Binding, binding) ||
				req.ExecutionEnded != nil && saved.Evidence != req.ExecutionEnded.Digest {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		switch {
		case event == finished && t.WorktreeState == end:
			alreadyDone = true
			return nil
		case event == intent && t.WorktreeState == pending:
			if t.Revision < saved.Revision {
				return record.Error(ports.ErrBindingChanged)
			}
			return s.archiveIdle(ctx, tx, t, saved)
		case !req.Restore && (event == "" || event == ports.WorktreeRestoredEvent) && t.WorktreeState == start:
			saved = archiveRecord{Version: 1, Actor: "@local", Binding: binding}
			if req.ExecutionEnded != nil {
				saved.EndedRun, saved.Evidence = &req.ExecutionEnded.RunID, req.ExecutionEnded.Digest
			}
			prepare, prepareRevision = true, t.Revision
			return s.archiveIdle(ctx, tx, t, saved)
		case req.Restore && event == ports.WorktreeArchivedEvent && t.WorktreeState == start:
			if err := s.archiveIdle(ctx, tx, t, saved); err != nil {
				return err
			}
			return s.archiveTransition(ctx, tx, t, &saved, pending, intent)
		default:
			return record.Error(ports.ErrCleanupBlocked)
		}
	})
	if err != nil {
		return out, err
	}
	if prepare {
		saved.Location, err = fs.Prepare(ctx, wt)
		if err != nil {
			return out, err
		}
		err = s.write(ctx, func(tx *sql.Tx) error {
			t, binding, err := load(ctx, tx)
			if err != nil {
				return err
			}
			if t.Revision != prepareRevision || t.WorktreeState != start || !sameArchiveBinding(saved.Binding, binding) {
				return record.Error(ports.ErrBindingChanged)
			}
			if err := s.archiveIdle(ctx, tx, t, saved); err != nil {
				return err
			}
			return s.archiveTransition(ctx, tx, t, &saved, pending, intent)
		})
		if err != nil {
			return out, err
		}
	}
	if alreadyDone {
		if !req.Restore {
			err = fs.Archive(ctx, wt, saved.Location, true)
		}
	} else {
		if req.Restore {
			err = fs.Restore(ctx, wt, saved.Location)
		} else {
			err = fs.Archive(ctx, wt, saved.Location, false)
		}
		if err != nil {
			return out, err
		}
		// The intent survives process loss. Record completion even if the
		// request was cancelled after the filesystem move.
		commit := context.WithoutCancel(ctx)
		err = s.write(commit, func(tx *sql.Tx) error {
			t, binding, err := load(commit, tx)
			if err != nil {
				return err
			}
			current, event, err := readArchive(commit, tx, id)
			if err != nil {
				return err
			}
			if t.WorktreeState != pending || event != intent || current.Revision != saved.Revision || t.Revision < saved.Revision ||
				!sameArchiveBinding(saved.Binding, binding) || !sameArchiveBinding(saved.Binding, current.Binding) ||
				current.Location != saved.Location || current.Evidence != saved.Evidence || !record.Equal(current.EndedRun, saved.EndedRun) {
				return record.Error(ports.ErrBindingChanged)
			}
			// Recheck liveness and pending effects after releasing the writer.
			if err := s.archiveIdle(commit, tx, t, saved); err != nil {
				return err
			}
			return s.archiveTransition(commit, tx, t, &saved, end, finished)
		})
		if err != nil {
			return out, &ports.APIError{Code: ports.ErrRequestUnresolved, TaskID: &id,
				Message: "Worktree moved. Repeat the same archive or restore command to record its receipt."}
		}
	}
	if err != nil {
		return out, err
	}
	return ports.ArchiveReceipt{TaskID: id, ParentID: saved.Binding.Parent, Generation: saved.Binding.Generation,
		RunID: saved.Binding.Run, State: end, Path: wt.Path, ArchivePath: fs.Path(wt, saved.Location),
		Head: saved.Location.Head, Ref: saved.Binding.Ref}, nil
}

func sameArchiveBinding(a, b archiveBinding) bool {
	if !record.Equal(a.Parent, b.Parent) || !record.Equal(a.Epoch, b.Epoch) ||
		!record.Equal(a.Generation, b.Generation) || !record.Equal(a.Run, b.Run) {
		return false
	}
	a.Parent, a.Epoch, a.Generation, a.Run = nil, nil, nil, nil
	b.Parent, b.Epoch, b.Generation, b.Run = nil, nil, nil, nil
	return a == b
}

func (s *Local) archiveTransition(ctx context.Context, tx *sql.Tx, t taskRow, saved *archiveRecord, state, event string) error {
	id := t.Summary.Task.ID
	if err := affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET worktree_state=?,revision=revision+1
		WHERE id=? AND revision=? AND worktree_state=?`, state, id, t.Revision, t.WorktreeState); err != nil {
		return err
	}
	saved.Revision = t.Revision + 1
	_, err := s.event(ctx, tx, id, t.active, event, saved)
	return err
}
