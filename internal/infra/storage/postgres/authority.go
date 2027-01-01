package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

var _ ports.ClusterAuthorityTx = (*Store)(nil)

type clusterRow struct {
	ports.ClusterTask
	updated   time.Time
	boundNode *ports.InstanceID
	frozen    json.RawMessage
	snapshot  json.RawMessage
}

const taskSelect = `SELECT t.task_id,t.node_id,n.instance_id,t.repo,t.local_task_id,t.reserved,t.status,t.desired,
	t.control_version,t.base_commit,t.spec_sha256,t.raw_spec,t.frozen,t.owner_id,t.epoch,t.lease_until,t.snapshot,t.observed_at,t.error,
	t.input_publish_run,t.updated_at,n.binding,t.created_at,t.task_updated_at,
	coalesce((SELECT c.principal FROM ato_cluster.commands c WHERE c.task_id=t.task_id AND c.kind='submit' ORDER BY c.seq LIMIT 1),'')
	FROM ato_cluster.tasks t JOIN ato_cluster.nodes n ON n.node_id=t.node_id`

func (s *Store) scanTask(row pgx.Row) (clusterRow, error) {
	var t clusterRow
	var owner *ports.OwnerID
	var until *time.Time
	var epoch ports.Epoch
	var binding json.RawMessage
	err := row.Scan(&t.Task.ID, &t.Placement.Node.Node, &t.boundNode, &t.Placement.Repo, &t.Placement.LocalTaskID, &t.Placement.Reserved,
		&t.Status, &t.Desired, &t.Version, &t.Spec.Base, &t.Spec.Digest, &t.RawSpec, &t.frozen, &owner, &epoch, &until,
		&t.snapshot, &t.ObservedAt, &t.Fault, &t.PublishRun, &t.updated, &binding, &t.Lifecycle.CreatedAt, &t.Lifecycle.UpdatedAt, &t.Task.Owner)
	if err != nil {
		return t, err
	}
	t.Task.Kind = ports.StandaloneTask
	t.Placement.Node.Cluster = s.Cluster
	if t.boundNode != nil {
		t.Placement.Node.Instance = *t.boundNode
	}
	t.Task.Node = &t.Placement.Node
	t.Task.LocalTaskID = &t.Placement.LocalTaskID
	t.Task.ControlEpoch = &epoch
	t.Task.Repository.Alias = t.Placement.Repo
	var repos map[ports.RepoAlias]struct {
		Root string        `json:"root"`
		Key  ports.RepoKey `json:"key"`
	}
	if len(binding) > 0 {
		if err = json.Unmarshal(binding, &repos); err != nil {
			return t, record.Error(ports.ErrStateCorrupt)
		}
	}
	if r, ok := repos[t.Placement.Repo]; ok {
		t.Task.Repository.Root, t.Task.Repository.Key = r.Root, r.Key
	}
	var frozen struct {
		Successor bool            `json:"successor"`
		Document  json.RawMessage `json:"document"`
	}
	if err = json.Unmarshal(t.frozen, &frozen); err != nil || !json.Valid(frozen.Document) {
		return t, record.Error(ports.ErrStateCorrupt)
	}
	t.Successor = frozen.Successor
	t.Spec, err = record.Frozen(s.Codec, t.Task.Repository, t.Spec.Base, t.Spec.Digest, frozen.Document)
	if err != nil {
		return t, err
	}
	if owner != nil && until != nil {
		t.Lease = &ports.TaskLease{TaskID: t.Task.ID, Owner: *owner, Epoch: epoch, Until: *until}
	}
	if len(t.snapshot) > 0 && string(t.snapshot) != "null" {
		t.Snapshot = &ports.StatusView{Task: ports.TaskSummary{Task: t.Task, State: t.Status, Blocker: t.Fault, Updated: t.updated}, Document: t.snapshot}
	}
	return t, nil
}

func (s *Store) task(ctx context.Context, tx pgx.Tx, id ports.TaskID, lock bool) (clusterRow, error) {
	query := taskSelect + " WHERE t.task_id=$1"
	if lock {
		query += " FOR UPDATE OF t"
	}
	return s.scanTask(tx.QueryRow(ctx, query, id))
}

