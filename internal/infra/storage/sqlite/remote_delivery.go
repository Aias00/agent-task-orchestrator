package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.RemoteDeliveryJournal = (*Local)(nil)

type remoteDeliveryEvent struct {
	Scope       ports.RemoteDeliveryScope        `json:"scope"`
	Request     ports.SHA256                     `json:"request_sha256,omitempty"`
	Observation *ports.RemoteDeliveryObservation `json:"observation,omitempty"`
}

type remoteDeliveryHistory struct {
	receipt      ports.RemoteDeliveryReceipt
	requests     map[ports.SHA256]*ports.RemoteDeliveryReceipt
	pending      int
	noticeState  string
	noticeUpdate ports.EventID
	noticeOpened ports.EventID
}

func (s *Local) deliverySource(ctx context.Context, tx *sql.Tx, id ports.TaskID) (ports.RemoteDeliveryScope, error) {
	t, err := s.task(ctx, tx, id)
	if err != nil {
		return ports.RemoteDeliveryScope{}, err
	}
	return s.deliverySourceForTask(ctx, tx, t)
}

func (s *Local) deliverySourceForTask(ctx context.Context, tx *sql.Tx, t taskRow) (ports.RemoteDeliveryScope, error) {
	return s.publicationSource(ctx, tx, t, true)
}

// Registration keeps its original base restriction. Outcome notices can
// attest to the completed publication of a verified repaired candidate.
func (s *Local) publicationSource(ctx context.Context, tx *sql.Tx, t taskRow, forRegistration bool) (ports.RemoteDeliveryScope, error) {
	id := t.Summary.Task.ID
	if t.Summary.Task.Kind != ports.StandaloneTask || t.Origin.Kind == "cluster" || t.Origin.Kind == "cluster_host_git" || t.Origin.Kind == "cluster_workflow" {
		return ports.RemoteDeliveryScope{}, record.Error(ports.ErrTaskControlUnsupported)
	}
	invalid := record.Error(ports.ErrInvalidEvidence)
	p := t.Product
	if t.Summary.State != "completed" || t.Summary.Blocker != nil || t.Stop || t.active == nil || p == nil ||
		!contract.ValidProduct(p.ID) || p.Base != t.Spec.Base || !contract.ValidOID(p.Base) {
		return ports.RemoteDeliveryScope{}, invalid
	}
	run, err := s.run(ctx, tx, t, *t.active)
	if err != nil {
		return ports.RemoteDeliveryScope{}, err
	}
	if run.State != ports.RunSettled || run.Outcome == nil || *run.Outcome != "completed" || run.Reason != nil {
		return ports.RemoteDeliveryScope{}, invalid
	}

	var doc record.Object
	if json.Unmarshal(p.Document, &doc) != nil {
		return ports.RemoteDeliveryScope{}, invalid
	}
	var source ports.GitOID
	if raw := doc["host_finalization"]; len(raw) != 0 && string(raw) != "null" {
		h, err := receiptFromProduct(p)
		if err != nil || h.State != "completed" || h.Reason != nil || h.Published == nil || *h.Published != h.Commit ||
			h.Product != p.ID || h.Spec != t.Spec.Digest || h.Base != p.Base ||
			(h.Expected != "" && (forRegistration && h.Expected != p.Base || !contract.ValidOID(h.Expected) || len(h.Expected) != len(p.Base))) ||
			h.Branch == "" || h.Branch != ports.BranchName(p.Branch) || !contract.ValidID(string(h.Verified), "run") ||
			!contract.ValidOID(h.Tree) || (p.Tree != nil && *p.Tree != h.Tree) || (p.Commit != nil && *p.Commit != *h.Published) {
			return ports.RemoteDeliveryScope{}, invalid
		}
		switch {
		case h.Run == *t.active && h.Verified == p.Run.RunID && (h.Verified == *t.active || run.Kind == ports.RunHostGit):
		case run.Kind == ports.RunRecheck && p.Run.RunID == *t.active && h.Run != *t.active:
			var matched bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN runs publisher
				ON publisher.task_id=e.task_id AND publisher.id=? AND publisher.phase='settled' AND publisher.outcome='completed'
				WHERE e.task_id=? AND e.run_id=? AND e.kind='recheck_completed'
				AND json_extract(e.detail_json,'$.passed')=1 AND json_extract(e.detail_json,'$.product_id')=?)`,
				h.Run, id, *t.active, p.ID).Scan(&matched)
			if err != nil {
				return ports.RemoteDeliveryScope{}, err
			}
			if !matched {
				return ports.RemoteDeliveryScope{}, invalid
			}
		default:
			return ports.RemoteDeliveryScope{}, invalid
		}
		if h.Expected != "" && h.Expected != p.Base {
			var settled bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='host_git_finalization'
				AND json_extract(detail_json,'$.state')='completed' AND json_extract(detail_json,'$.verified_run_id')=?
				AND json_extract(detail_json,'$.product_id')=? AND json_extract(detail_json,'$.expected_ref')=?
				AND json_extract(detail_json,'$.tree')=? AND json_extract(detail_json,'$.commit')=?)`,
				id, h.Run, h.Verified, h.Product, h.Expected, h.Tree, h.Published).Scan(&settled)
			if err != nil {
				return ports.RemoteDeliveryScope{}, err
			}
			if !settled {
				return ports.RemoteDeliveryScope{}, invalid
			}
		}
		source = *h.Published
	} else if p.Run.RunID == *t.active && p.Commit != nil {
		// Cleanup only records retained_commit. It cannot supply this proof.
		source = *p.Commit
	}
	if !contract.ValidOID(source) || len(source) != len(p.Base) {
		return ports.RemoteDeliveryScope{}, invalid
	}
	return ports.RemoteDeliveryScope{Task: id, Run: p.Run.RunID, Product: p.ID, Source: source}, nil
}

