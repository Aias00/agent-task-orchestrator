package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func (f *taskHistoryFixture) goalSpec(id ports.TaskID, objective string, criteria ...ports.Criterion) {
	f.t.Helper()
	doc, err := json.Marshal(map[string]any{"schema_version": 1, "worker_contract": map[string]any{
		"objective": objective, "acceptance": criteria, "scope": "private worker instructions",
	}})
	historyMust(f.t, err)
	f.exec("UPDATE tasks SET spec_json=?,spec_sha256=? WHERE id=?", string(doc), contract.SHA256(doc), id)
}

func (f *taskHistoryFixture) goalShow(id ports.TaskID) ports.TaskGoalView {
	f.t.Helper()
	return historyDecode[ports.TaskGoalView](f.t, f.run("", "goal", "show", string(id)))
}

func (f *taskHistoryFixture) goalCheck(id ports.TaskID, criterion, state string) ports.RunID {
	f.t.Helper()
	ctx := f.t.Context()
	row, err := f.services.Local.Task(ctx, id)
	historyMust(f.t, err)
	snapshot, err := f.services.Queries.Git.Snapshot(ctx, record.BoundWorktree(row.Summary.Task, *row.Worktree))
	historyMust(f.t, err)
	input := contract.SHA256([]byte("[]"))
	var run ports.RunID
	if state == "passed" {
		run = f.settle(id, "completed", "completed", nil)
		f.exec(`UPDATE tasks SET product_json=? WHERE id=?`, fmt.Sprintf(
			`{"product_id":%q,"base":%q,"run_id":%q,"task_input":{"revision":0,"sha256":%q,"run_id":%q}}`, snapshot.ID, row.Spec.Base, run, input, run), id)
	} else {
		run = f.settle(id, "blocked", "blocked", "CHECKS_FAILED")
		f.exec(`INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'task_input_snapshot',?,1)`,
			id, run, fmt.Sprintf(`{"revision":0,"sha256":%q}`, input))
	}
	f.exec(`INSERT INTO checks(id,task_id,run_id,criterion_id,state,receipt_id,output_excerpt,attempt,diagnostic_json,product_id,base_commit,created_at)
		VALUES(?,?,?,?,?,?,'private output',1,?,?,?,1)`, int(id[len(id)-1]), id, run, criterion, state,
		contract.SHA256([]byte(id)), `{"invocations":[{"argv":["private command"],"returncode":0,"passed":true}]}`, snapshot.ID, row.Spec.Base)
	dispatch := fmt.Sprintf(`{"check_binding":{"version":1,"source_instance":"local","spec_sha256":%q},"source":"checks","attempt":1,"product_id":%q,"base_commit":%q,"input_sha256":%q,"input_revision":0}`,
		row.Spec.Digest, snapshot.ID, row.Spec.Base, input)
	f.exec("INSERT INTO events(id,task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,'verification_dispatch_open',?,1)",
		int(id[len(id)-1])*10, id, run, dispatch)
	f.exec("INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'checks_finished',?,1)", id, run,
		fmt.Sprintf(`{"dispatch_id":%d,"attempt":1,"product_id":%q,"input_revision":0,"input_sha256":%q,"check_row_ids":[%d]}`,
			int(id[len(id)-1])*10, snapshot.ID, input, int(id[len(id)-1])))
	return run
}

