package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestServiceTaskTraceCompatibility(t *testing.T) {
	f := newLocal(t)
	hidden := ports.Repository{Root: filepath.Join(f.root, "other"), Key: "hidden"}
	f.seed(t, taskOne, "", f.repo)
	f.seed(t, taskTwo, "", hidden)
	db := serviceSQL(t, f.path)
	tx, err := db.BeginTx(f.ctx, nil)
	must(t, err)
	defer tx.Rollback()
	for i := range 224 {
		for _, id := range []ports.TaskID{taskOne, taskTwo} {
			_, err := tx.ExecContext(f.ctx, `INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'synthetic_trace',?,1)`, id, fmt.Sprintf(`{"index":%d}`, i))
			must(t, err)
		}
	}
	must(t, tx.Commit())
	path := "/api/v1/tasks/" + string(taskOne)
	rest := func(op, query string) envelope.Result {
		return replyFrom(t, f.handler(), request(f.ctx, "GET", path+"/"+op+query, "", ""))
	}
	mcp := func(args map[string]any) envelope.Result {
		args["task_id"], args["section"] = taskOne, "trace"
		return serviceMCPCall(t, f, "evidence", args)
	}
	legacy := rest("trace", "")
	requireReply(t, legacy, "")
	shape := decode[serviceSchema](t, legacy.Data)
	shape.keys(t, "task_id", "events")
	type event struct {
		ID     int64
		Kind   string
		Detail struct{ Index int }
	}
	recent := decode[[]event](t, shape["events"])
	if len(recent) != 200 || recent[0].Detail.Index != 24 || recent[199].Detail.Index != 223 {
		t.Fatalf("legacy trace tail: %d events", len(recent))
	}
	compare := func(want envelope.Result, replies ...envelope.Result) {
		t.Helper()
		requireReply(t, want, "")
		for _, got := range replies {
			requireReply(t, got, "")
			if !reflect.DeepEqual(decode[any](t, got.Data), decode[any](t, want.Data)) {
				t.Fatal("trace disagrees between CLI, REST or evidence")
			}
		}
	}
	compare(legacy, rest("evidence", "?section=trace"), serviceCLI(t, f, "project", "trace", string(taskOne)))
	var seen []event
	var cursor int64
	for i := range 12 {
		trace := rest("trace", fmt.Sprintf("?cursor=%d&limit=20", cursor))
		result := mcp(map[string]any{"cursor": cursor, "limit": 20})
		compare(trace, result, rest("evidence", fmt.Sprintf("?section=trace&cursor=%d&limit=20", cursor)))
		data := decode[struct {
			Events []event
			Next   *int64 `json:"next_cursor"`
		}](t, result.Data)
		for _, e := range data.Events {
			if e.ID <= cursor || e.Kind != "synthetic_trace" || e.Detail.Index != len(seen) {
				t.Fatalf("unexpected event at cursor %d: %+v", cursor, e)
			}
			seen = append(seen, e)
			cursor = e.ID
		}
		if len(data.Events) != min(20, 224-i*20) || (data.Next == nil) != (i == 11) || data.Next != nil && *data.Next != cursor {
			t.Fatalf("incorrect page %d", i)
		}
	}
	terminal := rest("trace", fmt.Sprintf("?cursor=%d&limit=20", seen[203].ID))
	terminalData := decode[serviceSchema](t, terminal.Data)
	terminalData.expects(t, "next_cursor", "null")
	if !reflect.DeepEqual(seen[204:], decode[[]event](t, terminalData["events"])) {
		t.Fatal("full last page carried a false continuation")
	}
	empty := mcp(map[string]any{"cursor": int64(math.MaxInt64)})
	shape = decode[serviceSchema](t, empty.Data)
	shape.expects(t, "events", "[]")
	shape.expects(t, "next_cursor", "null")
	page := rest("trace", "?limit=1")
	compare(page, serviceCLI(t, f, "project", "trace", string(taskOne), "--limit", "1"),
		serviceCLI(t, f, "project", "evidence", string(taskOne), "--section", "trace", "--limit", "1"))
	unchanged := serviceEvidenceWitness(t, f, taskOne)
	for _, args := range []map[string]any{{"cursor": -1}, {"cursor": json.Number("9223372036854775808")}, {"cursor": true}, {"cursor": "1"}, {"limit": 0}, {"limit": 21}, {"limit": 1.5}, {"review_id": 1}} {
		requireReply(t, mcp(args), ports.ErrUsage)
	}
	requireReply(t, rest("trace", "?limit=0"), ports.ErrUsage)
	requireReply(t, serviceCLI(t, f, "project", "trace", string(taskOne), "--cursor", "-1"), ports.ErrUsage)
	requireReply(t, replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(taskTwo)+"/evidence?section=trace&cursor=0&limit=1", "", "")), ports.ErrNotFound)
	unchanged(t)
}

