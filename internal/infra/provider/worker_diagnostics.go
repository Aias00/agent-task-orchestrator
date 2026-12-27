package provider

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func workerDiagnostic(d ports.CapabilityDeclaration) ports.WorkerDiagnostic {
	login := contract.WorkerFact(ports.WorkerUnknown, "", time.Time{}, "verify_cli_login")
	if d.Provider == ports.ProviderDSH {
		login = contract.WorkerFact(ports.WorkerUnsupported, "", time.Time{}, "none")
	}
	row := ports.WorkerDiagnostic{Provider: d.Provider, Protocol: d.Protocol, Declared: d.Supported,
		CLILogin: login, Model: contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "verify_model"),
		Quota: contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_quota")}
	for _, mode := range []ports.SandboxMode{ports.SandboxReadOnly, ports.SandboxWorkspaceWrite} {
		row.Sandbox = append(row.Sandbox, ports.WorkerSandboxDiagnostic{
			Mode: mode, Fact: contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_sandbox")})
	}
	return row
}

func candidateSource(source string) string {
	switch source {
	case "Config.Executables":
		return "configured"
	case "PATH":
		return "path"
	case "managed CLI directory":
		return "managed"
	case "user bin":
		return "user_bin"
	case "Codex standalone current":
		return "codex_current"
	case "Codex standalone releases":
		return "codex_releases"
	case "Claude versions":
		return "claude_versions"
	case "Cursor versions":
		return "cursor_versions"
	case "npm prefix":
		return "npm_prefix"
	case "user npm bin":
		return "user_npm_bin"
	}
	if strings.HasPrefix(source, "CTASK_") {
		return "legacy_override"
	}
	return "environment_override"
}

func (a Adapter) recordWorkerCandidate(d *ports.WorkerDiagnostic, source, path, state, reason string) {
	if d == nil {
		return
	}
	c := ports.WorkerCandidate{Source: candidateSource(source), State: state, Reason: reason}
	c.LayoutVersion = a.workerLayoutVersion(d.Provider, path)
	if state == "selected" || state == "eligible" {
		d.Selection, d.SelectionReason = "selected", reason
		if state == "eligible" {
			d.Selection = "unverified"
		} else if c.LayoutVersion != "" {
			d.SelectedVersion, d.VersionSource = c.LayoutVersion, "layout"
		}
	} else if d.Selection == "unavailable" || d.SelectionReason == "access_denied" {
		d.Selection, d.SelectionReason = state, reason
	}
	if len(d.Candidates) < ports.WorkerCandidateLimit {
		d.Candidates = append(d.Candidates, c)
	} else {
		d.CandidatesTruncated = true
		if state == "selected" || state == "eligible" {
			d.Candidates[len(d.Candidates)-1] = c
		}
	}
}

func (a Adapter) workerLayoutVersion(kind ports.ProviderKind, path string) string {
	home := platform.EnvValue(a.environment(), "HOME")
	if !filepath.IsAbs(home) || path == "" {
		return ""
	}
	root, err := filepath.EvalSymlinks(home)
	if err != nil {
		return ""
	}
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return ""
	}
	var value string
	switch kind {
	case ports.ProviderCodex:
		version, prefix := strings.CutPrefix(relative, ".codex/packages/standalone/releases/")
		version, suffix := strings.CutSuffix(version, "/bin/codex")
		if prefix && suffix {
			value = codexReleaseVersion(version)
		}
	case ports.ProviderClaude:
		version, prefix := strings.CutPrefix(relative, ".local/share/claude/versions/")
		if prefix {
			value = version
		}
	case ports.ProviderCursor:
		version, prefix := strings.CutPrefix(relative, ".local/share/cursor-agent/versions/")
		version, suffix := strings.CutSuffix(version, "/cursor-agent")
		if prefix && suffix {
			value = version
		}
	}
	value = contract.WorkerVersion(value)
	if containsSecret([]byte(value), a.secrets()) {
		return ""
	}
	return value
}

func attachSelectionFacts(d *ports.WorkerDiagnostic, s workerSelection, probe bool, now time.Time) {
	install, next := ports.WorkerFailedState, "check_installation"
	switch {
	case d.SelectionReason == "standalone_component":
		next = "check_installation"
	case s.installed:
		install, next = ports.WorkerPassed, "none"
	case s.code == ports.ErrProviderProbeTimeout:
		install, next = ports.WorkerUnknown, "inspect_probe"
	case d.Pinned:
		next = "check_override"
	}
	d.Installation = contract.WorkerFact(install, ports.WorkerDiscoverySource, now, next)
	d.Preflight = contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "inspect_probe")
	if !probe || !s.installed || d.SelectionReason == "standalone_component" {
		return
	}
	state, next := ports.WorkerFailedState, "inspect_probe"
	if s.code == ok {
		state, next = ports.WorkerPassed, "none"
	} else if d.Pinned {
		next = "check_override"
	}
	d.Preflight = contract.WorkerFact(state, ports.WorkerPreflightSource, now, next)
}

