package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

// Parent admission normalizes a fresh submission after checking its receipt.
type parentAdmissionCodec struct {
	ports.ContractCodec
	policy contract.ActionPolicy
}

func (c parentAdmissionCodec) NormalizeParent(ctx context.Context, request ports.SpecNormalization) (ports.ParentDefinition, error) {
	if err := c.policy.Require(ports.PolicyTaskAdmission, nil); err != nil {
		return ports.ParentDefinition{}, err
	}
	return c.ContractCodec.NormalizeParent(ctx, request)
}

type landingProducts struct {
	*gitops.Repository
	policy contract.ActionPolicy
}

func (p landingProducts) LandProduct(ctx context.Context, row ports.TaskRecord, req ports.LandRequest, check func(context.Context) error) (ports.LandingReceipt, error) {
	if err := p.policy.Require(ports.PolicyGitPublication, &row.Summary.Task.ID); err != nil {
		return ports.LandingReceipt{}, err
	}
	return p.Repository.LandProduct(ctx, row, req, check)
}

// The application consults the journal before attempting a new keyed landing.
// Refuse before reserving a key so a policy hold can be retried.
type landingJournal struct {
	*sqlite.Requests
	policy contract.ActionPolicy
}

func (j landingJournal) BeginRequest(ctx context.Context, intent ports.RequestIntent) (ports.RequestRecord, bool, error) {
	if intent.Operation == ports.OpLand {
		if denied := j.policy.Require(ports.PolicyGitPublication, intent.TaskID); denied != nil {
			prior, err := j.FindRequest(ctx, intent)
			if err != nil {
				return ports.RequestRecord{}, false, err
			}
			if prior != nil {
				return *prior, false, nil
			}
			return ports.RequestRecord{}, false, denied
		}
	}
	return j.Requests.BeginRequest(ctx, intent)
}
