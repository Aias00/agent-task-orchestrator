package sqlite

import (
	jsonv2 "encoding/json/v2"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"

	"context"
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Controller) inputs(tx controllerTx, id ports.TaskID) ([]ports.InputRecord, error) {
	rows, e := tx.QueryContext(tx.ctx, "SELECT revision,record FROM task_inputs WHERE task=? ORDER BY revision", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []ports.InputRecord
	for rows.Next() {
		var rev ports.Revision
		var doc string
		if e = rows.Scan(&rev, &doc); e != nil {
			return nil, e
		}
		r, e := record.DecodeInput(doc)
		if e != nil {
			return nil, e
		}
		if rev != ports.Revision(len(out)+1) {
			return nil, record.Error(ports.ErrBindingChanged)
		}
		if e = record.VerifyInput(s.Codec, r, id, rev); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Controller) inputVersion(tx controllerTx, id ports.TaskID) (ports.InputSnapshot, error) {
	prefix, e := s.inputs(tx, id)
	if e != nil {
		return ports.InputSnapshot{}, e
	}
	items := make([]json.RawMessage, 0, len(prefix))
	for _, r := range prefix {
		doc, e := record.EncodeInput(r)
		if e != nil {
			return ports.InputSnapshot{}, e
		}
		items = append(items, json.RawMessage(doc))
	}
	data, e := s.canonical(items)
	return ports.InputSnapshot{Revision: ports.Revision(len(items)), Digest: record.Digest(data)}, e
}
func (s *Controller) ClusterInputs(ctx context.Context, id ports.TaskID) (out []ports.InputRecord, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error { out, err = s.inputs(tx, id); return err })
	return
}

func (s *Controller) AppendClusterInput(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent, req ports.InputAddRequest) (out ports.InputRecord, err error) {
	if i.Operation != "input_add" || req.Key == nil || *req.Key != i.Key || (i.TaskID != nil && *i.TaskID != b.ID) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		doc, e := tx.request(i)
		if e != nil {
			return e
		}
		if doc != nil {
			out, e = record.DecodeInput(string(doc))
			if e == nil && out.TaskID != b.ID {
				return record.Error(ports.ErrRequestConflict)
			}
			return e
		}
		t, e := s.task(tx, b.ID)
		if e != nil {
			return e
		}
		if e = tx.activeStandalone(t.Task.ID); e != nil {
			return e
		}
		if (b.Node != nil && *b.Node != t.Placement.Node) || (b.Repository.Key != "" && b.Repository.Key != t.Task.Repository.Key) {
			return record.Error(ports.ErrBindingChanged)
		}
		rows, e := s.inputs(tx, b.ID)
		if e != nil {
			return e
		}
		r, created, e := record.AppendInput(s.Codec, rows, b.ID, i.Caller.Principal, i.Caller.Origin, req, func() error {
			if expected := req.ExpectedProduct; expected != nil {
				if !task.ValidStandaloneDecisionBinding(*expected) {
					return record.Error(ports.ErrUsage)
				}
				if t.Desired == "stop" {
					return record.Error(ports.ErrStopped)
				}
				if t.Status != "blocked" || t.Snapshot == nil {
					return record.Error(ports.ErrNotResumable)
				}
				var snapshot struct {
					Execution struct {
						Run ports.RunID `json:"run_id"`
					} `json:"execution"`
					Product struct {
						ID  ports.ProductID `json:"product_id"`
						Run ports.RunID     `json:"run_id"`
					} `json:"product"`
				}
				if jsonv2.Unmarshal(t.Snapshot.Document, &snapshot) != nil {
					return record.Error(ports.ErrInvalidEvidence)
				}
				if snapshot.Product.ID != expected.ProductID ||
					snapshot.Product.Run != expected.RunID || snapshot.Execution.Run != expected.RunID {
					return record.Error(ports.ErrProductChanged)
				}
			}
			if req.HostCheckRevision != nil {
				fields, e := record.Decode[record.Object](string(t.snapshot()))
				if e != nil {
					return e
				}
				claim := record.Get[controllerCheckClaim](fields, "host_check_claim")
				var current record.ClusterObservation
				if t.Desired != "run" || json.Unmarshal(t.snapshot(), &current) != nil ||
					current.Reason == nil || *current.Reason != ports.ErrHostCheckHandoffPending {
					return record.Error(ports.ErrNotResumable)
				}
				if claim.Run == "" || claim.Run != checkRun(fields) || claim.Version != t.Version || !t.Placement.Reserved ||
					current.Execution.Run == nil || *current.Execution.Run != claim.Run || req.SourceRef == nil || req.SourceRef.Project != string(t.Placement.LocalTaskID) ||
					req.SourceRef.Scope != "host_check" || req.SourceRef.Witness != string(t.Placement.Node.Instance) ||
					i.Caller.Origin != "host_check" || i.Caller.Authority != ports.ClusterAuthority {
					return record.Error(ports.ErrBindingChanged)
				}
			}
			if t.Status == "completed" {
				return record.Error(ports.ErrInputTaskCompleted)
			}
			// Keep the verified prefix pinned from admission through settlement.
			var landing bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM commands WHERE task=?
				AND kind='land' AND state IN ('pending','dispatch_unknown'))`, b.ID).Scan(&landing); err != nil {
				return err
			}
			if landing {
				return record.Error(ports.ErrBusy)
			}
			if req.Withdraws != "" {
				var neverClaimed bool
				if e := tx.QueryRowContext(ctx, "SELECT epoch=0 FROM tasks WHERE id=?", b.ID).Scan(&neverClaimed); e != nil {
					return e
				}
				if !neverClaimed || t.Status != "queued" || t.Lease != nil || t.Snapshot != nil {
					return record.Error(ports.ErrInputRebuildRequired)
				}
			}
			if t.PublishRun != nil {
				return record.Error(ports.ErrBusy)
			}
			return nil
		})
		if e != nil {
			return e
		}
		data, e := record.EncodeInput(r)
		if e != nil {
			return e
		}
		if created {
			if e = tx.exec("INSERT INTO task_inputs VALUES(?,?,?)", b.ID, r.Revision, data); e != nil {
				return e
			}
			if e = tx.save(t); e != nil {
				return e
			}
		}
		if e = tx.saveRequest(i, data); e != nil {
			return e
		}
		out = r
		return nil
	})
	return
}

func (s *Controller) BeginInputPublication(ctx context.Context, l ports.TaskLease, r ports.RunBinding, i ports.InputSnapshot) error {
	if r.RunID == "" || r.Task.Node == nil || i.Digest == "" || i.Revision < 0 || r.Task.ID != l.TaskID {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		t, e := s.fence(tx, l, r.Task.Node)
		if e != nil {
			return e
		}
		if t.Desired != "run" || !t.Placement.Reserved {
			return record.Error(ports.ErrStopped)
		}
		if e = s.requireTaskExecution(tx, t.ClusterTask); e != nil {
			return e
		}
		if t.PublishRun != nil && *t.PublishRun != r.RunID {
			return record.Error(ports.ErrLeaseLost)
		}
		current, e := s.inputVersion(tx, t.Task.ID)
		if e != nil {
			return e
		}
		if i.Revision != current.Revision {
			return record.Error(ports.ErrInputPending)
		}
		if current.Digest != i.Digest {
			return record.Error(ports.ErrBindingChanged)
		}
		t.PublishRun = &r.RunID
		return tx.save(t)
	})
}

func (s *Controller) WithInputPublication(ctx context.Context, l ports.TaskLease, r ports.RunBinding, update func(context.Context) (ports.GitPublication, error)) (out ports.GitPublication, err error) {
	if update == nil || r.Task.Node == nil || r.Task.ID != l.TaskID {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		t, e := s.fence(tx, l, r.Task.Node)
		if e != nil {
			return e
		}
		if t.Desired != "run" || !t.Placement.Reserved {
			return record.Error(ports.ErrStopped)
		}
		if t.PublishRun == nil || *t.PublishRun != r.RunID {
			return record.Error(ports.ErrLeaseLost)
		}
		if e = s.requireTaskExecution(tx, t.ClusterTask); e != nil {
			return e
		}
		binding := r
		binding.Task = t.Task
		out, e = update(record.WithClusterFence(ctx, l, binding))
		return e
	})
	return
}
