package integrationtests

import (
	"bytes"
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func entryGraph(base map[string]any, site string) map[string]any {
	worker := func(name string) map[string]any {
		return map[string]any{"objective": name, "scope": "isolated checkout", "authorization": base["worker_contract"].(map[string]any)["authorization"],
			"acceptance": []any{map[string]any{"id": "host", "kind": "command", "description": "check offline artifact", "checks": [][]string{{"/usr/bin/true"}}}}}
	}
	graph := map[string]any{"schema_version": 1, "repo": base["repo"], "base_ref": base["base_ref"], "max_parallel": 1,
		"worker_contract": base["worker_contract"], "children": []any{
			map[string]any{"child_key": "build", "depends_on": []string{}, "worker_contract": worker("build")},
			map[string]any{"child_key": "package", "depends_on": []string{"build"}, "worker_contract": worker("package")},
		}}
	if site != "" {
		graph["integration_node_id"], graph["final_node_id"] = "local", "local"
		for index, member := range graph["children"].([]any) {
			alias := "local"
			if index == 1 {
				alias = site
			}
			member.(map[string]any)["execution_node_id"] = alias
		}
	}
	return graph
}

func entryOwnerGraphs(t *testing.T, f entrySurfaces, store *auth.ConfigStore, cfg auth.Config, body map[string]any, idle func(ports.TaskID)) ports.TaskID {
	f.t = t
	ctx, s := f.ctx, f.options.Host
	db := s.Controller
	user := cfg.Principals["fixture"]
	graph := entryGraph(body, "")
	admit := map[string]any{"repo": body["repo"], "spec": graph}
	expect := func(id ports.TaskID, session bool) ports.ParentSnapshot {
		t.Helper()
		idle(id)
		view, err := db.Parent(ctx, id)
		must(t, err)
		if view.Task.Owner != user.Name || len(view.Children) != 2 || view.Final.RunID == nil {
			t.Fatalf("owner %s graph %s final %s children %s %s", view.Task.Owner, view.Status, view.Final.State, view.Children[0].State, view.Children[1].State)
		}
		for _, child := range view.Children {
			if child.RunID == nil || child.State != "passed" {
				t.Fatalf("member %s state %s", child.Task.ChildName, child.State)
			}
		}
		if session {
			origin := record.ParentSubmissionOrigin(view)
			if origin.Kind != "dsh" || origin.SessionID == nil || *origin.SessionID != string(user.DSHSession) {
				t.Fatalf("missing registered DSH origin %+v", origin)
			}
		}
		return view
	}
	id := f.taskID(f.rest("POST", "tasks", admit, "rest-parent"))
	parent := expect(id, false)
	replay := f.taskID(f.rest("POST", "tasks", admit, "rest-parent"))
	if replay != id {
		t.Fatal("REST admission changed parent")
	}
	args := maps.Clone(admit)
	args["request_id"] = "mcp-parent"
	viaTool := f.taskID(f.tool("submit", args))
	fromTool := expect(viaTool, true)
	if f.taskID(f.tool("submit", args)) != viaTool {
		t.Fatal("MCP admission changed parent")
	}

	// The project dispatch runs after the request has released its host. It
	// must preserve the authorized issue actor for the controller's driver.
	project, err := s.MigrateProjects(ctx, cfg)
	must(t, err)
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "enroll-owner", ports.ProjectMembership{Project: project.ID, Principal: user.Name, Role: ports.ProjectMember, Active: true})
	must(t, err)
	actor := auth.NetworkCaller(user, ports.OriginREST, ports.LocalAuthority)
	acting := auth.WithPrincipal(auth.WithConfig(ctx, cfg), user)
	issue, err := s.Projects.CreateIssue(acting, actor, ports.CreateIssue{Project: project.ID, Key: "issue-parent", Title: "Test graph", Objective: "run temporary graph"})
	must(t, err)
	job := ports.QueueIssueDispatch{IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "queue-parent", Expected: 1}, Repository: ports.RepoAlias(body["repo"].(ports.RepoAlias)), Spec: []byte(jsonText(t, graph)), Purpose: "inspect graph"}
	intent, err := s.Projects.QueueIssueDispatch(acting, actor, job)
	must(t, err)
	dispatch, err := s.Projects.DispatchProjectIntent(ctx, intent.ID)
	must(t, err)
	if dispatch.State != ports.DispatchAccepted || dispatch.Root == "" {
		t.Fatalf("project dispatch %+v", dispatch)
	}
	expect(dispatch.Root, false)
	if !db.ExecutionGranted(user.Name, "west", ports.RepoAlias("demo")) {
		t.Fatal("unauthorized scheduler peer placement")
	}
	if db.ExecutionGranted("unregistered", "west", ports.RepoAlias("demo")) {
		t.Fatal("site granted another operator's authority")
	}

	// Open the same policy independently and inspect the scheduler's real
	// host-check preflight and the durable, placement-bound site checks.
	reopened, err := host.Bootstrap(ctx)
	must(t, err)
	defer reopened.Close()
	root := parent.Definition.NodeRepositories["local"]
	if root.Alias == "" {
		t.Fatal("unbound local workflow")
	}
	check := func(want bool) {
		t.Helper()
		cp, e := reopened.OpenLocalController(ctx)
		must(t, e)
		defer cp.Close()
		if cp.Scheduler.HostCheckGrant(user.Name, "local", root.Alias) != want || cp.Scheduler.Parents.Backend.HostCheckGrant(user.Name, "local", root.Alias) != want {
			t.Fatalf("host check lost owner across bootstrap, want %t", want)
		}
		site, e := reopened.Controller.VerifyHostCheckSite(ctx, cp.Node.Binding, cp.Node.Binding, user.Name, root.Alias)
		if want {
			must(t, e)
			if site != root {
				t.Fatal("check site changed identity")
			}
		} else {
			requireCode(t, e, ports.ErrForbidden)
		}
	}
	check(true)
	cp, e := reopened.OpenLocalController(ctx)
	must(t, e)
	binding := cp.Node.Binding
	must(t, cp.Close())
	checkMemberPolicy(t, ctx, s, cfg, fromTool, binding)
	revoked := cfg
	revoked.Principals = map[ports.PrincipalID]auth.Principal{}
	must(t, s.PublishExecutionGrants(ctx, revoked))
	check(false)
	// A read-only CLI can still have an older file, including control
	// privileges. Reading as its stdio principal cannot republish that file.
	legacy := filepath.Join(t.TempDir(), "reader.json")
	t.Setenv("ATO_SERVER_TOKEN_ENTRY_READER", fixturePrincipalToken+"-reader")
	doc := map[string]any{"allowed_hosts": []string{"fixture.invalid"}, "stdio_principal": user.Name,
		"repositories": map[ports.RepoAlias]string{root.Alias: root.Root},
		"principals": map[ports.PrincipalID]any{user.Name: map[string]any{"scopes": []string{"read", "control"},
			"repositories": []ports.RepoAlias{root.Alias}, "token_env": "ATO_SERVER_TOKEN_ENTRY_READER"}}}
	must(t, os.WriteFile(legacy, []byte(jsonText(t, doc)), 0600))
	f.ok(cliReply(t, ctx, cli.Options{Host: reopened, Gateway: reopened.Gateway}, "status", string(id), "--config", legacy))
	check(false)
	must(t, s.PublishExecutionGrants(ctx, cfg))
	check(true)

	memberID := parent.Children[0].Task.ID
	target := "tasks/" + string(id)
	f.ok(f.rest("GET", target, nil, ""))
	wire := decode[struct {
		Rows []struct {
			ID     string `json:"receipt_id"`
			Cursor int64  `json:"cursor"`
		} `json:"receipts"`
	}](t, f.ok(f.rest("GET", target+"/receipts?consumer=fixture", nil, "")))
	if len(wire.Rows) == 0 {
		t.Fatal("parent has no durable receipt")
	}
	first := wire.Rows[0]
	ack := map[string]any{"consumer": "fixture", "cursor": first.Cursor, "receipt_id": first.ID}
	revoke := func() { store.Swap(revoked) }
	restore := func() { store.Swap(cfg) }
	defer restore()
	baseOpen := s.Gateway.Backend.OpenTasks
	during := func(name string, read bool, call func() envelope.Result) {
		t.Helper()
		defer func() { s.Gateway.Backend.OpenTasks = baseOpen; restore() }()
		s.Gateway.Backend.OpenTasks = func(c context.Context, who ports.Caller, op ports.Operation, args map[string]any) (gateway.Backend, func() error, error) {
			b, release, e := baseOpen(c, who, op, args)
			if e != nil || release == nil {
				return b, release, e
			}
			if read {
				return b, func() error { err := release(); revoke(); return err }, nil
			}
			b.Commands = revokingCommands{b.Commands, revoke}
			return b, release, nil
		}
		res := call()
		if res.OK || res.Error == nil || res.Error.Code != ports.ErrStaleRequest || bytes.Contains(res.Data, []byte(id)) {
			t.Fatalf("%s policy swap leaked a result: %v", name, res)
		}
	}
	during("parent", true, func() envelope.Result { return f.rest("GET", target, nil, "") })
	member := map[string]any{"task_id": string(id), "child_task_id": string(memberID)}
	f.ok(f.tool("status", member))
	during("member", true, func() envelope.Result { return f.tool("status", member) })
	before, e := db.ParentCommandHistory(ctx, id, ports.InputPage{})
	must(t, e)
	during("parent stop", false, func() envelope.Result { return f.rest("POST", target+"/stop", map[string]any{}, "revoked-parent") })
	after, e := db.ParentCommandHistory(ctx, id, ports.InputPage{})
	must(t, e)
	if len(before.Items) != len(after.Items) {
		t.Fatal("stale parent control persisted")
	}
	during("receipt ack", false, func() envelope.Result { return f.rest("POST", target+"/receipts/ack", ack, "revoked-ack") })
	query := ports.ReceiptsRequest{ParentID: id, Consumer: "fixture"}
	receipts, e := db.ReadReceipts(ctx, user.Name, query)
	must(t, e)
	if receipts.AcknowledgedCursor != 0 {
		t.Fatal("stale acknowledgment advanced consumer")
	}
	f.ok(f.rest("POST", target+"/receipts/ack", ack, "revoked-ack"))
	receipts, e = db.ReadReceipts(ctx, user.Name, query)
	must(t, e)
	if receipts.AcknowledgedCursor != first.Cursor {
		t.Fatal("authorized acknowledgment did not advance consumer")
	}
	origin := record.ParentSubmissionOrigin(fromTool)
	must(t, s.PublishExecutionGrants(ctx, auth.Config{}))
	args["request_id"] = "retired-session"
	if f.tool("submit", args).OK || origin.Kind != "dsh" {
		t.Fatal("unregistered session admitted a graph")
	}
	must(t, s.PublishExecutionGrants(ctx, cfg))
	return id
}

