package integrationtests

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type followupLauncher struct {
	*reviewRegression
	mu    sync.Mutex
	calls []ports.RunID
}

func (l *followupLauncher) Launch(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
	row, err := l.store.Run(ctx, p.RunID)
	if err != nil {
		return ports.LaunchReceipt{}, err
	}
	process, err := l.process.Identify(ctx, os.Getpid())
	if err != nil {
		return ports.LaunchReceipt{}, err
	}
	p.LaunchToken = contract.SHA256([]byte("synthetic token"))
	err = l.store.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: row.Binding, Spec: p.Frozen.Digest,
		Token: p.LaunchToken, Launcher: process, FollowupVersion: p.FollowupVersion})
	if err != nil {
		return ports.LaunchReceipt{}, err
	}
	if err := l.store.MarkRunStarted(ctx, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, Identity: process, LaunchToken: p.LaunchToken}); err != nil {
		return ports.LaunchReceipt{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, p.RunID)
	err = l.engine.Execute(ctx, p)
	return ports.LaunchReceipt{State: ports.EffectApplied}, err
}

func (l *followupLauncher) ReconcileLaunch(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
	return ports.LaunchReceipt{State: ports.EffectApplied}, nil
}

func TestLocalCLIFollowupFIFOAndRestart(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	launcher := &followupLauncher{reviewRegression: r}
	r.app.Codec, r.app.Worktrees, r.app.Launcher = r.engine.Codec, r.engine.Worktrees, launcher
	r.app.ResolveRepository = r.engine.Codec.(contract.Codec).ResolveRepository
	r.app.FollowupVersion = "fixture-v1"
	var out, stderr bytes.Buffer
	opts := cli.Options{Gateway: r.gw, Host: &host.Services{App: r.app}, Out: &out, Err: &stderr}
	call := func(args ...string) envelope.Result {
		t.Helper()
		out.Reset()
		stderr.Reset()
		cli.Run(r.ctx, opts, args)
		return decode[envelope.Result](t, out.Bytes())
	}
	path := filepath.Join(r.root, "followup.json")
	doc, err := contract.Encode(map[string]any{"schema_version": 1, "repo": "demo", "base_ref": r.prep.Frozen.Base,
		"worker_contract": map[string]any{"objective": "Run the queued synthetic task", "scope": "fixture",
			"authorization": "temporary fixture files", "acceptance": []map[string]any{{"id": "fixture", "kind": "command",
				"description": "fixture check", "checks": [][]string{{"fixture-check"}}}}}})
	must(t, err)
	must(t, os.WriteFile(path, doc, 0600))
	source := ports.SpecSource{RepoAlias: "demo", RawSpec: doc}
	_, err = r.app.Submit(r.ctx, ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginREST, Principal: "fixture"},
		ports.SubmitRequest{SpecSource: source, After: taskOne})
	requireCode(t, err, ports.ErrForbidden)
	other := filepath.Join(r.root, "other")
	r.seed(t, taskTwo, "", ports.Repository{Root: other, Key: ports.RepoKey(filepath.Join(other, ".git"))})
	_, err = r.app.Submit(r.ctx, auth.LocalCaller(), ports.SubmitRequest{SpecSource: source, After: taskTwo})
	requireCode(t, err, ports.ErrBindingChanged)
	submit := func(key string, extra ...string) envelope.Result {
		return call(append([]string{"run", "--repo", "@demo", "--spec", path, "--after", string(taskOne), "--request-id", key}, extra...)...)
	}
	requireReply(t, submit("foreground", "--foreground"), ports.ErrUsage)
	first, second := submit("first"), submit("second")
	requireReply(t, first, "")
	requireReply(t, second, "")
	firstID := ports.TaskID(fieldValue(t, first, "task_id").(string))
	secondID := ports.TaskID(fieldValue(t, second, "task_id").(string))
	if got := fieldValue(t, submit("first"), "task_id"); got != string(firstID) ||
		fieldValue(t, first, "status") != "queued" || fieldValue(t, first, "after_task_id") != string(taskOne) {
		t.Fatalf("invalid durable queue receipt: %s", first.Data)
	}
	httpTrace := replyFrom(t, r.handler(), request(r.ctx, "GET", "/api/v1/tasks/"+string(firstID)+"/trace", "", ""))
	requireReply(t, httpTrace, "")
	if strings.Contains(string(httpTrace.Data), r.repo.Root) || strings.Contains(string(httpTrace.Data), string(taskOne)) {
		t.Fatalf("remote trace disclosed a private queue binding: %s", httpTrace.Data)
	}
	waiting := call("status", string(firstID))
	if got := fieldValue(t, waiting, "reason"); got != "PREDECESSOR_QUEUED" {
		t.Fatalf("incorrect waiting reason %v", got)
	}
	_, err = r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: secondID}}})
	requireCode(t, err, ports.ErrBusy)
	r.run(t, "completed", "")
	waiting = call("status", string(secondID))
	if got := fieldValue(t, waiting, "reason"); got != "EARLIER_FOLLOWUP" {
		t.Fatalf("incorrect FIFO reason %v", got)
	}
	reopened, err := sqlite.OpenLocal(r.ctx, r.path, r.app.Codec, "synthetic", false, r.process)
	must(t, err)
	defer reopened.Close()
	prepared, err := reopened.PrepareFollowup(r.ctx, firstID, "fixture-v1", false)
	must(t, err)
	r.app.Rows = reopened
	r.app.FollowupVersion = "wrong-version"
	must(t, r.app.DispatchFollowups(r.ctx))
	if len(launcher.calls) != 0 {
		t.Fatalf("foreign runtime launched work: %v", launcher.calls)
	}
	r.app.FollowupVersion = "fixture-v1"
	must(t, r.app.DispatchFollowups(r.ctx))
	must(t, r.app.DispatchFollowups(r.ctx))
	a, err := reopened.ActiveRunID(r.ctx, firstID)
	must(t, err)
	b, err := reopened.ActiveRunID(r.ctx, secondID)
	must(t, err)
	if a == nil || b == nil || len(launcher.calls) != 2 || *a != prepared.RunID || launcher.calls[0] != *a || launcher.calls[1] != *b {
		t.Fatalf("wrong retry/FIFO admissions: %v", launcher.calls)
	}
	stopped := submit("stop-before-launch")
	afterStopped := submit("next-after-cancellation")
	cancelledID := ports.TaskID(fieldValue(t, stopped, "task_id").(string))
	nextID := ports.TaskID(fieldValue(t, afterStopped, "task_id").(string))
	requireReply(t, call("stop", string(cancelledID)), "")
	must(t, r.app.DispatchFollowups(r.ctx))
	cancelledRun, err := reopened.ActiveRunID(r.ctx, cancelledID)
	must(t, err)
	nextRun, err := reopened.ActiveRunID(r.ctx, nextID)
	must(t, err)
	if cancelledRun != nil || nextRun == nil || len(launcher.calls) != 3 || launcher.calls[2] != *nextRun {
		t.Fatalf("cancellation blocked the next follow-up or launched stopped work: %v", launcher.calls)
	}
	resume := []string{"resume", string(cancelledID), "--request-id", "resume-cancelled"}
	accepted := call(resume...)
	requireReply(t, accepted, "")
	replay := call(resume...)
	requireReply(t, replay, "")
	if !bytes.Equal(accepted.Data, replay.Data) || len(launcher.calls) != 4 {
		t.Fatalf("manual resume repeated a launch: %s vs %s, launches %v", accepted.Data, replay.Data, launcher.calls)
	}
}
