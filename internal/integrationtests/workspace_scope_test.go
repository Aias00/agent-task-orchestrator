package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	atohttp "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const workspaceSpec = `{"schema_version":1,"worker_contract":{"objective":"Write report.md","scope":"Task workspace","authorization":"Write the requested report","acceptance":[{"id":"report","kind":"manual","description":"Review the report"}]},"materials":["Synthetic source data"]}`

func TestStandaloneWorkspaceAcrossRESTAndMCP(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 for isolated Git worktrees")
	}
	f := newLocal(t)
	f.app.WorkspaceDir = filepath.Join(f.root, "task-workspaces")
	f.app.CreateWorkspace = gitops.CreateWorkspace
	f.app.Locks = platform.Locks{}
	repo := &gitops.Repository{
		WorktreesDir:  filepath.Join(f.root, "worktrees"),
		ArtifactsDir:  filepath.Join(f.root, "artifacts"),
		CanonicalJSON: contract.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		},
	}
	f.app.Worktrees, f.app.Products, f.queries.Git = repo, repo, repo
	trust := host.LocalTrust{Rows: f.store, Repos: f.queries.Repos, WorkspaceDir: f.app.WorkspaceDir}
	f.app.Authorization, f.queries.Auth, f.gw.Backend.Authorizer = trust, trust, trust
	p := f.cfg.Principals["fixture"]
	p.TaskWorkspaces = true
	f.cfg.Principals[p.Name] = p
	for _, name := range []ports.PrincipalID{"other", "reviewer"} {
		copy := p
		copy.Name, copy.Token, copy.TaskWorkspaces = name, string(name)+"-token", false
		if name == "reviewer" {
			copy.WorkspaceOwners = map[ports.PrincipalID]bool{"fixture": true}
		}
		f.cfg.Principals[name] = copy
	}
	var launches int
	f.app.Launcher = launchFunc{launch: func(ctx context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		run := f.claim(t, prep.Task.ID, prep.RunID)
		rows, err := f.store.StoredInputs(ctx, prep.Task.ID)
		must(t, err)
		if len(rows) != 1 || rows[0].Text != "Synthetic source data" {
			t.Fatalf("input was not committed before launch: %+v", rows)
		}
		must(t, os.WriteFile(filepath.Join(prep.Worktree.Path, "report.md"), []byte("Synthetic report\n"), 0600))
		row, err := f.store.Task(ctx, prep.Task.ID)
		must(t, err)
		_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, State: "blocked"})
		must(t, err)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	handler := (&atohttp.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.NetworkOperations(ports.LocalAuthority), MCPPath: "/mcp"}).NewHandler()
	body := `{"spec":` + workspaceSpec + `}`
	valid := replyFrom(t, handler, request(f.ctx, "POST", "/api/v1/validate", body, ""))
	requireReply(t, valid, "")
	if !bytes.Contains(valid.Data, []byte(`"workspace":true`)) {
		t.Fatalf("workspace validation: %s", valid.Data)
	}
	if _, err := os.Stat(f.app.WorkspaceDir); !os.IsNotExist(err) {
		t.Fatalf("validation created workspace state: %v", err)
	}
	first := replyFrom(t, handler, request(f.ctx, "POST", "/api/v1/tasks", body, "ordinary-report"))
	requireReply(t, first, "")
	id := decode[struct {
		ID string `json:"task_id"`
	}](t, first.Data).ID
	if !contract.ValidID(id, "task") || bytes.Contains(first.Data, []byte(f.root)) {
		t.Fatalf("invalid public submission: %s", first.Data)
	}
	mcp := request(f.ctx, "POST", "/mcp", fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ato_submit","arguments":{"spec":%s,"request_id":"ordinary-report"}}}`, workspaceSpec), "")
	mcp.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, mcp)
	rpc := decode[struct {
		Result struct{ Content []struct{ Text string } }
	}](t, w.Body.Bytes())
	if len(rpc.Result.Content) != 1 {
		t.Fatalf("MCP did not return submission receipt: %s", w.Body)
	}
	replayed := decode[envelope.Result](t, []byte(rpc.Result.Content[0].Text))
	requireReply(t, replayed, "")
	if !bytes.Equal(first.Data, replayed.Data) || launches != 1 {
		t.Fatalf("REST/MCP replay was not stable: %s / %s, launches=%d", first.Data, replayed.Data, launches)
	}
	call := func(method, suffix, body, key, token string) envelope.Result {
		r := request(f.ctx, method, "/api/v1/tasks/"+id+suffix, body, key)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return replyFrom(t, handler, r)
	}
	requireReply(t, call("GET", "/surface", "", "", "other-token"), ports.ErrNotFound)
	requireReply(t, call("GET", "/surface", "", "", "reviewer-token"), "")
	requireReply(t, call("GET", "/inputs", "", "", ""), "")
	question, err := f.app.OpenTaskQuestion(f.ctx, ports.TaskID(id), "", ports.AskRequest{
		Kind: "clarification", Question: "Which report should be retained?", Reason: "Synthetic workspace question",
	})
	must(t, err)
	inbox := call("GET", "/inbox", "", "", "")
	requireReply(t, inbox, "")
	if !bytes.Contains(inbox.Data, []byte(question.ID)) {
		t.Fatalf("workspace inbox is missing its question: %s", inbox.Data)
	}
	answerPath := "/questions/" + string(question.ID) + "/answer"
	answer := `{"answer":"Keep report.md."}`
	requireReply(t, call("POST", answerPath, answer, "workspace-answer", "other-token"), ports.ErrNotFound)
	requireReply(t, call("POST", answerPath, answer, "workspace-answer", ""), "")
	answered, err := f.store.Question(f.ctx, question.ID)
	must(t, err)
	if answered.TaskID != ports.TaskID(id) || answered.State != "answered" || answered.Answer == nil || *answered.Answer != "Keep report.md." {
		t.Fatalf("workspace answer was not retained: %+v", answered)
	}
	requireReply(t, call("POST", "/stop", "", "ordinary-stop", ""), "")
	requireReply(t, call("POST", "/resume", "", "ordinary-resume", ""), "")
	if launches != 2 {
		t.Fatalf("resume failed to launch once: %d", launches)
	}
	artifact := call("GET", "/artifact", "", "", "")
	requireReply(t, artifact, "")
	manifest := decode[ports.ArtifactManifest](t, artifact.Data)
	data := call("GET", "/artifacts/"+string(manifest.ID), "", "", "")
	requireReply(t, data, "")
	chunk := decode[ports.ArtifactChunk](t, data.Data)
	if !strings.Contains(string(chunk.Data), "+Synthetic report") || chunk.Manifest.Task != ports.TaskID(id) ||
		chunk.ChunkSHA != contract.SHA256(chunk.Data) {
		t.Fatalf("unexpected artifact: %+v\n%s", chunk.Manifest, chunk.Data)
	}
	missing := request(f.ctx, "POST", "/api/v1/tasks", body, "workspace-denied")
	missing.Header.Set("Authorization", "Bearer other-token")
	requireReply(t, replyFrom(t, handler, missing), ports.ErrForbidden)
	conflictBody, err := json.Marshal(map[string]any{"spec": json.RawMessage(strings.Replace(workspaceSpec, "source data", "changed data", 1))})
	must(t, err)
	requireReply(t, replyFrom(t, handler, request(f.ctx, "POST", "/api/v1/tasks", string(conflictBody), "ordinary-report")), ports.ErrRequestConflict)
	// Admission can be interrupted between seed creation and the task
	// transaction. The original request key recovers the same workspace.
	f.app.CreateWorkspace = func(ctx context.Context, repo ports.Repository) error {
		if err := gitops.CreateWorkspace(ctx, repo); err != nil {
			return err
		}
		return context.Canceled
	}
	interrupted := replyFrom(t, handler, request(f.ctx, "POST", "/api/v1/tasks", body, "workspace-interrupted"))
	requireReply(t, interrupted, ports.ErrRequestUnresolved)
	f.app.CreateWorkspace = gitops.CreateWorkspace
	recovered := replyFrom(t, handler, request(f.ctx, "POST", "/api/v1/tasks", body, "workspace-interrupted"))
	requireReply(t, recovered, "")
	recoveredID := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, recovered.Data).ID
	if interrupted.Error.TaskID == nil || recoveredID != *interrupted.Error.TaskID || recoveredID == ports.TaskID(id) {
		t.Fatalf("recovery changed the reserved task ID: %v, %s", interrupted.Error.TaskID, recoveredID)
	}

	workbench := newIssueWorkbench(t, f)
	issue := workbench.call(t, "POST", "/api/v1/issues", "workspace-issue",
		map[string]any{"project_id": workbench.project.ID, "title": "Report", "objective": "Keep report in its project"})
	requireReply(t, issue, "")
	issueID := decode[ports.Issue](t, issue.Data).ID
	dispatchPath := "/api/v1/issues/" + string(issueID) + "/dispatches"
	queued := workbench.call(t, "POST", dispatchPath, "workspace-issue-dispatch",
		map[string]any{"revision": 1, "purpose": "Report", "spec": json.RawMessage(workspaceSpec), "share": true})
	requireReply(t, queued, "")
	dispatch := decode[ports.DispatchReceipt](t, queued.Data)
	settled, err := workbench.projects.DispatchProjectIntent(f.ctx, dispatch.ID)
	must(t, err)
	if settled.State != ports.DispatchAccepted || settled.Root == "" {
		t.Fatalf("ordinary issue dispatch: %+v", settled)
	}
	dayToDay := workbench.call(t, "GET", dispatchPath+"/"+string(dispatch.ID), "", nil)
	requireReply(t, dayToDay, "")
	if got := decode[ports.IssueDispatchDetail](t, dayToDay.Data); got.Root != settled.Root {
		t.Fatalf("workspace task missing from issue receipt: %+v", got)
	}
	caller := auth.NetworkCaller(p, ports.OriginREST, ports.LocalAuthority)
	key := ports.RequestKey(dispatch.ID)
	lookedUp, err := f.app.LookupProjectSubmission(f.ctx, caller, ports.SubmitRequest{Key: &key,
		SpecSource: ports.SpecSource{RawSpec: json.RawMessage(workspaceSpec)}})
	must(t, err)
	if lookedUp == nil || lookedUp.ID != settled.Root || launches != 4 {
		t.Fatalf("workspace outbox lost its native receipt: %+v, launches=%d", lookedUp, launches)
	}

}
