package provider

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (a Adapter) dshPublicVersion(value string) *string {
	if !dshReportedVersion.MatchString(value) || containsSecret([]byte(value), a.secrets()) {
		return nil
	}
	return &value
}

// LegacyDSHCapabilities uses the same installation and sandbox checks as DSH
// dispatch. It never invokes the provider or modifies a host acceptance.
func (a Adapter) LegacyDSHCapabilities(ctx context.Context) (ports.DSHCapabilityFacts, error) {
	out := ports.DSHCapabilityFacts{Models: map[string]ports.DSHModelCapability{}, Modes: map[ports.SandboxMode]ports.DSHModeCapability{}}
	cfg, settingsErr := a.dshSettings("", "")
	out.Installed = settingsErr == nil
	var fingerprint ports.SHA256
	if out.Installed {
		for alias, model := range cfg.Models {
			if containsSecret([]byte(alias), a.secrets()) || containsSecret([]byte(model.Model), a.secrets()) {
				continue
			}
			out.Models[alias] = ports.DSHModelCapability{Provider: model.Provider, Model: model.Model}
		}
		if _, ok := out.Models[cfg.DefaultModel]; ok {
			out.DefaultModel = &cfg.DefaultModel
		}
		if a.Exec != nil {
			var err error
			fingerprint, err = a.dshFingerprint(ctx, cfg, ports.WorkerRequest{}, &out)
			compatible := err == nil && fingerprint != ""
			out.ProtocolCompatible = &compatible
		}
	}
	for _, mode := range []ports.SandboxMode{ports.SandboxReadOnly, ports.SandboxWorkspaceWrite} {
		fact := ports.DSHModeCapability{Backend: "none"}
		reason := "DSH worker is unconfigured or its installation is unavailable."
		if out.Installed {
			reason = "DSH local protocol version has not been observed."
			if a.Sandbox != nil {
				diagnostic, err := a.Sandbox.Diagnose(ctx, ports.SandboxRequest{
					Provider: ports.ProviderDSH, Role: ports.ProcessWorker, Policy: ports.SandboxPolicy{Mode: mode}})
				if err != nil {
					return out, err
				}
				fact.Backend = diagnostic.Declaration.Protocol
				fact.SandboxAvailable = diagnostic.Available != nil && *diagnostic.Available
			}
			switch {
			case out.ProtocolCompatible == nil:
			case !*out.ProtocolCompatible:
				reason = "DSH CLI/base/headless " + dshVersion + " and Node >=24.9.0 are required."
			case !fact.SandboxAvailable || a.Inspector == nil:
				reason = "DSH outer sandbox is unavailable."
			case a.dshCredential(cfg) == "":
				reason = "DSH provider credential reference is unavailable."
			case cfg.VerifiedModes[mode] != fingerprint:
				reason = "DSH " + string(mode) + " has no host acceptance for this installation fingerprint."
			default:
				reason = ""
			}
		}
		if reason != "" {
			fact.Reason = &reason
		}
		fact.Available = reason == ""
		out.Modes[mode] = fact
	}
	return out, ctx.Err()
}
