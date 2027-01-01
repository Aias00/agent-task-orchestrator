package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const controllerCommandFields = "seq,state,body"

func readControllerCommand(row scanner) (ports.CommandRecord, error) {
	var c ports.CommandRecord
	var body []byte
	var seq int64
	var state ports.CommandState
	if e := row.Scan(&seq, &state, &body); e != nil {
		return c, e
	}
	if json.Unmarshal(body, &c) != nil || c.ID == "" || c.TaskID == "" || c.Digest == "" {
		return c, record.Error(ports.ErrStateCorrupt)
	}
	c.Sequence, c.State = seq, state
	return c, nil
}
func (tx controllerTx) command(id ports.TaskID, cmd ports.CommandID) (ports.CommandRecord, error) {
	return readControllerCommand(tx.QueryRowContext(tx.ctx, "SELECT "+controllerCommandFields+" FROM commands WHERE task=? AND id=?", id, cmd))
}
func (tx controllerTx) commands(where string, args ...any) ([]ports.CommandRecord, error) {
	rows, err := tx.QueryContext(tx.ctx, "SELECT "+controllerCommandFields+" FROM commands "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.CommandRecord
	for rows.Next() {
		c, e := readControllerCommand(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (tx controllerTx) pending(id ports.TaskID) (*ports.CommandRecord, error) {
	cmd, err := readControllerCommand(tx.QueryRowContext(tx.ctx, "SELECT "+controllerCommandFields+` FROM commands WHERE task=?
 AND state IN ('pending','dispatch_unknown') ORDER BY (kind='stop') DESC,(state='dispatch_unknown') DESC,seq LIMIT 1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cmd, nil
}

// LifecycleRunTask resolves only controller-acknowledged run bindings. Never
// guess a task from a node journal or a caller-provided execution-site alias.
func (s *Controller) LifecycleRunTask(ctx context.Context, run ports.RunID) (id ports.TaskID, err error) {
	if !contract.ValidID(string(run), "run") {
		return "", record.Error(ports.ErrInvalidID)
	}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		query := `SELECT task FROM commands WHERE state=?1 AND json_extract(body,'$.Result.data.run_id')=?2`
		migrated, err := migrationTableExists(ctx, tx.Tx, "legacy_run_bindings")
		if err != nil {
			return err
		}
		if migrated {
			query += " UNION SELECT task FROM legacy_run_bindings WHERE run=?2"
		}
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT task FROM ("+query+") LIMIT 2", ports.CommandAcknowledged, run)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if id != "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if err := rows.Scan(&id); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if id == "" {
			return record.Error(ports.ErrNotFound)
		}
		return nil
	})
	return
}

func (s *Controller) LifecycleCommandRun(ctx context.Context, id ports.TaskID, command ports.CommandID) (run ports.RunID, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(json_extract(body,'$.Result.data.run_id'),'') FROM commands
			WHERE task=? AND id=?`, id, command).Scan(&run)
	})
	return
}

func (s *Controller) PendingCommand(ctx context.Context, id ports.TaskID) (out *ports.CommandRecord, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		out, err = tx.pending(id)
		return err
	})
	return
}
func (s *Controller) CommandHistory(ctx context.Context, id ports.TaskID, p ports.InputPage) (out ports.Page[ports.CommandRecord], err error) {
	cursor, limit := int64(0), 20
	if p.Cursor != nil {
		cursor = *p.Cursor
	}
	if p.Limit != nil {
		limit = *p.Limit
	}
	if cursor < 0 || limit < 1 || limit > 100 {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		out.Items, err = tx.commands("WHERE task=? AND seq>? ORDER BY seq LIMIT ?", id, cursor, limit+1)
		if len(out.Items) > limit {
			out.Items = out.Items[:limit]
			out.HasMore = true
			seq := out.Items[limit-1].Sequence
			out.NextCursor = &seq
		}
		return err
	})
	return
}

