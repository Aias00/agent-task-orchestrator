package host

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (s *Services) NotificationPolicy(ctx context.Context, repo string) (map[string]any, error) {
	cfg, err := readSettings(s.Layout)
	if err != nil {
		return nil, err
	}
	out := notificationPolicyView(cfg)
	var repoMuted bool
	if repo != "" {
		c := contract.Codec{Exec: platform.Executor{}, ATOHome: s.Layout.Home}
		r, err := c.ResolveRepository(ctx, repo)
		if err != nil {
			return nil, err
		}
		repoMuted = cfg.muted(r.Root)
		out["repo"], out["repo_muted"] = r.Root, repoMuted
	}
	out["controller_wake"] = hostWakeDiagnostic(cfg, repoMuted)
	return out, nil
}

// TaskNotificationPolicy is a trusted local CLI operation against the task ledger.
func (s *Services) TaskNotificationPolicy(ctx context.Context, id ports.TaskID, set *bool) (map[string]any, error) {
	op := ports.OpStatus
	if set != nil {
		op = ports.OpResume
	}
	reader, err := s.localNotificationReader()
	if err != nil {
		return nil, err
	}
	task, err := reader.authorize(ctx, id, op)
	if err != nil {
		return nil, err
	}
	cfg, err := readSettings(s.Layout)
	if err != nil {
		return nil, err
	}
	policy := interface {
		TaskFailureMuted(context.Context, ports.TaskID) (bool, error)
		SetTaskFailureMuted(context.Context, ports.TaskID, bool) error
	}(s.Local)
	if s.Controller != nil {
		policy = s.Controller
	}
	repo := task.binding.Repository.Root
	repoMuted := cfg.muted(task.policyRepo.Root)
	out := notificationPolicyView(cfg)
	if task.binding.Kind != ports.StandaloneTask && (s.Controller != nil || task.binding.Repository.Alias != "") {
		// The frozen placement and mute entries can contain private paths
		// from several nodes. Project only the selected public alias.
		repo = string(task.binding.Repository.Alias)
		aliases := []string{}
		if repoMuted && repo != "" {
			aliases = append(aliases, repo)
		}
		out["muted_repos"] = aliases
	}
	out["repo"], out["repo_muted"], out["task_id"] = repo, repoMuted, id
	var muted bool
	if set != nil {
		muted = *set
		err = policy.SetTaskFailureMuted(ctx, id, muted)
	} else {
		// The workflow ledger owns every member before launch. Only legacy
		// local members can also have their own execution preference row.
		hasPreference := task.binding.Kind == ports.StandaloneTask
		if hasPreference || s.Controller == nil && task.binding.ParentID != nil {
			muted, err = policy.TaskFailureMuted(ctx, id)
			if err != nil && (hasPreference || !ports.Is(err, ports.ErrNotFound)) {
				return nil, err
			}
			hasPreference = err == nil
		}
		out["controller_wake"] = reader.taskControllerWake(ctx, task, hostWakeDiagnostic(cfg, repoMuted))
		if !hasPreference {
			return out, nil
		}
	}
	if err != nil {
		return nil, err
	}
	out["task_failure_muted"] = muted
	var reason any
	switch {
	case repoMuted:
		reason = "REPOSITORY_MUTED"
	case !cfg.noticePolicy().Enabled:
		reason = "NOTIFICATIONS_DISABLED"
	case muted:
		reason = ports.TaskFailureMuted
	}
	out["task_failure_mute_reason"] = reason
	return out, nil
}

func notificationPolicyView(cfg settings) map[string]any {
	muted := cfg.MutedRepos
	if muted == nil {
		muted = []json.RawMessage{}
	}
	policy := cfg.noticePolicy()
	return map[string]any{"notifications_enabled": policy.Enabled,
		"controller_wakeup":                       policy.ControllerWakeup,
		"notification_mode":                      policy.Mode,
		"notification_mode_source":               policy.ModeSource,
		"progress_notifications_enabled":         policy.ProgressEnabled(),
		"progress_notification_interval_minutes": int64(policy.ProgressInterval / time.Minute),
		"stall_notification_minutes":             int64(policy.StallInterval / time.Minute),
		"completion_notification_ttl_hours":      int64(policy.CompletionTTL / time.Hour),
		"muted_repos":                            muted, "repo": nil, "repo_muted": nil}
}