// Pause the real driver at the durable preparing checkpoint. Every attempt
// uses the live lease, the production node and the same Git integration RPC.
type preparingPolicy struct {
	ports.ParentIntegration
	check func(context.Context, ports.ChildExecution)
}

func (p preparingPolicy) Integrate(ctx context.Context, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
	if ex.Child.Task.ChildName == "package" {
		p.check(ctx, ex)
	}
	return p.ParentIntegration.Integrate(ctx, ex)
}

func revokeDuringPreparation(t *testing.T, f entrySurfaces, cfg auth.Config, body map[string]any) {
	ctx, s := f.ctx, f.options.Host
	alias := body["repo"].(ports.RepoAlias)
	graph := entryGraph(body, "")
	var id ports.TaskID
	t.Run("admit", func(t *testing.T) {
		service, _ := queuedOwnerService(t, ctx, s, cfg, alias)
		actor := auth.NetworkCaller(cfg.Principals["fixture"], ports.OriginMCP, ports.ClusterAuthority)
		r, err := service.Submit(ctx, actor, ports.SubmitRequest{
			SpecSource: ports.SpecSource{RepoAlias: alias, RawSpec: []byte(jsonText(t, graph))},
			Key:        new(ports.RequestKey("prepare-owner"))})
		must(t, err)
		id = r.Task.ID
	})
	if id == "" {
		t.Fatal("missing durable graph")
	}
	cp, err := s.OpenLocalController(ctx)
	must(t, err)
	defer cp.Close()
	driver := cp.Scheduler.Parents
	backend := driver.Engine.Integration
	checked := false
	driver.Engine.Integration = preparingPolicy{backend, func(ctx context.Context, ex ports.ChildExecution) {
		if ex.Child.State != "preparing" || len(ex.Manifest.Dependencies) != 1 || ex.Child.RunID != nil {
			t.Fatal("expected a preparing dependent with an unissued run")
		}
		checkouts := func() []byte {
			data, err := exec.CommandContext(ctx, "git", "-C", cfg.Repositories[alias].Root, "worktree", "list", "--porcelain").Output()
			must(t, err)
			return data
		}
		before := checkouts()
		for _, remove := range []string{"principal", "repository", "session"} {
			next := cfg
			p := cfg.Principals["fixture"]
			switch remove {
			case "principal":
				next.Principals = nil
			case "repository":
				p.Repos = nil
				next.Principals = map[ports.PrincipalID]auth.Principal{p.Name: p}
			case "session":
				p.DSHSession = ""
				next.Principals = map[ports.PrincipalID]auth.Principal{p.Name: p}
			}
			must(t, s.PublishExecutionGrants(ctx, next))
			_, e := backend.Integrate(ctx, ex)
			if !ports.Is(e, ports.ErrForbidden) {
				t.Fatalf("%s withdrawal allowed preparation: %v", remove, e)
			}
			if !bytes.Equal(checkouts(), before) {
				t.Fatalf("%s withdrawal allowed Git checkout or merge", remove)
			}
			report, e := cp.Node.QueryChild(ctx, cp.Node.Binding, ex.Control)
			must(t, e)
			if report.State != "absent" || report.Run != nil {
				t.Fatal("reconciliation found an unauthorized member")
			}
		}
		must(t, s.PublishExecutionGrants(ctx, cfg))
		checked = true
	}}
	defer func() { must(t, s.PublishExecutionGrants(ctx, cfg)) }()
	for {
		active, e := driver.TickParent(ctx, id)
		must(t, e)
		if !active {
			break
		}
		must(t, ctx.Err())
		time.Sleep(80 * time.Millisecond)
	}
	live, err := cp.Store.Parent(ctx, id)
	must(t, err)
	if !checked || live.Children[1].State != "passed" || live.Final.RunID == nil {
		t.Fatalf("preparation guard exercised=%t member=%s final=%s", checked, live.Children[1].State, live.Final.State)
	}
}