func (s *Controller) canonical(v any) ([]byte, error) {
	doc, e := record.JSON(v)
	if e != nil {
		return nil, e
	}
	return s.Codec.CanonicalJSON(record.Document(doc))
}
func (s *Controller) queue(tx controllerTx, t controlTask, k ports.CommandKind, principal ports.PrincipalID, payload json.RawMessage) (ports.CommandRecord, error) {
	c := ports.CommandRecord{TaskID: t.Task.ID, Principal: principal, Kind: k, Version: t.Version, Payload: payload, State: ports.CommandPending, CreatedAt: controllerTime()}
	// A verified completion has no process to stop. Persist the receipt
	// for replay without scheduling an effect or advancing the task fence.
	if k == ports.CommandStop && t.Status == "completed" {
		c.State = ports.CommandAcknowledged
		result, err := record.StopAcknowledgement(t.Placement.LocalTaskID)
		if err != nil {
			return c, err
		}
		c.Result = result
	}
	canonical, e := s.canonical(map[string]any{"task_id": t.Task.ID, "kind": k, "version": t.Version, "payload": payload})
	if e != nil {
		return c, e
	}
	id, e := record.ID("command")
	if e != nil {
		return c, e
	}
	c.ID, c.Digest = ports.CommandID(id), record.Digest(canonical)
	body, e := json.Marshal(c)
	if e != nil {
		return c, e
	}
	e = tx.QueryRowContext(tx.ctx, "INSERT INTO commands(id,task,kind,state,body) VALUES(?,?,?,?,?) RETURNING seq", c.ID, c.TaskID, c.Kind, c.State, string(body)).Scan(&c.Sequence)
	return c, e
}

