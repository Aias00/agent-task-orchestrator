package provider

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

func TeamAgentSupported(kind ports.ProviderKind, role ports.ProcessRole, protocol string) bool {
	for _, d := range declarations {
		if d.Provider == kind && d.Role == role && d.Protocol == protocol && d.Supported && (d.Name == "worker" || d.Name == "reviewer") {
			return true
		}
	}
	return false
}

func TeamCapabilityDeclared(kind ports.ProviderKind, role ports.ProcessRole, protocol string, name ports.CapabilityName) bool {
	if !TeamAgentSupported(kind, role, protocol) {
		return false
	}
	switch name {
	case "start", "stop":
		return true // Runtime owns launch and process-group stop for either role.
	case "resume":
		return role == ports.ProcessWorker // Runtime resumes from retained inputs/worktree.
	case "read_only_review":
		return role == ports.ProcessReviewer
	case "live_input":
		return kind == ports.ProviderCodex && role == ports.ProcessWorker && protocol == "app_server"
	}
	return false
}

// TeamCapabilities only reports an installed adapter on the specified role
// and protocol. Live input also requires a current observed delivery witness.
func TeamCapabilities(report ports.DoctorReport, agent ports.TeamAgentConfig) []ports.CapabilityName {
	ready := false
	for _, d := range report.Diagnostics {
		c := d.Declaration
		if c.Provider == agent.Provider && c.Role == agent.Role && c.Protocol == agent.Protocol && c.Supported &&
			(c.Name == "worker" || c.Name == "reviewer") && d.Installed != nil && *d.Installed && (d.Available == nil || *d.Available) {
			ready = true
			break
		}
	}
	capabilities := []ports.CapabilityName{}
	if !ready {
		return capabilities
	}
	for _, name := range []ports.CapabilityName{"start", "resume", "stop", "read_only_review", "live_input"} {
		if !TeamCapabilityDeclared(agent.Provider, agent.Role, agent.Protocol, name) {
			continue
		}
		if name == "live_input" {
			found := false
			for _, w := range report.Witnesses {
				d := w.Declaration
				if w.State == ports.ObservationWitnessed && d.Name == name && d.Provider == agent.Provider && d.Role == agent.Role && d.Protocol == agent.Protocol && d.Supported {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		capabilities = append(capabilities, name)
	}
	return capabilities
}
