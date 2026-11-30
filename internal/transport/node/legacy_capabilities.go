package node

import (
	"runtime"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func legacyCapabilities(report ports.DoctorReport, observed *ports.RuntimeInstance) map[string]any {
	workers, reviewers := map[ports.ProviderKind]bool{}, map[ports.ProviderKind]bool{}
	installedWorkers, installedReviewers := map[ports.ProviderKind]bool{}, map[ports.ProviderKind]bool{}
	workerModes := map[ports.ProviderKind]map[string]any{}
	reviewerModes := map[ports.ProviderKind]map[string]any{}
	sandbox := false
	for _, d := range report.Diagnostics {
		fact := d.Declaration
		installed := d.Installed != nil && *d.Installed
		available := installed && d.Available == nil && fact.Provider == ports.ProviderCodex || d.Available != nil && *d.Available
		switch {
		case fact.Name == "worker":
			workers[fact.Provider] = workers[fact.Provider] || available
			installedWorkers[fact.Provider] = installedWorkers[fact.Provider] || installed
		case fact.Name == "reviewer":
			reviewers[fact.Provider] = reviewers[fact.Provider] || available
			installedReviewers[fact.Provider] = installedReviewers[fact.Provider] || installed
		case fact.Name == "outer_sandbox.read-only" || fact.Name == "outer_sandbox.workspace-write":
			sandbox = sandbox || available
		}
	}
	for provider, available := range workers {
		workerModes[provider] = map[string]any{"read-only": map[string]any{"available": available},
			"workspace-write": map[string]any{"available": available}}
	}
	for provider, available := range reviewers {
		reviewerModes[provider] = map[string]any{"read-only": map[string]any{"available": available}}
	}
	for _, d := range report.Diagnostics {
		var mode string
		switch d.Declaration.Name {
		case "outer_sandbox.read-only":
			mode = "read-only"
		case "outer_sandbox.workspace-write":
			mode = "workspace-write"
		}
		if mode == "" {
			continue
		}
		modes := workerModes[d.Declaration.Provider]
		if d.Declaration.Role == ports.ProcessReviewer {
			modes = reviewerModes[d.Declaration.Provider]
		}
		if modes != nil {
			modes[mode] = map[string]any{"available": d.Available != nil && *d.Available}
		}
	}
	var owner map[string]any
	if observed != nil {
		d := observed.Declaration
		owner = map[string]any{"execution_policy": d.Policy, "execution_deadline": nil, "role": d.Role, "version": d.Version,
			"schema_version": d.Schema, "handover_protocol": d.Handover, "capabilities": []string{"drain", "run_reconciliation", "stop_fencing"}}
	}
	machine := runtime.GOARCH
	switch machine {
	case "amd64":
		machine = "x86_64"
	case "arm64":
		if runtime.GOOS == "linux" {
			machine = "aarch64"
		}
	}
	return map[string]any{
		"protocol": ProtocolVersion, "platform": runtime.GOOS, "machine": machine, "runtime": owner,
		"workers": workers, "reviewers": reviewers, "providers_probed": false, "host_git_finalization": true,
		"sandbox_exec": sandbox, "cli_available": map[string]any{"workers": installedWorkers, "reviewers": installedReviewers},
		"adapter_modes": map[string]any{"workers": workerModes, "reviewers": reviewerModes},
		"task_input":    map[string]any{"delivery": "next_run", "live_steer": false, "runtime_acknowledgment": false},
		"codex_app_server": map[string]any{"declared": true, "installed": installedWorkers[ports.ProviderCodex],
			"protocol_preflight": "per_execution", "provider_verified": nil},
		"dsh_worker": map[string]any{"version": nil, "headless_version": nil, "base_version": nil, "node_version": nil,
			"protocol_compatible": nil, "default_model": nil, "models": []string{}},
		"parent_tasks": map[string]any{"schema_version": 1, "bundle_format": "ato-parent-task-bundle-v1",
			"max_bundle_bytes": 32 << 20, "chunk_bytes": 192 << 10, "explicit_placement": true, "final_verifier": true},
	}
}
