package contract

import (
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// PreflightInput supplies normalized spec context and read-only host/node
// diagnostic observations to build a unified pre-dispatch preflight summary.
type PreflightInput struct {
	Target           ports.PreflightTarget
	Specs            []ports.FrozenSpec
	VerificationOnly bool // Specs represent a DAG's final checks. Children still run workers.
	Children         []ports.ChildDefinition
	Capabilities     ports.DoctorReport
	RepoAccess       *ports.WorkerDiagnosticFact
	Baseline         *ports.WorkerDiagnosticFact
	WorktreeStorage  *ports.WorkerDiagnosticFact
	ToolFacts        map[string]ports.WorkerDiagnosticFact
	SnapshotCurrent  bool
	SnapshotReady    bool
}

var recognizableCheckBinaries = map[string]bool{
	"bash": true, "bun": true, "cargo": true, "dash": true, "deno": true,
	"docker": true, "git": true, "go": true, "jq": true, "make": true,
	"node": true, "nodejs": true, "npm": true, "npx": true, "perl": true,
	"pnpm": true, "pytest": true, "python": true, "python3": true,
	"rg": true, "ruby": true, "rustc": true, "sh": true, "uv": true,
	"yarn": true, "zsh": true,
}

// RecognizableCheckTools extracts sorted, deduplicated command binaries from
// acceptance check argv lists when the binary can be reliably identified
// without executing any command.
func RecognizableCheckTools(criteria []ports.Criterion) []string {
	seen := map[string]bool{}
	var out []string
	for _, criterion := range criteria {
		for _, argv := range criterion.Checks {
			if len(argv) == 0 {
				continue
			}
			cmd := strings.TrimSpace(argv[0])
			if cmd == "" || strings.HasPrefix(cmd, "./") || strings.HasPrefix(cmd, "../") || strings.Contains(cmd, "/") {
				continue
			}
			base := path.Base(cmd)
			if !recognizableCheckBinaries[base] || seen[base] {
				continue
			}
			seen[base] = true
			out = append(out, base)
		}
	}
	slices.Sort(out)
	return out
}

// PreflightFactAt evaluates a diagnostic fact at now while also marking facts
// expired when the underlying node snapshot is stale (!snapshotCurrent).
func PreflightFactAt(f ports.WorkerDiagnosticFact, now time.Time, snapshotCurrent bool) ports.WorkerDiagnosticFact {
	f = WorkerFactAt(f, now)
	if !snapshotCurrent && f.ObservedAt != nil {
		f.State, f.NextStep = ports.WorkerExpired, "inspect_evidence"
	}
	return f
}

// BuildPreflightSummary aggregates worker, reviewer, repository, storage, and
// check-tool facts for a single execution target using only read-only evidence.
func BuildPreflightSummary(in PreflightInput, now time.Time) ports.PreflightSummary {
	out := ports.PreflightSummary{Target: in.Target}
	workers := PublicWorkerDiagnostics(in.Capabilities.WorkerDiagnostics)
	receipts := sanitizePreflightReceipts(in.Capabilities.WorkerReceipts, now, in.SnapshotCurrent && in.SnapshotReady)

	type workerKey struct {
		provider ports.ProviderKind
		protocol string
		sandbox  ports.SandboxMode
	}
	sandboxFacts := map[workerKey]ports.WorkerDiagnosticFact{}

	type reviewerKey struct {
		member   string
		provider ports.ProviderKind
	}
	seenReviewers := map[reviewerKey]bool{}

	workerSandbox := func(spec ports.FrozenSpec) ports.WorkerDiagnosticFact {
		eff := EffectiveWorker(spec.Contract)
		proto := WorkerProtocol(eff.Kind, eff.Transport)
		if proto == "" {
			if cap, ok := WorkerCapabilityFor(eff.Kind, eff.Transport); ok {
				proto = string(cap.Protocol)
			}
		}
		wk := workerKey{provider: eff.Kind, protocol: proto, sandbox: spec.Contract.Sandbox.Mode}
		sandbox, seen := sandboxFacts[wk]
		if eff.Kind == "" {
			sandbox = WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_sandbox")
		} else if !seen {
			check := buildWorkerPreflightCheck(eff, proto, wk.sandbox, workers, receipts, now, in.SnapshotCurrent && in.SnapshotReady)
			out.Workers = append(out.Workers, check)
			sandbox = check.Sandbox
			sandboxFacts[wk] = sandbox
		}
		return sandbox
	}

	var allCriteria []ports.Criterion
	addSpec := func(spec ports.FrozenSpec, childKey string) {
		allCriteria = append(allCriteria, spec.Contract.Acceptance...)
		var row ports.PreflightExecutionBoundary
		if in.VerificationOnly && childKey == "" {
			row = ports.PreflightExecutionBoundary{
				VerificationOnly: true,
				WriteScope:       "verification_only",
				WorkerSandbox:    WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "none"),
				HostChecks:       preflightHostChecks(spec.Contract.Acceptance),
			}
		} else {
			row = preflightExecutionBoundary(spec, childKey, workerSandbox(spec))
		}
		out.ExecutionBoundaries = append(out.ExecutionBoundaries, row)
		if spec.Reviewer != nil {
			if len(spec.Reviewer.Members) == 0 {
				rk := reviewerKey{provider: spec.Reviewer.Agent.Kind}
				if rk.provider != "" && !seenReviewers[rk] {
					seenReviewers[rk] = true
					out.Reviewers = append(out.Reviewers, buildReviewerPreflightCheck("", spec.Reviewer.Agent, in.Capabilities.Diagnostics, receipts, now, in.SnapshotCurrent))
				}
			} else {
				for _, member := range spec.Reviewer.Members {
					rk := reviewerKey{member: member.ID, provider: member.Agent.Kind}
					if rk.provider != "" && !seenReviewers[rk] {
						seenReviewers[rk] = true
						out.Reviewers = append(out.Reviewers, buildReviewerPreflightCheck(member.ID, member.Agent, in.Capabilities.Diagnostics, receipts, now, in.SnapshotCurrent))
					}
				}
			}
		}
	}

	for _, spec := range in.Specs {
		addSpec(spec, "")
	}
	for _, child := range in.Children {
		addSpec(child.Spec, child.Name)
	}
	out.Repository = buildRepositoryPreflightCheck(in, allCriteria, now)
	return out
}

