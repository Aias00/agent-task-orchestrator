package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"slices"
	"strings"
)

func (s *Controller) SettleCommand(ctx context.Context, w ports.ClusterSettlement) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		t, e := s.fence(tx, w.Lease, nil)
		if e != nil {
			return e
		}
		var commandPayload ports.JSONDocument
		if w.Command != nil {
			c := w.Command
			prior, e := tx.command(t.Task.ID, c.ID)
			if e != nil {
				return e
			}
			if c.TaskID != t.Task.ID || c.Version != prior.Version || c.Kind != prior.Kind || c.Digest != prior.Digest {
				return record.Error(ports.ErrBindingChanged)
			}
			// STOP or a later control version can supersede a queued landing.
			// Preserve unknown commands, which may already have a host effect.
			if prior.Kind == ports.CommandLand && prior.State == ports.CommandPending && prior.Version != t.Version {
				return tx.exec("UPDATE commands SET state='superseded' WHERE id=?", c.ID)
			}
			dispatching := prior.State == ports.CommandPending && c.State == ports.CommandUnknown
			if dispatching && c.Version != t.Version && (c.Kind.LaunchesStandalone() || c.Kind == ports.CommandStop || c.Kind == ports.CommandRecover) {
				return record.Error(ports.ErrStaleRequest)
			}
			if dispatching && c.Kind.LaunchesStandalone() {
				if t.Desired != "run" {
					return record.Error(ports.ErrStopped)
				}
				if err := tx.requireAdmission(); err != nil {
					return err
				}
			}
			commandPayload = prior.Payload
			switch c.State {
			case ports.CommandUnknown, ports.CommandAcknowledged, ports.CommandFailed:
			default:
				return record.Error(ports.ErrUsage)
			}
			if prior.State == ports.CommandPending || prior.State == ports.CommandUnknown {
				prior.State, prior.Result = c.State, c.Result
				body, e := json.Marshal(prior)
				if e != nil {
					return e
				}
				if e = tx.exec("UPDATE commands SET state=?,body=? WHERE id=?", c.State, string(body), c.ID); e != nil {
					return e
				}
			} else {
				if c.State != prior.State {
					return record.Error(ports.ErrBindingChanged)
				}
				if !s.equalResults(c.Result, prior.Result) {
					return record.Error(ports.ErrRequestConflict)
				}
			}
		}
		if w.Snapshot == nil {
			if w.Fault == nil && w.Command == nil {
				return record.Error(ports.ErrUsage)
			}
			// A reverse RPC may have committed the command and the final
			// observation before either network reply was lost.
			if w.Command == nil && t.ObservedAt != nil && (t.Status == "completed" || t.Status == "stopped" || t.Desired == "stop" && !t.Placement.Reserved) {
				pending, err := tx.pending(t.Task.ID)
				if err != nil || pending == nil {
					return err
				}
			}
			state := "reconciling"
			if w.Command != nil && w.Command.State == ports.CommandUnknown {
				state = "dispatch_unknown"
			}
			if t.Desired == "stop" {
				state = "stop_requested"
			}
			t.Status, t.Fault = ports.TaskState(state), w.Fault
			return tx.save(t)

		}
		if w.Snapshot.Task.Task.ID != t.Placement.LocalTaskID && w.Snapshot.Task.Task.ID != t.Task.ID {
			return record.Error(ports.ErrBindingChanged)
		}
		var snapshot record.ClusterObservation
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
		if snapshot.Reason != nil && *snapshot.Reason == ports.ErrHostCheckHandoffPending && t.Snapshot != nil {
			prior, err := record.Decode[record.Object](string(t.snapshot()))
			if err != nil {
				return err
			}
			claim := record.Get[controllerCheckClaim](prior, "host_check_claim")
			if claim.Run != "" && claim.Run == checkRun(next) && claim.Run == checkRun(prior) && record.Get[ports.ErrorCode](prior, "reason") == ports.ErrHostCheckHandoffPending {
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
			}
		}
		var command *ports.CommandState
		e = tx.QueryRowContext(ctx, `SELECT state FROM commands WHERE task=? AND kind IN ('submit','resume','stop','recheck','recover') AND state IN ('pending','dispatch_unknown') ORDER BY seq LIMIT 1`, t.Task.ID).Scan(&command)
		if e != nil && e != sql.ErrNoRows {
			return e
		}
		var revision ports.Revision
		if e = tx.QueryRowContext(ctx, "SELECT coalesce(max(revision),0) FROM task_inputs WHERE task=?", t.Task.ID).Scan(&revision); e != nil {
			return e
		}
		// STOP is a no-op on an already completed run. Require verified
		// idleness and a closed STOP command before restoring publication.
		if t.Desired == "stop" && command == nil && snapshot.CompletedRun() {
			t.Desired = "run"
		}
		if command == nil && idle && snapshot.Status == "queued" && snapshot.Execution.Run == nil && t.Desired == "run" {
			// Missing local rows normally report queued. Preserve durable no-issue
			// evidence through the bare observation that follows reconciliation.
			var failed bool
			if e = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT state='failed' FROM commands WHERE task=? AND kind IN ('submit','resume') ORDER BY seq DESC LIMIT 1),0)`, t.Task.ID).Scan(&failed); e != nil {
				return e
			}
			if failed {
				snapshot.Status = "blocked"
				reason := ports.ErrLaunchFailed
				snapshot.Reason = &reason
				if e = next.Set("status", snapshot.Status); e != nil {
					return e
				}
				if e = next.Set("reason", ports.ErrLaunchFailed); e != nil {
					return e
				}
				doc, e = json.Marshal(next)
				if e != nil {
					return e
				}
			}
		}
		checkpoint, e := record.ProjectClusterCheckpoint(t.ClusterTask, doc, snapshot, command, revision, w.Command != nil)
		if e != nil {
			return e
		}
		now := controllerTime()
		t.Snapshot = &ports.StatusView{Document: checkpoint.Document}
		t.ObservedAt, t.Status, t.Fault = &now, checkpoint.Status, w.Fault
		if checkpoint.ReleaseReservation {
			t.Placement.Reserved = false
		}
		if checkpoint.ClearPublication {
			t.PublishRun = nil
		}
		if checkpoint.QueueLandingRepair {
			if e = s.repairLanding(tx, &t); e != nil {
				return e
			}
		}
		return tx.save(t)
	})
}

func (s *Controller) equalResults(left, right ports.JSONDocument) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == len(right)
	}
	a, e := s.Codec.CanonicalJSON(left)
	if e != nil {
		return false
	}
	b, e := s.Codec.CanonicalJSON(right)
	return e == nil && bytes.Equal(a, b)
}

func (s *Controller) repairLanding(tx controllerTx, t *controlTask) error {
	var principal ports.PrincipalID
	if e := tx.QueryRowContext(tx.ctx, "SELECT json_extract(body,'$.Principal') FROM commands WHERE task=? AND kind='submit'", t.Task.ID).Scan(&principal); e != nil {
		return e
	}
	var policy struct {
		Principals map[ports.PrincipalID]struct {
			Scopes []ports.Scope                      `json:"scopes"`
			Grants map[ports.NodeID][]ports.RepoAlias `json:"grants"`
		} `json:"principals"`
	}
	if json.Unmarshal(s.Policy, &policy) != nil {
		return record.Error(ports.ErrStateCorrupt)
	}
	grant := policy.Principals[principal]
	if !slices.Contains(grant.Scopes, ports.ScopeControl) || !slices.Contains(grant.Grants[t.Placement.Node.Node], t.Placement.Repo) {
		return nil
	}
	if e := tx.requireAdmission(); e != nil {
		if record.Is(e, ports.ErrRuntimeDraining) {
			return nil
		}
		return e
	}
	t.Version++
	t.Placement.Reserved, t.Status, t.Fault = true, "queued", nil
	_, err := s.queue(tx, *t, ports.CommandResume, principal, json.RawMessage(`{"automatic":true}`))
	return err
}
