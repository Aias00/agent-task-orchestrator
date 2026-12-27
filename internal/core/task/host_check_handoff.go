package task

import (
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func CheckHandoffActor(actor ports.HostCheckActor, step ports.HostCheckRequirement) error {
	if actor.Identity != step.Executor || !slices.Contains(actor.Capabilities, step.Capability) {
		return contract.Error(ports.ErrForbidden, nil)
	}
	return nil
}

func ValidateHostCheckPlan(p ports.HostCheckPlan, spec ports.FrozenSpec) error {
	if spec.CheckFiles != nil {
		return contract.ErrorDetail(ports.ErrUnsupportedCapability, nil, "check_files requires local execution without delegated checks.")
	}
	invalid := contract.Error(ports.ErrInvalidEvidence, nil)
	if p.Version != ports.HostCheckHandoffVersion || !contract.ValidRequestKey(string(p.Key)) ||
		p.Dispatch.ID <= 0 || p.Attempt < 1 || p.InputRevision < 0 || !contract.ValidSHA(p.InputSHA) ||
		p.Candidate.Base != spec.Base || !contract.ValidSHA(p.Spec) || p.Spec != spec.Digest || !ValidHostCandidate(p.Candidate) {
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
	if p.Environment != nil && (!validHostEnvironment(*p.Environment) || p.Candidate.SourceSHA == "") {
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
			command := p.Commands[next]
			for _, ids := range [][]string{command.Cases, command.Assertions, command.Artifacts} {
				seen := make(map[string]bool, len(ids))
				for _, id := range ids {
					if !validHostFindingID(id) || seen[id] {
						return invalid
					}
					seen[id] = true
				}
			}
			next++
		}
	}
	if next == 0 || next != len(p.Commands) {
		return invalid
	}
	return nil
}

func ValidHostCandidate(c ports.HostCheckCandidate) bool {
	return contract.ValidOID(c.Base) &&
		(c.Head == "" || contract.ValidOID(c.Head)) && (c.Tree == "" || contract.ValidOID(c.Tree)) &&
		(c.PatchSHA == "" || contract.ValidSHA(c.PatchSHA)) && (c.SourceSHA == "" || contract.ValidSHA(c.SourceSHA)) &&
		(c.IndexSHA == "" || contract.ValidSHA(c.IndexSHA)) &&
		(c.Head != "" && c.Tree != "" || c.PatchSHA != "" || c.SourceSHA != "")
}

func validHostEnvironment(e ports.HostCheckEnvironment) bool {
	return contract.ValidToken(e.OS) && contract.ValidToken(e.Arch) && contract.ValidSHA(e.Toolchain)
}

func ValidateHostCheckReport(report ports.HostCheckReport, h ports.HostCheckHandoff, lease ports.HostCheckLease) error {
	invalid := contract.Error(ports.ErrInvalidEvidence, nil)
	if report.PlanSHA != h.PlanSHA || !ValidHostCandidate(report.Candidate) ||
		(report.Candidate != h.Plan.Candidate && !hostCheckEquivalent(*h.Plan, report)) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	if h.Plan.Environment != nil && (report.Environment == nil || *report.Environment != *h.Plan.Environment ||
		report.InputRevision == nil || *report.InputRevision != h.Plan.InputRevision || report.InputSHA != h.Plan.InputSHA) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	if report.Equivalence != nil && !hostCheckEquivalent(*h.Plan, report) {
		return invalid
	}
	if !contract.ValidRequestKey(string(report.Key)) || len(report.Commands) != len(h.Plan.Commands) ||
		report.StartedAt.IsZero() || report.FinishedAt.Before(report.StartedAt) {
		return invalid
	}
	for i, command := range report.Commands {
		if len(command.Excerpt) > 32<<10 || command.Code != "" && !contract.ValidToken(string(command.Code)) {
			return invalid
		}
		switch command.Result {
		case ports.HostCheckPassed:
			if command.ExitCode == nil || *command.ExitCode != 0 {
				return invalid
			}
		case ports.HostCheckFailed:
			if command.ExitCode == nil || h.Plan.Environment != nil && *command.ExitCode == 0 &&
				!slices.ContainsFunc(command.Cases, failedHostFinding) && !slices.ContainsFunc(command.Assertions, failedHostFinding) {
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
				if !validHostFindingID(finding.ID) ||
					seen[finding.ID] || !validHostFinding(command.Result, finding.Result) {
					return invalid
				}
				seen[finding.ID] = true
			}
		}
		refsByKind := [][]ports.HostCheckObjectRef{command.Artifacts, command.Logs}
		if report.Equivalence != nil {
			refsByKind = append(refsByKind, report.Equivalence.Artifacts[i])
		}
		for _, refs := range refsByKind {
			seen := make(map[string]bool, len(refs))
			for _, ref := range refs {
				if ref.Node != lease.Executor.Node || !contract.ValidRequestKey(ref.ID) || !contract.ValidSHA(ref.SHA256) || seen[ref.ID] {
					return invalid
				}
				seen[ref.ID] = true
			}
		}
		expected := h.Plan.Commands[i]
		if command.Result == ports.HostCheckPassed &&
			(!passedHostFindings(expected.Cases, command.Cases) || !passedHostFindings(expected.Assertions, command.Assertions) ||
				!hasHostArtifacts(expected.Artifacts, command.Artifacts)) {
			return invalid
		}
		for _, argv := range command.BuildArgs {
			if len(argv) == 0 || argv[0] == "" || slices.ContainsFunc(argv, func(arg string) bool { return strings.ContainsRune(arg, 0) }) {
				return invalid
			}
		}
	}
	return nil
}

func hasHostArtifacts(required []string, objects []ports.HostCheckObjectRef) bool {
	for _, id := range required {
		if !slices.ContainsFunc(objects, func(ref ports.HostCheckObjectRef) bool { return ref.ID == id }) {
			return false
		}
	}
	return true
}

func validHostFindingID(id string) bool {
	return len(id) <= 256 && strings.TrimSpace(id) != "" && !strings.ContainsAny(id, "\x00\r\n")
}

func failedHostFinding(f ports.HostCheckFinding) bool {
	return f.Result == ports.HostCheckFailed
}

func passedHostFindings(required []string, findings []ports.HostCheckFinding) bool {
	for _, id := range required {
		if !slices.ContainsFunc(findings, func(f ports.HostCheckFinding) bool { return f.ID == id && f.Result == ports.HostCheckPassed }) {
			return false
		}
	}
	return true
}

func hostCheckEquivalent(plan ports.HostCheckPlan, report ports.HostCheckReport) bool {
	a, b, proof := plan.Candidate, report.Candidate, report.Equivalence
	if plan.Environment == nil || proof == nil || proof.Planned != a || a.Base != b.Base ||
		a.Head == "" || b.Head == "" || a.Head == b.Head || a.Tree == "" || a.Tree != b.Tree ||
		a.PatchSHA != "" || b.PatchSHA != "" || a.IndexSHA != b.IndexSHA || a.SourceSHA == "" || a.SourceSHA != b.SourceSHA ||
		len(proof.Artifacts) != len(report.Commands) {
		return false
	}
	for i, command := range report.Commands {
		if len(command.Artifacts) == 0 || !slices.Equal(command.Artifacts, proof.Artifacts[i]) {
			return false
		}
	}
	return len(report.Commands) != 0
}

func AssessHostCheck(h ports.HostCheckHandoff, observed ports.HostCheckCandidate) ports.HostCheckAssessment {
	out := ports.HostCheckAssessment{Expected: h.Plan.Candidate, Observed: observed}
	if h.Receipt == nil {
		return out
	}
	report := h.Receipt.Report
	out.Tested = report.Candidate
	out.Applicable = h.Plan.Environment != nil && h.Input != nil && h.Input.ObjectsVerified &&
		(observed == report.Candidate || observed == h.Plan.Candidate && hostCheckEquivalent(*h.Plan, report))
	for i, result := range report.Commands {
		criterion := h.Plan.Commands[i].Criterion
		if !out.Applicable || result.Result != ports.HostCheckPassed {
			if !slices.Contains(out.Rerun, criterion) {
				out.Rerun = append(out.Rerun, criterion)
			}
		}
		for _, f := range result.Cases {
			if f.Result == ports.HostCheckFailed && !slices.Contains(out.FailedCases, f.ID) {
				out.FailedCases = append(out.FailedCases, f.ID)
			}
		}
		for _, f := range result.Assertions {
			if f.Result == ports.HostCheckFailed && !slices.Contains(out.FailedAssertions, f.ID) {
				out.FailedAssertions = append(out.FailedAssertions, f.ID)
			}
		}
	}
	return out
}

func HostCheckInputMatches(h ports.HostCheckHandoff, run ports.RunID, inputs ports.InputSnapshot) bool {
	return h.Continuation != nil && h.Continuation.Run == run && h.Input != nil &&
		inputs.Revision == h.Input.Revision && slices.ContainsFunc(ports.ActiveInputs(inputs.Records), func(in ports.InputRecord) bool {
		return in.ID == h.Input.InputID && in.Revision == h.Input.Revision
	})
}

func HostCheckPassedCriteria(h ports.HostCheckHandoff, candidate ports.HostCheckCandidate) []string {
	assessment := AssessHostCheck(h, candidate)
	if !assessment.Applicable {
		return nil
	}
	var passed []string
	for _, command := range h.Plan.Commands {
		if !slices.Contains(assessment.Rerun, command.Criterion) && !slices.Contains(passed, command.Criterion) {
			passed = append(passed, command.Criterion)
		}
	}
	return passed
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

func HostCheckResumeGuidance(h ports.HostCheckHandoff) ports.HostCheckGuidance {
	g := ports.HostCheckGuidance{
		State: h.State, Phase: "waiting_host", Owner: ports.ProcessCheck, Environment: ports.ObservationUnknown,
		Missing: []string{"authorized host receipt"}, Next: "Have the authorized checker return the frozen command results.",
	}
	if h.Open == nil || h.Plan == nil {
		return g
	}
	g.Open, g.OriginRun, g.WorkerProbe = h.Open.ID, h.Open.RunID, &h.Plan.WorkerProbe
	g.Progress, g.ProgressAt = "handoff_opened", h.LastEventAt
	if h.LastEvent == "host_check_handoff_placed" {
		g.Progress = "host_placement_recorded"
	}
	if probe := h.Plan.HostProbe; probe != nil {
		g.Environment = probe.State
	}
	switch h.State {
	case ports.HostHandoffPending:
		if g.Environment != ports.ObservationWitnessed {
			g.Missing = append(g.Missing, "successful host loopback probe")
			g.Next = "Verify loopback bind and connect on an authorized host, then retry the check handoff."
		}
	case ports.HostHandoffClaimed:
		if len(h.Leases) == 0 {
			return g
		}
		lease := h.Leases[len(h.Leases)-1]
		g.Phase, g.Assignee, g.Environment = "host_check_claimed", &lease.Executor.Node, lease.Claim.Probe.State
		g.LeaseUntil = &lease.ExpiresAt
		g.Progress, g.Next = "host_claim_recorded", "Wait for the checker holding the lease to record the result."
		if h.ProcessRecorded {
			g.Phase = "host_check_running"
		}
	case ports.HostHandoffExpired:
		g.Progress, g.Environment = "host_claim_recorded", ports.ObservationUnknown
		g.Missing = []string{"prior execution reconciliation", "authorized host receipt"}
		g.Next = "Reconcile the expired execution before the checker claims the plan again."
	}
	if receipt := h.Receipt; receipt != nil {
		g.Receipt, g.HostNode, g.HostResult = receipt.Event.ID, &receipt.Executor.Node, "passed"
		for i, result := range receipt.Report.Commands {
			if result.Result == ports.HostCheckPassed {
				continue
			}
			if i < len(h.Plan.Commands) && !slices.Contains(g.Failed, h.Plan.Commands[i].Criterion) {
				g.Failed = append(g.Failed, h.Plan.Commands[i].Criterion)
			}
			switch {
			case result.Result == ports.HostCheckFailed && result.ExitCode != nil && *result.ExitCode >= 0:
				g.HostResult = "failed"
			case g.HostResult != "failed":
				g.HostResult = "incomplete"
			}
		}
		g.Phase, g.Owner, g.Progress = "importing_host_receipt", ports.ProcessExecutor, "host_receipt_recorded"
		g.Missing, g.Next = []string{"verified task input"}, "Verify and import the receipt at the original execution authority."
	}
	if h.Input != nil {
		g.Input, g.Progress = &h.Input.Revision, "receipt_input_recorded"
		g.Phase = "worker_reconciliation"
		g.Missing, g.Next = []string{"original worker reconciliation"}, "Continue the original worker with the imported receipt."
	}
	expected := h.Plan.InputRevision
	if h.Input != nil {
		expected = h.Input.Revision
	}
	if h.StoredInput != nil && *h.StoredInput != expected && h.Continuation == nil {
		g.Phase, g.Owner, g.Assignee, g.LeaseUntil = "refresh_host_plan", ports.ProcessWorker, nil, nil
		g.Missing = []string{"host checks for the updated input revision"}
		g.Next = "Refresh the check plan for the current input; use explicit resume to reopen the worker when needed."
	}
	if h.Continuation != nil {
		g.Run, g.Checks, g.Owner = &h.Continuation.Run, h.Continuation.Assessment, ports.ProcessWorker
		g.Progress = "worker_continuation_prepared"
		g.Next = "Have the original worker reconcile the host receipt against the current candidate."
	}
	if h.State == ports.HostHandoffInactive {
		g.Phase, g.Owner, g.Missing, g.Next = "", "", nil, ""
	}
	return g
}

// HostCheckTaskGuidance applies the task's current run and outcome to the saved
// handoff. A historical handoff cannot take responsibility from a newer run.
func HostCheckTaskGuidance(h ports.HostCheckHandoff, row ports.TaskRecord, run *ports.RunID) *ports.HostCheckGuidance {
	if h.Open == nil {
		return nil
	}
	g := HostCheckResumeGuidance(h)
	if row.Stop || row.Summary.ForegroundClosure != nil || !g.BindsRun(run) {
		g.Phase, g.Owner, g.Assignee, g.LeaseUntil, g.Missing, g.Next = "", "", nil, nil, nil, ""
		return &g
	}
	if product := row.Product; product != nil && g.Run != nil && g.Input != nil && product.InputRevision != nil {
		g.Covered = (product.Run.RunID == *g.Run || product.ProducingRun == *g.Run) && *product.InputRevision >= *g.Input
	}
	switch {
	case row.Summary.State == "completed" || row.Summary.State == "waiting_input" || row.Summary.State == "awaiting_acceptance":
		g.Phase, g.Owner, g.Missing, g.Next = "", "", nil, ""
	case g.Run != nil && row.Summary.State == "blocked" && row.Summary.Blocker != nil:
		switch *row.Summary.Blocker {
		case "CHECKS_FAILED":
			if g.HostResult == "incomplete" {
				g.Phase, g.Owner, g.Progress, g.ProgressAt = "check_diagnosis", ports.ProcessCheck, "continuation_checks_failed", &row.Summary.Updated
				g.Missing = []string{"conclusive check diagnostics"}
				g.Next = "Inspect the continuation check diagnostics to resolve the failed or incomplete command."
				break
			}
			g.Phase, g.Progress, g.ProgressAt = "product_repair", "continuation_checks_failed", &row.Summary.Updated
			g.Missing = []string{"passing results for the failed criteria"}
			g.Next = "Inspect the failing criteria, repair the candidate, and rerun the required checks."
		case ports.ErrVerificationEnvironment:
			g.Phase, g.Owner, g.Progress, g.ProgressAt = "host_environment", ports.ProcessCheck, "continuation_checks_blocked", &row.Summary.Updated
			g.Missing = []string{"usable host check environment"}
			g.Next = "Restore the host prerequisites and recheck the candidate."
		default:
			g.Phase, g.Owner, g.Missing, g.Next = "", "", nil, ""
		}
	}
	return &g
}

// SetHostContinuationStage uses a stage already bound to the current run.
func SetHostContinuationStage(g *ports.HostCheckGuidance, stage string) {
	if g == nil || g.Phase != "worker_reconciliation" || g.Run == nil {
		return
	}
	switch stage {
	case "verify":
		g.Phase, g.Owner = "continuation_host_checks", ports.ProcessCheck
		g.Missing, g.Next = []string{"continuation check results"}, "Wait for acceptance results for the candidate being reconciled."
	case "review":
		g.Phase, g.Owner = "continuation_review", ports.ProcessReviewer
		g.Missing, g.Next = []string{"continuation review result"}, "Wait for the reviewer to record a verdict."
	}
}

func ExplainHostCheck(h ports.HostCheckHandoff) *ports.HostCheckProgress {
	if h.Open == nil || h.Plan == nil {
		return nil
	}
	out := &ports.HostCheckProgress{State: h.State, Open: *h.Open, Executor: h.Plan.Execute.Executor,
		WorkerProbe: h.Plan.WorkerProbe, HostProbe: h.Plan.HostProbe}
	if n := len(h.Leases); n > 0 {
		out.HostProbe = &h.Leases[n-1].Claim.Probe
	}
	if h.Receipt != nil {
		out.Receipt = &h.Receipt.Event
	}
	switch h.State {
	case ports.HostHandoffPending:
		out.Missing, out.NextStep = "host_check_receipt", "Wait for the authorized host to execute the frozen checks."
		if out.HostProbe == nil || out.HostProbe.State != ports.ObservationWitnessed {
			out.Missing, out.NextStep = "host_loopback_probe", "Verify loopback bind and connect on the authorized execution host."
		}
	case ports.HostHandoffClaimed:
		out.Missing, out.NextStep = "host_check_receipt", "Wait for the check host to record the result."
	case ports.HostHandoffExpired:
		out.Missing, out.NextStep = "prior_execution_resolution", "Reconcile the prior check process and lease before retrying."
	case ports.HostHandoffReceived:
		out.Missing, out.NextStep = "receipt_import", "Import the retained receipt into the original task."
	case ports.HostHandoffImported:
		out.Missing, out.NextStep = "worker_continuation", "Prepare the original worker continuation with the imported receipt."
	}
	if h.StoredInput != nil && (h.State == ports.HostHandoffReceived && *h.StoredInput != h.Plan.InputRevision ||
		h.State == ports.HostHandoffImported && h.Input != nil && *h.StoredInput != h.Input.Revision) {
		out.Missing, out.NextStep = "input_revision_match", "Reconcile the changed input with the retained check receipt."
	}
	return out
}

// ValidateMarkedHostChecks checks the runtime's automatic delegation policy.
// Manual handoff callers have a separate plan validation contract.
func ValidateMarkedHostChecks(p ports.HostCheckPlan, spec ports.FrozenSpec) error {
	i := 0
	for _, criterion := range spec.Contract.Acceptance {
		if criterion.Kind != ports.CommandCriterion || !criterion.RequiresLoopback {
			continue
		}
		for _, argv := range criterion.Checks {
			if i >= len(p.Commands) || p.Commands[i].Criterion != criterion.ID || !slices.Equal(p.Commands[i].Argv, argv) {
				return contract.Error(ports.ErrInvalidEvidence, nil)
			}
			i++
		}
	}
	if i == 0 || i != len(p.Commands) {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	return nil
}