// Reload the listener policy after the real journal reservation commits,
// while the independent execution node still holds its task lock.
type revokeAfterReservation struct {
	cluster.NodeAuthority
	revoke func() error
}

func (a *revokeAfterReservation) WithTaskCommandFence(ctx context.Context, req ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	err := a.NodeAuthority.WithTaskCommandFence(ctx, req, fn)
	if err != nil || !req.Prepare || a.revoke == nil {
		return err
	}
	revoke := a.revoke
	a.revoke = nil
	return revoke()
}

// Release the network request before another scheduler claims its submit.
// Inspect the execution ledger and the checkout before reconciliation can
// turn an unissued dispatch into a durable negative receipt.
func revokeBeforeStandalone(t *testing.T, f entrySurfaces, cfg auth.Config, spec map[string]any) ports.TaskID {
	ctx, s := f.ctx, f.options.Host
	alias := spec["repo"].(ports.RepoAlias)
	var id ports.TaskID
	t.Run("admit", func(t *testing.T) {
		service, actor := queuedOwnerService(t, ctx, s, cfg, alias)
		out, err := service.Submit(ctx, actor, ports.SubmitRequest{
			SpecSource: ports.SpecSource{RepoAlias: alias, RawSpec: []byte(jsonText(t, spec))},
			Key:        new(ports.RequestKey("queued-owner"))})
		must(t, err)
		id = out.Task.ID
	})
	cp, err := s.OpenLocalController(ctx)
	must(t, err)
	defer cp.Close()
	defer func() { must(t, s.PublishExecutionGrants(ctx, cfg)) }()
	row, err := cp.Store.ClusterTask(ctx, id)
	must(t, err)
	if row.Task.Owner != "fixture" || row.Placement.Node != cp.Node.Binding {
		t.Fatal("queued submit lost its network owner or execution site")
	}
	local := row.Placement.LocalTaskID
	worktree := filepath.Join(s.Queries.Git.WorktreesDir, string(local))
	untouched := func() {
		t.Helper()
		if _, err := os.Lstat(worktree); !os.IsNotExist(err) {
			t.Fatalf("unexpected worktree before authorization: %v", err)
		}
		if ref := workflowGit(t, row.Spec.Repo.Root, "branch", "--list", ports.TaskBranch(local)); ref != "" {
			t.Fatalf("unauthorized task ref %s", ref)
		}
		_, err := s.Local.Task(ctx, local)
		requireCode(t, err, ports.ErrNotFound)
	}
	untouched()
	must(t, s.PublishExecutionGrants(ctx, auth.Config{}))
	tick := func() {
		t.Helper()
		worked, err := cp.Scheduler.TickTask(ctx, id)
		must(t, err)
		if !worked {
			t.Fatal("independent scheduler did not claim the queued task")
		}
	}
	tick()
	row, err = cp.Store.ClusterTask(ctx, id)
	must(t, err)
	untouched()
	if row.Fault == nil || *row.Fault != ports.ErrForbidden || row.Lease != nil || row.Task.ControlEpoch == nil {
		t.Fatalf("revoked dispatch status=%s fault=%v", row.Status, row.Fault)
	}
	cmd, err := cp.Store.PendingCommand(ctx, id)
	must(t, err)
	if cmd == nil || cmd.Kind != ports.CommandSubmit || cmd.State != ports.CommandUnknown {
		t.Fatal("missing dispatch for reconciliation")
	}
	entry, err := cp.Node.Journal.ReadCommand(ctx, ports.NodeFence{Binding: row.Placement.Node,
		TaskID: id, Epoch: *row.Task.ControlEpoch, Version: cmd.Version}, *cmd)
	must(t, err)
	if entry != nil {
		t.Fatal("revoked preparation reserved a new execution journal entry")
	}

	// Retry the same dispatch after reauthorization. A second policy reload
	// between reservation and checkout must be visible before Git runs.
	must(t, s.PublishExecutionGrants(ctx, cfg))
	lease, err := cp.Store.ClaimTaskByID(ctx, id, "prepare-owner", time.Minute)
	must(t, err)
	if lease == nil {
		t.Fatal("could not reclaim retained dispatch")
	}
	race := &revokeAfterReservation{NodeAuthority: cp.Node.Authority, revoke: func() error {
		return s.PublishExecutionGrants(ctx, auth.Config{})
	}}
	cp.Node.Authority = race
	issue := ports.LeaseCommand{Lease: *lease, Node: row.Placement.Node, Command: cmd.ID, Version: cmd.Version}
	_, err = cp.Node.Apply(ctx, issue.Node, issue)
	must(t, cp.Store.ReleaseLease(ctx, *lease))
	cp.Node.Authority = race.NodeAuthority
	requireCode(t, err, ports.ErrForbidden)
	entry, err = cp.Node.Journal.ReadCommand(ctx, ports.NodeFence{Binding: issue.Node, TaskID: id, Epoch: lease.Epoch, Version: cmd.Version}, *cmd)
	must(t, err)
	if race.revoke != nil || entry == nil || entry.RunID != nil || entry.State != ports.EffectUnknown {
		t.Fatal("policy reload missed the gap between reservation and preparation")
	}
	untouched()
	cp.Service.Wake = nil
	operator := auth.LocalCaller()
	operator.Authority = ports.ClusterAuthority
	_, err = cp.Service.Stop(ctx, operator, ports.Mutation{Target: ports.TaskTarget{TaskID: id}, Key: new(ports.RequestKey("stop-revoked"))})
	must(t, err)
	tick()
	tick()
	history, err := cp.Store.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	if len(history.Items) != 2 || history.Items[0].ID != cmd.ID || history.Items[0].State != ports.CommandFailed ||
		history.Items[1].Kind != ports.CommandStop || history.Items[1].State != ports.CommandAcknowledged {
		t.Fatalf("unissued launch or STOP not reconciled: %+v", history.Items)
	}
	untouched()
	return id
}