func sandboxFact(diagnostic ports.CapabilityDiagnostic, now time.Time) ports.WorkerDiagnosticFact {
	state, next := ports.WorkerNotChecked, "check_sandbox"
	switch {
	case diagnostic.Available != nil && *diagnostic.Available:
		state, next = ports.WorkerPassed, "none"
	case !diagnostic.Declaration.Supported:
		state = ports.WorkerUnsupported
	case diagnostic.Available != nil:
		state = ports.WorkerFailedState
	}
	if diagnostic.At != nil {
		now = *diagnostic.At
	}
	return contract.WorkerFact(state, ports.WorkerSandboxSource, now, next)
}

func setWorkerSandbox(d *ports.WorkerDiagnostic, mode ports.SandboxMode, fact ports.WorkerDiagnosticFact) {
	for i := range d.Sandbox {
		if d.Sandbox[i].Mode == mode {
			d.Sandbox[i].Fact = fact
		}
	}
}

func (a Adapter) describeDSH(d *ports.WorkerDiagnostic, installed bool, now time.Time) {
	d.Pinned, d.RequiredVersion, d.MinimumNode = a.Config.DSH != nil, dshVersion, dshMinimumNode
	d.Selection, d.SelectionReason = "unavailable", "configuration_invalid"
	d.Preflight = contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "inspect_probe")
	if !d.Pinned {
		d.SelectionReason = "configuration_missing"
		d.Installation = contract.WorkerFact(ports.WorkerNotChecked, ports.WorkerConfigSource, now, "check_installation")
		return
	}
	state, candidate, next := ports.WorkerFailedState, "unavailable", "check_override"
	if installed {
		d.Selection, d.SelectionReason = "unverified", "preflight_not_checked"
		state, candidate, next = ports.WorkerPassed, "eligible", "none"
		d.Model = contract.WorkerFact(ports.WorkerNotChecked, ports.WorkerConfigSource, now, "verify_model")
	}
	d.Installation = contract.WorkerFact(state, ports.WorkerConfigSource, now, next)
	d.Candidates = []ports.WorkerCandidate{{Source: "configured", State: candidate, Reason: d.SelectionReason}}
}

func (a Adapter) describeDSHProbe(d *ports.WorkerDiagnostic, facts *ports.DSHCapabilityFacts, compatible bool, now time.Time) {
	d.MeasuredVersion, d.MeasuredNode = contract.ReportedWorkerVersion(facts.Version), contract.ReportedWorkerVersion(facts.NodeVersion)
	state, candidate, next := ports.WorkerFailedState, "rejected", "check_override"
	d.Selection, d.SelectionReason = "rejected", "protocol_mismatch"
	if compatible {
		state, candidate, next = ports.WorkerPassed, "selected", "none"
		d.Selection, d.SelectionReason = "selected", "identity_and_protocol_match"
		if d.MeasuredVersion != "" {
			d.SelectedVersion, d.VersionSource = d.MeasuredVersion, "cli_version"
		}
	}
	d.Preflight = contract.WorkerFact(state, ports.WorkerPreflightSource, now, next)
	d.Candidates[0].State, d.Candidates[0].Reason = candidate, d.SelectionReason
}