// AttachPreflightPreview embeds a unified preflight summary into an existing
// validation preview JSON document without altering existing fields.
func AttachPreflightPreview(preview ports.JSONDocument, summary ports.PreflightSummary) (ports.JSONDocument, error) {
	doc, err := parseObject(preview, ports.ErrStateCorrupt)
	if err != nil {
		return nil, err
	}
	preflight := object{}
	if scopes, ok := doc["scope_comparisons"]; ok {
		preflight["scope_comparisons"] = scopes
	}
	doc["preflight"] = preflight
	raw, err := marshalPreflightSummary(doc, summary)
	if err != nil {
		return nil, err
	}
	generic, err := parseObject(raw, ports.ErrStateCorrupt)
	if err != nil {
		return nil, err
	}
	maps.Copy(preflight, generic)
	return Encode(doc)
}

func sanitizePreflightReceipts(in []ports.WorkerDiagnosticReceipt, now time.Time, current bool) []ports.WorkerDiagnosticReceipt {
	var out []ports.WorkerDiagnosticReceipt
	for _, r := range in[:min(len(in), ports.WorkerReceiptLimit)] {
		clean, ok := PublicWorkerReceipt(r)
		if !ok {
			continue
		}
		clean.Fact = PreflightFactAt(clean.Fact, now, current)
		out = append(out, clean)
	}
	return out
}