func TestGoalLineageAndCoverage(t *testing.T) {
	f := newTaskHistoryFixture(t)
	original, _ := f.add(1, f.repo, f.base, true)
	first, _ := f.add(2, f.repo, f.base, false)
	second, _ := f.add(3, f.repo, f.base, false)
	third, _ := f.add(4, f.repo, f.base, true)
	branch, _ := f.add(5, f.repo, f.base, true)
	unrelated, _ := f.add(6, f.repo, f.base, false)
	reviewer, _ := f.add(7, f.repo, f.base, true)
	cmd := func(id string) ports.Criterion {
		return ports.Criterion{ID: id, Kind: ports.CommandCriterion, Description: "Verify stable results", Checks: [][]string{{"private command"}}}
	}
	f.goalSpec(original, "Preserve the original delivery objective", cmd("behavior"), ports.Criterion{ID: "review", Kind: ports.ManualCriterion})
	f.goalSpec(first, "Rewrite the method", cmd("behavior"))
	f.goalSpec(second, "Rewrite the method again", cmd("behavior"))
	f.goalSpec(third, "Move the implementation", cmd("regression"))
	f.goalSpec(branch, "Try a competing fix", cmd("variant"))
	f.goalSpec(unrelated, "Preserve the original delivery objective", cmd("behavior"))
	f.goalSpec(reviewer, "Review the delivered behavior", ports.Criterion{ID: "approval", Kind: ports.ManualCriterion})
	oldRun := f.goalCheck(original, "behavior", "passed")
	f.run("", "goal", "link", string(first), "--after", string(original))
	f.run("", "supersede", string(first), "--by", string(second), "--reason", "Record second revision")
	// Seed the same native receipts produced by an independent retry submission.
	secondRun := f.settle(second, "blocked", "failed", ports.ErrChecksRequired)
	retry, err := json.Marshal(ports.RetryRelation{Source: ports.RetrySource{Task: second, Run: secondRun}, Replacement: third})
	historyMust(t, err)
	f.exec("INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'retry_predecessor',?,1),(?,'retry_replacement',?,1)",
		third, string(retry), second, string(retry))
	f.exec("INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'retry_replacement',?,1)", second, string(retry))
	link := []string{"goal", "link", string(third), "--after", string(second), "--covers", "behavior=regression"}
	firstLink := f.run("", link...)
	if again := f.run("", link...); !bytes.Equal(firstLink, again) {
		t.Fatal("explicit link replay changed the association")
	}
	f.run(ports.ErrBindingChanged, "goal", "link", string(original), "--after", string(third))
	f.run(ports.ErrUsage, "goal", "link", string(branch), "--after", string(third), "--covers", "review=variant")
	f.run("", "archive", string(original), "--reason", "Archive historical work")
	view := f.goalShow(third)
	if view.Anchor != original || view.Objective != "Preserve the original delivery objective" || len(view.Tasks) != 4 || len(view.Edges) != 4 {
		t.Fatalf("three rewrites lost the original goal or included unrelated text: %+v", view)
	}
	if row := view.Criteria[0]; row.State != "uncovered" || len(row.Evidence) != 2 ||
		row.Evidence[0].State != "stale" || row.Evidence[0].Run == nil || *row.Evidence[0].Run != oldRun {
		t.Fatalf("archive, supersession or matching IDs revived old evidence: %+v", row)
	}
	if !view.Tasks[0].Archived || len(view.Tasks[0].Decisions) == 0 || view.Tasks[3].Next.Task != third {
		t.Fatalf("progress lost visibility receipts or handoff: %+v", view.Tasks)
	}
	f.goalCheck(third, "regression", "passed")
	view = f.goalShow(third)
	if view.Criteria[0].State != "covered" || view.Criteria[1].State != "uncovered" {
		t.Fatalf("explicit current coverage or original manual criterion missing: %+v", view.Criteria)
	}
	f.run("", "goal", "link", string(branch), "--after", string(second), "--covers", "behavior=variant")
	f.goalCheck(branch, "variant", "failed")
	if view := f.goalShow(branch); view.Criteria[0].State != "conflict" {
		t.Fatalf("opposed current evidence was silently selected: %+v", view.Criteria)
	}
	f.run("", "goal", "link", string(reviewer), "--with", string(third), "--covers", "review=approval")
	reviewRun := f.settle(reviewer, "completed", "completed", nil)
	row, err := f.services.Local.Task(t.Context(), reviewer)
	historyMust(t, err)
	product, err := f.services.Queries.Git.Snapshot(t.Context(), record.BoundWorktree(row.Summary.Task, *row.Worktree))
	historyMust(t, err)
	f.exec(`UPDATE tasks SET product_json=? WHERE id=?`,
		fmt.Sprintf(`{"product_id":%q,"base":%q,"run_id":%q,"task_input":{"revision":0,"sha256":%q,"run_id":%q}}`,
			product.ID, row.Spec.Base, reviewRun, contract.SHA256([]byte("[]")), reviewRun), reviewer)
	f.run("", "accept", string(reviewer))
	if got := f.goalShow(reviewer).Criteria[1]; got.State != "covered" || !slices.ContainsFunc(got.Evidence, func(e ports.TaskGoalEvidence) bool {
		return e.Task == reviewer && e.Source == ports.ProofHuman && e.State == "passed" && e.Receipt != ""
	}) {
		t.Fatalf("current manual acceptance missing: %+v", got)
	}

	f.exec("UPDATE task_goal_links SET previous_task_id=? WHERE task_id=?", "task-ffffffffffffffffffffffffffffffff", first)
	if view := f.goalShow(first); view.Anchor != "" || !slices.Contains(view.Issues, "broken_link") {
		t.Fatalf("missing predecessor silently became the goal: %+v", view)
	}
	f.exec("UPDATE task_goal_links SET previous_task_id=? WHERE task_id=?", third, first)
	if view := f.goalShow(third); view.Anchor != "" || !slices.Contains(view.Issues, "lineage_cycle") {
		t.Fatalf("cycle silently resolved: %+v", view)
	}

	parent := f.addParent()
	if view := f.goalShow(parent.Children[0].Task.ID); view.Anchor != parent.Task.ID ||
		len(view.Tasks) != len(parent.Children)+2 || len(view.Edges) != len(parent.Children)+1 {
		t.Fatalf("parent DAG did not anchor member: %+v", view)
	}
}

