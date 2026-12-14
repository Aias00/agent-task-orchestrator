package postgres

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/jackc/pgx/v5"
)

// AdmitLand pins the target node and the verified run before queuing the
// command. Replays return the original receipt even after the task changes.
func (s *Store) AdmitLand(ctx context.Context, binding ports.TaskBinding, intent ports.RequestIntent) (ports.AdmissionReceipt, error) {
	var out ports.AdmissionReceipt
	var args struct {
		Task        ports.TaskID `json:"task_id"`
		Push        bool         `json:"push"`
		ForceReview bool         `json:"force_review"`
	}
	if intent.Operation != ports.OpLand || intent.TaskID == nil || *intent.TaskID != binding.ID ||
		json.Unmarshal(intent.Arguments, &args) != nil || args.Task != binding.ID {
		return out, record.Error(ports.ErrUsage)
	}
	err := s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if err := s.requestLock(ctx, tx, intent); err != nil {
			return err
		}
		prior, err := s.request(ctx, tx, intent)
		if err != nil {
			return err
		}
		if prior != nil {
			out, err = s.replay(ctx, tx, intent, prior)
			return err
		}
		t, err := s.task(ctx, tx, binding.ID, true)
		if err != nil {
			return err
		}
		if binding.Node == nil || *binding.Node != t.Placement.Node || binding.Repository != t.Task.Repository || t.Placement.Node.Instance == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		var snapshot observed
		if json.Unmarshal(t.snapshot, &snapshot) != nil {
			return record.Error(ports.ErrChecksRequired)
		}
		override := args.ForceReview && (t.Status == "blocked" || t.Status == "stopped") && snapshot.Status == t.Status
		if (!override && (t.Desired == "stop" || t.Status != "completed" || snapshot.Status != "completed" || snapshot.Execution.Stop)) || t.Placement.Reserved ||
			snapshot.Execution.State != "idle" || !snapshot.Execution.Verified || snapshot.Execution.Run == nil ||
			override && snapshot.Product.ID == "" {
			return record.Error(ports.ErrChecksRequired)
		}
		p, err := pending(ctx, tx, binding.ID)
		if err != nil {
			return err
		}
		if p != nil {
			return record.Error(ports.ErrBusy)
		}
		input, err := s.inputPrefixVersion(ctx, tx, binding.ID)
		if err != nil {
			return err
		}
		productInput := snapshot.Product.Input
		if productInput == nil && input.Revision != 0 || productInput != nil && productInput.Revision != input.Revision {
			return record.Error(ports.ErrInputPending)
		}
		if productInput != nil && productInput.Digest != input.Digest {
			return record.Error(ports.ErrBindingChanged)
		}
		payloadArgs := (ports.LandRequest{Push: args.Push, ForceReview: args.ForceReview}).Arguments()
		payloadArgs["_instance_id"], payloadArgs["_run_id"] = t.Placement.Node.Instance, *snapshot.Execution.Run
		payloadArgs["_input_revision"], payloadArgs["_input_sha256"] = input.Revision, input.Digest
		if snapshot.Product.ID != "" {
			payloadArgs["_product_id"] = snapshot.Product.ID
		}
		payload, err := s.canonical(payloadArgs)
		if err != nil {
			return err
		}
		canonical, err := s.canonical(map[string]any{"task_id": binding.ID, "kind": ports.CommandLand, "version": t.Version, "payload": json.RawMessage(payload)})
		if err != nil {
			return err
		}
		id, err := record.ID("command")
		if err != nil {
			return err
		}
		cmd, err := scanCommand(tx.QueryRow(ctx, `INSERT INTO ato_cluster.commands(command_id,task_id,kind,principal,version,payload,digest)
			VALUES($1,$2,$3,$4,$5,$6::jsonb,$7) RETURNING `+commandFields, id, binding.ID, ports.CommandLand, intent.Caller.Principal, t.Version, string(payload), record.Digest(canonical)))
		if err != nil {
			return err
		}
		result, err := record.JSON(map[string]any{"task_id": binding.ID, "command_id": cmd.ID, "operation": cmd.Kind, "role": "standalone",
			"backend": "cluster", "cluster_id": s.Cluster, "node_id": t.Placement.Node.Node, "local_task_id": t.Placement.LocalTaskID, "dispatch": "pending"})
		if err != nil {
			return err
		}
		if err := s.saveRequest(ctx, tx, intent, result); err != nil {
			return err
		}
		if err := s.bindIngress(ctx, tx, t.Task, &cmd.ID); err != nil {
			return err
		}
		out = ports.AdmissionReceipt{Task: t.Task, Command: cmd, Data: record.Document(result)}
		return nil
	})
	if err != nil {
		return ports.AdmissionReceipt{}, err
	}
	return out, nil
}

