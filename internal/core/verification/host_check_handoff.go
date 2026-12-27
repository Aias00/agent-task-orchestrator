package verification

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform/probe"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// LocalCheckSite reads the frozen plan from the execution authority. The
// invocation has no argv, source path or environment supplied by its caller.
type LocalCheckSite struct {
	Checks
	Identity ports.HostCheckIdentity
	Probe    func(context.Context, string) error
}

func (s LocalCheckSite) CheckIdentity() ports.HostCheckIdentity { return s.Identity }

func (s LocalCheckSite) ProbeLoopback(ctx context.Context) (ports.HostCheckProbe, error) {
	probe := s.Probe
	if probe == nil {
		probe = platformprobe.CheckSocket
	}
	state, reason := ports.ObservationWitnessed, ports.ErrorCode("")
	if err := probe(ctx, "loopback"); err != nil {
		if ctx.Err() != nil {
			return ports.HostCheckProbe{}, ctx.Err()
		}
		state, reason = ports.ObservationUnavailable, ports.ErrHostCheckCapabilityMissing
	}
	return LoopbackWitness(s.Identity, state, reason)
}

func LoopbackWitness(actor ports.HostCheckIdentity, state ports.Observation, reason ports.ErrorCode) (ports.HostCheckProbe, error) {
	result := ports.HostCheckProbe{At: time.Now().UTC(), State: state, Reason: reason}
	err := signLoopbackWitness(actor, &result)
	return result, err
}

func signLoopbackWitness(actor ports.HostCheckIdentity, result *ports.HostCheckProbe) error {
	result.Digest = ""
	result.At = result.At.UTC()
	doc, err := json.Marshal(struct {
		Capability string
		Actor      ports.HostCheckIdentity
		Result     ports.HostCheckProbe
	}{"loopback", actor, *result})
	result.Digest = contract.SHA256(doc)
	return err
}

