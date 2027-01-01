package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func admission(ctx context.Context, tx *sql.Tx) error {
	draining, err := drainState(ctx, tx)
	if err == nil && draining {
		return record.Error(ports.ErrRuntimeDraining)
	}
	return err
}

func (s *Local) CreateTask(ctx context.Context, creation ports.TaskCreation) (ports.TaskRecord, error) {
	return s.createTask(ctx, creation, nil)
}

func (s *Local) createTask(ctx context.Context, creation ports.TaskCreation, manifest *ports.IntegrationManifest) (ports.TaskRecord, error) {
	return s.insertTask(ctx, creation, manifest, nil)
}

// A successor binds its ledger before prepareRun reads the admission. Failure
// in either direction rolls back both task identities and the launch intent.
func (s *Local) insertTask(ctx context.Context, creation ports.TaskCreation, manifest *ports.IntegrationManifest, transfer func(*sql.Tx) error) (out ports.TaskRecord, err error) {
	t := creation.Task
	b := t.Summary.Task
	if !taskIDPattern.MatchString(string(b.ID)) || t.Spec.Digest == "" || t.Spec.Base == "" ||
		!json.Valid(t.Spec.Document) || b.Repository.Root == "" || b.Repository.Key == "" {
		return out, record.Error(ports.ErrUsage)
	}
	if err := record.VerifySpec(t.Spec); err != nil {
		return out, err
	}
	l, e := lock(ctx, s.path+".maintenance.lock", false, true)
	if e != nil {
		return out, e
	}
	defer l.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		if e := admission(ctx, tx); e != nil {
			return e
		}
		if source := creation.RetryFrom; source != nil {
			c := creation.Submitter
			if c.Authority != ports.LocalAuthority || c.Origin != ports.OriginCLI || c.Principal != "@local" {
				return record.Error(ports.ErrForbidden)
			}
			if b.Kind != ports.StandaloneTask || manifest != nil || creation.Followup != nil || creation.Run == nil ||
				source.Task == b.ID || source.Commit != "" && source.Commit != t.Spec.Base {
				return record.Error(ports.ErrBindingChanged)
			}
			if err := s.validateRetrySource(ctx, tx, b.Repository, *source); err != nil {
				return err
			}
		}
		branch := ports.TaskBranch(b.ID)
		var path *string
		if t.Worktree != nil {
			branch = ports.BranchName(t.Worktree.Ref)
			path = &t.Worktree.Path
		}
		kind := t.Origin.Kind
		if kind == "" {
			kind = "cli"
		}
		cfg := t.Reviewer
		if cfg == nil {
			cfg = t.Spec.Reviewer
		}
		var reviewer any
		if cfg != nil {
			if !json.Valid(cfg.Document) {
				return record.Error(ports.ErrInvalidJSON)
			}
			reviewer = record.Value(cfg.Document)
		}
		now := record.Now()
		e := affectedRow(tx, ctx, ports.ErrTaskIDCollision, `INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,worktree_path,spec_json,spec_sha256,
			origin_kind,origin_session_id,status,reviewer_json,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,'queued',?,?,?) ON CONFLICT(id) DO NOTHING`,
			b.ID, b.Repository.Root, b.Repository.Key, t.Spec.Base, branch, path, string(t.Spec.Document), t.Spec.Digest, kind, t.Origin.SessionID,
			reviewer, now, now)
		if e != nil {
			return e
		}
		if manifest != nil {
			if e = s.appendChildManifest(ctx, tx, t, *manifest); e != nil {
				return e
			}
		}
		if creation.Followup != nil {
			if manifest != nil || creation.Run != nil {
				return record.Error(ports.ErrBindingChanged)
			}
			if e = s.recordFollowup(ctx, tx, t, *creation.Followup); e != nil {
				return e
			}
		}
		var initial []ports.InputRecord
		for index, material := range creation.InitialMaterials {
			key := ports.RequestKey("initial-" + string(b.ID) + "-" + strconv.Itoa(index+1))
			input, _, err := record.AppendInput(s.codec, initial, b.ID, creation.Submitter.Principal, creation.Submitter.Origin,
				ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: material}, func() error { return nil })
			if err != nil {
				return err
			}
			if err := s.saveInput(ctx, tx, b.ID, input); err != nil {
				return err
			}
			initial = append(initial, input)
		}
		if transfer != nil {
			if err := transfer(tx); err != nil {
				return err
			}
		}
		if creation.Run != nil {
			p := *creation.Run
			if p.Task.ID != b.ID || p.Kind != ports.RunInitial {
				return record.Error(ports.ErrBindingChanged)
			}
			if p.ExpectedRowRevision == 0 {
				p.ExpectedRowRevision = 1
			}
			if _, e = s.prepareRun(ctx, tx, p); e != nil {
				return e
			}
		}
		if source := creation.RetryFrom; source != nil {
			// Only a freshly inserted task can gain an incoming edge. Both
			// directions are written together and are indexed by task ID.
			link := ports.RetryRelation{Source: *source, Replacement: b.ID}
			if _, e = s.event(ctx, tx, b.ID, nil, "retry_predecessor", link); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, source.Task, nil, "retry_replacement", link); e != nil {
				return e
			}
		}
		if e := s.markBoardPhase(ctx, tx, b.ID); e != nil {
			return e
		}
		r, e := s.task(ctx, tx, b.ID)
		out = r.TaskRecord
		if manifest != nil {
			out.Summary.Task = b
		}
		return e
	})
	if err != nil {
		return ports.TaskRecord{}, err
	}
	return
}
