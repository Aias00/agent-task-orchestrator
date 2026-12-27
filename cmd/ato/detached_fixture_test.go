package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const detachedFixtureHome = "detached-fixture-ato"
const detachedFixtureOwnerFile = "ato-test-owner.json"

func bindDetachedFixtureOwner(t *testing.T, root string) {
	t.Helper()
	writeFixtureOwner(t, filepath.Join(root, detachedFixtureOwnerFile))
	// The Observer's restricted launch environment already passes HOME and
	// ATO_HOME. This fixture layout requires an owner even if its file vanishes.
	t.Setenv("ATO_HOME", filepath.Join(root, detachedFixtureHome))
}

func writeFixtureOwner(t *testing.T, path string) {
	t.Helper()
	owner, err := (platform.Inspector{}).Identify(t.Context(), os.Getpid())
	requireNoError(t, err)
	data, err := json.Marshal(owner)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(path, data, 0600))
}

func usesDetachedFixtureHome() bool {
	home := os.Getenv("HOME")
	return home != "" && os.Getenv("ATO_HOME") == filepath.Join(home, detachedFixtureHome)
}

func watchFixtureOwner(path string, onLoss func()) (func(), error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read fixture owner: %w", err)
	}
	var owner ports.ProcessIdentity
	if err := json.Unmarshal(data, &owner); err != nil {
		return nil, fmt.Errorf("decode fixture owner: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	alive := func() bool {
		state, err := (platform.Inspector{}).Inspect(ctx, owner)
		return err == nil && state.Disposition == ports.ProcessLive
	}
	// Validate before fixture setup. The owner may have exited during launch.
	if !alive() {
		cancel()
		return nil, fmt.Errorf("fixture owner %d is no longer live", owner.PID)
	}
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !alive() && ctx.Err() == nil {
					onLoss()
					return
				}
			}
		}
	}()
	return cancel, nil
}

func runDetachedFixture() int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Ordinary CLI shutdown lets the executor reap its worker group.
	stop, err := watchFixtureOwner(filepath.Join(os.Getenv("HOME"), detachedFixtureOwnerFile), cancel)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer stop()
	return run(ctx)
}