func (s *Store) ClaimTask(ctx context.Context, owner ports.OwnerID, duration time.Duration) (out *ports.TaskLease, err error) {
	if owner == "" || duration <= 0 {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		lease := ports.TaskLease{Owner: owner}
		e := tx.QueryRow(ctx, `WITH candidate AS (
			SELECT t.task_id FROM ato_cluster.tasks t
			WHERE (lease_until IS NULL OR lease_until<=clock_timestamp()) AND (reserved OR EXISTS (SELECT 1 FROM ato_cluster.commands c
			 WHERE c.task_id=t.task_id AND c.state IN ('pending','dispatch_unknown')))
			ORDER BY (EXISTS(SELECT 1 FROM ato_cluster.commands c WHERE c.task_id=t.task_id AND c.kind='stop' AND c.state IN ('pending','dispatch_unknown'))
			 AND (t.error IS NULL OR t.updated_at<clock_timestamp()-interval '2 seconds')) DESC,t.updated_at,t.task_id FOR UPDATE SKIP LOCKED LIMIT 1)
			UPDATE ato_cluster.tasks t SET owner_id=$1,epoch=t.epoch+1,lease_until=clock_timestamp()+$2::double precision*interval '1 second'
			FROM candidate c WHERE t.task_id=c.task_id RETURNING t.task_id,t.epoch,t.lease_until`, owner, duration.Seconds()).Scan(&lease.TaskID, &lease.Epoch, &lease.Until)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e == nil {
			out = &lease
		}
		return e
	})
	return
}

func (s *Store) RenewTask(ctx context.Context, l ports.TaskLease, duration time.Duration) (out ports.TaskLease, err error) {
	if duration <= 0 {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		out = l
		e := tx.QueryRow(ctx, `UPDATE ato_cluster.tasks SET lease_until=clock_timestamp()+$1::double precision*interval '1 second'
			WHERE task_id=$2 AND owner_id=$3 AND epoch=$4 AND lease_until>clock_timestamp() RETURNING lease_until`, duration.Seconds(), l.TaskID, l.Owner, l.Epoch).Scan(&out.Until)
		if errors.Is(e, pgx.ErrNoRows) {
			return record.Error(ports.ErrLeaseLost)
		}
		return e
	})
	return
}

func (s *Store) ReleaseLease(ctx context.Context, l ports.TaskLease) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `UPDATE ato_cluster.tasks SET lease_until=NULL,updated_at=clock_timestamp() WHERE task_id=$1 AND owner_id=$2 AND epoch=$3`, l.TaskID, l.Owner, l.Epoch)
		return e
	})
}

func (s *Store) fence(ctx context.Context, tx pgx.Tx, l ports.TaskLease, node *ports.NodeBinding) (clusterRow, error) {
	t, e := s.task(ctx, tx, l.TaskID, true)
	if e != nil {
		return t, e
	}
	if t.Lease == nil || l.Owner == "" || t.Lease.Owner != l.Owner || t.Lease.Epoch != l.Epoch || (node != nil && (node.Instance == "" || *node != t.Placement.Node)) {
		return t, record.Error(ports.ErrLeaseLost)
	}
	var valid bool
	if e = tx.QueryRow(ctx, "SELECT $1::timestamptz>clock_timestamp()", t.Lease.Until).Scan(&valid); e != nil {
		return t, e
	}
	if !valid {
		return t, record.Error(ports.ErrLeaseLost)
	}
	return t, nil
}

func (s *Store) FenceTask(ctx context.Context, l ports.TaskLease, node *ports.NodeBinding) (out ports.ClusterTask, err error) {
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		t, e := s.fence(ctx, tx, l, node)
		out = t.ClusterTask
		return e
	})
	return
}