func (s *Store) ClusterTask(ctx context.Context, id ports.TaskID) (out ports.ClusterTask, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error { t, e := s.task(ctx, tx, id, false); out = t.ClusterTask; return e })
	return
}

func (s *Store) ClusterTasks(ctx context.Context, req ports.ListRequest) (out []ports.ClusterTask, err error) {
	limit := 100
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 || limit > 100 || req.ParentTaskID != nil || req.LocalRepoPath != nil {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, taskSelect+` WHERE ($1::text IS NULL OR t.repo=$1) AND ($2::text IS NULL OR t.node_id=$2)
			AND ($3::text IS NULL OR t.task_id>$3) ORDER BY t.task_id LIMIT $4`, req.Repo, req.Node, req.Cursor, limit)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.ClusterTask, error) {
			t, e := s.scanTask(row)
			return t.ClusterTask, e
		})
		return e
	})
	return
}

func (s *Store) canonical(value any) ([]byte, error) {
	if s.Codec == nil {
		return nil, record.Error(ports.ErrInvalidJSON)
	}
	doc, err := record.JSON(value)
	if err != nil {
		return nil, err
	}
	return s.Codec.CanonicalJSON(record.Document(doc))
}

func (s *Store) requestLock(ctx context.Context, tx pgx.Tx, i ports.RequestIntent) error {
	if i.Key == "" || i.Operation == "" {
		return record.Error(ports.ErrUsage)
	}
	key, e := s.canonical([]any{s.Cluster, i.Caller.Principal, i.Operation, i.Key})
	if e != nil {
		return e
	}
	n, e := strconv.ParseInt(string(record.Digest(key)[:15]), 16, 64)
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", n)
	return e
}

func (s *Store) request(ctx context.Context, tx pgx.Tx, i ports.RequestIntent) (json.RawMessage, error) {
	if i.Caller.Principal == "" || i.Operation == "" || i.Key == "" || i.Digest == "" {
		return nil, record.Error(ports.ErrUsage)
	}
	var digest ports.SHA256
	var data json.RawMessage
	e := tx.QueryRow(ctx, `SELECT digest,receipt FROM ato_cluster.requests WHERE cluster_id=$1 AND principal=$2 AND operation=$3 AND request_id=$4`,
		s.Cluster, i.Caller.Principal, i.Operation, i.Key).Scan(&digest, &data)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if digest != i.Digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	return data, nil
}

func (s *Store) saveRequest(ctx context.Context, tx pgx.Tx, i ports.RequestIntent, data string) error {
	_, e := tx.Exec(ctx, `INSERT INTO ato_cluster.requests(cluster_id,principal,operation,request_id,digest,receipt) VALUES($1,$2,$3,$4,$5,$6::jsonb)`,
		s.Cluster, i.Caller.Principal, i.Operation, i.Key, i.Digest, data)
	return e
}

const commandFields = `command_id,task_id,seq,kind,principal,version,payload,digest,state,result,created_at`

func scanCommand(row pgx.Row) (c ports.CommandRecord, err error) {
	err = row.Scan(&c.ID, &c.TaskID, &c.Sequence, &c.Kind, &c.Principal, &c.Version, &c.Payload, &c.Digest, &c.State, &c.Result, &c.CreatedAt)
	return
}