func TestGoalAccessAndStaleEvidence(t *testing.T) {
	f := newTaskHistoryFixture(t)
	public, checkout := f.add(1, f.repo, f.base, true)
	other, base := f.newRepo("other")
	private, _ := f.add(2, other, base, false)
	support, _ := f.add(3, f.repo, f.base, false)
	criterion := ports.Criterion{ID: "check", Kind: ports.CommandCriterion, Description: "/private/path", Checks: [][]string{{"private command"}}}
	f.goalSpec(public, "Check the new task", criterion)
	f.goalSpec(private, "Operator token=synthetic-secret", criterion)
	if view := f.goalShow(public); view.Anchor != public || len(view.Edges) > 0 || len(view.Criteria) != 1 {
		t.Fatalf("unlinked goal: %+v", view)
	}
	var tables int
	historyMust(t, f.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='task_goal_links'").Scan(&tables))
	if tables != 0 {
		t.Fatal("show installed a table")
	}
	f.run("", "goal", "link", string(public), "--after", string(private), "--covers", "check=check")
	var version int
	historyMust(t, f.db.QueryRow("PRAGMA user_version").Scan(&version))
	if version != ports.LocalSchemaVersion {
		t.Fatalf("goal link changed the ledger schema to %d", version)
	}
	firstRun := f.goalCheck(public, "check", "passed")
	f.run("", "goal", "link", string(support), "--with", string(public))
	if view := f.goalShow(support); view.Anchor != private || view.Criteria[0].State != "covered" {
		t.Fatalf("association invalidated current evidence: %+v", view)
	}
	if view := f.goalShow(public); view.Criteria[0].State != "covered" || view.Objective != "" || view.Criteria[0].Description != "" {
		t.Fatalf("current evidence or text filtering failed: %+v", view)
	}
	historyMust(t, os.WriteFile(filepath.Join(checkout, "local-change"), []byte("modified"), 0600))
	if view := f.goalShow(public); view.Criteria[0].State != "uncovered" || view.Criteria[0].Evidence[0].Reason != "product_unverified" {
		t.Fatalf("dirty checkout retained coverage: %+v", view.Criteria)
	}
	historyMust(t, os.Remove(filepath.Join(checkout, "local-change")))
	nextRun := ports.RunID("run-ffffffffffffffffffffffffffffffff")
	f.exec("INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at) VALUES(?,?,'recheck','settled','failed',3,4)", nextRun, public)
	f.exec("UPDATE tasks SET active_run_id=?,status='blocked',revision=revision+1 WHERE id=?", nextRun, public)
	view := f.goalShow(public)
	if row := view.Criteria[0]; row.State != "uncovered" || row.Evidence[0].State != "stale" ||
		row.Evidence[0].Run == nil || *row.Evidence[0].Run != firstRun {
		t.Fatalf("old run still covered the criterion: %+v", row)
	}
	f.exec(fmt.Sprintf("PRAGMA user_version=%d", ports.LocalSchemaVersion))
	principal := auth.Principal{Name: "goal-reader", Token: "synthetic-goal-token", Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"demo": true}}
	trust := host.LocalTrust{Rows: f.services.Local, Parents: f.services.Parents, Repos: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
	f.services.Queries.Auth, f.services.Gateway.Backend.Authorizer = trust, trust
	cfg := auth.Config{AllowedHosts: map[string]bool{"example.com": true}, Principals: map[ports.PrincipalID]auth.Principal{principal.Name: principal}}
	handler := (&rest.Service{Config: cfg, Gateway: f.services.Gateway, Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	request := func(id ports.TaskID) (int, envelope.Result) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+string(id)+"/goal", nil)
		req.Header.Set("Authorization", "Bearer "+principal.Token)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res.Code, historyDecode[envelope.Result](t, res.Body.Bytes())
	}
	code, denied := request(private)
	if code != http.StatusNotFound || denied.Error == nil || denied.Error.TaskID != nil {
		t.Fatalf("private goal was disclosed: HTTP %d %+v", code, denied)
	}
	code, reply := request(public)
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("authorized goal unavailable: HTTP %d %+v", code, reply)
	}
	data := string(reply.Data)
	for _, text := range []string{string(private), "synthetic-secret", "private command", "private output", "private worker instructions", "/private/path", checkout} {
		if strings.Contains(data, text) {
			t.Fatalf("goal response exposed %q: %s", text, data)
		}
	}
	if view := historyDecode[ports.TaskGoalView](t, reply.Data); view.Anchor != public || len(view.Edges) != 1 || len(view.Tasks) != 2 || len(view.Issues) != 0 {
		t.Fatalf("authorization was applied after projection: %+v", view)
	}
	ctx := auth.WithPrincipal(t.Context(), principal)
	if _, err := f.services.Queries.TaskGoal(ctx, auth.NetworkCaller(principal, ports.OriginREST, ports.ClusterAuthority), public); contract.PublicError(err).Code != ports.ErrForbidden {
		t.Fatalf("cluster caller read the local goal: %v", err)
	}
}
