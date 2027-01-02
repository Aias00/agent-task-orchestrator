package contract

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// The sandbox observation concerns the selected mode only. Even a current
// success says nothing about PostgreSQL IPC, loopback or a host check result.
func preflightExecutionBoundary(spec ports.FrozenSpec, childKey string, sandbox ports.WorkerDiagnosticFact) ports.PreflightExecutionBoundary {
	out := ports.PreflightExecutionBoundary{
		ChildKey:      childKey,
		SandboxMode:   spec.Contract.Sandbox.Mode,
		WorkerSandbox: sandbox,
		HostChecks:    preflightHostChecks(spec.Contract.Acceptance),
	}
	writes := spec.Contract.ExpectedWritePaths
	if writes == nil {
		out.WriteScope = "scope_unknown"
		if len(spec.Guardrails.ProtectedPaths) > 0 || spec.CheckFiles != nil && len(spec.CheckFiles.Files) > 0 {
			out.WriteNextStep = "declare_expected_write_paths"
		}
		return out
	}
	out.WriteScope = "no_declared_overlap"
	for _, write := range *writes {
		if hit := protectedWrite(spec, write); hit.ProtectedPath != "" {
			out.ProtectedWrites = append(out.ProtectedWrites, hit)
		}
	}
	if len(out.ProtectedWrites) > 0 {
		out.WriteScope = "protected_path_overlap"
		out.WriteNextStep = "narrow_writes_or_split_protected_work"
	}
	return out
}

// Prefer a definite hit to a containing directory. Frozen check files are
// individual entries, including those selected by the codec during admission.
func protectedWrite(spec ports.FrozenSpec, write string) ports.PreflightProtectedWrite {
	name, directory := strings.CutSuffix(write, "/")
	var possible string
	for _, protected := range spec.Guardrails.ProtectedPaths {
		if name == protected || strings.HasPrefix(name, protected+"/") {
			return ports.PreflightProtectedWrite{WritePath: write, ProtectedPath: protected}
		}
		if directory && possible == "" && strings.HasPrefix(protected, write) {
			possible = protected
		}
	}
	if spec.CheckFiles != nil {
		for _, file := range spec.CheckFiles.Files {
			if write == file.Path {
				return ports.PreflightProtectedWrite{WritePath: write, ProtectedPath: file.Path}
			}
			if directory && possible == "" && strings.HasPrefix(file.Path, write) {
				possible = file.Path
			}
		}
	}
	return ports.PreflightProtectedWrite{WritePath: write, ProtectedPath: possible, DirectoryOnly: possible != ""}
}

// Start with all path witnesses omitted. This measures the mandatory facts,
// actions and counts, including any single-site mirror of reviewer receipts.
func marshalPreflightSummary(preview object, summary ports.PreflightSummary) ([]byte, error) {
	type details struct {
		row    *ports.PreflightExecutionBoundary
		writes []ports.PreflightProtectedWrite
	}
	var pending []details
	omit := func(rows []ports.PreflightExecutionBoundary) []ports.PreflightExecutionBoundary {
		rows = slices.Clone(rows)
		for i := range rows {
			row := &rows[i]
			if len(row.ProtectedWrites) > 0 {
				pending = append(pending, details{row, row.ProtectedWrites})
				row.OmittedProtectedWrites += len(row.ProtectedWrites)
				row.ProtectedWrites = nil
			}
		}
		return rows
	}
	summary.ExecutionBoundaries = omit(summary.ExecutionBoundaries)
	summary.Sites = slices.Clone(summary.Sites)
	for i := range summary.Sites {
		summary.Sites[i].ExecutionBoundaries = omit(summary.Sites[i].ExecutionBoundaries)
	}

	required, err := json.Marshal(summary)
	if err != nil {
		return required, err
	}
	// Include the surrounding validation document and both copies of scope
	// comparisons. The two extra braces cover the comma joining the objects.
	envelope, err := json.Marshal(preview)
	if err != nil {
		return nil, err
	}
	available := MaxJSONBytes - len(envelope)
	if len(required) > available {
		// Compact only as much as the full envelope requires. Large
		// sibling scope comparisons may leave room for only the receipt
		// identity on repeated rows.
		repeated := repeatedReceiptFacts(&summary)
		for _, trim := range []func(*ports.WorkerDiagnosticFact){
			func(f *ports.WorkerDiagnosticFact) { f.ObservedAt, f.ExpiresAt = nil, nil },
			func(f *ports.WorkerDiagnosticFact) { f.Source = "" },
			func(f *ports.WorkerDiagnosticFact) { *f = ports.WorkerDiagnosticFact{} },
		} {
			for _, fact := range repeated {
				trim(fact)
			}
			required, err = json.Marshal(summary)
			if err != nil {
				return nil, err
			}
			if len(required) <= available {
				break
			}
		}
	}
	if len(pending) == 0 {
		return required, nil
	}
	const pathBudget = 1 << 20
	budget := min(pathBudget, available-len(required))
	perRow := budget/len(pending) - len(`,"protected_writes":[]`)
	if perRow <= 0 {
		return required, nil
	}
	for _, d := range pending {
		remaining := perRow
		for j, hit := range d.writes {
			encoded, err := json.Marshal(hit)
			if err != nil {
				return nil, err
			}
			remaining -= len(encoded) + 1 // include the array separator
			if remaining < 0 {
				break
			}
			d.row.ProtectedWrites = d.writes[:j+1]
			d.row.OmittedProtectedWrites--
		}
	}
	return json.Marshal(summary)
}

