package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestExplicitControllerStorage(t *testing.T) {
	ctx := t.Context()
	raw := workflowControllerConfig(t)
	legacy := readWorkflowController(t, raw, true)
	if legacy.Store == nil || legacy.Authority != legacy.Store || legacy.Local != nil || legacy.Store.Pool.Stat().TotalConns() != 0 {
		t.Fatal("legacy DSN did not select the original lazy PostgreSQL store")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "control.db")
	raw["sqlite_path"] = db
	readWorkflowController(t, raw, false)
	delete(raw, "dsn_env")
	t.Setenv("ATO_CLUSTER_FIXTURE_DSN", "")
	raw["sqlite_path"] = "relative.db"
	readWorkflowController(t, raw, false)
	raw["sqlite_path"] = db
	config := filepath.Join(dir, "controller.json")
	write := func() {
		data, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(config, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	cfg, err := loadController(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.close()
	if cfg.Store != nil || cfg.Local == nil || cfg.Authority != cfg.Local || cfg.SQLitePath != db {
		t.Fatal("sqlite selection opened PostgreSQL")
	}
	if err = cfg.Local.Open(ctx); err == nil {
		t.Fatal("uninitialized controller opened")
	}
	if _, err = os.Stat(db); !os.IsNotExist(err) {
		t.Fatal("opening a missing authority created a database")
	}
	if _, err = cfg.Authority.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	service, scheduler, err := bootstrapController(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if service.Authority != cfg.Local || scheduler.Authority != cfg.Local || cfg.nodeBackend() != cfg.Local || cfg.ingress() == nil {
		t.Fatal("split controller authority")
	}
	if _, err = service.Authority.Health(ctx, ports.Caller{}); err != nil {
		t.Fatal(err)
	}
	schedulerLock, err := cfg.Local.LockRole(ctx, "scheduler")
	if err != nil {
		t.Fatal(err)
	}
	defer schedulerLock.Release()
	if competing, err := cfg.Local.LockRole(ctx, "scheduler"); err == nil {
		competing.Release()
		t.Fatal("second scheduler acquired the role")
	} else if contract.PublicError(err).Code != ports.ErrBusy {
		t.Fatal(err)
	}
	serveLock, err := cfg.Local.LockRole(ctx, "serve")
	if err != nil {
		t.Fatal(err)
	}
	defer serveLock.Release()
	// Even a credential-only change alters the persisted policy. A reload
	// cannot publish it without an authority policy update.
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", strings.Repeat("q", 40))
	if _, err = reloadCluster(ctx, config, cfg); err == nil || contract.PublicError(err).Code != ports.ErrBindingChanged {
		t.Fatalf("unpinned token accepted: %v", err)
	}
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", strings.Repeat("p", 40))
	if _, err = reloadCluster(ctx, config, cfg); err != nil {
		t.Fatal(err)
	}
	raw["sqlite_path"] = filepath.Join(dir, "another.db")
	write()
	if _, err = reloadCluster(ctx, config, cfg); err == nil || contract.PublicError(err).Code != ports.ErrBindingChanged {
		t.Fatalf("storage path changed on reload: %v", err)
	}
	delete(raw, "sqlite_path")
	readWorkflowController(t, raw, false)
}

func TestControllerDestinationReload(t *testing.T) {
	ctx := t.Context()
	config := workflowControllerConfig(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "controller.json")
	delete(config, "dsn_env")
	config["sqlite_path"] = filepath.Join(dir, "authority.db")
	p := config["principals"].(map[string]any)["bot"].(map[string]any)
	p["personal"] = true
	targets := func(key string) {
		if key == "" {
			delete(p, "notification_targets")
		} else {
			p["notification_targets"] = map[string]any{"codex": []string{key}}
		}
		writeReloadConfig(t, file, config)
	}
	targets("00000000-0000-4000-8900-555555555555")
	initial, err := loadController(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer initial.close()
	if _, err = initial.Local.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err = initial.Local.Open(ctx); err != nil {
		t.Fatal(err)
	}
	stale, err := loadController(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.close()
	if err = stale.Local.Open(ctx); err != nil {
		t.Fatal(err)
	}
	live := initial.Local.Session()
	for _, next := range []string{"", "00000000-0000-4000-8900-666666666666"} {
		targets(next)
		got, err := reloadCluster(ctx, file, initial)
		expected := 0
		if next != "" {
			expected = 1
		}
		if err != nil || len(got.Principals["bot"].NotificationTargets[ports.ChannelCodex]) != expected {
			t.Fatalf("reload %q: %v", next, err)
		}
		if _, err := live.Health(ctx, ports.Caller{}); err != nil {
			t.Fatal(err)
		}
		if _, err := stale.Local.Health(ctx, ports.Caller{}); !ports.Is(err, ports.ErrBindingChanged) {
			t.Fatalf("old grant survived: %v", err)
		}
		fresh, err := loadController(ctx, file)
		if err != nil {
			t.Fatal(err)
		}
		if err = fresh.Local.Open(ctx); err != nil {
			t.Fatal(err)
		}
		fresh.close()
	}
	p["grants"] = map[string]any{"edge": []string{}}
	writeReloadConfig(t, file, config)
	if _, err := reloadCluster(ctx, file, initial); err == nil {
		t.Fatal("invalid grant changed the binding")
	}
	if _, err := live.Health(ctx, ports.Caller{}); err != nil {
		t.Fatal(err)
	}
}
