package task

import (
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func CheckHandoffActor(actor ports.HostCheckActor, step ports.HostCheckRequirement) error {
	if actor.Identity != step.Executor || !slices.Contains(actor.Capabilities, step.Capability) {
		return contract.Error(ports.ErrForbidden, nil)
	}
	return nil
}

func ValidateHostCheckPlan(p ports.HostCheckPlan, spec ports.FrozenSpec) error {
	invalid := contract.Error(ports.ErrInvalidEvidence, nil)
	if p.Version != ports.HostCheckHandoffVersion || !contract.ValidRequestKey(string(p.Key)) ||
		p.Dispatch.ID <= 0 || p.Attempt < 1 || p.InputRevision < 0 || !contract.ValidSHA(p.InputSHA) ||
		p.Candidate.Base != spec.Base || !contract.ValidSHA(p.Spec) || p.Spec != spec.Digest || !validHostCandidate(p.Candidate) {
		return invalid
	}
	for _, expected := range []struct {
		step ports.HostCheckRequirement
		role ports.ProcessRole
		cap  ports.CapabilityName
	}{
		{p.Offer, ports.ProcessWorker, ports.CapabilityOfferHostCheck},
		{p.Execute, ports.ProcessCheck, ports.CapabilityExecuteHostCheck},
		{p.Import, ports.ProcessExecutor, ports.CapabilityImportHostCheck},
		{p.Resume, ports.ProcessExecutor, ports.CapabilityResumeHostCheck},
	} {
		id := expected.step.Executor
		if expected.step.Capability != expected.cap || id.Role != expected.role ||
			id.Principal == "" || !contract.ValidRequestKey(string(id.Node.Instance)) ||
			(id.Node.Cluster == "") != (id.Node.Node == "") {
			return invalid
		}
	}
	if p.Offer.Executor.Node != p.Import.Executor.Node || p.Offer.Executor.Node != p.Resume.Executor.Node {
		return invalid
	}
	// Select whole command criteria in frozen order. Partial command lists
	// would give an incomplete account of a criterion.
	next := 0
	for _, c := range spec.Contract.Acceptance {
		if next == len(p.Commands) {
			break
		}
		if c.Kind != ports.CommandCriterion || len(c.Checks) == 0 || p.Commands[next].Criterion != c.ID {
			continue
		}
		for _, argv := range c.Checks {
			if next >= len(p.Commands) || p.Commands[next].Criterion != c.ID || !slices.Equal(argv, p.Commands[next].Argv) {
				return invalid
			}
			next++
		}
	}
	if next == 0 || next != len(p.Commands) {
		return invalid
	}
	return nil
}

func validHostCandidate(c ports.HostCheckCandidate) bool {
	return contract.ValidOID(c.Base) &&
		(c.Head == "" || contract.ValidOID(c.Head)) && (c.Tree == "" || contract.ValidOID(c.Tree)) &&
		(c.PatchSHA == "" || contract.ValidSHA(c.PatchSHA)) && (c.SourceSHA == "" || contract.ValidSHA(c.SourceSHA)) &&
		(c.Head != "" && c.Tree != "" || c.PatchSHA != "" || c.SourceSHA != "")
}

func ValidateHostCheckReport(report ports.HostCheckReport, h ports.HostCheckHandoff, lease ports.HostCheckLease) error {
	invalid := contract.Error(ports.ErrInvalidEvidence, nil)
	if report.PlanSHA != h.PlanSHA || report.Candidate != h.Plan.Candidate {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	if !contract.ValidRequestKey(string(report.Key)) || len(report.Commands) != len(h.Plan.Commands) ||
		report.StartedAt.IsZero() || report.FinishedAt.Before(report.StartedAt) {
		return invalid
	}
	for _, command := range report.Commands {
		switch command.Result {
		case ports.HostCheckPassed:
			if command.ExitCode == nil || *command.ExitCode != 0 {
				return invalid
			}
		case ports.HostCheckFailed:
			if command.ExitCode == nil {
				return invalid
			}
		case ports.HostCheckSkipped:
			if command.ExitCode != nil {
				return invalid
			}
		default:
			return invalid
		}
		for _, findings := range [][]ports.HostCheckFinding{command.Cases, command.Assertions} {
			seen := make(map[string]bool, len(findings))
			for _, finding := range findings {
				if strings.TrimSpace(finding.ID) == "" || strings.ContainsRune(finding.ID, 0) ||
					seen[finding.ID] || !validHostFinding(command.Result, finding.Result) {
					return invalid
				}
				seen[finding.ID] = true
			}
		}
		for _, refs := range [][]ports.HostCheckObjectRef{command.Artifacts, command.Logs} {
			for _, ref := range refs {
				if ref.Node != lease.Executor.Node || !contract.ValidRequestKey(ref.ID) || !contract.ValidSHA(ref.SHA256) {
					return invalid
				}
			}
		}
		for _, argv := range command.BuildArgs {
			if len(argv) == 0 || argv[0] == "" || slices.ContainsFunc(argv, func(arg string) bool { return strings.ContainsRune(arg, 0) }) {
				return invalid
			}
		}
	}
	return nil
}

func validHostFinding(command, finding ports.HostCheckResult) bool {
	switch command {
	case ports.HostCheckPassed:
		return finding == ports.HostCheckPassed || finding == ports.HostCheckSkipped
	case ports.HostCheckSkipped:
		return finding == ports.HostCheckSkipped
	default:
		return finding == ports.HostCheckPassed || finding == ports.HostCheckFailed || finding == ports.HostCheckSkipped
	}
}