func (s *Store) replay(ctx context.Context, tx pgx.Tx, i ports.RequestIntent, data json.RawMessage) (ports.AdmissionReceipt, error) {
	out := ports.AdmissionReceipt{Replay: true, Data: data}
	var ids struct {
		Task    ports.TaskID    `json:"task_id"`
		Command ports.CommandID `json:"command_id"`
	}
	if e := json.Unmarshal(data, &ids); e != nil || ids.Task == "" || ids.Command == "" {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	if i.TaskID != nil && *i.TaskID != ids.Task {
		return out, record.Error(ports.ErrRequestConflict)
	}
	var parent *ports.TaskID
	var fields struct {
		Parent *ports.TaskID `json:"parent_task_id"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	parent = fields.Parent
	if parent != nil {
		receipt, e := s.parentAdmission(ctx, tx, data)
		receipt.Replay = true
		return receipt, e
	}
	t, e := s.task(ctx, tx, ids.Task, false)
	if e != nil {
		return out, e
	}
	out.Task = t.Task
	out.Command, e = scanCommand(tx.QueryRow(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE task_id=$1 AND command_id=$2", ids.Task, ids.Command))
	return out, e
}

func (s *Store) FindClusterRequest(ctx context.Context, i ports.RequestIntent) (out *ports.AdmissionReceipt, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		// Workflows retain submit keys in their original rows. A cross-kind
		// conflict is final even when the newly requested node is offline.
		if i.Operation == ports.OpSubmit {
			p, err := s.parentRequest(ctx, tx, i)
			if err != nil {
				return err
			}
			if p != nil {
				return record.Error(ports.ErrRequestConflict)
			}
		}
		doc, e := s.request(ctx, tx, i)
		if e != nil || doc == nil {
			return e
		}
		value, e := s.replay(ctx, tx, i, doc)
		if e == nil {
			out = &value
		}
		return e
	})
	return
}

func requireAdmission(ctx context.Context, tx pgx.Tx) error {
	var drain bool
	e := tx.QueryRow(ctx, "SELECT draining FROM ato_cluster.meta WHERE singleton").Scan(&drain)
	if e == nil && drain {
		return record.Error(ports.ErrRuntimeDraining)
	}
	return e
}

type capacityRow struct {
	instance     *ports.InstanceID
	binding      json.RawMessage
	capabilities json.RawMessage
}

func capacity(ctx context.Context, tx pgx.Tx, node ports.NodeID) (out capacityRow, err error) {
	if err = lockWorkerCapacity(ctx, tx, node, false); err != nil {
		return out, err
	}
	var ready bool
	var slots int
	err = tx.QueryRow(ctx, `SELECT instance_id,binding,capabilities,capacity,coalesce(heartbeat>clock_timestamp()-interval '90 seconds',false)
		FROM ato_cluster.nodes WHERE node_id=$1 FOR UPDATE`, node).Scan(&out.instance, &out.binding, &out.capabilities, &slots, &ready)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, record.Error(ports.ErrNodeUnavailable)
	}
	if err != nil {
		return out, err
	}
	if !ready || out.instance == nil || *out.instance == "" || len(out.binding) == 0 || slots <= 0 {
		return out, record.Error(ports.ErrNodeUnavailable)
	}
	var doc nodeCapabilityDocument
	if len(out.capabilities) != 0 && json.Unmarshal(out.capabilities, &doc) != nil {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	if doc.Protocol != nodeProtocol {
		return out, record.Error(ports.ErrUnsupportedVersion)
	}
	if doc.Ready != nil && !*doc.Ready {
		return out, record.Error(ports.ErrNodeUnavailable)
	}
	var reserved int
	err = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM ato_cluster.tasks WHERE node_id=$1 AND reserved)+
		(SELECT count(*) FROM ato_cluster.workflow_slots WHERE node_id=$1)`, node).Scan(&reserved)
	if err == nil && reserved >= slots {
		return out, record.Error(ports.ErrNodeCapacity)
	}
	return
}

type observed = record.ClusterObservation

func (s *Store) admitTask(ctx context.Context, tx pgx.Tx, a ports.ClusterAdmission) (clusterRow, json.RawMessage, error) {
	var empty clusterRow
	payload := json.RawMessage("{}")
	if a.Kind == ports.CommandSubmit {
		f := a.Frozen
		if f == nil || f.Task.ID == "" || f.Placement.LocalTaskID == "" || f.Placement.Repo == "" || !json.Valid(f.Spec.Document) || !json.Valid(f.RawSpec) {
			return empty, nil, record.Error(ports.ErrUsage)
		}
		if e := s.requestLock(ctx, tx, ports.RequestIntent{Operation: "task_identity", Key: ports.RequestKey(f.Task.ID)}); e != nil {
			return empty, nil, e
		}
		n, e := capacity(ctx, tx, f.Placement.Node.Node)
		if e != nil {
			return empty, nil, e
		}
		if f.Placement.Node.Cluster != s.Cluster || *n.instance != f.Placement.Node.Instance {
			return empty, nil, record.Error(ports.ErrBindingChanged)
		}
		var repos map[ports.RepoAlias]nodeRepository
		if e = json.Unmarshal(n.binding, &repos); e != nil {
			return empty, nil, record.Error(ports.ErrStateCorrupt)
		}
		r, ok := repos[f.Placement.Repo]
		if !ok || r.Root != f.Spec.Repo.Root || r.Key != f.Spec.Repo.Key || f.Spec.Repo.Alias != f.Placement.Repo ||
			f.Task.Repository != f.Spec.Repo || f.Task.Node != nil && *f.Task.Node != f.Placement.Node {
			return empty, nil, record.Error(ports.ErrBindingChanged)
		}
		if r.Owner != "" {
			if e = requireParentGrant(ctx, tx, a.Request.Caller.Principal, f.Placement.Node.Node, f.Placement.Repo); e != nil {
				return empty, nil, e
			}
		}
		var collision bool
		if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.workflows WHERE id=$1 OR (owner=$2 AND request_key=$3)
			UNION ALL SELECT 1 FROM ato_cluster.workflow_tasks WHERE task_id=$1)`, f.Task.ID, a.Request.Caller.Principal, a.Request.Key).Scan(&collision); e != nil {
			return empty, nil, e
		}
		if collision {
			return empty, nil, record.Error(ports.ErrTaskIDCollision)
		}
		if err := record.VerifySpec(f.Spec); err != nil {
			return empty, nil, err
		}
		preview, e := record.FrozenPreview(f.Spec, f.RawSpec)
		if e != nil {
			return empty, nil, e
		}
		fields := map[string]any{"document": f.Spec.Document, "spec_sha256": f.Spec.Digest, "preview": preview}
		if a.Request.Operation == "successor_create" {
			fields["successor"] = true
		}
		frozen, e := record.JSON(fields)
		if e != nil {
			return empty, nil, e
		}
		if _, e = tx.Exec(ctx, `INSERT INTO ato_cluster.tasks(task_id,node_id,repo,base_commit,spec_sha256,raw_spec,frozen,local_task_id)
			VALUES($1,$2,$3,$4,$5,$6::jsonb,$7::jsonb,$8)`, f.Task.ID, f.Placement.Node.Node, f.Placement.Repo, f.Spec.Base, f.Spec.Digest, string(f.RawSpec), frozen, f.Placement.LocalTaskID); e != nil {
			return empty, nil, e
		}
		t, e := s.task(ctx, tx, f.Task.ID, true)
		// The submit command is inserted later in the same transaction.
		t.Task.Owner = a.Request.Caller.Principal
		return t, payload, e
	}
	t, e := s.task(ctx, tx, a.Task.ID, false)
	if e != nil {
		return empty, nil, e
	}
	if a.Kind == ports.CommandResume || a.Kind == ports.CommandRecheck {
		n, e := capacity(ctx, tx, t.Placement.Node.Node)
		if e != nil {
			return empty, nil, e
		}
		var cap struct {
			Runtime struct {
				Policy string `json:"execution_policy"`
			} `json:"runtime"`
		}
		if json.Unmarshal(n.capabilities, &cap) != nil || cap.Runtime.Policy != ports.ObserverOnly {
			return empty, nil, record.Error(ports.ErrRuntimeHandoverIncompatible)
		}
	}
	t, e = s.task(ctx, tx, a.Task.ID, true)
	if e != nil {
		return empty, nil, e
	}
	if a.Kind != ports.CommandStop {
		if e = activeStandalone(ctx, tx, t.Task.ID); e != nil {
			return empty, nil, e
		}
	}
	if a.Task.Node != nil && *a.Task.Node != t.Placement.Node {
		return empty, nil, record.Error(ports.ErrBindingChanged)
	}
	maintenance := a.Kind.StandaloneMaintenance()
	if maintenance && (a.Task.Node == nil || a.Task.Repository != t.Task.Repository || t.Placement.Node.Instance == "") {
		return empty, nil, record.Error(ports.ErrBindingChanged)
	}
	if maintenance && (a.Request.TaskID == nil || *a.Request.TaskID != t.Task.ID || len(a.Request.Arguments) == 0) {
		return empty, nil, record.Error(ports.ErrUsage)
	}
	var expected *ports.ResumeBinding
	if len(a.Request.Arguments) > 0 {
		var args map[string]json.RawMessage
		if e = json.Unmarshal(a.Request.Arguments, &args); e != nil || args == nil {
			return empty, nil, record.Error(ports.ErrInvalidJSON)
		}
		delete(args, "task_id")
		delete(args, "request_id")
		if _, present := args["_successor_head"]; present {
			return empty, nil, record.Error(ports.ErrUsage)
		}
		if a.Kind == ports.CommandAnswer || a.Kind == ports.CommandAccept {
			args["_decision_origin"], _ = json.Marshal(a.Request.Caller.Origin)
		}
		if a.Kind == ports.CommandAccept {
			if e = s.bindStandaloneDecision(ctx, tx, t, args); e != nil {
				return empty, nil, e
			}
		}
		if maintenance {
			args["_instance_id"], _ = json.Marshal(t.Placement.Node.Instance)
			if a.Kind == ports.CommandRecheck {
				args["_prior_desired"], _ = json.Marshal(t.Desired)
			}
		}
		if binding := args["expected_binding"]; a.Kind == ports.CommandResume && len(binding) != 0 {
			if json.Unmarshal(binding, &expected) != nil || expected == nil {
				return empty, nil, record.Error(ports.ErrUsage)
			}
			delete(args, "expected_binding")
		}
		payload, e = s.canonical(args)
		if e != nil {
			return empty, nil, e
		}
	}
	switch a.Kind {
	case ports.CommandRecheck:
		p, e := pending(ctx, tx, t.Task.ID)
		if e != nil {
			return empty, nil, e
		}
		var snapshot observed
		if t.Placement.Reserved || p != nil || json.Unmarshal(t.snapshot, &snapshot) != nil ||
			snapshot.Execution.State != "idle" || !snapshot.Execution.Verified || snapshot.Execution.Run == nil {
			return empty, nil, record.Error(ports.ErrNotResumable)
		}
		t.Version++
		_, e = tx.Exec(ctx, `UPDATE ato_cluster.tasks SET desired='run',control_version=$1,reserved=true,status='queued',error=NULL,updated_at=clock_timestamp() WHERE task_id=$2`, t.Version, t.Task.ID)
		if e != nil {
			return empty, nil, e
		}
	case ports.CommandResume:
		var options struct {
			Automatic bool `json:"automatic"`
		}
		if json.Unmarshal(payload, &options) != nil {
			return empty, nil, record.Error(ports.ErrInvalidJSON)
		}
		if options.Automatic {
			if t.Desired == "stop" {
				return empty, nil, record.Error(ports.ErrStopped)
			}
			if t.Status != "blocked" {
				return empty, nil, record.Error(ports.ErrNotResumable)
			}
		}
		p, e := pending(ctx, tx, t.Task.ID)
		if e != nil {
			return empty, nil, e
		}
		var snapshot observed
		if t.Placement.Reserved || p != nil || (t.Status != "stopped" && t.Status != "blocked" && t.Status != "waiting_input") ||
			json.Unmarshal(t.snapshot, &snapshot) != nil || !snapshot.Resumable() {
			return empty, nil, record.Error(ports.ErrNotResumable)
		}
		if expected != nil {
			if expected.OnlyIfBlocked && (t.Desired == "stop" || t.Status != "blocked") || !record.Equal(expected.Run, snapshot.Execution.Run) || expected.Generation != nil || !record.Equal(expected.Epoch, t.Task.ControlEpoch) {
				return empty, nil, record.Error(ports.ErrStaleRequest)
			}
		}
		// STOP may have superseded the original admission before the node ever
		// created its local row. An explicit resume must install the same frozen
		// assignment and budget, never an unpinned legacy task.
		if t.Successor && snapshot.Execution.Run == nil {
			if !snapshot.Execution.Verified || options.Automatic {
				return empty, nil, record.Error(ports.ErrNotResumable)
			}
			if e = tx.QueryRow(ctx, `SELECT payload FROM ato_cluster.commands WHERE task_id=$1 AND kind='submit' AND state='superseded'`, t.Task.ID).Scan(&payload); e != nil {
				return empty, nil, e
			}
		}
		t.Version++
		_, e = tx.Exec(ctx, `UPDATE ato_cluster.tasks SET desired='run',control_version=$1,reserved=true,status='queued',error=NULL,updated_at=clock_timestamp() WHERE task_id=$2`, t.Version, t.Task.ID)
		if e != nil {
			return empty, nil, e
		}
	case ports.CommandStop:
		var snapshot observed
		if t.Status == "completed" && !t.Placement.Reserved && t.Desired == "run" &&
			json.Unmarshal(t.snapshot, &snapshot) == nil && snapshot.CompletedRun() {
			return t, payload, nil
		}
		// An automatic push may already have reached the remote. Keep its
		// publishing run eligible for reconciliation under the next lease.
		if t.PublishRun != nil && t.Spec.PushEnabled() {
			return empty, nil, record.Error(ports.ErrBusy)
		}
		t.Version++
		t.Status = "stop_requested"
		if _, e = tx.Exec(ctx, `UPDATE ato_cluster.tasks SET desired='stop',control_version=$1,status='stop_requested',updated_at=clock_timestamp() WHERE task_id=$2`, t.Version, t.Task.ID); e != nil {
			return empty, nil, e
		}
		// Unknown effects retain their journal identity across STOP. Only
		// commands still waiting for their first dispatch can be superseded.
		_, e = tx.Exec(ctx, `UPDATE ato_cluster.commands SET state='superseded' WHERE task_id=$1
			AND kind IN ('submit','resume','stop','recover','recheck','cleanup','ask','set_reviewer') AND state='pending'`, t.Task.ID)
	case ports.CommandAnswer, ports.CommandAccept, ports.CommandRecover, ports.CommandCleanup, ports.CommandAsk, ports.CommandSetReviewer:
	default:
		return empty, nil, record.Error(ports.ErrUsage)
	}
	return t, payload, e
}

func (s *Store) AdmitCommand(ctx context.Context, a ports.ClusterAdmission) (out ports.AdmissionReceipt, err error) {
	if a.Request.Operation != ports.Operation(a.Kind) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if e := s.requestLock(ctx, tx, a.Request); e != nil {
			return e
		}
		doc, e := s.request(ctx, tx, a.Request)
		if e != nil {
			return e
		}
		if doc != nil {
			out, e = s.replay(ctx, tx, a.Request, doc)
			return e
		}
		if a.Kind == ports.CommandSubmit {
			prior, err := s.parentRequest(ctx, tx, a.Request)
			if err != nil {
				return err
			}
			if prior != nil {
				return record.Error(ports.ErrRequestConflict)
			}
		}
		if a.Kind.LaunchesStandalone() {
			if e = requireAdmission(ctx, tx); e != nil {
				return e
			}
		}
		t, payload, e := s.admitTask(ctx, tx, a)
		if e != nil {
			return e
		}
		if e = s.checkTaskCommand(ctx, tx, t.ClusterTask, ports.CommandRecord{Kind: a.Kind, Principal: a.Request.Caller.Principal}); e != nil {
			return e
		}
		cmd, e := s.insertCommand(ctx, tx, t, a.Kind, a.Request.Caller.Principal, payload)
		if e != nil {
			return e
		}
		var execution *ports.CommandID
		if a.Kind.LaunchesStandalone() {
			execution = &cmd.ID
		}
		effective, e := record.AdmissionPreview(t.frozen, cmd)
		if e != nil {
			return e
		}
		result, e := record.JSON(map[string]any{"task_id": t.Task.ID, "command_id": cmd.ID, "operation": cmd.Kind, "role": "standalone", "backend": "cluster",
			"parent_task_id": nil, "execution_node_id": t.Placement.Node.Node, "dispatch": cmd.State, "cluster_id": s.Cluster, "node_id": t.Placement.Node.Node,
			"local_task_id": t.Placement.LocalTaskID, "base_commit": t.Spec.Base, "execution_id": execution, "spec_sha256": t.Spec.Digest,
			"effective": effective})
		if e != nil {
			return e
		}
		if e = s.saveRequest(ctx, tx, a.Request, result); e != nil {
			return e
		}
		if e = record.BindSubmissionRoute(a, func(query string, args ...any) error {
			_, err := tx.Exec(ctx, record.PostgresNotificationSQL(query), args...)
			return err
		}); e != nil {
			return e
		}
		if err := s.bindIngress(ctx, tx, t.Task, &cmd.ID); err != nil {
			return err
		}
		if a.Kind == ports.CommandSubmit {
			if err := s.traceDAG(ctx, tx, t.Task.ID, []ports.LifecycleEntry{{TaskID: t.Task.ID, CommandID: cmd.ID, Kind: "task_admitted",
				State: "queued", Facts: map[string]any{"business_origin": record.LifecycleOrigin(a.BusinessOrigin), "node_id": t.Placement.Node.Node,
					"node_instance": t.Placement.Node.Instance}}}); err != nil {
				return err
			}
		}
		if a.Kind == ports.CommandSubmit || a.Kind == ports.CommandResume {
			if err := s.lifecycleWrite(ctx, tx, func(tTrace pgx.Tx) error {
				return registerLifecycleStream(ctx, tTrace, ports.LifecycleStream{TaskID: t.Task.ID, LocalTask: t.Placement.LocalTaskID, Node: t.Placement.Node})
			}); err != nil {
				return err
			}
		}
		out = ports.AdmissionReceipt{Task: t.Task, Command: cmd, Data: record.Document(result)}
		return nil
	})
	if err != nil {
		return ports.AdmissionReceipt{}, err
	}
	return
}

func pending(ctx context.Context, tx pgx.Tx, id ports.TaskID) (*ports.CommandRecord, error) {
	c, e := scanCommand(tx.QueryRow(ctx, "SELECT "+commandFields+` FROM ato_cluster.commands WHERE task_id=$1
		AND state IN ('pending','dispatch_unknown') ORDER BY (kind='stop') DESC,(state='dispatch_unknown') DESC,seq LIMIT 1`, id))
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	}
	return &c, e
}

func (s *Store) PendingCommand(ctx context.Context, id ports.TaskID) (out *ports.CommandRecord, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error { out, err = pending(ctx, tx, id); return err })
	return
}

func pageArgs(p ports.InputPage) (int64, int, error) {
	cursor, limit := int64(0), 20
	if p.Cursor != nil {
		cursor = *p.Cursor
	}
	if p.Limit != nil {
		limit = *p.Limit
	}
	if cursor < 0 || limit < 1 || limit > 100 {
		return 0, 0, record.Error(ports.ErrUsage)
	}
	return cursor, limit, nil
}

func (s *Store) CommandHistory(ctx context.Context, id ports.TaskID, p ports.InputPage) (out ports.Page[ports.CommandRecord], err error) {
	cursor, limit, e := pageArgs(p)
	if e != nil {
		return out, e
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE task_id=$1 AND seq>$2 ORDER BY seq LIMIT $3", id, cursor, limit+1)
		if e != nil {
			return e
		}
		out.Items, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.CommandRecord, error) { return scanCommand(row) })
		if e != nil {
			return e
		}
		if len(out.Items) > limit {
			out.Items = out.Items[:limit]
			out.HasMore = true
			seq := out.Items[limit-1].Sequence
			out.NextCursor = &seq
		}
		return nil
	})
	return
}

func (s *Store) insertCommand(ctx context.Context, tx pgx.Tx, t clusterRow, kind ports.CommandKind, principal ports.PrincipalID, payload json.RawMessage) (ports.CommandRecord, error) {
	id, e := record.ID("command")
	if e != nil {
		return ports.CommandRecord{}, e
	}
	canonical, e := s.canonical(map[string]any{"task_id": t.Task.ID, "kind": kind, "version": t.Version, "payload": payload})
	if e != nil {
		return ports.CommandRecord{}, e
	}
	state := ports.CommandPending
	var receipt ports.JSONDocument
	if kind == ports.CommandStop && t.Status == "completed" {
		state = ports.CommandAcknowledged
		receipt, e = record.StopAcknowledgement(t.Placement.LocalTaskID)
		if e != nil {
			return ports.CommandRecord{}, e
		}
	}
	cmd, e := scanCommand(tx.QueryRow(ctx, `INSERT INTO ato_cluster.commands(command_id,task_id,kind,principal,version,payload,digest,state,result)
            VALUES($1,$2,$3,$4,$5,$6::jsonb,$7,$8,$9::jsonb) RETURNING `+commandFields, id, t.Task.ID, kind, principal, t.Version, string(payload), record.Digest(canonical), state, record.Value(receipt)))
	if e != nil {
		return ports.CommandRecord{}, e
	}
	return cmd, nil
}
