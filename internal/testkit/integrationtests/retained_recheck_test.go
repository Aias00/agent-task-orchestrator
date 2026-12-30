package integrationtests

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestRetainedRecheckCLI(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b", deps: []string{"a"}}}, false)
	g.tick(t)
	g.finish(t, "a")
	g.tick(t)
	g.finish(t, "b")
	p := g.tick(t)
	// Reproduce the old invalidation, including the missing attempt field.
	initial := updateWorkflowFixture(t, g.authority, p, func(doc map[string]any) {
		doc["status"] = "blocked"
		nodes := doc["nodes"].(map[string]any)
		for _, name := range []string{"b", parent.Final} {
			n := nodes[name].(map[string]any)
			n["state"], n["error"] = "invalidated", "PRODUCT_CHANGED"
			delete(n, "pinned_attempt")
		}
	})
	ch := initial.Children[1]
	if ch.Artifact == nil {
		t.Fatal("missing pin")
	}
	trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	g.gw.Backend.Authorizer, g.app.Authorization, g.queries.Auth = trust, trust, trust
	commands := &application.ParentCommands{Local: g.app, Engine: g.engine, Service: parent.Service{Auth: trust, Authority: g.authority}}
	g.queries.Parent, g.app.Parent = commands, commands
	var stdout, stderr bytes.Buffer
	opts := cli.Options{Gateway: g.gw, Host: &host.Services{App: g.app, Queries: g.queries}, Out: &stdout, Err: &stderr}
	args := []string{"--child-task-id", string(ch.Task.ID), "--run-id", string(*ch.RunID), "--product-id", string(ch.Artifact.ProductID)}
	launches := len(g.launches)
	check := func(want bool, flags ...string) ports.ParentSnapshot {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		exit := cli.Run(g.ctx, opts, append([]string{"project", "recheck", string(g.parentID)}, flags...))
		if result := decode[envelope.Result](t, stdout.Bytes()); result.OK != want || (exit == 0) != want {
			t.Fatalf("exit %d: %s %s", exit, stdout.String(), stderr.String())
		}
		got, err := g.authority.Parent(g.ctx, g.parentID)
		must(t, err)
		if len(g.launches) != launches || got.Status != "blocked" || got.Epoch != initial.Epoch || !bytes.Equal(got.Final.Document, initial.Final.Document) {
			t.Fatal("recheck changed parent lifecycle, final gate or worker count")
		}
		if !want && !bytes.Equal(got.Document, initial.Document) {
			t.Fatal("failed validation changed checkpoint")
		}
		return got
	}
	check(false, args[:4]...)
	check(false, append(args, "--checks-only")...)
	check(false, "--child-task-id=")
	wrong := append([]string(nil), args...)
	wrong[3] = string(*initial.Children[0].RunID)
	check(false, wrong...)
	wrong[3], wrong[5] = args[3], string(initial.Children[0].Artifact.ProductID)
	check(false, wrong...)
	for _, member := range initial.Children {
		task, err := g.store.Task(g.ctx, member.Task.ID)
		must(t, err)
		file := filepath.Join(task.Worktree.Path, member.Task.ChildName+".txt")
		original, err := os.ReadFile(file)
		must(t, err)
		must(t, os.WriteFile(file, []byte("changed"), 0600))
		check(false, args...)
		must(t, os.WriteFile(file, original, 0600))
	}
	original := g.engine.Backend
	local := original.(parent.LocalBackend)
	local.Store = unavailableChecks{local.Store, ch.Task.ID}
	g.engine.Backend = local
	check(false, args...)
	g.engine.Backend = original
	got := check(true, args...)
	member := got.Children[1]
	if member.State != "passed" || member.Generation != ch.Generation || *member.RunID != *ch.RunID || *member.Artifact != *ch.Artifact ||
		!bytes.Equal(initial.Children[0].Document, got.Children[0].Document) {
		t.Fatal("recheck did not preserve original bindings")
	}
	fields := decode[record.Object](t, member.Document)
	if len(record.Get[[]record.Object](fields, "retained_rechecks")) != 1 {
		t.Fatal("audit receipt missing")
	}
	initial = got
	check(false, args...)
}

func TestRetainedRecheckMissingManualDecision(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a", manual: true}}, false)
	g.tick(t)
	g.finish(t, "a")
	p := g.tick(t)
	before := updateWorkflowFixture(t, g.authority, p, func(doc map[string]any) {
		doc["status"] = "blocked"
		n := doc["nodes"].(map[string]any)["a"].(map[string]any)
		n["state"], n["error"] = "invalidated", "PRODUCT_CHANGED"
	})
	ch := before.Children[0]
	if ch.Artifact == nil {
		t.Fatal("missing manual target")
	}
	f := ports.ParentFence{ParentID: g.parentID, ControlEpoch: before.Epoch, ChildName: "a", Generation: ch.Generation, RunID: ch.RunID}
	pin := ports.RetainedProductTarget{ChildTaskID: ch.Task.ID, RunID: *ch.RunID, ProductID: ch.Artifact.ProductID}
	if err := g.engine.RevalidateRetainedLocal(g.ctx, f, pin); !ports.Is(err, ports.ErrChecksRequired) {
		t.Fatalf("missing approval: %v", err)
	}
	after, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if !bytes.Equal(before.Document, after.Document) {
		t.Fatal("lost original checkpoint")
	}
}