// Reacquire the original durable graph through a fresh scheduler lease.
// Probe and issue pass through the same frozen placement and policy.
func checkMemberPolicy(t *testing.T, ctx context.Context, s *host.Services, cfg auth.Config, doc ports.ParentSnapshot, source ports.NodeBinding) {
	t.Helper()
	db := s.Controller
	id := doc.Task.ID
	var lease ports.TaskLease
	for {
		var err error
		lease, err = db.ClaimGraphRepair(ctx, id, "policy-driver", time.Minute)
		if !ports.Is(err, ports.ErrBusy) {
			must(t, err)
			break
		}
		must(t, ctx.Err())
		time.Sleep(50 * time.Millisecond)
	}
	defer func() { must(t, db.ReleaseParent(ctx, lease)) }()
	check := func(want bool) {
		t.Helper()
		for _, child := range doc.Children {
			f := ports.ParentFence{ParentID: id, ChildName: child.Task.ChildName, Owner: lease.Owner, Fence: lease.Epoch, ControlEpoch: *doc.Task.ControlEpoch, Generation: child.Generation, RunID: child.RunID}
			site := doc.Definition.Placement(child.Task.ChildName, false)
			selected := source
			if site != source.Node {
				rows, e := db.NodeInventory(ctx)
				must(t, e)
				for _, node := range rows {
					if node.Binding.Node == site {
						selected = node.Binding
					}
				}
			}
			repo := doc.Definition.NodeRepositories[site]
			got, e := db.VerifyParentHostCheckSite(ctx, f, selected, selected, doc.Task.Owner, repo.Alias)
			// Exercise the dispatch-time check pinning the transfer manifest.
			dispatch := db.WithHostCheckDispatch(ctx, nil, &f, selected, selected, func(_ context.Context, _ ports.ClusterTask, live ports.ParentSnapshot, _ ports.Revision, grant func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error {
				if live.Task.Owner != doc.Task.Owner {
					t.Fatal("host check used another scheduler identity")
				}
				bound, err := grant(live.Task.Owner, repo.Alias)
				if err == nil && bound != repo {
					t.Fatal("graph host check repository drift")
				}
				return err
			})
			released := func(context.Context, ports.ParentSnapshot) error { return nil }
			if want {
				must(t, e)
				if got != repo {
					t.Fatal("member host check did not bind original checkout")
				}
				must(t, dispatch)
				must(t, db.WithParentFence(ctx, f, selected, false, released))
			} else {
				requireCode(t, e, ports.ErrForbidden)
				requireCode(t, dispatch, ports.ErrForbidden)
				requireCode(t, db.WithParentFence(ctx, f, selected, false, released), ports.ErrForbidden)
				must(t, db.WithParentFence(ctx, f, selected, true, released))
			}
		}
	}
	check(true)
	for _, remove := range []string{"repository", "node", "actor", "session"} {
		if remove == "node" && len(doc.Definition.NodeRepositories) == 1 {
			continue
		}
		if remove == "session" && record.ParentSubmissionOrigin(doc).Kind != "dsh" {
			continue
		}
		next := cfg
		user := cfg.Principals[doc.Task.Owner]
		switch remove {
		case "repository":
			user.Repos = nil
		case "node":
			user.NodeGrants = nil
		case "session":
			user.DSHSession = ""
		}
		next.Principals = map[ports.PrincipalID]auth.Principal{user.Name: user}
		if remove == "actor" {
			next.Principals = nil
		}
		must(t, s.PublishExecutionGrants(ctx, next))
		check(false)
		must(t, s.PublishExecutionGrants(ctx, cfg))
		check(true)
	}
}

// Feed a verified, idle worker observation through the real publication
// and settlement protocol. The controller owns repair admission and replay.
func verifyRepairOwner(t *testing.T, ctx context.Context, s *host.Services, cfg auth.Config, remote *cluster.NodeProxyClient, base map[string]any, restart func()) {
	t.Helper()
	service, caller := queuedOwnerService(t, ctx, s, cfg, "demo")
	db := s.Controller
	user := cfg.Principals[caller.Principal]
	raw := maps.Clone(base)
	contractFields := maps.Clone(base["worker_contract"].(map[string]any))
	contractFields["commit_on_completion"] = true
	contractFields["acceptance"] = []any{map[string]any{"id": "host", "kind": "command", "description": "verify offline result", "checks": [][]string{{"/usr/bin/true"}}}}
	raw["worker_contract"] = contractFields
	for _, site := range []ports.NodeID{"local", "west"} {
		t.Run(string(site), func(t *testing.T) {
			key := ports.RequestKey("repair-" + string(site))
			source := ports.SpecSource{RepoAlias: "demo", Node: &site, RawSpec: []byte(jsonText(t, raw))}
			receipt, err := service.Submit(ctx, caller, ports.SubmitRequest{SpecSource: source, Key: &key})
			must(t, err)
			id := receipt.Task.ID
			task, err := db.ClusterTask(ctx, id)
			must(t, err)
			if task.Task.Owner != user.Name || task.Placement.Node.Node != site || !task.Spec.Contract.CommitOnCompletion {
				t.Fatal("repair lost owner or site")
			}
			lease, e := db.ClaimTaskByID(ctx, id, "repair-driver", time.Minute)
			must(t, e)
			if lease == nil {
				t.Fatal("missing execution lease")
			}
			defer func() { must(t, db.ReleaseLease(ctx, *lease)) }()
			var node interface {
				cluster.NodeAuthority
				ports.ClusterGitFence
			} = db
			if site == "west" {
				node = remote
			}
			checkSite, e := db.VerifyHostCheckSite(ctx, task.Placement.Node, task.Placement.Node, task.Task.Owner, task.Placement.Repo)
			must(t, e)
			if checkSite != task.Spec.Repo {
				t.Fatal("standalone check changed repository")
			}
			must(t, db.WithHostCheckDispatch(ctx, lease, nil, task.Placement.Node, task.Placement.Node, func(_ context.Context, live ports.ClusterTask, _ ports.ParentSnapshot, _ ports.Revision, grant func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error {
				if live.Task.Owner != user.Name {
					t.Fatal("host check lost original standalone owner")
				}
				repo, err := grant(user.Name, live.Placement.Repo)
				if err == nil && repo != checkSite {
					t.Fatal("standalone dispatch changed site")
				}
				_, wrong := grant("@local", live.Placement.Repo)
				requireCode(t, wrong, ports.ErrForbidden)
				return err
			}))
			cmd, e := node.PendingCommand(ctx, id)
			must(t, e)
			if cmd == nil || cmd.Principal != user.Name {
				t.Fatal("missing original command")
			}
			run, e := contract.NewID("run")
			must(t, e)
			rb := ports.RunBinding{Task: task.Task, RunID: ports.RunID(run)}
			must(t, node.BeginInputPublication(ctx, *lease, rb, ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}))
			cmd.State = ports.CommandAcknowledged
			cmd.Result = []byte(jsonText(t, map[string]any{"ok": true, "data": map[string]any{"run_id": run}}))
			must(t, node.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: cmd}))
			observed := ports.StatusView{Task: ports.TaskSummary{Task: task.Task}, Document: []byte(jsonText(t, map[string]any{
				"status": "blocked", "reason": ports.ErrLandingRepairRequired, "execution": map[string]any{"state": "idle", "verified": true, "run_id": run}}))}
			for range 2 {
				must(t, node.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Snapshot: &observed}))
			}
			page, e := db.CommandHistory(ctx, id, ports.InputPage{})
			must(t, e)
			if len(page.Items) != 2 || page.Items[1].Kind != ports.CommandResume || page.Items[1].Principal != user.Name ||
				!decode[map[string]bool](t, page.Items[1].Payload)["automatic"] {
				t.Fatalf("recovery journal: %+v", page.Items)
			}
			next, e := db.ClusterTask(ctx, id)
			must(t, e)
			if next.Placement.Node != task.Placement.Node || !next.Placement.Reserved {
				t.Fatal("repair moved away from the original site")
			}
			resume := page.Items[1]
			request := ports.LeaseCommand{Lease: *lease, Command: resume.ID, Node: next.Placement.Node, Version: resume.Version}
			preparation := request
			preparation.Prepare = true
			reserve := func(context.Context, ports.ClusterTask, ports.CommandRecord) error { return nil }
			must(t, node.WithTaskCommandFence(ctx, preparation, reserve))
			issue := func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error { return nil }
			must(t, node.WithTaskCommandInputs(ctx, request, issue))
			if site == "west" {
				// Hold a real reverse fence across listener shutdown. Even
				// with an identical enrollment a new proxy cannot finish it.
				entered := false
				err := node.WithTaskCommandInputs(ctx, request, func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error {
					entered = true
					restart()
					return nil
				})
				if !entered || err == nil {
					t.Fatalf("old session retained after restart: entered=%v err=%v", entered, err)
				}
				must(t, node.WithTaskCommandInputs(ctx, request, issue))
			}
			must(t, s.PublishExecutionGrants(ctx, auth.Config{}))
			requireCode(t, node.WithTaskCommandFence(ctx, preparation, reserve), ports.ErrForbidden)
			must(t, node.WithTaskCommandFence(ctx, request, reserve))
			requireCode(t, db.WithTaskCommandInputs(ctx, request, issue), ports.ErrForbidden)
			_, err = db.VerifyHostCheckSite(ctx, task.Placement.Node, task.Placement.Node, task.Task.Owner, task.Placement.Repo)
			requireCode(t, err, ports.ErrForbidden)
			// A terminal journal receipt can always be reconciled.
			resume.State = ports.CommandFailed
			resume.Result = []byte(`{"ok":false}`)
			must(t, node.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: &resume, Snapshot: &observed}))
			final, e := db.ClusterTask(ctx, id)
			must(t, e)
			must(t, s.PublishExecutionGrants(ctx, cfg))
			if final.Placement.Reserved || final.Placement.Node != task.Placement.Node {
				t.Fatal("reconciliation lost original placement")
			}
		})
	}
}

// Hold scheduling while the test exercises admission, queued material edits
// and the node's publication protocol under a caller's actual grants.
func queuedOwnerService(t *testing.T, ctx context.Context, s *host.Services, cfg auth.Config, alias ports.RepoAlias) (cluster.Service, ports.Caller) {
	t.Helper()
	cp, err := s.OpenLocalController(ctx)
	must(t, err)
	t.Cleanup(func() { must(t, cp.Close()) })
	user := cfg.Principals["fixture"]
	service := cp.Service
	service.Wake = nil
	sites := map[ports.NodeID]map[ports.RepoAlias]bool{"local": {alias: user.Repos[alias]}}
	for node, aliases := range user.NodeGrants {
		sites[node] = map[ports.RepoAlias]bool{}
		for _, repo := range aliases {
			sites[node][repo] = true
		}
	}
	grant := cluster.PrincipalGrant{Scopes: user.Scopes, Repositories: sites}
	service.Auth = cluster.Grants{Authority: cp.Store, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{user.Name: grant}}
	return service, auth.NetworkCaller(user, ports.OriginREST, ports.ClusterAuthority)
}
