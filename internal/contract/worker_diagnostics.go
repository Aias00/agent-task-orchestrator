package contract

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var workerVersion = regexp.MustCompile(`^(?:[0-9]+\.[0-9]+\.[0-9]+(?:-(?:alpha|beta|rc|dev|preview|nightly)(?:[.-][0-9]+)*)?|[0-9]{4}\.[0-9]{1,2}\.[0-9]{1,2}-[0-9a-fA-F]{6,16})$`)

// WorkerVersion admits version tokens without retaining vendor prose or build
// metadata. Keep receipt and executable version parsing on the same boundary.
func WorkerVersion(value string) string {
	value = strings.TrimPrefix(value, "v")
	if len(value) <= 48 && workerVersion.MatchString(value) {
		return value
	}
	return ""
}

// ReportedWorkerVersion extracts a version from bounded CLI version output.
func ReportedWorkerVersion(output *string) string {
	if output == nil || len(*output) > 512 || strings.ContainsAny(*output, "\r\n") {
		return ""
	}
	fields := strings.Fields(*output)
	switch len(fields) {
	case 1:
		return WorkerVersion(fields[0])
	case 2:
		switch fields[0] {
		case "codex-cli", "codex", "cursor-agent", "claude", "pi":
			return WorkerVersion(fields[1])
		}
	case 3:
		if fields[1] == "(Claude" && fields[2] == "Code)" {
			return WorkerVersion(fields[0])
		}
	}
	return ""
}

func WorkerProtocol(provider ports.ProviderKind, transport ports.WorkerTransport) string {
	protocol := string(transport)
	if provider == ports.ProviderDSH && transport == ports.WorkerBatch {
		protocol = "headless_ndjson"
	}
	if !KnownWorkerProtocol(provider, protocol) {
		return ""
	}
	return protocol
}

func KnownWorkerProtocol(provider ports.ProviderKind, protocol string) bool {
	switch provider {
	case ports.ProviderCodex:
		return protocol == "batch" || protocol == "app_server"
	case ports.ProviderClaude, ports.ProviderCursor, ports.ProviderPi:
		return protocol == "batch"
	case ports.ProviderDSH:
		return protocol == "headless_ndjson"
	default:
		return false
	}
}

func WorkerFact(state ports.WorkerDiagnosticState, source ports.WorkerEvidenceSource, at time.Time, next string) ports.WorkerDiagnosticFact {
	f := ports.WorkerDiagnosticFact{State: state, Source: source, NextStep: next}
	if !at.IsZero() {
		at = at.UTC()
		expires := at.Add(ports.WorkerDiagnosticTTL)
		f.ObservedAt, f.ExpiresAt = &at, &expires
	}
	return f
}

// PublicWorkerFact accepts only the known states, sources and action codes.
func PublicWorkerFact(f ports.WorkerDiagnosticFact) ports.WorkerDiagnosticFact {
	switch f.State {
	case ports.WorkerUnknown, ports.WorkerNotChecked, ports.WorkerUnsupported, ports.WorkerPassed, ports.WorkerFailedState:
	default:
		return ports.WorkerDiagnosticFact{State: ports.WorkerUnknown, NextStep: "inspect_evidence"}
	}
	switch f.Source {
	case ports.WorkerDiscoverySource, ports.WorkerPreflightSource, ports.WorkerSandboxSource, ports.WorkerConfigSource,
		ports.WorkerRepositorySource, ports.WorkerStorageSource, ports.WorkerFailureSource, ports.WorkerRuntimeSource:
		if f.ObservedAt != nil && !f.ObservedAt.IsZero() && f.ExpiresAt != nil &&
			f.ExpiresAt.After(*f.ObservedAt) && !f.ExpiresAt.After(f.ObservedAt.Add(ports.WorkerDiagnosticTTL)) {
			at, expires := f.ObservedAt.UTC(), f.ExpiresAt.UTC()
			f.ObservedAt, f.ExpiresAt = &at, &expires
		} else {
			return ports.WorkerDiagnosticFact{State: ports.WorkerUnknown, NextStep: "inspect_evidence"}
		}
	default:
		if f.State != ports.WorkerUnknown && f.State != ports.WorkerNotChecked && f.State != ports.WorkerUnsupported {
			return ports.WorkerDiagnosticFact{State: ports.WorkerUnknown, NextStep: "inspect_evidence"}
		}
		f.Source, f.ObservedAt, f.ExpiresAt = "", nil, nil
	}
	switch f.NextStep {
	case "none", "inspect_evidence", "check_installation", "check_override", "inspect_probe",
		"verify_cli_login", "verify_model", "check_quota", "check_sandbox", "check_repository", "check_storage":
	default:
		f.NextStep = "inspect_evidence"
	}
	return f
}

func WorkerFactAt(f ports.WorkerDiagnosticFact, now time.Time) ports.WorkerDiagnosticFact {
	f = PublicWorkerFact(f)
	if f.ObservedAt != nil && f.ObservedAt.After(now.Add(90*time.Second)) {
		return ports.WorkerDiagnosticFact{State: ports.WorkerUnknown, NextStep: "inspect_evidence"}
	}
	if f.ExpiresAt != nil && !now.Before(*f.ExpiresAt) {
		f.State, f.NextStep = ports.WorkerExpired, "inspect_evidence"
	}
	return f
}