func buildWorkerPreflightCheck(
	agent ports.AgentSelection,
	protocol string,
	sandboxMode ports.SandboxMode,
	diagnostics []ports.WorkerDiagnostic,
	receipts []ports.WorkerDiagnosticReceipt,
	now time.Time,
	snapshotCurrent bool,
) ports.PreflightAgentCheck {
	check := ports.PreflightAgentCheck{
		Role:         ports.ProcessWorker,
		Provider:     agent.Kind,
		Protocol:     protocol,
		SandboxMode:  sandboxMode,
		Selection:    "unknown",
		Installation: WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_installation"),
		Preflight:    WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "inspect_probe"),
		Sandbox:      WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_sandbox"),
		CLILogin:     WorkerFact(ports.WorkerUnknown, "", time.Time{}, "verify_cli_login"),
		Model:        WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "verify_model"),
		Quota:        WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_quota"),
	}
	if agent.Kind == ports.ProviderDSH {
		check.CLILogin = WorkerFact(ports.WorkerUnsupported, "", time.Time{}, "none")
	}

	for _, d := range diagnostics {
		if d.Provider != agent.Kind || (protocol != "" && d.Protocol != protocol) {
			continue
		}
		check.Protocol = d.Protocol
		check.Selection = d.Selection
		check.SelectionReason = d.SelectionReason
		check.SelectedVersion = d.SelectedVersion
		check.Installation = PreflightFactAt(d.Installation, now, snapshotCurrent)
		check.Preflight = PreflightFactAt(d.Preflight, now, snapshotCurrent)
		check.CLILogin = PreflightFactAt(d.CLILogin, now, snapshotCurrent)
		check.Model = PreflightFactAt(d.Model, now, snapshotCurrent)
		check.Quota = PreflightFactAt(d.Quota, now, snapshotCurrent)
		if sandboxMode != "" {
			for _, sb := range d.Sandbox {
				if sb.Mode == sandboxMode {
					check.Sandbox = PreflightFactAt(sb.Fact, now, snapshotCurrent)
					break
				}
			}
		}
		break
	}
	if agent.Model != nil && *agent.Model != "" && check.Model.State == ports.WorkerNotChecked && check.Model.Source == "" {
		check.Model = WorkerFact(ports.WorkerNotChecked, ports.WorkerConfigSource, now, "verify_model")
	}
	applyReceiptsToAgentCheck(&check, receipts)
	return check
}

func buildReviewerPreflightCheck(
	member string,
	agent ports.AgentSelection,
	diagnostics []ports.CapabilityDiagnostic,
	receipts []ports.WorkerDiagnosticReceipt,
	now time.Time,
	snapshotCurrent bool,
) ports.PreflightAgentCheck {
	check := ports.PreflightAgentCheck{
		Role:         ports.ProcessReviewer,
		Member:       member,
		Provider:     agent.Kind,
		Protocol:     reviewerProtocolFor(agent.Kind),
		SandboxMode:  ports.SandboxReadOnly,
		Selection:    "unknown",
		Installation: WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_installation"),
		Preflight:    WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "inspect_probe"),
		Sandbox:      WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_sandbox"),
		CLILogin:     WorkerFact(ports.WorkerUnknown, "", time.Time{}, "verify_cli_login"),
		Model:        WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "verify_model"),
		Quota:        WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_quota"),
	}
	for _, d := range diagnostics {
		if d.Declaration.Role != ports.ProcessReviewer || d.Declaration.Provider != agent.Kind {
			continue
		}
		observed := now
		if d.At != nil && !d.At.IsZero() {
			observed = *d.At
		}
		if d.Declaration.Name == "reviewer" {
			if d.Declaration.Protocol != "" {
				check.Protocol = d.Declaration.Protocol
			}
			if d.Installed != nil {
				if *d.Installed {
					check.Selection = "unverified"
					check.Installation = PreflightFactAt(WorkerFact(ports.WorkerPassed, ports.WorkerDiscoverySource, observed, "none"), now, snapshotCurrent)
				} else {
					check.Selection = "unavailable"
					check.Installation = PreflightFactAt(WorkerFact(ports.WorkerFailedState, ports.WorkerDiscoverySource, observed, "check_installation"), now, snapshotCurrent)
				}
			}
			if d.Available != nil && !*d.Available && d.Installed != nil && *d.Installed {
				check.Sandbox = PreflightFactAt(WorkerFact(ports.WorkerFailedState, ports.WorkerSandboxSource, observed, "check_sandbox"), now, snapshotCurrent)
			}
			if d.Version != nil {
				check.SelectedVersion = ReportedWorkerVersion(d.Version)
			}
		} else if strings.HasSuffix(string(d.Declaration.Name), "."+string(ports.SandboxReadOnly)) && d.Available != nil {
			state, next := ports.WorkerFailedState, "check_sandbox"
			if *d.Available {
				state, next = ports.WorkerPassed, "none"
			}
			check.Sandbox = PreflightFactAt(WorkerFact(state, ports.WorkerSandboxSource, observed, next), now, snapshotCurrent)
		}
	}
	if agent.Model != nil && *agent.Model != "" {
		check.Model = WorkerFact(ports.WorkerNotChecked, ports.WorkerConfigSource, now, "verify_model")
	}
	applyReceiptsToAgentCheck(&check, receipts)
	return check
}

