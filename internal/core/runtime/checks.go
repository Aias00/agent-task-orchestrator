package runtime

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// HostChecks runs the original ordered argv on the execution host. The
// configured environment is already stripped of transport credentials.
type HostChecks struct {
	Products    ports.Products
	Exec        ports.Exec
	Environment []string
	Redact      func(string) string
}

var _ ports.HostChecks = HostChecks{}

func (h HostChecks) RunChecks(ctx context.Context, r ports.CheckRequest) (ports.CheckSet, error) {
	if r.CheckFilesSHA256 != "" {
		return ports.CheckSet{}, invalid(ports.ErrUnsupportedCapability)
	}
	run := r.Binding
	set := ports.CheckSet{
		Run: run, Dispatch: r.Dispatch,
		Binding: ports.ProofBinding{TaskID: run.Task.ID, RunID: &run.RunID, Attempt: &run.Attempt, ProductID: r.Snapshot,
			Base: &r.Worktree.Base, Input: &r.Inputs, Generation: run.Task.Generation},
		ExpectedInputs: r.Inputs, Passed: true,
	}
	if h.Products == nil || r.Snapshot == nil {
		return set, invalid(ports.ErrInvalidEvidence)
	}
	current, err := h.Products.Snapshot(ctx, r.Worktree)
	if err != nil {
		return set, err
	}
	drift := current.ID != *r.Snapshot || current.Base != r.Worktree.Base
	for _, criterion := range r.Criteria {
		if criterion.Kind != ports.CommandCriterion {
			continue
		}
		if h.Environment == nil || h.Exec == nil || h.Products == nil || r.Snapshot == nil || len(criterion.Checks) == 0 {
			return set, invalid(ports.ErrInvalidEvidence)
		}
		row := ports.CheckReceipt{Criterion: criterion.ID, State: "passed",
			Proof: ports.ProofRef{Source: ports.ProofHostCheck, Binding: set.Binding}}
		if r.Dispatch != nil {
			row.Proof.Event, row.Proof.Instance = r.Dispatch, r.Dispatch.SourceInstance
		}
		if current.ID != *r.Snapshot || current.Base != r.Worktree.Base {
			row.Proof.Binding.ProductID = nil
		}
		for index, argv := range criterion.Checks {
			if len(argv) == 0 || argv[0] == "" {
				return set, invalid(ports.ErrInvalidEvidence)
			}
			result, err := h.Exec.Run(ctx, ports.ExecRequest{
				Role: ports.ProcessCheck, Argv: append([]string(nil), argv...), Directory: r.Worktree.Path,
				Env: h.Environment, NewSession: true, MaxOutputBytes: 8192,
			}, r.Hooks)
			if result.Code == ports.ErrStopped {
				return set, invalid(ports.ErrStopped)
			}
			if !cleaned(result.Cleanup) || result.ExitCode == nil {
				// A failed launch or lost process result has no actual exit
				// status. Keep dispatch open for reconciliation.
				return set, invalid(codeOf(err, ports.ErrExecutionUnknown))
			}
			call, cancel := short(ctx)
			observed, snapshotErr := h.Products.Snapshot(call, r.Worktree)
			cancel()
			if snapshotErr != nil {
				return set, snapshotErr
			}
			current = observed
			if current.ID != *r.Snapshot || current.Base != r.Worktree.Base {
				drift = true
				row.Proof.Binding.ProductID = nil
			}
			passed := *result.ExitCode == 0 && (result.Code == "" || result.Code == "OK")
			row.Invocations = append(row.Invocations, ports.CheckInvocation{Argv: append([]string(nil), argv...), ExitCode: *result.ExitCode, Passed: passed})
			if h.Redact != nil {
				row.Excerpt = bounded(h.Redact(string(result.Stdout)+"\n"+string(result.Stderr)), 4096)
			}
			if !passed {
				set.Passed, row.State = false, "failed"
				code := result.Code
				if code == "" {
					code = "PROCESS_ERROR"
				}
				row.Diagnostic = &ports.CheckDiagnostic{CommandIndex: index + 1, Code: code, ExitCode: *result.ExitCode}
				break
			}
		}
		digest, err := contract.CheckReceiptDigest(run.Task.ID, criterion.ID, row.State, row.Invocations)
		if err != nil {
			return set, err
		}
		row.Proof.ReceiptID = string(digest)
		set.Receipts = append(set.Receipts, row)
	}
	if drift {
		code := ports.ErrProductChanged
		set.Passed, set.Failure = false, &code
	}
	return set, nil
}
