package presentation

import (
	"encoding/json"
	"regexp"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var agentVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-(?:alpha|beta|rc)(?:\.[0-9]+)?)?$`)

func publicRunEnvironment(run ports.RunID, environment *ports.RunEnvironment) ports.JSONDocument {
	if environment == nil {
		return nil
	}
	e := environment.Evidence
	if e.Version != 1 || e.RunID != run || !contract.ValidID(string(run), "run") {
		return nil
	}
	d := e.Declared
	policySHA := contract.RunEnvironmentPolicySHA(d)
	if e.PolicySHA256 != policySHA || d.WritableRoots < 0 ||
		!slices.Contains([]ports.ProviderKind{"", ports.ProviderCodex, ports.ProviderDSH, ports.ProviderCursor, ports.ProviderClaude, ports.ProviderPi}, d.Agent) ||
		!slices.Contains([]ports.WorkerTransport{"", ports.WorkerBatch, ports.WorkerAppServer}, d.Transport) ||
		!slices.Contains([]ports.SandboxMode{"", ports.SandboxReadOnly, ports.SandboxWorkspaceWrite}, d.Sandbox) {
		return nil
	}
	e.ObservedScope, e.Cleanup = "unknown", "unknown"
	if e.SamplingStatus != "not_sampled" {
		e.SamplingStatus = "unavailable"
	}
	e.CleanupGroups = make([]ports.ProcessCleanup, 0, len(environment.Evidence.CleanupGroups))
	groups := make(map[ports.EventID]bool)
	released := environment.Evidence.Cleanup == "released"
	for _, group := range environment.Evidence.CleanupGroups {
		if group.ProcessIdentityRef <= 0 || groups[group.ProcessIdentityRef] {
			return nil
		}
		groups[group.ProcessIdentityRef] = true
		if !slices.Contains([]string{"executor_cleanup", "stop_cleanup"}, group.Source) ||
			group.EvidenceRef <= group.ProcessIdentityRef ||
			!slices.Contains([]ports.ProcessDisposition{ports.ProcessExited, ports.ProcessAbsent, ports.ProcessOther, ports.ProcessUnknown}, group.Disposition) {
			group.Disposition, group.Source, group.EvidenceRef = ports.ProcessUnknown, "", 0
		}
		if group.Disposition != ports.ProcessAbsent && group.Disposition != ports.ProcessExited {
			released = false
		}
		if recovery := group.RecoveryObservation; recovery != nil &&
			(recovery.Source != "recovery_identity_check" || recovery.EvidenceRef <= group.ProcessIdentityRef ||
				recovery.Disposition != ports.ProcessAbsent && recovery.Disposition != ports.ProcessOther) {
			group.RecoveryObservation = nil
		}
		e.CleanupGroups = append(e.CleanupGroups, group)
	}
	if len(groups) > 0 {
		e.ObservedScope, e.SamplingStatus = "process", "sampled"
		if released {
			e.Cleanup = "released"
		}
	}
	e.Attempts = make([]ports.WorkerEnvironment, 0, len(environment.Evidence.Attempts))
	for _, attempt := range environment.Evidence.Attempts {
		if attempt.Attempt < 1 || !groups[attempt.ProcessIdentityRef] {
			continue
		}
		e.Attempts = append(e.Attempts, publicWorkerEnvironment(d, attempt))
	}
	raw, _ := json.Marshal(e)
	return raw
}

func publicWorkerEnvironment(policy ports.RunEnvironmentPolicy, attempt ports.WorkerEnvironment) ports.WorkerEnvironment {
	launch := &attempt.Launch
	if launch.Sandbox != policy.Sandbox {
		launch.Sandbox = ""
	}
	if launch.Platform != "darwin" && launch.Platform != "linux" {
		launch.Platform = "unknown"
	}
	switch launch.SandboxBackend {
	case "codex_native":
		if policy.Agent != ports.ProviderCodex {
			launch.SandboxBackend = ""
		}
	case "required_outer":
		if policy.Agent != ports.ProviderClaude && policy.Agent != ports.ProviderCursor && policy.Agent != ports.ProviderPi {
			launch.SandboxBackend = ""
		}
	case "seatbelt", "bubblewrap-apparmor":
		if policy.Agent != ports.ProviderDSH || launch.SandboxBackend == "seatbelt" && launch.Platform != "darwin" ||
			launch.SandboxBackend == "bubblewrap-apparmor" && launch.Platform != "linux" {
			launch.SandboxBackend = ""
		}
	default:
		launch.SandboxBackend = ""
	}
	if launch.LocalSocketPolicy != "local_proxy_allowlist" || launch.LocalSocketSource != "codex_launch_flags" ||
		launch.Platform != "darwin" || launch.SandboxBackend != "codex_native" || policy.Sandbox != ports.SandboxWorkspaceWrite ||
		policy.NetworkAccess != nil {
		launch.LocalSocketPolicy, launch.LocalSocketSource = "unsampled", ""
	}
	if !slices.Contains([]string{"configured", "not_configured", "disabled_by_launch", "not_applicable"}, launch.BasicMemory) {
		launch.BasicMemory = "unknown"
	}
	if policy.Agent != ports.ProviderDSH || launch.VersionSource != "dsh_installation_preflight" || !validAgentVersion(launch.AgentVersion) {
		launch.AgentVersion, launch.VersionSource = "", ""
	}
	if attempt.Witness == nil {
		attempt.WitnessRef = 0
		return attempt
	}
	witness := *attempt.Witness
	switch {
	case attempt.WitnessRef <= attempt.ProcessIdentityRef || witness.Sandbox == "" || witness.Sandbox != launch.Sandbox:
		attempt.Witness = nil
	case witness.Source == "codex_thread_start" && launch.SandboxBackend == "codex_native" && policy.Transport == ports.WorkerAppServer:
		if !validAgentVersion(witness.AgentVersion) {
			witness.AgentVersion = ""
		}
		attempt.Witness = &witness
	case witness.Source == "dsh_session_under_wrapper" && launch.SandboxBackend != "" && policy.Agent == ports.ProviderDSH:
		witness.AgentVersion = ""
		attempt.Witness = &witness
	default:
		attempt.Witness = nil
	}
	if attempt.Witness == nil {
		attempt.WitnessRef = 0
	}
	return attempt
}

func validAgentVersion(version string) bool {
	return len(version) <= 48 && agentVersion.MatchString(version)
}
