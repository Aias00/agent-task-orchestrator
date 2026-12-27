package projectsql

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type dispatchBody struct {
	Origin       ports.Origin
	Authority    ports.Authority
	Repository   ports.RepoAlias
	Node         *ports.NodeID
	Spec         ports.JSONDocument
	Purpose      string
	Share        bool
	Agents       []ports.BoundTeamAgent
	Plan         *ports.DispatchPlan         `json:",omitempty"`
	Continuation *ports.ContinuationEvidence `json:",omitempty"`
	Trigger      *ports.TriggerReceipt       `json:",omitempty"`
}

func (t *transaction) InsertDispatch(d ports.ProjectDispatchIntent) error {
	body, err := record.JSON(dispatchBody{
		Origin: d.Caller.Origin, Authority: d.Caller.Authority, Repository: d.Request.RepoAlias,
		Node: d.Request.Node, Spec: d.Request.RawSpec, Purpose: d.Purpose, Share: d.Share, Agents: d.Agents, Trigger: d.Trigger,
		Plan: d.Plan, Continuation: d.Continuation,
	})
	if err != nil {
		return err
	}
	pos, err := t.nextPosition()
	if err != nil {
		return err
	}
	return t.exec(`INSERT INTO collab_dispatch(id,issue,actor,request_key,position,state,body,failure)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, d.Receipt.ID, d.Receipt.Issue, d.Caller.Principal, *d.Request.Key, pos, d.Receipt.State, body, d.Receipt.Failure)
}

func (t *transaction) Dispatch(id ports.DispatchID) (out ports.ProjectDispatchIntent, err error) {
	var key ports.RequestKey
	var docs, binding string
	var issued int
	var until int64
	out.Receipt.ID = id
	err = t.row(`SELECT issue,actor,request_key,state,attempt,lease_until,body,root,failure,issued,repository_binding
		FROM collab_dispatch WHERE id=$1`, id).
		Scan(&out.Receipt.Issue, &out.Caller.Principal, &key, &out.Receipt.State,
			&out.Attempt, &until, &docs, &out.Receipt.Root, &out.Receipt.Failure, &issued, &binding)
	if err != nil {
		return out, notFound(err)
	}
	body, err := record.Decode[dispatchBody](docs)
	if err != nil {
		return out, err
	}
	out.LeaseUntil = time.UnixMilli(until)
	out.Caller.Origin, out.Caller.Authority = body.Origin, body.Authority
	out.Request = ports.SubmitRequest{
		SpecSource: ports.SpecSource{RepoAlias: body.Repository, Node: body.Node, RawSpec: body.Spec},
		Key:        &key,
	}
	out.Purpose, out.Share, out.Issued, out.Trigger = body.Purpose, body.Share, issued == 1, body.Trigger
	out.Agents, out.Plan, out.Continuation = body.Agents, body.Plan, body.Continuation
	if binding != "" {
		repo, err := record.Decode[ports.Repository](binding)
		if err != nil {
			return out, err
		}
		out.Request.ExpectedRepository = &repo
	}
	return out, nil
}

func (t *transaction) UpdateDispatch(d ports.ProjectDispatchIntent, attempt int64) error {
	binding := ""
	if d.Request.ExpectedRepository != nil {
		var err error
		binding, err = record.JSON(d.Request.ExpectedRepository)
		if err != nil {
			return err
		}
	}
	lease := int64(0)
	if !d.LeaseUntil.IsZero() {
		lease = d.LeaseUntil.UnixMilli()
	}
	return t.one(ports.ErrLeaseLost, `UPDATE collab_dispatch SET state=$1,attempt=$2,lease_until=$3,root=$4,failure=$5,
		issued=$6,repository_binding=$7 WHERE id=$8 AND attempt=$9`, d.Receipt.State, d.Attempt, lease, d.Receipt.Root,
		d.Receipt.Failure, flag(d.Issued), binding, d.Receipt.ID, attempt)
}

func (t *transaction) ReadyDispatches(limit int) ([]ports.DispatchID, error) {
	now, err := t.Now()
	if err != nil {
		return nil, err
	}
	scan := func(row Row) (id ports.DispatchID, err error) {
		err = row.Scan(&id)
		return
	}
	// Retired trigger dispatches are reconciled explicitly from retained receipts.
	return collect(t, scan, `SELECT id FROM collab_dispatch WHERE
		state IN ('pending','in_flight','unknown') AND lease_until <= $1
		AND NOT EXISTS (SELECT 1 FROM collab_trigger_deliveries WHERE id=collab_dispatch.request_key)
		AND EXISTS (SELECT 1 FROM collab_meta WHERE mode IN ('active','draining'))
		ORDER BY position LIMIT $2`, now.UnixMilli(), limit)
}