func TestServiceListLegacyProjection(t *testing.T) {
	f := newLocal(t)
	configureAdmission(t, f)
	f.seed(t, taskOne, "", f.repo)
	f.seed(t, taskTwo, "", ports.Repository{Root: filepath.Join(f.root, "other"), Key: "hidden"})
	db := serviceSQL(t, f.path)
	for _, legacy := range []bool{false, true} {
		var blocker any
		if legacy {
			blocker = "CHECKS_FAILED"
		}
		_, err := db.ExecContext(f.ctx, "UPDATE tasks SET status='completed',reason=? WHERE id=?", blocker, taskOne)
		must(t, err)
		state, err := f.store.Task(f.ctx, taskOne)
		must(t, err)
		if state.LegacyAdvisoryCompletion != legacy {
			t.Fatal("legacy task row was not recognized")
		}
		local := serviceCLI(t, f, "list", "--repo", f.repo.Root)
		api := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks", "", ""))
		for _, c := range []struct {
			reply envelope.Result
			repo  string
		}{{local, f.repo.Root}, {api, "demo"}} {
			requireReply(t, c.reply, "")
			shape := decode[serviceSchema](t, c.reply.Data)
			shape.keys(t, "tasks", "next_cursor")
			shape.expects(t, "next_cursor", "null")
			rows := shape.values(t, "tasks")
			if len(rows) != 1 {
				t.Fatalf("filtered list contains %d tasks", len(rows))
			}
			rows[0].keys(t, "task_id", "repo", "status", "updated_at", "reason")
			rows[0].expects(t, "task_id", fmt.Sprintf("%q", taskOne))
			rows[0].expects(t, "repo", fmt.Sprintf("%q", c.repo))
			rows[0].expects(t, "status", `"completed"`)
			if legacy {
				rows[0].expects(t, "reason", `"CHECKS_FAILED"`)
			} else {
				rows[0].expects(t, "reason", "null")
			}
		}
	}
}

func TestServiceListUsesRepositoryGrantForParentMembers(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	g.seed(t, taskOne, "", g.repo)
	snap := g.tick(t)
	if snap.Task.Owner != "fixture" || len(snap.Children) != 1 || len(g.launches) != 1 {
		t.Fatal("fixture failed to materialize another principal's child")
	}
	g.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: g.authority}}
	trust := host.LocalTrust{Rows: g.store, Repos: g.queries.Repos, Parents: g.authority}
	g.queries.Auth, g.gw.Backend.Authorizer = trust, trust
	bot := auth.Principal{Name: "bot", Token: "synthetic-token", Authority: ports.LocalAuthority, Repos: map[ports.RepoAlias]bool{"demo": true}, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	g.cfg.Principals[bot.Name] = bot
	list := func(query string) []serviceSchema {
		r := request(g.ctx, "GET", "/api/v1/tasks"+query, "", "")
		r.Header.Set("Authorization", "Bearer "+bot.Token)
		rep := replyFrom(t, g.handler(), r)
		requireReply(t, rep, "")
		return decode[serviceSchema](t, rep.Data).values(t, "tasks")
	}
	rows := map[ports.TaskID]serviceSchema{}
	for _, row := range list("") {
		rows[decode[ports.TaskID](t, row["task_id"])] = row
	}
	if rows[taskOne] == nil || rows[g.parentID] == nil || rows[snap.Children[0].Task.ID] == nil {
		t.Fatal("same-repository read grant did not show parent and child")
	}
	child := rows[snap.Children[0].Task.ID]
	child.expects(t, "role", `"child"`)
	child.expects(t, "parent_task_id", fmt.Sprintf("%q", g.parentID))
	if len(list("?parent_task_id="+string(g.parentID))) == 0 {
		t.Fatal("same-repo parent filter has no members")
	}
}