// Reviewers on one site can project the same authorized receipts hundreds
// of times. Keep the first copy intact in each list, including the single-site
// mirror. Only collect exact repeats, leaving the agent's own timed facts
// and each task/run/event binding intact.
func repeatedReceiptFacts(summary *ports.PreflightSummary) []*ports.WorkerDiagnosticFact {
	type key struct {
		provider          ports.ProviderKind
		protocol          string
		receipt           ports.PreflightReceiptRef
		observed, expires time.Time
	}
	var repeated []*ports.WorkerDiagnosticFact
	collect := func(agents []ports.PreflightAgentCheck) []ports.PreflightAgentCheck {
		agents = slices.Clone(agents)
		seen := make(map[key]bool)
		for i := range agents {
			refs := slices.Clone(agents[i].FailureReceipts)
			agents[i].FailureReceipts = refs
			for j, ref := range refs {
				if ref.Fact.ObservedAt == nil || ref.Fact.ExpiresAt == nil {
					continue
				}
				id := key{agents[i].Provider, agents[i].Protocol, ref, *ref.Fact.ObservedAt, *ref.Fact.ExpiresAt}
				id.receipt.Fact.ObservedAt, id.receipt.Fact.ExpiresAt = nil, nil
				if seen[id] {
					repeated = append(repeated, &refs[j].Fact)
				}
				seen[id] = true
			}
		}
		return agents
	}
	summary.Reviewers = collect(summary.Reviewers)
	for i := range summary.Sites {
		site := &summary.Sites[i]
		site.Reviewers = collect(site.Reviewers)
	}
	return repeated
}

func preflightHostChecks(criteria []ports.Criterion) ports.PreflightHostChecks {
	plan := ports.PreflightHostChecks{
		State:                 "missing",
		CandidateVerification: ports.WorkerNotChecked,
		NextStep:              "declare_command_checks_if_host_verification_needed",
	}
	for _, criterion := range criteria {
		if criterion.Kind != ports.CommandCriterion || len(criterion.Checks) == 0 {
			continue
		}
		plan.Criteria = append(plan.Criteria, criterion.ID)
		if criterion.RequiresLoopback {
			plan.RequiresLoopback = append(plan.RequiresLoopback, criterion.ID)
		}
		for _, argv := range criterion.Checks {
			if declaresPostgresIntegration(argv) {
				plan.PostgresIPC = append(plan.PostgresIPC, criterion.ID)
				break
			}
		}
	}
	if len(plan.Criteria) > 0 {
		plan.State, plan.Authority = "declared", "execution_host"
		plan.NextStep = "run_host_checks_and_verify_current_candidate_receipt"
		if len(plan.PostgresIPC) > 0 || len(plan.RequiresLoopback) > 0 {
			plan.NextStep = "continue_offline_and_require_candidate_bound_host_checks_for_ipc_or_loopback"
		}
	}
	return plan
}

// Only inspect explicit env assignments before the command. Shell bodies,
// descriptions and arbitrary arguments are opaque, including quoted examples.
func declaresPostgresIntegration(argv []string) bool {
	if len(argv) < 3 || argv[0] != "env" && argv[0] != "/usr/bin/env" {
		return false
	}
	args := argv[1:]
	if args[0] == "-i" || args[0] == "--ignore-environment" {
		args = args[1:]
	}
	if args[0] == "--" {
		args = args[1:]
	}
	enabled := false
	for _, arg := range args {
		key, value, assignment := strings.Cut(arg, "=")
		if key == "" || strings.HasPrefix(key, "-") {
			return false
		}
		if !assignment {
			return enabled
		}
		if key == "ATO_INTEGRATION_POSTGRES" {
			enabled = value == "1"
		}
	}
	return false
}