func (s *Controller) replay(tx controllerTx, i ports.RequestIntent, data []byte) (ports.AdmissionReceipt, error) {
	out := ports.AdmissionReceipt{Replay: true, Data: data}
	var ids struct {
		Task    ports.TaskID    `json:"task_id"`
		Command ports.CommandID `json:"command_id"`
		Parent  ports.TaskID    `json:"parent_task_id"`
	}
	if json.Unmarshal(data, &ids) != nil || ids.Task == "" || ids.Command == "" {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	if i.TaskID != nil && *i.TaskID != ids.Task {
		return out, record.Error(ports.ErrRequestConflict)
	}
	if ids.Parent != "" {
		r, e := s.parentAdmission(tx.ctx, tx, data)
		r.Replay = true
		return r, e
	}
	t, e := s.task(tx, ids.Task)
	if e != nil {
		return out, e
	}
	out.Task = t.Task
	out.Command, e = tx.command(ids.Task, ids.Command)
	return out, e
}
func (s *Controller) FindClusterRequest(ctx context.Context, i ports.RequestIntent) (out *ports.AdmissionReceipt, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		data, e := tx.request(i)
		if e != nil || data == nil {
			return e
		}
		receipt, e := s.replay(tx, i, data)
		if e == nil {
			out = &receipt
		}
		return e
	})
	return
}
func (s *Controller) admitCommand(ctx context.Context, a ports.ClusterAdmission) (out ports.AdmissionReceipt, err error) {
	i := a.Request
	if i.Operation != ports.Operation(a.Kind) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		data, e := tx.request(i)
		if e != nil {
			return e
		}
		if data != nil {
			out, e = s.replay(tx, i, data)
			return e
		}
		if a.Kind.LaunchesStandalone() {
			if e = tx.requireAdmission(); e != nil {
				return e
			}
		}
		t, payload, e := s.admit(tx, a)
		if e != nil {
			return e
		}
		if a.Kind == ports.CommandSubmit && s.embedded != "" && t.Placement.Node.Node == s.embedded && t.Spec.Base == contract.WorkspaceBase {
			if e = s.seedMaterials(tx, t.ClusterTask, i.Caller); e != nil {
				return e
			}
		}
		if record.RequiresDecisionGrant(a.Kind) {
			if e = s.requireCommandGrant(tx, i.Caller.Principal, a.Kind, t.Placement.Node.Node, t.Placement.Repo); e != nil {
				return e
			}
		}
		var cmd ports.CommandRecord
		if a.Kind == ports.CommandResume && t.QueuedVersion != "" {
			// Resume wakes the original submit. A second launch command would
			// start an additional run after the first one settles.
			pending, err := tx.pending(t.Task.ID)
			if err != nil {
				return err
			}
			if pending == nil || pending.Kind != ports.CommandSubmit || pending.State != ports.CommandPending || pending.Sequence != int64(t.Followup.Sequence) {
				return record.Error(ports.ErrStateCorrupt)
			}
			cmd = *pending
		} else {
			cmd, e = s.queue(tx, t, a.Kind, i.Caller.Principal, payload)
		}
		if e != nil {
			return e
		}
		if t.Followup != nil && a.Kind == ports.CommandSubmit {
			t.Followup.Sequence = ports.EventID(cmd.Sequence)
		}
		if cmd.State == ports.CommandPending {
			if e = tx.save(t); e != nil {
				return e
			}
		}
		var execution *ports.CommandID
		if a.Kind.LaunchesStandalone() {
			execution = &cmd.ID
		}
		preview, e := record.AdmissionPreview(t.Frozen, cmd)
		if e != nil {
			return e
		}
		details := map[string]any{"task_id": t.Task.ID, "command_id": cmd.ID, "operation": a.Kind, "role": "standalone", "backend": "cluster",
			"parent_task_id": nil, "execution_node_id": t.Placement.Node.Node, "dispatch": cmd.State, "cluster_id": s.Cluster, "node_id": t.Placement.Node.Node,
			"local_task_id": t.Placement.LocalTaskID, "base_commit": t.Spec.Base, "execution_id": execution, "spec_sha256": t.Spec.Digest, "effective": preview}
		if t.Followup != nil && a.Kind == ports.CommandSubmit {
			details["dispatch"] = "queued"
			details["after_task_id"] = t.Followup.After
			details["sequence"] = cmd.Sequence
		}
		result, e := record.JSON(details)
		if e != nil {
			return e
		}
		if e = tx.saveRequest(i, result); e != nil {
			return e
		}
		if e = record.BindSubmissionRoute(a, tx.exec); e != nil {
			return e
		}
		if e = tx.bindIngress(t.Task, &cmd.ID); e != nil {
			return e
		}
		out = ports.AdmissionReceipt{Command: cmd, Task: t.Task, Data: record.Document(result)}
		return nil
	})
	if err != nil {
		return ports.AdmissionReceipt{}, err
	}
	return
}

func (s *Controller) submit(tx controllerTx, a ports.ClusterAdmission) (controlTask, error) {
	var empty controlTask
	f := a.Frozen
	if f == nil || f.Task.ID == "" || f.Placement.LocalTaskID == "" || f.Placement.Repo == "" || !json.Valid(f.RawSpec) {
		return empty, record.Error(ports.ErrUsage)
	}
	if e := checkClusterTaskCollision(tx.ctx, tx, f.Task.ID); e != nil {
		return empty, e
	}
	n, e := s.capacity(tx, f.Placement.Node)
	// A queued submission holds no slot. Readiness and binding still apply.
	if e != nil && !(a.After != "" && ports.Is(e, ports.ErrNodeCapacity)) {
		return empty, e
	}
	repo, ok := n.repos[f.Placement.Repo]
	if !ok || repo != f.Spec.Repo || f.Task.Repository != repo || f.Task.Node == nil || *f.Task.Node != n.Binding {
		return empty, record.Error(ports.ErrBindingChanged)
	}
	if e = record.VerifySpec(f.Spec); e != nil {
		return empty, e
	}
	spec, e := record.Frozen(s.Codec, repo, f.Spec.Base, f.Spec.Digest, f.Spec.Document)
	if e != nil {
		return empty, e
	}
	preview, e := record.FrozenPreview(spec, f.RawSpec)
	if e != nil {
		return empty, e
	}
	frozen, e := record.JSON(map[string]any{"document": spec.Document, "spec_sha256": spec.Digest, "preview": preview})
	if e != nil {
		return empty, e
	}
	t := controlTask{ClusterTask: ports.ClusterTask{Task: f.Task, Placement: f.Placement, Spec: spec, RawSpec: f.RawSpec, Version: 1, Status: "queued", Desired: "run"}, Frozen: record.Document(frozen)}
	t.Task.Kind = ports.StandaloneTask
	t.Task.Owner = a.Request.Caller.Principal
	t.Placement.Reserved = true
	t.Task.LocalTaskID = &t.Placement.LocalTaskID
	t.Task.Node = &t.Placement.Node
	now := controllerTime()
	t.Times.CreatedAt = &now
	return t, affectedRow(tx.Tx, tx.ctx, ports.ErrTaskIDCollision, `INSERT INTO tasks(id,node,repo,reserved,updated,document) VALUES(?,?,?,1,?,'') ON CONFLICT(id) DO NOTHING`, t.Task.ID, n.Binding.Node, t.Placement.Repo, now.UnixNano())
}