func TestResumeWorktreeCLI(t *testing.T) {
	for _, change := range []bool{false, true} {
		name := "keeps edits"
		if change {
			name = "rejects drift"
		}
		t.Run(name, func(t *testing.T) {
			g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b", deps: []string{"a"}}, {name: "c", deps: []string{"b"}}}, false)
			g.tick(t)
			g.finish(t, "a")
			p := g.tick(t)
			b := g.launch(t, "b")
			path := filepath.Join(b.Worktree.Path, "unfinished.txt")
			must(t, os.WriteFile(path, []byte("draft"), 0600))
			initial := updateWorkflowFixture(t, g.authority, p, func(doc map[string]any) {
				doc["status"] = "blocked"
				nodes := doc["nodes"].(map[string]any)
				for _, key := range []string{"b", "c", parent.Final} {
					n := nodes[key].(map[string]any)
					n["state"], n["error"] = "invalidated", "PRODUCT_CHANGED"
				}
			})
			trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
			g.gw.Backend.Authorizer, g.app.Authorization, g.queries.Auth = trust, trust, trust
			commands := &application.ParentCommands{Local: g.app, Engine: g.engine, Service: parent.Service{Auth: trust, Authority: g.authority}}
			g.queries.Parent, g.app.Parent = commands, commands
			var stdout, stderr bytes.Buffer
			opts := cli.Options{Gateway: g.gw, Host: &host.Services{App: g.app, Queries: g.queries}, Out: &stdout, Err: &stderr}
			inbox := func() ports.ActionItemsPage {
				return actionItemsPage(t, actionItemsCLI(t, g.ctx, g.gw, "inbox", "--aggregate", "--parent-task-id", string(g.parentID)))
			}
			args := []string{"project", "resume-worktree", string(g.parentID), "--child-task-id", string(b.Task.ID), "--run-id", string(b.RunID), "--request-id", "resume-original-worktree"}
			check := func(want bool, argv []string) ports.ParentSnapshot {
				t.Helper()
				stdout.Reset()
				stderr.Reset()
				exit := cli.Run(g.ctx, opts, argv)
				if (exit == 0) != want || decode[envelope.Result](t, stdout.Bytes()).OK != want {
					t.Fatalf("exit %d: %s %s", exit, stdout.String(), stderr.String())
				}
				got, err := g.authority.Parent(g.ctx, g.parentID)
				must(t, err)
				if !want && !bytes.Equal(got.Document, initial.Document) {
					t.Fatal("failed validation modified checkpoint")
				}
				return got
			}
			check(false, args[:7])
			check(false, args)
			stop := ports.StopRequest{TaskID: b.Task.ID, ExpectedRun: &b.RunID, RequireExpectedRun: true}
			_, err := g.store.RequestStop(g.ctx, stop)
			must(t, err)
			must(t, g.store.SettleStop(g.ctx, stop, ports.ProcessExited))
			page := inbox()
			if len(page.Items) != 1 || page.Items[0].Type != ports.ActionProductChanged || page.Items[0].ID != string(b.RunID) {
				t.Fatalf("wrong inbox: %+v", page)
			}
			wrong := append([]string(nil), args...)
			wrong[6] = string(g.launch(t, "a").RunID)
			check(false, wrong)
			upstream := filepath.Join(g.launch(t, "a").Worktree.Path, "a.txt")
			must(t, os.WriteFile(upstream, []byte("drift"), 0600))
			check(false, args)
			must(t, os.WriteFile(upstream, []byte("a"), 0600))
			queued := check(true, args)
			if queued.Status != "queued" || queued.Children[1].State != "retry_pending" || queued.Children[2].State != "pending" || queued.Final.State != "pending" || len(g.launches) != 2 || len(inbox().Items) != 0 {
				t.Fatalf("not queued correctly: %v %v %v %v", queued.Status, queued.Children[1].State, queued.Children[2].State, queued.Final.State)
			}
			if !bytes.Equal(check(true, args).Document, queued.Document) {
				t.Fatal("request replay changed checkpoint")
			}
			if change {
				must(t, os.WriteFile(path, []byte("updated"), 0600))
			}
			running := g.tick(t)
			if change {
				if len(g.launches) != 2 || running.Children[1].State != "invalidated" || running.Status != "blocked" || len(inbox().Items) != 1 {
					t.Fatalf("drift lost: %s launches=%d", running.Children[1].State, len(g.launches))
				}
				return
			}
			next := g.launch(t, "b")
			data, err := os.ReadFile(path)
			must(t, err)
			if len(g.launches) != 3 || next.Kind != ports.RunResume || next.RunID == b.RunID || next.Worktree.Path != b.Worktree.Path || string(data) != "draft" || running.Children[1].Generation != initial.Children[1].Generation {
				t.Fatalf("worktree not resumed: %s, %s, launches=%d", running.Children[1].State, next.Kind, len(g.launches))
			}
			if !bytes.Equal(check(true, args).Document, running.Document) {
				t.Fatal("late replay changed checkpoint")
			}
			g.finish(t, "b")
			g.tick(t)
			g.finish(t, "c")
			g.tick(t)
			g.finish(t, parent.Final)
			if g.tick(t).Status != "completed" {
				t.Fatal("final acceptance failed")
			}
		})
	}
}