func TestServiceScopedInboxProjection(t *testing.T) {
	f := newLocal(t)
	hidden := ports.Repository{Root: filepath.Join(f.root, "hidden"), Key: "hidden"}
	const sibling ports.TaskID = "task-00000000000000000000000000000003"
	ids := []ports.TaskID{taskOne, sibling, taskTwo}
	questions := map[ports.RequestID]ports.TaskID{}
	var own ports.RequestID
	for _, id := range ids {
		repo := f.repo
		if id == taskTwo {
			repo = hidden
		}
		f.seed(t, id, "", repo)
		q, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: id, Kind: "permission", Text: "Proceed?", Reason: "Synthetic", Continuation: pointer("Resume"), PurposeRef: pointer("private-purpose")}, nil)
		must(t, err)
		questions[q.ID] = id
		if id == taskOne {
			own = q.ID
		}
	}
	local := serviceCLI(t, f, "inbox")
	requireReply(t, local, "")
	localView := decode[serviceSchema](t, local.Data)
	localView.keys(t, "requests", "count", "next_cursor")
	localView.expects(t, "next_cursor", "null")
	localView.expects(t, "count", "3")
	assertInboxRow := func(row serviceSchema) {
		t.Helper()
		row.keys(t, "request_id", "task_id", "kind", "question", "reason", "continuation", "created_at", "occurrence")
		id := decode[ports.RequestID](t, row["request_id"])
		row.expects(t, "task_id", fmt.Sprintf("%q", questions[id]))
		row.expects(t, "question", `"Proceed?"`)
		row.expects(t, "continuation", `"Resume"`)
		occurrence := decode[ports.DecisionOccurrence](t, row["occurrence"])
		if occurrence.ID == "" || occurrence.Kind != ports.CommandAnswer || occurrence.TaskID != questions[id] || occurrence.QuestionID != id {
			t.Fatalf("unbound inbox occurrence: %+v", occurrence)
		}
	}
	seen := map[ports.RequestID]bool{}
	for _, row := range localView.values(t, "requests") {
		assertInboxRow(row)
		seen[decode[ports.RequestID](t, row["request_id"])] = true
	}
	if len(seen) != len(questions) {
		t.Fatal("CLI missed open questions")
	}
	inbox := func(id ports.TaskID) envelope.Result {
		return replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(id)+"/inbox", "", ""))
	}
	got := inbox(taskOne)
	requireReply(t, got, "")
	scope := decode[serviceSchema](t, got.Data)
	scope.keys(t, "requests", "count", "next_cursor", "task_id", "unavailable")
	scope.expects(t, "count", "1")
	scope.expects(t, "unavailable", "[]")
	visible := scope.values(t, "requests")
	if len(visible) != 1 {
		t.Fatal("scoped inbox returned sibling questions")
	}
	assertInboxRow(visible[0])
	visible[0].expects(t, "request_id", fmt.Sprintf("%q", own))
	requireReply(t, inbox(taskTwo), ports.ErrNotFound)
	_, err := f.store.RecordAnswer(f.ctx, taskOne, ports.AnswerRequest{QuestionID: own, Answer: "Yes"})
	must(t, err)
	got = inbox(taskOne)
	requireReply(t, got, "")
	scope = decode[serviceSchema](t, got.Data)
	scope.expects(t, "requests", "[]")
	scope.expects(t, "count", "0")
}

func TestServiceDiffKeepsBoundedGoProjection(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires isolated Git integration")
	}
	f := newLocal(t)
	must(t, os.MkdirAll(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	base := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	b := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	spec := ports.FrozenSpec{Repo: f.repo, Base: base, Document: json.RawMessage(`{"worker_contract":{"acceptance":[]}}`)}
	spec.Digest = contract.SHA256(spec.Document)
	r := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	wt, err := r.Create(f.ctx, b, spec)
	must(t, err)
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b}, Spec: spec, Worktree: &wt}})
	must(t, err)
	_, err = serviceSQL(t, f.path).ExecContext(f.ctx, "UPDATE tasks SET status='completed',reason='CHECKS_FAILED' WHERE id=?", taskOne)
	must(t, err)
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	if !row.LegacyAdvisoryCompletion {
		t.Fatal("fixture failed to create a legacy advisory completion")
	}
	f.queries.Git = r
	must(t, os.WriteFile(filepath.Join(wt.Path, "synthetic.txt"), []byte("synthetic patch\n"), 0600))
	for _, stat := range []bool{false, true} {
		argv := []string{"project", "diff", string(taskOne)}
		if stat {
			argv = append(argv, "--stat")
		}
		local := serviceCLI(t, f, argv...)
		requireReply(t, local, "")
		api := replyFrom(t, f.handler(), request(f.ctx, "GET", fmt.Sprintf("/api/v1/tasks/%s/diff?stat=%t", taskOne, stat), "", ""))
		requireReply(t, api, "")
		if !bytes.Equal(local.Data, api.Data) {
			t.Fatal("diff shares a different projection across surfaces")
		}
		data := decode[serviceSchema](t, api.Data)
		for _, absent := range []string{"status", "patch", "branch", "worktree_state", "summary"} {
			data.expects(t, absent, "")
		}
		if (data["patch_bytes"] == nil) != stat {
			t.Fatalf("stat=%t: %s", stat, api.Data)
		}
		data.expects(t, "base", fmt.Sprintf("%q", base))
	}
}