func (s *Store) SettleCommand(ctx context.Context, w ports.ClusterSettlement) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		t, e := s.fence(ctx, tx, w.Lease, nil)
		if e != nil {
			return e
		}
		var commandPayload ports.JSONDocument
		if w.Command != nil {
			c := w.Command
			prior, e := scanCommand(tx.QueryRow(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE command_id=$1 AND task_id=$2 FOR UPDATE", c.ID, t.Task.ID))
			if e != nil {
				return e
			}
			if c.TaskID != t.Task.ID || c.Version != prior.Version || c.Kind != prior.Kind || c.Digest != prior.Digest {
				return record.Error(ports.ErrBindingChanged)
			}
			// STOP or a later control version can supersede a queued landing.
			// Preserve unknown commands, which may already have a host effect.
			if prior.Kind == ports.CommandLand && prior.State == ports.CommandPending && prior.Version != t.Version {
				_, err := tx.Exec(ctx, "UPDATE ato_cluster.commands SET state='superseded' WHERE command_id=$1", c.ID)
				return err
			}
			commandPayload = prior.Payload
			switch c.State {
			case ports.CommandUnknown, ports.CommandAcknowledged, ports.CommandFailed:
			default:
				return record.Error(ports.ErrUsage)
			}
			if prior.State == ports.CommandPending || prior.State == ports.CommandUnknown {
				if e = changed(ctx, tx, ports.ErrLeaseLost, `UPDATE ato_cluster.commands SET state=$1,result=$2::jsonb WHERE command_id=$3 AND state=$4`, c.State, record.Value(c.Result), c.ID, prior.State); e != nil {
					return e
				}
				if prior.State != c.State {
					if err := s.traceDAG(ctx, tx, t.Task.ID, []ports.LifecycleEntry{{TaskID: t.Task.ID, CommandID: c.ID, Kind: "controller_command",
						State: string(c.State), Facts: map[string]any{"operation": c.Kind, "lease_epoch": w.Lease.Epoch, "control_version": c.Version,
							"node_id": t.Placement.Node.Node, "node_instance": t.Placement.Node.Instance}}}); err != nil {
						return err
					}
				}
			} else {
				if c.State != prior.State {
					return record.Error(ports.ErrBindingChanged)
				}
				var equal bool
				if e = tx.QueryRow(ctx, "SELECT $1::jsonb IS NOT DISTINCT FROM $2::jsonb", record.Value(c.Result), record.Value(prior.Result)).Scan(&equal); e != nil {
					return e
				}
				if !equal {
					return record.Error(ports.ErrRequestConflict)
				}
			}
		}
		if w.Snapshot == nil {
			if w.Fault == nil && w.Command == nil {
				return record.Error(ports.ErrUsage)
			}
			state := "reconciling"
			if w.Command != nil && w.Command.State == ports.CommandUnknown {
				state = "dispatch_unknown"
			}
			if t.Desired == "stop" {
				state = "stop_requested"
			}
			_, e = tx.Exec(ctx, "UPDATE ato_cluster.tasks SET status=$1,error=$2 WHERE task_id=$3", state, w.Fault, t.Task.ID)
			if e == nil && w.Fault != nil && !record.Equal(t.Fault, w.Fault) {
				if err := s.traceDAG(ctx, tx, t.Task.ID, []ports.LifecycleEntry{{TaskID: t.Task.ID, Kind: "controller_observation", State: state,
					Facts: map[string]any{"node_id": t.Placement.Node.Node, "lease_epoch": w.Lease.Epoch, "observation": "unavailable"}}}); err != nil {
					return err
				}
			}
			return e
		}
		if w.Snapshot.Task.Task.ID != t.Placement.LocalTaskID && w.Snapshot.Task.Task.ID != t.Task.ID {
			return record.Error(ports.ErrBindingChanged)
		}
		var snapshot observed
		doc := w.Snapshot.Document
		if !json.Valid(doc) || json.Unmarshal(doc, &snapshot) != nil || snapshot.Status == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		next, err := record.Decode[record.Object](string(doc))
		if err != nil {
			return err
		}
		scrubbed := false
		for key := range next {
			if strings.EqualFold(key, "host_check_claim") {
				delete(next, key)
				scrubbed = true
			}
		}
		if snapshot.Reason != nil && *snapshot.Reason == ports.ErrHostCheckHandoffPending {
			prior, _ := record.Decode[record.Object](string(t.snapshot))
			run := hostCheckSnapshotRun(next)
			if priorClaim := record.Get[storedHostCheckClaim](prior, "host_check_claim"); run != "" && priorClaim.Run == run &&
				record.Get[ports.ErrorCode](prior, "reason") == ports.ErrHostCheckHandoffPending {
				next["host_check_claim"] = prior["host_check_claim"]
				scrubbed = true
			}
		}
		if scrubbed {
			doc, err = json.Marshal(next)
			if err != nil {
				return err
			}
		}
		idle := snapshot.Execution.State == "idle" && snapshot.Execution.Verified
		if c := w.Command; c != nil && c.Kind == ports.CommandRecheck && c.State == ports.CommandFailed &&
			c.Version == t.Version && idle && snapshot.Execution.Stop {
			var args struct {
				PriorDesired string `json:"_prior_desired"`
			}
			if json.Unmarshal(commandPayload, &args) != nil {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if args.PriorDesired == "stop" {
				t.Desired = args.PriorDesired
				if _, e = tx.Exec(ctx, "UPDATE ato_cluster.tasks SET desired='stop' WHERE task_id=$1", t.Task.ID); e != nil {
					return e
				}
			}
		}
		var command *ports.CommandState
		e = tx.QueryRow(ctx, `SELECT state FROM ato_cluster.commands WHERE task_id=$1 AND kind IN ('submit','resume','stop','recheck')
			AND state IN ('pending','dispatch_unknown') ORDER BY seq LIMIT 1`, t.Task.ID).Scan(&command)
		if e != nil && !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		var revision ports.Revision
		if e = tx.QueryRow(ctx, "SELECT coalesce(max(revision),0) FROM ato_cluster.task_inputs WHERE task_id=$1", t.Task.ID).Scan(&revision); e != nil {
			return e
		}
		if idle && snapshot.Status == "completed" && revision > snapshot.Input.Covered {
			fields, e := record.Decode[map[string]json.RawMessage](string(doc))
			if e != nil {
				return e
			}
			reason := ports.ErrInputPending
			snapshot.Status = "blocked"
			if t.Desired == "stop" && snapshot.Execution.Stop {
				reason, snapshot.Status = ports.ErrStopped, "stopped"
			}
			snapshot.Reason = &reason
			state, _ := record.JSON(snapshot.Status)
			why, _ := record.JSON(reason)
			fields["node_reported_status"] = json.RawMessage(`"completed"`)
			fields["status"], fields["reason"] = record.Document(state), record.Document(why)
			delete(fields, "explanation")
			delete(fields, "acceptance_occurrence")
			value, e := record.JSON(fields)
			if e != nil {
				return e
			}
			doc = record.Document(value)
		}
		gitPending := t.Desired == "run" && snapshot.Reason != nil && *snapshot.Reason == ports.ErrHostFinalizationPending
		clear := t.PublishRun != nil && idle && record.Equal(t.PublishRun, snapshot.Execution.Run) &&
			(snapshot.Reason == nil || *snapshot.Reason != ports.ErrHostFinalizationPending)
		handoffPending := t.Desired == "run" && snapshot.Reason != nil && *snapshot.Reason == ports.ErrHostCheckHandoffPending
		release := idle && command == nil && !gitPending && !handoffPending && (t.PublishRun == nil || clear) && (t.Desired != "stop" || snapshot.Execution.Stop)
		repair := t.Placement.Reserved && release && clear && t.Desired == "run" && snapshot.Status == "blocked" &&
			snapshot.Reason != nil && *snapshot.Reason == ports.ErrLandingRepairRequired && t.Spec.Contract.CommitOnCompletion
		if repair && w.Command != nil {
			// A node may settle the launch command. Keep the publishing run and
			// reservation available for the scheduler to authorize the repair.
			clear, release = false, false
		}
		status := snapshot.Status
		if gitPending || (t.PublishRun != nil && !clear) || snapshot.Execution.State == "unknown" {
			status = "reconciling"
		}
		if command != nil && t.Desired == "run" {
			status = "queued"
			if *command == ports.CommandUnknown {
				status = "dispatch_unknown"
			}
		}
		if t.Desired == "stop" && (!idle || !snapshot.Execution.Stop) {
			status = "stop_requested"
		}
		_, e = tx.Exec(ctx, `UPDATE ato_cluster.tasks SET snapshot=$1::jsonb,observed_at=clock_timestamp(),status=$2,
			reserved=CASE WHEN $3 THEN false ELSE reserved END,error=$4,input_publish_run=CASE WHEN $5 THEN NULL ELSE input_publish_run END,
			updated_at=clock_timestamp() WHERE task_id=$6`, string(doc), status, release, w.Fault, clear, t.Task.ID)
		if e == nil && repair && w.Command == nil {
			queued, err := s.queueLandingRepair(ctx, tx, t, *snapshot.Execution.Run)
			if err != nil {
				return err
			}
			if queued {
				status = "queued"
			}
		}
		var previous observed
		_ = json.Unmarshal(t.snapshot, &previous)
		if e == nil && (status != t.Status || !record.Equal(previous.Execution.Run, snapshot.Execution.Run) ||
			previous.Execution.State != snapshot.Execution.State || previous.Execution.Verified != snapshot.Execution.Verified) {
			if err := s.traceDAG(ctx, tx, t.Task.ID, []ports.LifecycleEntry{{TaskID: t.Task.ID, RunID: snapshot.Execution.Run,
				Kind: "controller_observation", State: string(status), Facts: map[string]any{"node_id": t.Placement.Node.Node,
					"lease_epoch": w.Lease.Epoch, "execution_verified": snapshot.Execution.Verified, "idle": idle}}}); err != nil {
				return err
			}
		}
		return e
	})
}

