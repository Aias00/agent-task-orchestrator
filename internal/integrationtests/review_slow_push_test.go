package integrationtests

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestReviewSlowPushOtherTask(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	r := newReviewRegression(t, nil, nil, retryOptIn, func(c map[string]any) { c["push_on_completion"] = true })
	git := fixtureGit(t, r.localFixture)
	bare := filepath.Join(r.root, "origin.git")
	git(r.root, "init", "--bare", "--template=", bare)
	git(r.repo.Root, "remote", "add", "origin", "file://"+bare)
	must(t, os.MkdirAll(filepath.Join(bare, "hooks"), 0700))
	must(t, os.WriteFile(filepath.Join(bare, "hooks", "pre-receive"), []byte("#!/bin/sh\n: > slow-receive\nsleep 8\n"), 0700))
	r.seed(t, taskTwo, "", r.repo)
	other, err := sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "synthetic", false, r.process)
	must(t, err)
	defer other.Close()
	app := *r.app
	app.Material = other
	appendOther := func(key ports.RequestKey) error {
		_, err := app.InputAdd(r.ctx, auth.LocalCaller(), ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskTwo}, Key: &key}, Text: string(key)})
		return err
	}
	must(t, appendOther("before-push"))
	done := make(chan error, 1)
	go func() { done <- r.engine.Execute(r.ctx, r.prep) }()
	for {
		if _, err := os.Stat(filepath.Join(bare, "slow-receive")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("did not observe the receiver running: %v", err)
		case <-time.After(25 * time.Millisecond):
		}
	}
	start := time.Now()
	during := appendOther("during-push")
	elapsed := time.Since(start)
	must(t, <-done)
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if row.Summary.State != "completed" {
		t.Fatalf("push failed: %s", row.Summary.State)
	}
	must(t, appendOther("after-push"))
	if during != nil {
		t.Fatalf("independent input failed only during slow push in %.1fs: %v", elapsed.Seconds(), during)
	}
}
