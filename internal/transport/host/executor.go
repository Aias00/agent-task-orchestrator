package host

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
)

var Version = "2.13.0"

var probePath = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)

type settings struct {
	ActionPolicy      json.RawMessage `json:"action_policy"`
	actionPolicy      contract.ActionPolicy
	WorkerReleases    provider.WorkerReleaseConfig `json:"worker_versions"`
	WorktreeStorage   gitops.WorktreeStorage       `json:"worktree_storage"`
	Guest             *platform.GuestSettings      `json:"macos_test_guest"`
	NotificationMode  json.RawMessage              `json:"notification_mode"`
	ProgressMinutes   json.RawMessage              `json:"progress_notification_interval_minutes"`
	StallMinutes      json.RawMessage              `json:"stall_notification_minutes"`
	CompletionHours   json.RawMessage              `json:"completion_notification_ttl_hours"`
	SampleSeconds     int                          `json:"observer_sample_seconds"`
	Notifications     *bool                        `json:"notifications_enabled"`
	ControllerWakeup  bool                         `json:"controller_wakeup"`
	MutedRepos        []json.RawMessage            `json:"muted_repos"`
	QueueBin          string                       `json:"codex_queue_bin"`
	DSH               *provider.DSHConfig          `json:"dsh_worker"`
	ACPX              *provider.ACPXConfig         `json:"codex_acpx"`
	CodexDefaultModel json.RawMessage              `json:"codex_worker_default_model"`
	CodexDisabledMCP  json.RawMessage              `json:"codex_worker_disabled_mcp_servers"`
	CodexLocalSockets json.RawMessage              `json:"codex_worker_local_socket_dirs"`
}