func reviewerProtocolFor(kind ports.ProviderKind) string {
	if p := WorkerProtocol(kind, ports.WorkerBatch); p != "" {
		return p
	}
	switch kind {
	case ports.ProviderAGY:
		return "headless_json"
	case ports.ProviderACPX:
		return "acp"
	default:
		return ""
	}
}

func applyReceiptsToAgentCheck(check *ports.PreflightAgentCheck, receipts []ports.WorkerDiagnosticReceipt) {
	for _, r := range receipts {
		if r.Provider != check.Provider {
			continue
		}
		if check.Protocol != "" && r.Protocol != "" && r.Protocol != check.Protocol {
			continue
		}
		if r.Kind != "cli_login" && r.Kind != "model" && r.Kind != "quota" {
			continue
		}
		check.FailureReceipts = append(check.FailureReceipts, ports.PreflightReceiptRef{
			Kind:    r.Kind,
			Fact:    r.Fact,
			TaskID:  r.Task,
			RunID:   r.Run,
			EventID: r.EventID,
		})
		if r.Fact.State == ports.WorkerFailedState {
			shouldReplace := func(cur ports.WorkerDiagnosticFact) bool {
				if cur.State != ports.WorkerFailedState {
					return true
				}
				if r.Fact.ObservedAt == nil {
					return cur.ObservedAt == nil
				}
				if cur.ObservedAt == nil {
					return true
				}
				return !r.Fact.ObservedAt.Before(*cur.ObservedAt)
			}
			switch r.Kind {
			case "cli_login":
				if shouldReplace(check.CLILogin) {
					check.CLILogin = r.Fact
				}
			case "model":
				if shouldReplace(check.Model) {
					check.Model = r.Fact
				}
			case "quota":
				if shouldReplace(check.Quota) {
					check.Quota = r.Fact
				}
			}
		}
	}
}

func buildRepositoryPreflightCheck(in PreflightInput, criteria []ports.Criterion, now time.Time) ports.PreflightRepositoryCheck {
	access := WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_repository")
	if in.RepoAccess != nil {
		access = PreflightFactAt(*in.RepoAccess, now, in.SnapshotCurrent)
	}
	baseline := WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_repository")
	if in.Baseline != nil {
		baseline = PreflightFactAt(*in.Baseline, now, in.SnapshotCurrent)
	}
	storage := WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_storage")
	if in.WorktreeStorage != nil {
		storage = PreflightFactAt(*in.WorktreeStorage, now, in.SnapshotCurrent)
	} else if in.Capabilities.WorktreeStorage != nil {
		storage = PreflightFactAt(*in.Capabilities.WorktreeStorage, now, in.SnapshotCurrent)
	}

	tools := RecognizableCheckTools(criteria)
	var deps []ports.PreflightToolDependency
	for _, tool := range tools {
		fact := WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_installation")
		if measured, ok := in.ToolFacts[tool]; ok {
			fact = PreflightFactAt(measured, now, in.SnapshotCurrent)
		}
		deps = append(deps, ports.PreflightToolDependency{Tool: tool, Fact: fact})
	}
	return ports.PreflightRepositoryCheck{
		Access:          access,
		Baseline:        baseline,
		WorktreeStorage: storage,
		CheckTools:      deps,
	}
}