func PublicWorkerDiagnostics(rows []ports.WorkerDiagnostic) []ports.WorkerDiagnostic {
	var out []ports.WorkerDiagnostic
	seen := map[struct {
		provider ports.ProviderKind
		protocol string
	}]bool{}
	for _, d := range rows {
		key := struct {
			provider ports.ProviderKind
			protocol string
		}{d.Provider, d.Protocol}
		if !KnownWorkerProtocol(d.Provider, d.Protocol) || seen[key] {
			continue
		}
		seen[key] = true
		switch d.Selection {
		case "selected", "unverified", "rejected", "unavailable":
		default:
			d.Selection = "unknown"
		}
		d.SelectionReason = workerSelectionReason(d.SelectionReason)
		switch d.VersionProbe {
		case "measured", "unknown", "login_required", "keychain_locked", "quota_limited":
		default:
			d.VersionProbe = ""
		}
		switch d.Management {
		case "available", "remote_disabled", "source_unconfigured", "source_invalid", "explicit_pin", "unsupported":
		default:
			d.Management = ""
		}
		available := d.AvailableVersions
		d.AvailableVersions = nil
		for _, version := range available[:min(len(available), 32)] {
			if ExactWorkerVersion(version) && !slices.Contains(d.AvailableVersions, version) {
				d.AvailableVersions = append(d.AvailableVersions, version)
			}
		}
		d.SelectedVersion, d.MeasuredVersion = WorkerVersion(d.SelectedVersion), WorkerVersion(d.MeasuredVersion)
		d.RequiredVersion, d.MinimumVersion = WorkerVersion(d.RequiredVersion), WorkerVersion(d.MinimumVersion)
		d.MinimumNode, d.MeasuredNode = WorkerVersion(d.MinimumNode), WorkerVersion(d.MeasuredNode)
		if d.SelectedVersion == "" || d.VersionSource != "layout" && d.VersionSource != "cli_version" {
			d.SelectedVersion, d.VersionSource = "", ""
		}
		candidates := d.Candidates
		d.CandidatesTruncated = d.CandidatesTruncated || len(candidates) > ports.WorkerCandidateLimit
		d.Candidates = nil
		for _, c := range candidates[:min(len(candidates), ports.WorkerCandidateLimit)] {
			switch c.Source {
			case "path", "configured", "environment_override", "legacy_override", "managed", "user_bin",
				"codex_current", "codex_releases", "cursor_versions", "claude_versions", "npm_prefix", "user_npm_bin":
			default:
				continue
			}
			switch c.State {
			case "selected", "eligible", "rejected", "unavailable":
			default:
				continue
			}
			c.Reason, c.LayoutVersion = workerSelectionReason(c.Reason), WorkerVersion(c.LayoutVersion)
			d.Candidates = append(d.Candidates, c)
		}
		d.Installation, d.Preflight = PublicWorkerFact(d.Installation), PublicWorkerFact(d.Preflight)
		d.CLILogin = unsampledWorkerFact(d.CLILogin, "verify_cli_login")
		d.Model = unsampledWorkerFact(d.Model, "verify_model")
		d.Quota = unsampledWorkerFact(d.Quota, "check_quota")
		modes := d.Sandbox
		d.Sandbox = nil
		for _, mode := range []ports.SandboxMode{ports.SandboxReadOnly, ports.SandboxWorkspaceWrite} {
			idx := slices.IndexFunc(modes, func(s ports.WorkerSandboxDiagnostic) bool { return s.Mode == mode })
			if idx >= 0 {
				d.Sandbox = append(d.Sandbox, ports.WorkerSandboxDiagnostic{Mode: mode, Fact: PublicWorkerFact(modes[idx].Fact)})
			}
		}
		out = append(out, d)
	}
	return out
}

func unsampledWorkerFact(f ports.WorkerDiagnosticFact, next string) ports.WorkerDiagnosticFact {
	f = PublicWorkerFact(f)
	switch {
	case f.Source == ports.WorkerConfigSource && f.State == ports.WorkerNotChecked:
		return f
	case f.Source == "" && (f.State == ports.WorkerUnknown || f.State == ports.WorkerNotChecked || f.State == ports.WorkerUnsupported):
		return f
	default:
		return WorkerFact(ports.WorkerUnknown, "", time.Time{}, next)
	}
}

func workerSelectionReason(reason string) string {
	switch reason {
	case "identity_and_protocol_match", "preflight_not_checked", "executable_unavailable", "access_denied",
		"standalone_component", "identity_mismatch", "protocol_mismatch", "probe_failed", "probe_timeout",
		"probe_stopped", "cleanup_blocked", "probe_budget", "configuration_missing", "configuration_invalid":
		return reason
	default:
		return "unknown"
	}
}

func PublicWorkerReceipt(r ports.WorkerDiagnosticReceipt) (ports.WorkerDiagnosticReceipt, bool) {
	if !KnownWorkerProtocol(r.Provider, r.Protocol) || r.EventID < 1 ||
		RequireID(string(r.Task), "task") != nil || RequireID(string(r.Run), "run") != nil {
		return ports.WorkerDiagnosticReceipt{}, false
	}
	r.Fact = PublicWorkerFact(r.Fact)
	switch r.Kind {
	case "cli_login", "model", "quota":
		if r.Fact.Source != ports.WorkerFailureSource || r.Fact.State != ports.WorkerFailedState {
			return ports.WorkerDiagnosticReceipt{}, false
		}
		r.MeasuredVersion = ""
	case "worker":
		if r.Fact.Source != ports.WorkerRuntimeSource || r.Fact.State != ports.WorkerPassed {
			return ports.WorkerDiagnosticReceipt{}, false
		}
		r.MeasuredVersion = WorkerVersion(r.MeasuredVersion)
	default:
		return ports.WorkerDiagnosticReceipt{}, false
	}
	return r, true
}