func ValidateLoopbackWitness(actor ports.HostCheckIdentity, probe ports.HostCheckProbe) error {
	want := probe.Digest
	if err := signLoopbackWitness(actor, &probe); err != nil {
		return err
	}
	if probe.Digest != want || probe.State != ports.ObservationWitnessed || probe.At.IsZero() {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	return nil
}

func (s LocalCheckSite) ExecuteHandoff(ctx context.Context, ref ports.HostCheckHandoffRef, lease ports.HostCheckLease, hooks ports.ExecHooks) (ports.HostCheckReport, error) {
	var report ports.HostCheckReport
	if s.Handoffs == nil || s.Checks.Exec == nil {
		return report, contract.Error(ports.ErrUnsupportedCapability, &ref.Task)
	}
	h, err := s.Handoffs.ReadHostCheckHandoff(ctx, ref)
	if err != nil {
		return report, err
	}
	if h.State != ports.HostHandoffClaimed || h.Plan.Execute.Executor != s.Identity ||
		len(h.Leases) == 0 || lease.Executor != s.Identity {
		return report, contract.Error(ports.ErrLeaseLost, &ref.Task)
	}
	current := h.Leases[len(h.Leases)-1]
	if current.Event.ID != lease.Event.ID || current.Claim != lease.Claim ||
		current.Executor != lease.Executor || !current.ExpiresAt.Equal(lease.ExpiresAt) {
		return report, contract.Error(ports.ErrLeaseLost, &ref.Task)
	}
	row, err := s.Tasks.Task(ctx, ref.Task)
	if err != nil {
		return report, err
	}
	if row.Spec.CheckFiles != nil {
		return report, contract.Error(ports.ErrUnsupportedCapability, &ref.Task)
	}
	if row.Worktree == nil || row.Spec.Digest != h.Plan.Spec ||
		row.Summary.Task.Node != nil && *row.Summary.Task.Node != s.Identity.Node ||
		h.Plan.Offer.Executor.Node != s.Identity.Node {
		return report, contract.Error(ports.ErrBindingChanged, &ref.Task)
	}
	wt := *row.Worktree
	if row.Summary.Task.Kind == ports.ChildTask {
		checkout := ports.TaskID(filepath.Base(wt.Path))
		wt.Task.LocalTaskID = &checkout
	}
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	return s.Checks.ExecuteFrozenHostCheck(ctx, h, lease, wt, hooks)
}

// ExecuteFrozenHostCheck runs only after the adapter has authorized the lease
// and prepared a verified checkout for the frozen handoff.
func (c Checks) ExecuteFrozenHostCheck(ctx context.Context, h ports.HostCheckHandoff, lease ports.HostCheckLease, wt ports.Worktree, hooks ports.ExecHooks) (ports.HostCheckReport, error) {
	var report ports.HostCheckReport
	ctx, cancel := context.WithDeadline(ctx, lease.ExpiresAt)
	defer cancel()
	id := h.Open.TaskID
	candidate, err := ObserveHostCheckCandidate(ctx, c.Products, wt)
	if err != nil {
		return report, err
	}
	if candidate != h.Plan.Candidate {
		return report, contract.Error(ports.ErrProductChanged, &id)
	}
	report = ports.HostCheckReport{Key: "terminal", Lease: lease.Event.ID, PlanSHA: h.PlanSHA,
		Candidate: candidate, StartedAt: time.Now().UTC()}
	env, secrets := c.checkEnvironment()
	var failedCriterion string
	for _, command := range h.Plan.Commands {
		if command.Criterion == failedCriterion {
			report.Commands = append(report.Commands, ports.HostCheckCommandResult{Result: ports.HostCheckSkipped})
			continue
		}
		process := ports.ExecRequest{Role: ports.ProcessCheck, Argv: slices.Clone(command.Argv), Directory: wt.Path,
			Env: env, NewSession: true, MaxOutputBytes: 8 << 20}
		result, err := c.invoke(ctx, id, process, hooks)
		if err != nil {
			return ports.HostCheckReport{}, err
		}
		code, exit := checkExit(result)
		out := ports.HostCheckCommandResult{Result: ports.HostCheckPassed, Code: code, ExitCode: &exit,
			Excerpt: excerpt(append(slices.Clone(result.Stdout), result.Stderr...), secrets)}
		if code != platform.OK || exit != 0 {
			out.Result, failedCriterion = ports.HostCheckFailed, command.Criterion
		}
		if len(command.Argv) > 1 && filepath.Base(command.Argv[0]) == "go" && command.Argv[1] == "build" {
			out.BuildArgs = [][]string{slices.Clone(command.Argv)}
		}
		if result.ExitCode != nil {
			out.Assertions = []ports.HostCheckFinding{{ID: command.Criterion, Result: out.Result}}
			if len(command.Argv) > 1 && filepath.Base(command.Argv[0]) == "go" && command.Argv[1] == "test" {
				out.Cases = goCheckCases(result.Stdout, out.Result)
			}
		}
		report.Commands = append(report.Commands, out)
		current, err := ObserveHostCheckCandidate(ctx, c.Products, wt)
		if err != nil {
			return ports.HostCheckReport{}, err
		}
		if current != candidate {
			return ports.HostCheckReport{}, contract.Error(ports.ErrProductChanged, &id)
		}
	}
	if err := checkStop(ctx, id, hooks); err != nil {
		return ports.HostCheckReport{}, err
	}
	report.FinishedAt = time.Now().UTC()
	return report, nil
}

func ObserveHostCheckCandidate(ctx context.Context, products ports.Products, wt ports.Worktree) (ports.HostCheckCandidate, error) {
	product, err := products.Snapshot(ctx, wt)
	if err != nil {
		return ports.HostCheckCandidate{}, err
	}
	if product.Base != wt.Base || !contract.ValidProduct(product.ID) {
		return ports.HostCheckCandidate{}, contract.Error(ports.ErrProductChanged, &wt.Task.ID)
	}
	candidate := ports.HostCheckCandidate{Base: wt.Base, SourceSHA: ports.SHA256(strings.TrimPrefix(string(product.ID), "product-"))}
	if indexes, ok := products.(interface {
		CheckCandidateIndex(context.Context, ports.Worktree) (ports.SHA256, error)
	}); ok {
		candidate.IndexSHA, err = indexes.CheckCandidateIndex(ctx, wt)
		if err != nil {
			return ports.HostCheckCandidate{}, err
		}
	}
	if worktrees, ok := products.(ports.Worktrees); ok {
		observed, err := worktrees.Verify(ctx, wt)
		if err != nil {
			return ports.HostCheckCandidate{}, err
		}
		if observed.Head != nil {
			candidate.Head = *observed.Head
		}
	}
	return candidate, nil
}

func goCheckCases(stdout []byte, kind ports.HostCheckResult) []ports.HostCheckFinding {
	var cases []ports.HostCheckFinding
	seen := map[string]bool{}
	for line := range bytes.SplitSeq(stdout, []byte{'\n'}) {
		var row struct {
			Package string
			Test    string
			Action  string
			Time    time.Time
		}
		if json.Unmarshal(line, &row) != nil || row.Time.IsZero() || row.Package == "" || row.Test == "" {
			continue
		}
		id := row.Package + "/" + row.Test
		if seen[id] || len(id) > 1024 || strings.ContainsRune(id, 0) {
			continue
		}
		var result ports.HostCheckResult
		switch row.Action {
		case "pass":
			result = ports.HostCheckPassed
		case "fail":
			if kind != ports.HostCheckFailed {
				continue
			}
			result = ports.HostCheckFailed
		case "skip":
			result = ports.HostCheckSkipped
		default:
			continue
		}
		seen[id] = true
		cases = append(cases, ports.HostCheckFinding{ID: id, Result: result})
		if len(cases) == 64 {
			break
		}
	}
	return cases
}

// The receipt can cover marked criteria only for the exact continuation,
// frozen input prefix and still-current candidate.
func (c Checks) reusableHandoff(ctx context.Context, req ports.CheckRequest, row ports.TaskRecord, product ports.Product) (map[string][]ports.HostCheckCommandResult, *ports.EventRef, *ports.HostCheckCandidate, error) {
	if req.Handoff == 0 {
		return nil, nil, nil, nil
	}
	id := req.Binding.Task.ID
	invalid := contract.Error(ports.ErrInvalidEvidence, &id)
	if c.Handoffs == nil {
		return nil, nil, nil, invalid
	}
	h, err := c.Handoffs.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: id, Open: req.Handoff})
	if err != nil {
		return nil, nil, nil, err
	}
	if h.State != ports.HostHandoffContinued || h.Continuation.Run != req.Binding.RunID || h.Plan.Spec != row.Spec.Digest ||
		h.Input.Revision != req.Inputs.Revision || h.Receipt == nil || req.Snapshot == nil || product.ID != *req.Snapshot ||
		h.Plan.Candidate.Base != product.Base || "product-"+string(h.Plan.Candidate.SourceSHA) != string(product.ID) {
		return nil, nil, nil, invalid
	}
	if !slices.ContainsFunc(ports.ActiveInputs(req.Inputs.Records), func(in ports.InputRecord) bool {
		return in.ID == h.Input.InputID && in.Revision == h.Input.Revision
	}) {
		return nil, nil, nil, invalid
	}
	current, err := ObserveHostCheckCandidate(ctx, c.Products, req.Worktree)
	if err != nil {
		return nil, nil, nil, err
	}
	if current != h.Plan.Candidate {
		return nil, nil, nil, contract.Error(ports.ErrProductChanged, &id)
	}
	if len(h.Leases) == 0 || len(h.Plan.Commands) != len(h.Receipt.Report.Commands) {
		return nil, nil, nil, invalid
	}
	if err := task.ValidateHostCheckReport(h.Receipt.Report, h, h.Leases[len(h.Leases)-1]); err != nil {
		return nil, nil, nil, err
	}
	results := make(map[string][]ports.HostCheckCommandResult)
	for i, command := range h.Plan.Commands {
		results[command.Criterion] = append(results[command.Criterion], h.Receipt.Report.Commands[i])
	}
	for _, criterion := range req.Criteria {
		saved := results[criterion.ID]
		if criterion.RequiresLoopback && len(criterion.Checks) != len(saved) ||
			!criterion.RequiresLoopback && len(saved) != 0 {
			return nil, nil, nil, invalid
		}
	}
	return results, &h.Receipt.Event, &current, nil
}
