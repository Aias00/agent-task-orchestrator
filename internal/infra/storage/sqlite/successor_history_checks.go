package sqlite

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Historical check batches are joined by dispatch ID. A checks_finished row
// alone does not prove which retry branch ran. In particular, a host fault,
// a command failure and a batch infrastructure error have different charges.
type checkInventory struct {
	action   ports.BudgetAction
	permit   ports.SHA256
	finished *ports.BudgetCheckResult
	revision ports.Revision
	resolved bool
}

func (c *checkInventory) open(group ports.SHA256, ev *ports.BudgetEvent, kind string, doc record.Object) error {
	if c.permit != "" {
		return record.Error(ports.ErrExecutionUnknown)
	}
	c.action = ports.BudgetAction{Stage: ports.BudgetChecks, Intent: ev.Receipt, Attempt: record.Get[ports.Attempt](doc, "attempt"),
		Product: record.Get[ports.ProductID](doc, "product_id"), Input: record.Get[ports.SHA256](doc, "input_sha256"), Payload: ev.Evidence}
	c.revision = record.Get[ports.Revision](doc, "input_revision")
	if kind == "guardrail_violation" {
		c.action.Stage = ports.BudgetGuardrail
	}
	if !contract.ValidSHA(c.action.Input) || !contract.ValidProduct(c.action.Product) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	ev.Step, ev.Action = ports.BudgetReserve, c.action
	var err error
	c.permit, err = task.BudgetPermit(group, ev.Run, c.action)
	return err
}

func (c *checkInventory) finish(ev *ports.BudgetEvent, doc record.Object) error {
	a := c.action
	if c.permit == "" || c.finished != nil || a.Stage != ports.BudgetChecks ||
		record.Get[ports.EventID](doc, "dispatch_id") != a.Intent || record.Get[ports.Attempt](doc, "attempt") != a.Attempt ||
		record.Get[ports.SHA256](doc, "input_sha256") != a.Input || record.Get[ports.Revision](doc, "input_revision") != c.revision ||
		record.Get[ports.ProductID](doc, "product_id") != a.Product || record.Get[*bool](doc, "passed") == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	c.finished = &ports.BudgetCheckResult{Passed: record.Get[bool](doc, "passed"), Failure: record.Get[*ports.ErrorCode](doc, "failure")}
	ev.Step, ev.Permit = ports.BudgetIssue, c.permit
	return nil
}

func (c *checkInventory) resolve(ev *ports.BudgetEvent, doc record.Object) error {
	if c.permit == "" || c.resolved || c.finished == nil || c.action.Stage != ports.BudgetChecks ||
		record.Get[ports.EventID](doc, "dispatch_id") != c.action.Intent || record.Get[*bool](doc, "passed") == nil ||
		record.Get[bool](doc, "passed") != c.finished.Passed || !record.Equal(record.Get[*ports.ErrorCode](doc, "failure"), c.finished.Failure) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	c.resolved = true
	if c.finished.Passed {
		c.settle(ev)
	}
	return nil
}

func (c *checkInventory) settle(ev *ports.BudgetEvent) {
	ev.Step, ev.Permit = ports.BudgetSettle, c.permit
	ev.Result = &ports.BudgetResult{Effect: ports.EffectApplied, Checks: c.finished, Receipt: ev.Receipt, Evidence: ev.Evidence}
	*c = checkInventory{}
}

func (s *Local) recoverDisposition(ctx context.Context, tx *sql.Tx, c *checkInventory, run ports.RunRecord, ev *ports.BudgetEvent,
	policy ports.BudgetPolicy, raw string) error {
	d, err := record.Decode[ports.VerificationDisposition](raw)
	a := c.action
	if err != nil || c.permit == "" || d.Policy != policy.Verification || d.Run != ev.Run.Run || d.Product != a.Product ||
		d.Attempt != a.Attempt || d.InputRevision != c.revision || d.RepairAuthorized != (d.Action == "worker_rework") {
		return record.Error(ports.ErrInvalidEvidence)
	}
	req := ports.VerificationDecision{Run: run.Binding, Product: a.Product, Input: ports.InputSnapshot{Revision: c.revision, Digest: a.Input}}
	req.Run.Attempt = a.Attempt
	if a.Stage == ports.BudgetGuardrail {
		if d.Guardrail == nil || *d.Guardrail != a.Intent || d.Dispatch != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		req.Guardrail = true
		c.finished = &ports.BudgetCheckResult{}
	} else {
		if !c.resolved || c.finished == nil || c.finished.Passed || d.Dispatch == nil || *d.Dispatch != a.Intent || d.Guardrail != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		req.Dispatch = &ports.EventRef{TaskID: ev.Run.Head.Location.Local, SourceInstance: s.instance, RunID: &ev.Run.Run, ID: a.Intent}
	}
	// Recompute criterion IDs, normalized fingerprints and attribution from
	// native check rows / violations under the same read snapshot.
	var source ports.VerificationDisposition
	if err = s.verificationFailureEvidence(ctx, tx, req, &source); err != nil {
		return err
	}
	if len(source.Issues) == 0 || len(source.Issues) != len(d.Issues) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	for i, issue := range source.Issues {
		issue.AutoReworks = d.Issues[i].AutoReworks
		issue.EnvironmentRechecks = d.Issues[i].EnvironmentRechecks
		if !reflect.DeepEqual(issue, d.Issues[i]) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if d.RepairAuthorized && (issue.AutoReworks < 1 || policy.Verification == ports.VerificationFingerprintV1 && issue.AutoReworks != 1) {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	if c.finished.Failure == nil {
		c.finished.Issues = d.Issues
		c.finished.RepairEligible = d.RepairAuthorized
	}
	c.settle(ev)
	return nil
}