func (s *Services) SystemStatus(ctx context.Context, caller ports.Caller) (map[string]any, error) {
	report, err := s.Queries.RuntimeStatus(ctx, caller)
	if err != nil {
		return nil, err
	}
	readCounts := s.Local.NotificationCounts
	if s.Controller != nil {
		readCounts = s.Controller.NotificationCounts
	}
	counts, expired, err := readCounts(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"schema_version": 2, "version": Version, "state_dir": s.Layout.StateRoot,
		"runtime": report, "observer": report.Observer, "notifications": counts, "expired_completion_notifications": expired}, nil
}

func (s *Services) NotificationStats(ctx context.Context, caller ports.Caller, since, until, now time.Time) (sqlite.NotificationStats, error) {
	if caller != auth.LocalCaller() {
		return sqlite.NotificationStats{}, contract.Error(ports.ErrForbidden, nil)
	}
	if s.Local == nil || s.Queries == nil {
		return sqlite.NotificationStats{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := s.Queries.authorize(ctx, caller, ports.OpRuntimeStatus, nil, nil); err != nil {
		return sqlite.NotificationStats{}, err
	}
	return s.Local.NotificationStats(ctx, since, until, now)
}

func GuestTest(ctx context.Context, layout Layout, argv []string) (ports.ProcessResult, error) {
	var empty ports.ProcessResult
	cfg, err := readSettings(layout)
	if err != nil {
		return empty, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return empty, err
	}
	exec := platform.Executor{Inspector: platform.Inspector{}}
	tester := platform.GuestTester{ATOHome: layout.Home, Settings: cfg.Guest, Exec: exec}
	return tester.RunGuestTest(ctx, ports.GuestTestRequest{Worktree: filepath.Clean(cwd), Argv: argv}, ports.ExecHooks{})
}

// UpgradePreflight checks the candidate against the local ledgers before handover.
func UpgradePreflight(ctx context.Context, review *sqlite.UpgradeCloseout) (ports.RuntimeReport, error) {
	s, report, err := openRuntimeInventory(ctx)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	defer s.Close()
	// Embedded admissions are drained on the controller, not the node ledger.
	if s.Layout.Embedded() {
		instance, err := s.Local.ExecutionInstance(ctx)
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		if instance == "" {
			return ports.RuntimeReport{}, contract.Error(ports.ErrBindingChanged, nil)
		}
		db, _, err := s.Layout.localController(ports.NodeBinding{Instance: instance})
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		inventory, err := db.UpgradeInventory(ctx, instance, report.ActiveRuns)
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		report.Draining, report.Document = inventory.Draining, inventory.Document
	}
	if review != nil {
		if _, err := os.Stat(s.Layout.NodeJournalDB); !os.IsNotExist(err) {
			return ports.RuntimeReport{}, &ports.APIError{Code: ports.ErrUsage, Message: "Reviewed closeouts apply to standalone instances only."}
		}
		if err := s.Local.VerifyUpgradeCloseout(ctx, s.Requests, report, *review); err != nil {
			return ports.RuntimeReport{}, err
		}
	} else if len(report.Unresolved)+len(report.PendingCommands) > 0 {
		return ports.RuntimeReport{}, &ports.APIError{Code: ports.ErrBusy, Message: "Upgrade blocked by pending commands or unresolved effects. Inspect ato system runtime-status."}
	} else if err := s.Local.VerifyUpgradeRuns(ctx, report); err != nil {
		return ports.RuntimeReport{}, err
	}
	return report, nil
}