func readSettings(layout Layout) (settings, error) {
	raw, err := os.ReadFile(filepath.Join(layout.StateRoot, "settings.json"))
	if os.IsNotExist(err) {
		return settings{}, nil
	}
	if err != nil {
		return settings{}, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	return decodeSettings(raw)
}

func decodeSettings(raw []byte) (settings, error) {
	var cfg settings
	if json.Unmarshal(raw, &cfg) != nil {
		return cfg, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	if cfg.ActionPolicy != nil {
		object, err := contract.ParseObject(raw, ports.ErrInvalidServerConfig)
		if err != nil || object["action_policy"] == nil {
			return cfg, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
		for key := range object {
			if key != "action_policy" && strings.EqualFold(key, "action_policy") {
				return cfg, contract.Error(ports.ErrInvalidServerConfig, nil)
			}
		}
		cfg.actionPolicy, err = contract.ParseActionPolicy(cfg.ActionPolicy)
		if err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

func ReadActionPolicy(layout Layout) (contract.ActionPolicy, error) {
	cfg, err := readSettings(layout)
	return cfg.actionPolicy, err
}

func (s settings) muted(root string) bool {
	target, err := filepath.EvalSymlinks(root)
	if err != nil {
		target = filepath.Clean(root)
	}
	for _, entry := range s.MutedRepos {
		var path string
		if json.Unmarshal(entry, &path) != nil {
			var obj struct {
				Repo string `json:"repo"`
			}
			if json.Unmarshal(entry, &obj) != nil {
				continue
			}
			path = obj.Repo
		}
		if path == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			resolved = filepath.Clean(path)
		}
		if resolved == target {
			return true
		}
	}
	return false
}

func privateHome(name, fallback string) string {
	if path := os.Getenv(name); path != "" {
		return path
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, fallback)
}

func disabledMCPNames(raw json.RawMessage) []string {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		var name string
		if json.Unmarshal(entry, &name) == nil && name != "" {
			names = append(names, name)
		}
	}
	return names
}

func providerAdapter(layout Layout, cfg settings) provider.Adapter {
	inspector := platform.Inspector{}
	exec := platform.Executor{Inspector: inspector}
	home, _ := os.UserHomeDir()
	codexHome := privateHome("CODEX_HOME", ".codex")
	var model string
	if json.Unmarshal(cfg.CodexDefaultModel, &model) != nil || !contract.ValidModel(model) {
		model = ""
	}
	var socketDirs []string
	if json.Unmarshal(cfg.CodexLocalSockets, &socketDirs) != nil {
		socketDirs = nil
	}
	return provider.Adapter{
		Exec: exec, Inspector: inspector,
		Sandbox: platform.Sandboxes{
			Exec: exec, Home: home, ATOState: layout.StateRoot,
			CodexHome: codexHome,
			PiState:   privateHome("PI_CODING_AGENT_DIR", ".pi/agent"),
		},
		Config: provider.Config{
			AgentProtocolVersion:     ports.AgentProtocolV2,
			WorkerReleaseRoot:        filepath.Join(layout.StateRoot, "worker-releases"),
			WorkerAdoptPins:          cfg.WorkerReleases.AdoptPins,
			ManagedBin:               filepath.Join(home, ".local/share/ctask-agent-clis/node_modules/.bin"),
			TransportCredentialNames: credentialNames(),
			DSH:                      cfg.DSH, ACPX: cfg.ACPX,
			CodexHome:         codexHome,
			CodexDefaultModel: model,
			CodexDisabledMCP:  disabledMCPNames(cfg.CodexDisabledMCP),
			CodexLocalSockets: socketDirs,
		},
	}
}

func credentialNames() []string {
	return append([]string{"ATO_SOURCES_FILE", "ATO_PG_DSN", "ATO_CONTROLLER_TOKEN", "ATO_NODE_TOKEN"}, strings.Fields(os.Getenv("ATO_TRANSPORT_CREDENTIAL_NAMES"))...)
}

func newExecutor(q *LocalQueries, adapter provider.Adapter) *runtime.Executor {
	store, layout, git := q.Store, q.Layout, q.Git
	if git != nil && git.LocalStorage != nil {
		adapter.Config.ManagedWorktreePath = git.LocalStorage.Contains
	}
	workers := make(map[ports.ProviderKind]ports.WorkerAdapter)
	for _, capability := range contract.WorkerCapabilities() {
		workers[capability.Provider] = adapter
	}
	reviewers := make(map[ports.ProviderKind]ports.ReviewAdapter)
	for _, kind := range []ports.ProviderKind{ports.ProviderCodex, ports.ProviderClaude, ports.ProviderAGY, ports.ProviderACPX} {
		reviewers[kind] = adapter
	}
	credentials := adapter.Config.TransportCredentialNames
	var secrets []string
	for _, name := range credentials {
		if value := os.Getenv(name); value != "" {
			secrets = append(secrets, value)
		}
	}
	redactionSecrets := provider.Secrets(os.Environ(), secrets)
	checks := verification.Checks{
		Exec: adapter.Exec, Tx: store, Tasks: store, Products: git, FullDiff: git.FullDiff,
		TransportCredentialNames: credentials, Handoffs: store,
	}
	probeCommand := ""
	if exe, err := os.Executable(); err == nil && probePath.MatchString(exe) {
		probeCommand = exe + " system check-worker-test-env loopback"
	}
	return &runtime.Executor{
		RecheckExecutionGrant: q.RecheckExecutionGrant,
		SuccessorMaterial:     q.SuccessorMaterial,
		HostBudget:            func() ports.BudgetAuthority { return q.executionLedger },
		Rows:                  store, Runs: store, Control: store, Material: store, Live: store, ACP: store, HostCheckHandoffs: store,
		Verify: store, Proof: store, Worktrees: git, Products: git, Publication: store, Checks: checks,
		Packages: verification.Packages{
			Git: git, Exec: adapter.Exec, ProtectedValues: secrets,
			Env:          provider.Environment(os.Environ(), credentials, secrets),
			PrivatePaths: []string{layout.StateRoot, privateHome("CODEX_HOME", ".codex")},
		},
		Version: Version, Inspector: adapter.Inspector, Locks: platform.Locks{}, Codec: contract.Codec{},
		Workers: workers, Reviewers: reviewers, RuntimeRoot: layout.RuntimeRoot, StateRoot: layout.StateRoot,
		HostCheckProbeCommand: probeCommand,
		HostCheckSites: func(_ context.Context, _ ports.TaskBinding, node ports.NodeBinding) ([]ports.HostCheckSite, error) {
			return []ports.HostCheckSite{verification.LocalCheckSite{Checks: checks,
				Identity: ports.HostCheckIdentity{Principal: "ato-check", Role: ports.ProcessCheck, Node: node}}}, nil
		},
		WorkerOptions: func(ctx context.Context, task ports.TaskRecord, agent ports.AgentSelection) ([]string, error) {
			if agent.Kind != ports.ProviderCodex || agent.Model != nil || adapter.Config.CodexDefaultModel != "" ||
				task.Origin.Kind != "codex" || task.Origin.SessionID == nil {
				return nil, nil
			}
			return codexSessionSelection(ctx, adapter.Config.CodexHome, *task.Origin.SessionID), nil
		},
		Redact: func(s string) string { return string(provider.Redact([]byte(s), redactionSecrets)) },
	}
}

// Doctor reports declarations and local installation diagnostics. Callers
// choose explicitly whether to request executable version probes.
func Doctor(ctx context.Context, layout Layout, versions bool) (ports.DoctorReport, error) {
	cfg, err := readSettings(layout)
	if err != nil {
		return ports.DoctorReport{}, err
	}
	return providerAdapter(layout, cfg).Diagnose(ctx, ports.DoctorRequest{ProbeVersions: versions})
}