func readRemoteDelivery(ctx context.Context, tx *sql.Tx, id ports.TaskID) ([]*remoteDeliveryHistory, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,detail_json FROM events WHERE task_id=?
		AND kind IN (?,?,?) ORDER BY id`, id, ports.RemoteDeliveryIntentEvent, ports.RemoteDeliveryOpenedEvent, ports.RemoteDeliveryObservedEvent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var histories []*remoteDeliveryHistory
	scopes := make(map[ports.RemoteDeliveryScope]*remoteDeliveryHistory)
	for rows.Next() {
		var kind, detail string
		var event ports.EventID
		if err := rows.Scan(&event, &kind, &detail); err != nil {
			return nil, err
		}
		e, err := record.Decode[remoteDeliveryEvent](detail)
		if err != nil {
			return nil, err
		}
		h := scopes[e.Scope]
		switch kind {
		case ports.RemoteDeliveryIntentEvent:
			if h != nil {
				return nil, record.Error(ports.ErrStateCorrupt)
			}
			h = &remoteDeliveryHistory{receipt: ports.RemoteDeliveryReceipt{RemoteDeliveryScope: e.Scope, State: "intent_recorded"},
				requests: make(map[ports.SHA256]*ports.RemoteDeliveryReceipt), noticeOpened: event}
			scopes[e.Scope] = h
			histories = append(histories, h)
		case ports.RemoteDeliveryOpenedEvent:
			if h == nil || !contract.ValidSHA(e.Request) {
				return nil, record.Error(ports.ErrStateCorrupt)
			}
			if _, exists := h.requests[e.Request]; exists {
				return nil, record.Error(ports.ErrStateCorrupt)
			}
			h.requests[e.Request] = nil
			h.pending++
		case ports.RemoteDeliveryObservedEvent:
			if h == nil || e.Observation == nil || !validRemoteDeliveryObservation(e.Scope, *e.Observation) {
				return nil, record.Error(ports.ErrStateCorrupt)
			}
			if previous, exists := h.requests[e.Request]; !exists || previous != nil {
				return nil, record.Error(ports.ErrStateCorrupt)
			}
			h.observe(e.Request, e.Observation, event)
		}
	}
	return histories, rows.Err()
}

func (h *remoteDeliveryHistory) observe(key ports.SHA256, observation *ports.RemoteDeliveryObservation, event ports.EventID) {
	h.pending--
	// The operator holds the per-task delivery lease across the read and
	// settlement. Journal order survives wall-clock changes.
	h.receipt.Latest, h.receipt.State = observation, observation.State
	if observation.State == "verified" {
		h.receipt.LastVerified = observation
	}
	// A transport failure or a different head that still contains the same
	// source does not establish a change in delivery.
	switch observation.State {
	case "verified", "not_contained", "target_absent":
		if observation.State != h.noticeState {
			h.noticeState, h.noticeUpdate = observation.State, event
		}
	}
	snapshot := h.receipt
	h.requests[key] = &snapshot
}

func (h *remoteDeliveryHistory) current() ports.RemoteDeliveryReceipt {
	out := h.receipt
	if h.pending > 0 {
		out.State = "reconciling"
	}
	return out
}

func (h *remoteDeliveryHistory) result(key ports.SHA256) ports.RemoteDeliveryReceipt {
	if settled := h.requests[key]; settled != nil {
		return *settled
	}
	return h.current()
}

func remoteDeliveryFor(ctx context.Context, tx *sql.Tx, scope ports.RemoteDeliveryScope, key ports.SHA256) (*remoteDeliveryHistory, error) {
	all, err := readRemoteDelivery(ctx, tx, scope.Task)
	if err != nil {
		return nil, err
	}
	var match *remoteDeliveryHistory
	for _, h := range all {
		if h.receipt.RemoteDeliveryScope == scope {
			match = h
		} else if _, exists := h.requests[key]; exists {
			return nil, record.Error(ports.ErrRequestConflict)
		}
	}
	return match, nil
}

func (s *Local) OpenRemoteDelivery(ctx context.Context, id ports.TaskID, target ports.RemoteDeliveryTarget, key ports.SHA256) (out ports.RemoteDeliveryReceipt, err error) {
	if !contract.ValidRemoteDeliveryRef(target.Ref) || !contract.ValidSHA(target.Origin) || (key != "" && !contract.ValidSHA(key)) {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		scope, err := s.deliverySource(ctx, tx, id)
		if err != nil {
			return err
		}
		scope.RemoteDeliveryTarget = target
		h, err := remoteDeliveryFor(ctx, tx, scope, key)
		if err != nil {
			return err
		}
		e := remoteDeliveryEvent{Scope: scope, Request: key}
		if key == "" {
			if h != nil {
				out = h.current()
				return nil
			}
			out = ports.RemoteDeliveryReceipt{RemoteDeliveryScope: scope, State: "intent_recorded"}
			_, err := s.event(ctx, tx, id, &scope.Run, ports.RemoteDeliveryIntentEvent, e)
			return err
		}
		if h == nil {
			return record.Error(ports.ErrNotFound)
		}
		if _, exists := h.requests[key]; !exists {
			if _, err = s.event(ctx, tx, id, &scope.Run, ports.RemoteDeliveryOpenedEvent, e); err != nil {
				return err
			}
			h.pending++
		}
		out = h.result(key)
		return nil
	})
	return
}

func (s *Local) FinishRemoteDelivery(ctx context.Context, scope ports.RemoteDeliveryScope, key ports.SHA256, observation ports.RemoteDeliveryObservation) (out ports.RemoteDeliveryReceipt, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		current, err := s.deliverySource(ctx, tx, scope.Task)
		if err != nil {
			return err
		}
		current.RemoteDeliveryTarget = scope.RemoteDeliveryTarget
		if current != scope {
			return record.Error(ports.ErrBindingChanged)
		}
		h, err := remoteDeliveryFor(ctx, tx, scope, key)
		if err != nil {
			return err
		}
		if h == nil {
			return record.Error(ports.ErrNotFound)
		}
		previous, exists := h.requests[key]
		if !exists {
			return record.Error(ports.ErrNotFound)
		}
		if previous == nil {
			if !validRemoteDeliveryObservation(scope, observation) {
				return record.Error(ports.ErrInvalidEvidence)
			}
			e := remoteDeliveryEvent{Scope: scope, Request: key, Observation: &observation}
			ref, err := s.event(ctx, tx, scope.Task, &scope.Run, ports.RemoteDeliveryObservedEvent, e)
			if err != nil {
				return err
			}
			h.observe(key, &observation, ref.ID)
			if h.noticeUpdate == ref.ID {
				if err := s.enqueueCompletionOutcome(ctx, tx, scope.Task, nil); err != nil {
					return err
				}
			}
		}
		out = h.result(key)
		return nil
	})
	return
}

func validRemoteDeliveryObservation(scope ports.RemoteDeliveryScope, observation ports.RemoteDeliveryObservation) bool {
	if observation.At.IsZero() || (observation.Head != "" &&
		(!contract.ValidOID(observation.Head) || len(observation.Head) != len(scope.Source))) {
		return false
	}
	switch observation.State {
	case "verified", "not_contained":
		return observation.Head != ""
	case "target_absent":
		return observation.Head == ""
	case "remote_unavailable", "proof_unavailable":
		return true
	default:
		return false
	}
}

func (s *Local) RemoteDeliveryReceipts(ctx context.Context, id ports.TaskID) (out []ports.RemoteDeliveryReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		all, err := readRemoteDelivery(ctx, tx, id)
		for _, h := range all {
			out = append(out, h.current())
		}
		return err
	})
	return
}
