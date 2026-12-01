package host

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

func NotificationSchema(ctx context.Context, layout Layout, mode ports.NotificationSchemaMode) (int, error) {
	return sqlite.MigrateLocal(ctx, layout.TasksDB, mode)
}

func (s *Services) NotificationPolicy(ctx context.Context, repo string) (map[string]any, error) {
	cfg, err := readSettings(s.Layout)
	if err != nil {
		return nil, err
	}
	muted := cfg.MutedRepos
	if muted == nil {
		muted = []json.RawMessage{}
	}
	policy := cfg.noticePolicy()
	out := map[string]any{"notifications_enabled": policy.Enabled,
		"progress_notification_interval_minutes": int64(policy.ProgressInterval / time.Minute),
		"muted_repos":                            muted, "repo": nil, "repo_muted": nil}
	if repo != "" {
		c := contract.Codec{Exec: platform.Executor{}, ATOHome: s.Layout.Home}
		r, err := c.ResolveRepository(ctx, repo)
		if err != nil {
			return nil, err
		}
		out["repo"], out["repo_muted"] = r.Root, cfg.muted(r.Root)
	}
	return out, nil
}

func (s *Services) SystemStatus(ctx context.Context, caller ports.Caller) (map[string]any, error) {
	report, err := s.Queries.RuntimeStatus(ctx, caller)
	if err != nil {
		return nil, err
	}
	counts, err := s.Local.NotificationCounts(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"schema_version": 2, "version": Version, "state_dir": s.Layout.StateRoot,
		"runtime": report, "observer": report.Observer, "notifications": counts}, nil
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
	result, err := exec.Run(ctx, ports.ExecRequest{Role: ports.ProcessCheck, Directory: cwd,
		NewSession: true, Env: []string{"PATH=/usr/bin:/bin", "LC_ALL=C"},
		Argv: []string{"/usr/bin/git", "rev-parse", "--show-prefix"}}, ports.ExecHooks{})
	if err != nil {
		return empty, err
	}
	if result.Code != platform.OK || string(result.Stdout) != "\n" {
		return empty, contract.Error(ports.ErrUsage, nil)
	}
	tester := platform.GuestTester{ATOHome: layout.Home, Settings: cfg.Guest, Exec: exec}
	return tester.RunGuestTest(ctx, ports.GuestTestRequest{Worktree: filepath.Clean(cwd), Argv: argv}, ports.ExecHooks{})
}