func clusterInputs(ctx context.Context, tx pgx.Tx, id ports.TaskID) ([]ports.InputRecord, error) {
	rows, e := tx.Query(ctx, "SELECT record FROM ato_cluster.task_inputs WHERE task_id=$1 ORDER BY revision", id)
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.InputRecord, error) {
		var doc string
		if e := row.Scan(&doc); e != nil {
			return ports.InputRecord{}, e
		}
		return record.DecodeInput(doc)
	})
}

func (s *Store) ClusterInputs(ctx context.Context, id ports.TaskID) (out []ports.InputRecord, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error { out, err = clusterInputs(ctx, tx, id); return err })
	return
}

func (s *Store) AppendClusterInput(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent, req ports.InputAddRequest) (out ports.InputRecord, err error) {
	if i.Operation != "input_add" || req.Key == nil || *req.Key != i.Key || (i.TaskID != nil && *i.TaskID != b.ID) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if e := s.requestLock(ctx, tx, i); e != nil {
			return e
		}
		doc, e := s.request(ctx, tx, i)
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
		t, e := s.task(ctx, tx, b.ID, true)
		if e != nil {
			return e
		}
		if (b.Node != nil && *b.Node != t.Placement.Node) || (b.Repository.Key != "" && b.Repository.Key != t.Task.Repository.Key) {
			return record.Error(ports.ErrBindingChanged)
		}
		rows, e := clusterInputs(ctx, tx, b.ID)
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
				var current observed
				if t.Desired != "run" || json.Unmarshal(t.snapshot, &current) != nil ||
					current.Reason == nil || *current.Reason != ports.ErrHostCheckHandoffPending {
					return record.Error(ports.ErrNotResumable)
				}
			}
			if t.Status == "completed" {
				return record.Error(ports.ErrInputTaskCompleted)
			}
			// Keep the verified prefix pinned from admission through settlement.
			var landing bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.commands WHERE task_id=$1
				AND kind='land' AND state IN ('pending','dispatch_unknown'))`, b.ID).Scan(&landing); err != nil {
				return err
			}
			if landing {
				return record.Error(ports.ErrBusy)
			}
			if req.Withdraws != "" {
				var neverClaimed bool
				if e := tx.QueryRow(ctx, "SELECT epoch=0 FROM ato_cluster.tasks WHERE task_id=$1", b.ID).Scan(&neverClaimed); e != nil {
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
			if _, e = tx.Exec(ctx, "INSERT INTO ato_cluster.task_inputs(task_id,revision,record) VALUES($1,$2,$3::jsonb)", r.TaskID, r.Revision, data); e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, "UPDATE ato_cluster.tasks SET task_updated_at=$1 WHERE task_id=$2", r.At, r.TaskID); e != nil {
				return e
			}
		}
		if e = s.saveRequest(ctx, tx, i, data); e != nil {
			return e
		}
		out = r
		return nil
	})
	return
}

var _ ports.ClusterGitFence = (*Store)(nil)

func (s *Store) inputPrefixVersion(ctx context.Context, tx pgx.Tx, id ports.TaskID) (ports.InputSnapshot, error) {
	var input ports.InputSnapshot
	var stored json.RawMessage
	if err := tx.QueryRow(ctx, `SELECT count(*),COALESCE(jsonb_agg(record ORDER BY revision),'[]'::jsonb)
		FROM ato_cluster.task_inputs WHERE task_id=$1`, id).Scan(&input.Revision, &stored); err != nil {
		return input, err
	}
	if s.Codec == nil {
		return input, record.Error(ports.ErrInvalidJSON)
	}
	data, err := s.Codec.CanonicalJSON(stored)
	if err != nil {
		return input, err
	}
	input.Digest = record.Digest(data)
	return input, nil
}

func (s *Store) BeginInputPublication(ctx context.Context, l ports.TaskLease, r ports.RunBinding, i ports.InputSnapshot) error {
	if r.RunID == "" || r.Task.Node == nil || i.Digest == "" || i.Revision < 0 || r.Task.ID != l.TaskID {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		t, e := s.fence(ctx, tx, l, r.Task.Node)
		if e != nil {
			return e
		}
		if t.Desired != "run" || !t.Placement.Reserved {
			return record.Error(ports.ErrStopped)
		}
		if t.PublishRun != nil && *t.PublishRun != r.RunID {
			return record.Error(ports.ErrLeaseLost)
		}
		current, e := s.inputPrefixVersion(ctx, tx, t.Task.ID)
		if e != nil {
			return e
		}
		if i.Revision != current.Revision {
			return record.Error(ports.ErrInputPending)
		}
		if current.Digest != i.Digest {
			return record.Error(ports.ErrBindingChanged)
		}
		_, e = tx.Exec(ctx, "UPDATE ato_cluster.tasks SET input_publish_run=$1 WHERE task_id=$2", r.RunID, t.Task.ID)
		return e
	})
}

func (s *Store) WithInputPublication(ctx context.Context, l ports.TaskLease, r ports.RunBinding, update func(context.Context) (ports.GitPublication, error)) (out ports.GitPublication, err error) {
	if update == nil || r.Task.Node == nil || r.Task.ID != l.TaskID {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		t, e := s.fence(ctx, tx, l, r.Task.Node)
		if e != nil {
			return e
		}
		if t.Desired != "run" || !t.Placement.Reserved {
			return record.Error(ports.ErrStopped)
		}
		if t.PublishRun == nil || *t.PublishRun != r.RunID {
			return record.Error(ports.ErrLeaseLost)
		}
		binding := r
		binding.Task = t.Task
		out, e = update(record.WithClusterFence(ctx, l, binding))
		return e
	})
	return
}

func (s *Store) RecordNodeHeartbeat(ctx context.Context, o ports.NodeObservation) error {
	if o.Binding.Cluster != s.Cluster || o.Binding.Node == "" || o.Binding.Instance == "" {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		var instance *ports.InstanceID
		var repos []ports.RepoAlias
		var bindings map[ports.RepoAlias]nodeRepository
		e := tx.QueryRow(ctx, `SELECT instance_id,repositories,binding FROM ato_cluster.nodes WHERE node_id=$1 FOR UPDATE`, o.Binding.Node).Scan(&instance, &repos, &bindings)
		if e != nil {
			return e
		}
		if bindings == nil || instance == nil || *instance != o.Binding.Instance || !sameAliases(repos, o.Repositories) {
			return record.Error(ports.ErrBindingChanged)
		}
		addManagedAliases(&o, bindings)
		return s.saveHeartbeat(ctx, tx, o)
	})
}

func (s *Store) NodeInventory(ctx context.Context) (out []ports.NodeObservation, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `SELECT n.node_id,n.instance_id,n.heartbeat,n.capacity,n.repositories,n.capabilities,n.binding,
			coalesce(n.heartbeat>clock_timestamp()-interval '90 seconds',false),
			(SELECT count(*) FROM ato_cluster.tasks t WHERE t.node_id=n.node_id AND t.reserved)+
			(SELECT count(*) FROM ato_cluster.workflow_slots w WHERE w.node_id=n.node_id) FROM ato_cluster.nodes n ORDER BY n.node_id`)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.NodeObservation, error) {
			o := ports.NodeObservation{Binding: ports.NodeBinding{Cluster: s.Cluster}, State: ports.ObservationUnknown}
			var instance *ports.InstanceID
			var raw, repositories json.RawMessage
			e := row.Scan(&o.Binding.Node, &instance, &o.Heartbeat, &o.Capacity, &o.Repositories, &raw, &repositories, &o.Current, &o.Reservations)
			if e != nil {
				return o, e
			}
			var bindings map[ports.RepoAlias]nodeRepository
			if len(repositories) > 0 && json.Unmarshal(repositories, &bindings) != nil {
				return o, record.Error(ports.ErrStateCorrupt)
			}
			addManagedAliases(&o, bindings)
			o.ObservedAt = o.Heartbeat
			if instance != nil {
				o.Binding.Instance = *instance
			}
			if o.Current {
				o.State = ports.ObservationWitnessed
			}
			if e = applyNodeCapabilities(&o, raw); e != nil {
				return o, e
			}
			return o, nil
		})
		return e
	})
	return
}

func (s *Store) CommitClusterDrain(ctx context.Context, i ports.RequestIntent, mode ports.DrainMode) (out ports.RuntimeReport, err error) {
	if mode != ports.Drain && mode != ports.Open {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if e := s.requestLock(ctx, tx, i); e != nil {
			return e
		}
		d, e := s.request(ctx, tx, i)
		if e != nil {
			return e
		}
		if d != nil {
			return json.Unmarshal(d, &out)
		}
		out.Draining = mode == "drain"
		if _, e = tx.Exec(ctx, `UPDATE ato_cluster.meta SET draining=$1,maintenance_changed_at=clock_timestamp() WHERE singleton AND draining<>$1`, out.Draining); e != nil {
			return e
		}
		doc, e := record.JSON(map[string]bool{"draining": out.Draining})
		if e != nil {
			return e
		}
		return s.saveRequest(ctx, tx, i, doc)
	})
	return
}

// RecordRuntime persists scheduler observations in the existing authority.
func (s *Store) RecordRuntime(ctx context.Context, id ports.InstanceID, doc ports.JSONDocument) error {
	if id == "" || !json.Valid(doc) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `INSERT INTO ato_cluster.runtime_instances(instance_id,report,observed_at) VALUES($1,$2::jsonb,clock_timestamp())
			ON CONFLICT(instance_id) DO UPDATE SET report=excluded.report,observed_at=excluded.observed_at`, id, string(doc))
		return e
	})
}

func (s *Store) RuntimeInventory(ctx context.Context) (out ports.RuntimeReport, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var raw string
		if e := tx.QueryRow(ctx, `SELECT draining,jsonb_build_object(
			'maintenance',jsonb_build_object('draining',draining,'maintenance_changed_at',maintenance_changed_at,'version',version),
			'node_protocol',$1::integer,
			'tasks',(SELECT jsonb_build_object(
				'reserved',count(*) FILTER(WHERE reserved),
				'unsettled',count(*) FILTER(WHERE status IN ('queued','dispatch_unknown','reconciling','stop_requested')),
				'waiting_human',count(*) FILTER(WHERE status='waiting_input'),
				'unknown',count(*) FILTER(WHERE snapshot->'execution'->>'state'='unknown'),
				'active',count(*) FILTER(WHERE snapshot->'execution'->>'state' IN ('active','running'))) FROM ato_cluster.tasks),
			'workflows',(SELECT jsonb_build_object(
				'unsettled',count(*) FILTER(WHERE state->>'status' NOT IN ('completed','stopped','blocked','waiting_input')
					OR (stop_requested AND state->>'status'<>'stopped')),
				'waiting_human',count(*) FILTER(WHERE state->>'status' IN ('waiting_input','awaiting_acceptance'))) FROM ato_cluster.workflows),
			'workflow_slots',(SELECT count(*) FROM ato_cluster.workflow_slots),
			'unsettled_commands',(SELECT count(*) FROM ato_cluster.commands WHERE state IN ('pending','dispatch_unknown'))+
				(SELECT count(*) FROM ato_cluster.workflow_commands WHERE state IN ('pending','executing','unknown')),
			'scheduler_observations',coalesce((SELECT jsonb_agg(to_jsonb(o) ORDER BY o.observed_at DESC) FROM
				(SELECT instance_id,report,observed_at FROM ato_cluster.runtime_instances
				WHERE observed_at>clock_timestamp()-interval '90 seconds' ORDER BY observed_at DESC LIMIT 50)o),'[]'::jsonb)
			) FROM ato_cluster.meta WHERE singleton`, nodeProtocol).Scan(&out.Draining, &raw); e != nil {
			return e
		}
		out.Document = record.Document(raw)
		rows, e := tx.Query(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE state IN ('pending','dispatch_unknown') ORDER BY seq LIMIT 50")
		if e != nil {
			return e
		}
		out.PendingCommands, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.CommandRecord, error) { return scanCommand(row) })
		return e
	})
	return
}

// WithTaskCommandFence keeps the command and task bound while the execution
// host records its local intent. The caller acquires its node task flock first.
func (s *Store) WithTaskCommandFence(ctx context.Context, l ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	if fn == nil || l.Command == "" || l.Version < 1 {
		return record.Error(ports.ErrUsage)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if err := s.pinTaskNode(ctx, tx, l.Node); err != nil {
			return err
		}
		t, e := s.fence(ctx, tx, l.Lease, &l.Node)
		if e != nil {
			return e
		}
		c, e := scanCommand(tx.QueryRow(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE task_id=$1 AND command_id=$2 FOR UPDATE", t.Task.ID, l.Command))
		if e != nil {
			return e
		}
		replayableFailure := c.State == ports.CommandFailed && c.Kind.StandaloneMaintenance()
		if c.Version != l.Version || (c.State != ports.CommandPending && c.State != ports.CommandUnknown && c.State != ports.CommandAcknowledged && !replayableFailure) {
			return record.Error(ports.ErrLeaseLost)
		}
		if e = verifyMaintenanceNode(c, l.Node); e != nil {
			return e
		}
		switch c.Kind {
		case ports.CommandSubmit, ports.CommandResume:
			if t.Desired != "run" || t.Version != c.Version || !t.Placement.Reserved {
				return record.Error(ports.ErrStopped)
			}
		case ports.CommandStop:
			if t.Desired != "stop" || t.Version != c.Version {
				return record.Error(ports.ErrLeaseLost)
			}
		}
		return fn(ctx, t.ClusterTask, c)
	})
}

// VerifyHostCheckSite grants only a check at the caller's current registered
// repository. Cross-node task reads remain behind the source lease.
func (s *Store) VerifyHostCheckSite(ctx context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (repo ports.Repository, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		repo, err = s.verifyHostCheckSite(ctx, tx, source, site, owner, alias)
		return err
	})
	return
}

func (s *Store) verifyHostCheckSite(ctx context.Context, tx pgx.Tx, source, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (repo ports.Repository, err error) {
	if site.Cluster != s.Cluster || source.Cluster != s.Cluster || site.Instance == "" || source.Instance == "" || owner == "" || alias == "" {
		return repo, record.Error(ports.ErrForbidden)
	}
	var instance, sourceInstance *ports.InstanceID
	var repos record.Object
	var token ports.SHA256
	err = tx.QueryRow(ctx, `SELECT n.instance_id,src.instance_id,n.binding,
			COALESCE(m.policy->'nodes'->$1::text->>'token_sha256','')
			FROM ato_cluster.nodes n CROSS JOIN ato_cluster.meta m
			JOIN ato_cluster.nodes src ON src.node_id=$2
			WHERE n.node_id=$1 AND m.singleton`,
		site.Node, source.Node).Scan(&instance, &sourceInstance, &repos, &token)
	if err != nil {
		return repo, err
	}
	if instance == nil || *instance != site.Instance || sourceInstance == nil || *sourceInstance != source.Instance {
		return repo, record.Error(ports.ErrNodeIdentityMismatch)
	}
	if err := requireParentGrant(ctx, tx, owner, site.Node, alias); err != nil {
		return repo, err
	}
	if s.NodeTokenSHA != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.NodeTokenSHA)) != 1 {
		return repo, record.Error(ports.ErrForbidden)
	}
	current := record.Get[nodeRepository](repos, string(alias))
	if current.Root == "" || current.Key == "" {
		return repo, record.Error(ports.ErrForbidden)
	}
	return ports.Repository{Alias: alias, Root: current.Root, Key: current.Key}, nil
}

// The scheduler can release its lease while the destination prepares checkout.
// The claim's control version still fences dispatch. Pin node bindings and
// policy, and serialize with STOP on the task or workflow row until gate release.
func (s *Store) WithHostCheckDispatch(ctx context.Context, taskLease *ports.TaskLease, member *ports.ParentFence, source, site ports.NodeBinding,
	fn func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error {
	if (taskLease == nil) == (member == nil) || fn == nil {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		first, second := source, site
		if first.Node > second.Node {
			first, second = second, first
		}
		if err := s.pinTaskNode(ctx, tx, first); err != nil {
			return err
		}
		if first != second {
			if err := s.pinTaskNode(ctx, tx, second); err != nil {
				return err
			}
		}
		grant := func(owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error) {
			return s.verifyHostCheckSite(ctx, tx, source, site, owner, repo)
		}
		if taskLease != nil {
			t, err := s.task(ctx, tx, taskLease.TaskID, true)
			if err != nil {
				return err
			}
			cmd, err := scanCommand(tx.QueryRow(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE task_id=$1 ORDER BY seq LIMIT 1", t.Task.ID))
			if err != nil {
				return err
			}
			if cmd.Kind != ports.CommandSubmit || cmd.Principal == "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			t.Task.Owner = cmd.Principal
			var revision ports.Revision
			if err := tx.QueryRow(ctx, "SELECT COALESCE(MAX(revision),0) FROM ato_cluster.task_inputs WHERE task_id=$1", t.Task.ID).Scan(&revision); err != nil {
				return err
			}
			return fn(ctx, t.ClusterTask, ports.ParentSnapshot{}, revision, grant)
		}
		p, err := s.parent(ctx, tx, member.ParentID, true)
		if err != nil {
			return err
		}
		return fn(ctx, ports.ClusterTask{}, p.ParentSnapshot, 0, grant)
	})
}

// FenceHostCheckParent checks the source placement under the DAG lease.
// The check-site operation separately authenticates the destination's token.
func (s *Store) FenceHostCheckParent(ctx context.Context, f ports.ParentFence, source ports.NodeBinding) (ports.ParentSnapshot, error) {
	authority := *s
	authority.NodeTokenSHA = ""
	return authority.FenceParent(ctx, f, source)
}

type storedHostCheckClaim struct {
	Run     ports.RunID
	KeySHA  ports.SHA256
	Expires time.Time
	Version int64
}

func hostCheckSnapshotRun(doc record.Object) ports.RunID {
	return record.Get[ports.RunID](record.Get[record.Object](doc, "host_check_run_binding"), "Run")
}

// RecordHostCheckClaim checkpoints the source node's claim under the current
// scheduler fence. The claim remains usable across scheduler lease turnover.
func (s *Store) RecordHostCheckClaim(ctx context.Context, taskLease *ports.TaskLease, member *ports.ParentFence, source ports.NodeBinding,
	taskID ports.TaskID, run ports.RunID, keySHA ports.SHA256, expires time.Time) error {
	if (taskLease == nil) == (member == nil) || taskID == "" || run == "" || keySHA == "" || expires.IsZero() {
		return record.Error(ports.ErrBindingChanged)
	}
	claim := storedHostCheckClaim{Run: run, KeySHA: keySHA, Expires: expires.UTC()}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		check := func(prior storedHostCheckClaim) (bool, error) {
			if prior.Run != run {
				return false, nil
			}
			if prior.KeySHA != claim.KeySHA || !prior.Expires.Equal(claim.Expires) || prior.Version != claim.Version {
				return false, record.Error(ports.ErrBindingChanged)
			}
			return true, nil
		}
		if taskLease != nil {
			t, err := s.fence(ctx, tx, *taskLease, &source)
			if err != nil {
				return err
			}
			if t.Desired != "run" {
				return record.Error(ports.ErrStopped)
			}
			doc, err := record.Decode[record.Object](string(t.snapshot))
			if err != nil || !t.Placement.Reserved || t.Placement.LocalTaskID != taskID || hostCheckSnapshotRun(doc) != run ||
				record.Get[ports.ErrorCode](doc, "reason") != ports.ErrHostCheckHandoffPending {
				return record.Error(ports.ErrBindingChanged)
			}
			claim.Version = t.Version
			if same, err := check(record.Get[storedHostCheckClaim](doc, "host_check_claim")); same || err != nil {
				return err
			}
			raw, err := record.JSON(claim)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE ato_cluster.tasks SET snapshot=jsonb_set(snapshot, '{host_check_claim}', $2::jsonb) WHERE task_id=$1`,
				taskLease.TaskID, raw)
			return err
		}
		p, err := s.parentFence(ctx, tx, *member, false)
		if err != nil {
			return err
		}
		if err := s.verifyParentNode(ctx, tx, p, member.ChildName, source); err != nil {
			return err
		}
		ch, err := p.Child(member.ChildName)
		if err != nil || ch.Task.ID != taskID || !record.Equal(ch.RunID, &run) || ch.State != "blocked" ||
			record.Get[ports.ErrorCode](p.Nodes[member.ChildName], "error") != ports.ErrHostCheckHandoffPending {
			return record.Error(ports.ErrBindingChanged)
		}
		claims := record.Get[record.Object](p.State, "host_check_claims")
		if same, err := check(record.Get[storedHostCheckClaim](claims, member.ChildName)); same || err != nil {
			return err
		}
		raw, err := record.JSON(claim)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE ato_cluster.workflows SET state=jsonb_set(state, '{host_check_claims}',
			COALESCE(state->'host_check_claims','{}'::jsonb) || jsonb_build_object($2::text,$3::jsonb)) WHERE id=$1`,
			member.ParentID, member.ChildName, raw)
		return err
	})
}