func (s *Controller) AdmitCommand(ctx context.Context, a ports.ClusterAdmission) (ports.AdmissionReceipt, error) {
	if a.Kind == ports.CommandLand {
		return ports.AdmissionReceipt{}, record.Error(ports.ErrUsage)
	}
	return s.admitCommand(ctx, a)
}
func (s *Controller) AdmitLand(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent) (ports.AdmissionReceipt, error) {
	return s.admitCommand(ctx, ports.ClusterAdmission{Task: b, Request: i, Kind: ports.CommandLand})
}
func (t controlTask) snapshot() json.RawMessage {
	if t.Snapshot == nil {
		return nil
	}
	return t.Snapshot.Document
}
func (s *Controller) land(tx controllerTx, t controlTask, binding ports.TaskBinding, intent ports.RequestIntent) (json.RawMessage, error) {
	var args struct {
		Task        ports.TaskID `json:"task_id"`
		Push        bool         `json:"push"`
		ForceReview bool         `json:"force_review"`
	}
	if intent.Operation != ports.OpLand || intent.TaskID == nil || *intent.TaskID != binding.ID ||
		json.Unmarshal(intent.Arguments, &args) != nil || args.Task != binding.ID {
		return nil, record.Error(ports.ErrUsage)
	}
	if binding.Node == nil || *binding.Node != t.Placement.Node || binding.Repository != t.Task.Repository || t.Placement.Node.Instance == "" {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	var snapshot record.ClusterObservation
	if json.Unmarshal(t.snapshot(), &snapshot) != nil {
		return nil, record.Error(ports.ErrChecksRequired)
	}
	override := args.ForceReview && (t.Status == "blocked" || t.Status == "stopped") && snapshot.Status == t.Status
	if (!override && (t.Desired == "stop" || t.Status != "completed" || snapshot.Status != "completed" || snapshot.Execution.Stop)) || t.Placement.Reserved ||
		snapshot.Execution.State != "idle" || !snapshot.Execution.Verified || snapshot.Execution.Run == nil ||
		override && snapshot.Product.ID == "" {
		return nil, record.Error(ports.ErrChecksRequired)
	}
	p, err := tx.pending(binding.ID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return nil, record.Error(ports.ErrBusy)
	}
	input, err := s.inputVersion(tx, binding.ID)
	if err != nil {
		return nil, err
	}
	productInput := snapshot.Product.Input
	if productInput == nil && input.Revision != 0 || productInput != nil && productInput.Revision != input.Revision {
		return nil, record.Error(ports.ErrInputPending)
	}
	if productInput != nil && productInput.Digest != input.Digest {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	payloadArgs := (ports.LandRequest{Push: args.Push, ForceReview: args.ForceReview}).Arguments()
	payloadArgs["_instance_id"], payloadArgs["_run_id"] = t.Placement.Node.Instance, *snapshot.Execution.Run
	payloadArgs["_input_revision"], payloadArgs["_input_sha256"] = input.Revision, input.Digest
	if snapshot.Product.ID != "" {
		payloadArgs["_product_id"] = snapshot.Product.ID
	}
	payload, err := s.canonical(payloadArgs)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

// AnswerTarget recovers the original routing of a CLI request after the
// question has closed. Admission still checks the request digest and grants.
func (s *Controller) AnswerTarget(ctx context.Context, actor ports.PrincipalID, key ports.RequestKey) (id ports.TaskID, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		e := tx.QueryRowContext(ctx, `SELECT json_extract(data,'$.task_id') FROM receipts
			WHERE principal=? AND operation=? AND key=?`, actor, ports.OpAnswer, key).Scan(&id)
		if e == sql.ErrNoRows {
			return nil
		}
		return e
	})
	return
}

// ReadSettledDecision returns only node-acknowledged decision receipts.
func (s *Controller) ReadSettledDecision(ctx context.Context, task ports.TaskID, parent *ports.TaskID, occurrence string) (out *ports.DecisionReceipt, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		var raw string
		var err error
		if parent != nil {
			err = tx.QueryRowContext(ctx, `SELECT json_extract(result,'$.data.Detail.decision') FROM workflow_commands
 WHERE workflow_id=? AND state='acknowledged' AND operation='answer'
 AND json_extract(result,'$.data.Task.ID')=? AND json_extract(result,'$.data.Detail.decision.occurrence.occurrence_id')=? ORDER BY seq LIMIT 1`, *parent, task, occurrence).Scan(&raw)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT json_extract(body,'$.Result.data.Detail.decision') FROM commands
 WHERE task=? AND state='acknowledged' AND kind IN ('answer','accept')
 AND json_extract(body,'$.Result.data.Detail.decision.occurrence.occurrence_id')=? ORDER BY seq LIMIT 1`, task, occurrence).Scan(&raw)
		}
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		out, err = record.Decode[*ports.DecisionReceipt](raw)
		return err
	})
	return
}

func (tx controllerTx) bindDecision(t controlTask, args map[string]ports.JSONDocument) error {
	occurrence := record.Get[string](args, "occurrence_id")
	if occurrence == "" || record.Get[ports.ProductID](args, "product_id") != "" {
		return record.BindStandaloneAcceptance(t.ClusterTask, args)
	}
	var snapshot *ports.DecisionOccurrence
	if len(t.snapshot()) != 0 {
		fields, err := record.Decode[record.Object](string(t.snapshot()))
		if err != nil {
			return err
		}
		snapshot = record.Get[*ports.DecisionOccurrence](fields, "acceptance_occurrence")
	}
	if t.Status == "completed" && snapshot != nil && snapshot.ID == occurrence && snapshot.ProductID != "" {
		return record.Object(args).Set("product_id", snapshot.ProductID)
	}
	var product ports.ProductID
	err := tx.QueryRowContext(tx.ctx, `SELECT json_extract(body,'$.Result.data.Detail.decision.occurrence.product_id') FROM commands
		WHERE task=? AND kind='accept' AND state='acknowledged'
		AND json_extract(body,'$.Result.data.Detail.decision.occurrence.occurrence_id')=? ORDER BY seq LIMIT 1`, t.Task.ID, occurrence).Scan(&product)
	if err == sql.ErrNoRows {
		return record.Error(ports.ErrProductChanged)
	}
	if err != nil {
		return err
	}
	return record.Object(args).Set("product_id", product)
}

func (s *Controller) admit(tx controllerTx, a ports.ClusterAdmission) (controlTask, json.RawMessage, error) {
	var empty controlTask
	payload := json.RawMessage("{}")
	if a.Kind == ports.CommandSubmit {
		t, e := s.submit(tx, a)
		if e == nil {
			e = s.bindLocalLink(tx, a, &t)
		}
		return t, payload, e
	}
	t, e := s.task(tx, a.Task.ID)
	if e != nil {
		return empty, nil, e
	}
	if a.Kind != ports.CommandStop {
		if t.QueuedVersion != "" {
			if a.Kind != ports.CommandResume || t.Placement.Reserved {
				return empty, nil, record.Error(ports.ErrBusy)
			}
			return s.resumeFollowup(tx, a, t)
		}
		if e = tx.activeStandalone(t.Task.ID); e != nil {
			return empty, nil, e
		}
	}
	if a.Kind == ports.CommandLand {
		payload, e := s.land(tx, t, a.Task, a.Request)
		return t, payload, e
	}
	if a.Kind.LaunchesStandalone() {
		n, e := s.capacity(tx, t.Placement.Node)
		if e != nil {
			return empty, nil, e
		}
		if n.Runtime == nil || n.Runtime.Declaration.Policy != ports.ObserverOnly {
			return empty, nil, record.Error(ports.ErrRuntimeHandoverIncompatible)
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
		if a.Kind == ports.CommandAnswer || a.Kind == ports.CommandAccept {
			args["_decision_origin"], _ = json.Marshal(a.Request.Caller.Origin)
		}
		if a.Kind == ports.CommandAccept {
			if e = tx.bindDecision(t, args); e != nil {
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
		p, e := tx.pending(t.Task.ID)
		if e != nil {
			return empty, nil, e
		}
		var snapshot record.ClusterObservation
		if t.Placement.Reserved || p != nil || json.Unmarshal(t.snapshot(), &snapshot) != nil ||
			snapshot.Execution.State != "idle" || !snapshot.Execution.Verified || snapshot.Execution.Run == nil {
			return empty, nil, record.Error(ports.ErrNotResumable)
		}
		t.Version++
		t.Desired, t.Placement.Reserved, t.Status, t.Fault = "run", true, "queued", nil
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
		p, e := tx.pending(t.Task.ID)
		if e != nil {
			return empty, nil, e
		}
		var snapshot record.ClusterObservation
		if t.Placement.Reserved || p != nil || (t.Status != "stopped" && t.Status != "blocked" && t.Status != "waiting_input") ||
			json.Unmarshal(t.snapshot(), &snapshot) != nil || !snapshot.Resumable() {
			return empty, nil, record.Error(ports.ErrNotResumable)
		}
		if expected != nil {
			if expected.OnlyIfBlocked && (t.Desired == "stop" || t.Status != "blocked") || !record.Equal(expected.Run, snapshot.Execution.Run) || expected.Generation != nil || !record.Equal(expected.Epoch, t.Task.ControlEpoch) {
				return empty, nil, record.Error(ports.ErrStaleRequest)
			}
		}
		t.Version++
		t.Desired, t.Placement.Reserved, t.Status, t.Fault = "run", true, "queued", nil
	case ports.CommandStop:
		if t.Status == "completed" && !t.Placement.Reserved && t.Desired == "run" {
			var snapshot record.ClusterObservation
			if json.Unmarshal(t.snapshot(), &snapshot) == nil && snapshot.CompletedRun() {
				return t, payload, nil
			}
		}
		// An automatic push may already have reached the remote. Keep its
		// publishing run eligible for reconciliation under the next lease.
		if t.PublishRun != nil && t.Spec.PushEnabled() {
			return empty, nil, record.Error(ports.ErrBusy)
		}
		t.Version++
		t.QueuedVersion = ""
		t.Desired, t.Status = "stop", "stop_requested"
		e = tx.exec(`UPDATE commands SET state='superseded' WHERE task=? AND
 state='pending' AND kind IN ('submit','resume','stop','recover','recheck','cleanup','ask','set_reviewer')`, t.Task.ID)
	case ports.CommandAnswer, ports.CommandAccept, ports.CommandRecover, ports.CommandCleanup, ports.CommandAsk, ports.CommandSetReviewer:
	default:
		return empty, nil, record.Error(ports.ErrUsage)
	}
	return t, payload, e
}
