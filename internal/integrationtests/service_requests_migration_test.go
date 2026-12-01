package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func serviceCLI(t *testing.T, f *localFixture, argv ...string) envelope.Result {
	t.Helper()
	var out, stderr bytes.Buffer
	code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app, Queries: f.queries}, Out: &out, Err: &stderr}, argv)
	reply := decode[envelope.Result](t, out.Bytes())
	if (code == 0) != reply.OK {
		t.Fatalf("CLI exit %d contradicts envelope: %s %s", code, &out, &stderr)
	}
	return reply
}

func serviceJournalReroute(t *testing.T, f *localFixture) {
	t.Helper()
	j, err := sqlite.OpenRequests(f.ctx, sqlite.RequestPath(f.path), contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, j.Close()) })
	f.app.Journal = j
}

func TestServiceCompletedSubmitReplay(t *testing.T) {
	f := newLocal(t)
	codec, raw := configureAdmission(t, f)
	worktrees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = worktrees
	f.app.Origin = host.SubmissionOrigin
	t.Setenv("ATO_SUBMISSION_KIND", "codex")
	t.Setenv("CODEX_THREAD_ID", session)
	initialLaunches := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		initialLaunches++
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	s := decode[map[string]any](t, raw)
	preview := serviceMCPCall(t, f, "validate", map[string]any{"repo": "demo", "spec": s})
	requireReply(t, preview, "")
	data := decode[serviceSchema](t, preview.Data)
	data.expects(t, "timeout_seconds", "null")
	data.expects(t, "reviewer_timeout_seconds", "")

	restSubmit := func(s map[string]any) envelope.Result {
		body, err := json.Marshal(s)
		must(t, err)
		return replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, body), "replay"))
	}
	s["unexpected"] = true
	requireReply(t, restSubmit(s), ports.ErrInvalidSpec)
	assertServiceAdmissionCounts(t, f, 0, 0)
	if initialLaunches != 0 || worktrees.creates != 0 {
		t.Fatal("rejected request crossed the effect boundary")
	}
	delete(s, "unexpected")
	first := restSubmit(s)
	requireReply(t, first, "")
	id := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, first.Data).ID
	before, err := f.store.Task(f.ctx, id)
	must(t, err)
	if before.Summary.State != "queued" || before.Origin.Kind != "api" || before.Origin.SessionID != nil {
		t.Fatalf("network submit lost its neutral origin or waited for completion: %+v", before)
	}
	localOrigin, err := host.SubmissionOrigin(f.ctx, auth.LocalCaller())
	must(t, err)
	if localOrigin.Kind != "codex" {
		t.Fatalf("CLI origin changed: %+v", localOrigin)
	}

	serviceJournalReroute(t, f)
	codec.Exec = fixtureExec(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
		t.Fatal("replay resolved Git state")
		return ports.ProcessResult{}, nil
	})
	f.app.Codec = codec
	args := map[string]any{"repo": "demo", "spec": s, "request_id": "replay"}
	replay := serviceMCPCall(t, f, "submit", args)
	requireReply(t, replay, "")
	if !bytes.Equal(first.Data, replay.Data) {
		t.Fatalf("cross-transport replay changed response: %s vs %s", first.Data, replay.Data)
	}
	w := s["worker_contract"].(map[string]any)
	w["timeout_seconds"] = 600
	requireReply(t, serviceMCPCall(t, f, "submit", args), ports.ErrRequestConflict)
	delete(w, "timeout_seconds")
	requireReply(t, serviceMCPCall(t, f, "stop", map[string]any{"task_id": id, "request_id": "replay"}), ports.ErrRequestConflict)
	p := f.cfg.Principals["fixture"]
	delete(p.Repos, "demo")
	requireReply(t, serviceMCPCall(t, f, "submit", args), ports.ErrNotFound)
	p.Repos["demo"] = true
	delete(p.Scopes, ports.ScopeControl)
	requireReply(t, restSubmit(s), ports.ErrForbidden)
	p.Scopes[ports.ScopeControl] = true
	other := ports.Repository{Alias: "demo", Root: filepath.Join(f.root, "other"), Key: "another-git-dir"}
	f.queries.Repos["demo"] = other
	resolve := f.app.ResolveRepository
	f.app.ResolveRepository = func(ctx context.Context, root string) (ports.Repository, error) {
		if root == other.Root {
			return other, nil
		}
		return resolve(ctx, root)
	}
	requireReply(t, serviceMCPCall(t, f, "submit", args), ports.ErrRequestConflict)
	f.queries.Repos["demo"] = f.repo
	after, err := f.store.Task(f.ctx, id)
	must(t, err)
	if initialLaunches != 1 || worktrees.creates != 1 || !reflect.DeepEqual(before, after) {
		t.Fatal("replay, denied replay or collision changed the admitted task")
	}
	assertServiceAdmissionCounts(t, f, 1, 1)
	path := sqlite.RequestPath(f.path)
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("request journal mode = %v", info.Mode())
	}
	for _, p := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(p)
		must(t, err)
		if bytes.Contains(data, []byte(f.cfg.Principals["fixture"].Token)) {
			t.Fatal("journal retained the bearer")
		}
	}
}

type serviceFailedWorktree struct {
	ports.Worktrees
	calls int
}

func (w *serviceFailedWorktree) Create(context.Context, ports.TaskBinding, ports.FrozenSpec) (ports.Worktree, error) {
	w.calls++
	return ports.Worktree{}, errors.New("private fixture error")
}

func TestServiceUnresolvedSubmitReplay(t *testing.T) {
	f := newLocal(t)
	codec, raw := configureAdmission(t, f)
	wt := &serviceFailedWorktree{}
	f.app.Worktrees = wt
	s := decode[map[string]any](t, raw)
	args := map[string]any{"repo": "demo", "spec": s, "request_id": "legacy-unresolved"}
	first := serviceMCPCall(t, f, "submit", args)
	requireReply(t, first, ports.ErrRequestUnresolved)
	if first.Error.TaskID == nil || strings.Contains(first.Error.Message, "private fixture error") {
		t.Fatalf("lost reserved identity or disclosed private failure: %+v", first.Error)
	}
	type witness struct{ task, digest, state string }
	witnessRow := func() witness {
		db, err := sql.Open("sqlite", sqlite.RequestPath(f.path))
		must(t, err)
		defer db.Close()
		var w witness
		must(t, db.QueryRowContext(f.ctx, "SELECT task_id,args_hash,state FROM requests").Scan(&w.task, &w.digest, &w.state))
		return w
	}
	before := witnessRow()
	if before.task != string(*first.Error.TaskID) || before.state != "unresolved" || !contract.ValidSHA(ports.SHA256(before.digest)) {
		t.Fatalf("bad reservation: %+v", before)
	}
	serviceJournalReroute(t, f)
	codec.Exec = fixtureExec(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
		t.Fatal("unresolved replay resolved Git")
		return ports.ProcessResult{}, nil
	})
	f.app.Codec = codec
	replay := serviceMCPCall(t, f, "submit", args)
	requireReply(t, replay, ports.ErrRequestUnresolved)
	if !reflect.DeepEqual(first.Error, replay.Error) {
		t.Fatalf("unresolved replay changed result: %+v vs %+v", first.Error, replay.Error)
	}
	s["worker_contract"].(map[string]any)["timeout_seconds"] = 600
	requireReply(t, serviceMCPCall(t, f, "submit", args), ports.ErrRequestConflict)
	assertServiceAdmissionCounts(t, f, 0, 1)
	if after := witnessRow(); after != before || wt.calls != 1 {
		t.Fatalf("unresolved replay changed reservation or repeated worktree creation: %+v", after)
	}
	// A hidden row under the retained identity still requires current access.
	delete(s["worker_contract"].(map[string]any), "timeout_seconds")
	f.seed(t, *first.Error.TaskID, "", ports.Repository{Root: filepath.Join(f.root, "hidden"), Key: "hidden"})
	denied := serviceMCPCall(t, f, "submit", args)
	requireReply(t, denied, ports.ErrNotFound)
	if denied.Error.TaskID != nil || wt.calls != 1 || witnessRow() != before {
		t.Fatal("denied replay disclosed a hidden ID or repeated the effect")
	}
}

func TestServiceKeylessForegroundUsesInjectedRunners(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires isolated Git integration")
	}
	reviewer := map[string]any{"agent": map[string]any{"kind": "claude"}}
	r := newReviewRegression(t, reviewer, nil)
	f := r.localFixture
	f.app.Journal = nil
	f.app.Codec = r.engine.Codec
	f.app.ResolveRepository = (contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}).ResolveRepository
	repository := r.engine.Worktrees.(*gitops.Repository)
	repository.FrozenSpec = func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
		row, err := f.store.Task(ctx, b.ID)
		return row.Spec, err
	}
	f.app.Worktrees = repository
	doc := map[string]any{
		"schema_version": 1, "repo": f.repo.Root, "base_ref": r.prep.Frozen.Base, "reviewer": reviewer,
		"worker_contract": map[string]any{
			"objective": "exercise the worker and reviewer", "scope": "synthetic worktree", "authorization": "fixture",
			"acceptance": []map[string]any{{"id": "check", "kind": "command", "description": "synthetic check", "checks": [][]string{{"fixture-check"}}}},
		},
	}
	data, err := json.Marshal(doc)
	must(t, err)
	path := filepath.Join(f.root, "spec.json")
	must(t, os.WriteFile(path, data, 0600))
	var launched ports.RunPreparation
	var reviewed int
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		reviewed++
		return regressionVerdict("approve")
	}
	f.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launched = p
		if p.Request != nil {
			t.Fatal("foreground CLI reserved a key")
		}
		must(t, r.engine.Execute(ctx, p))
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	rep := serviceCLI(t, f, "run", "--repo", f.repo.Root, "--spec", path, "--foreground")
	requireReply(t, rep, "")
	public := decode[struct {
		TaskID ports.TaskID `json:"task_id"`
		RunID  ports.RunID  `json:"run_id"`
		Detail serviceSchema
	}](t, rep.Data)
	if public.TaskID != launched.Task.ID || public.RunID != launched.RunID || launched.Task.Repository.Root != f.repo.Root ||
		r.workerCalls != 1 || reviewed != 1 {
		t.Fatalf("foreground binding: %+v, workers %d, reviews %d", public, r.workerCalls, reviewed)
	}
	public.Detail.expects(t, "run_state", `"settled"`)
	public.Detail.expects(t, "outcome", `"completed"`)
	assertServiceAdmissionCounts(t, f, 2, 0) // The review fixture also seeds an unlaunched task.
}

func TestServiceMCPStopResumeFrozenTimeout(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	f.app.Worktrees = &serviceVerifyingWorktrees{fixtureWorktrees: fixtureWorktrees{root: f.root}}
	f.process.disposition = ports.ProcessExited
	var launches []ports.RunPreparation
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches = append(launches, p)
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	rawSpec := decode[map[string]any](t, raw)
	rawSpec["worker_contract"].(map[string]any)["timeout_seconds"] = 120
	first := serviceMCPCall(t, f, "submit", map[string]any{"repo": "demo", "spec": rawSpec, "request_id": "explicit"})
	requireReply(t, first, "")
	body, err := json.Marshal(rawSpec)
	must(t, err)
	replay := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, body), "explicit"))
	requireReply(t, replay, "")
	if !bytes.Equal(replay.Data, first.Data) || len(launches) != 1 {
		t.Fatal("REST replay repeated MCP submission or changed the receipt")
	}
	id := launches[0].Task.ID
	original, err := f.store.Task(f.ctx, id)
	must(t, err)
	for i, want := range []int64{300, 120} {
		requireReply(t, serviceMCPCall(t, f, "stop", map[string]any{"task_id": id, "request_id": fmt.Sprintf("stop-%d", i)}), "")
		args := map[string]any{"task_id": id, "request_id": fmt.Sprintf("resume-%d", i)}
		if i == 0 {
			args["timeout_seconds"] = want
		}
		reply := serviceMCPCall(t, f, "resume", args)
		requireReply(t, reply, "")
		if len(launches) != i+2 {
			t.Fatalf("resume launched %d times", len(launches))
		}
		control := decode[ports.ControlReceipt](t, reply.Data)
		decode[serviceSchema](t, control.Detail).expects(t, "execution_deadline", "null")
		run, err := f.store.Run(f.ctx, launches[i+1].RunID)
		must(t, err)
		row, err := f.store.Task(f.ctx, id)
		must(t, err)
		if run.Kind != ports.RunResume || run.LegacyTimeoutSeconds == nil || *run.LegacyTimeoutSeconds != want ||
			row.Spec.Digest != original.Spec.Digest || !bytes.Equal(row.Spec.Document, original.Spec.Document) {
			t.Fatalf("resume did not preserve spec or select timeout %d: %+v", want, run)
		}
		status := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(id), "", ""))
		requireReply(t, status, "")
		view := decode[serviceSchema](t, status.Data)
		view.expects(t, "execution_deadline", "null")
		history := view.values(t, "run_history")
		var runView serviceSchema
		for _, entry := range history {
			if string(entry["run_id"]) == fmt.Sprintf("%q", run.Binding.RunID) {
				runView = entry
				break
			}
		}
		if runView == nil {
			t.Fatal("resume run missing from history")
		}
		runView.expects(t, "timeout_seconds", strconv.FormatInt(want, 10))
		source := `"spec"`
		if i == 0 {
			source = `"resume_override"`
		}
		runView.expects(t, "timeout_source", source)
		restBody := ""
		if i == 0 {
			restBody = `{"timeout_seconds":300}`
		}
		replay := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks/"+string(id)+"/resume", restBody, args["request_id"].(string)))
		requireReply(t, replay, "")
		if !bytes.Equal(replay.Data, reply.Data) || len(launches) != i+2 {
			t.Fatal("REST replay repeated the MCP resume")
		}
	}
}

type serviceVerifyingWorktrees struct{ fixtureWorktrees }

func (w *serviceVerifyingWorktrees) Verify(_ context.Context, wt ports.Worktree) (ports.Worktree, error) {
	return wt, nil
}

func serviceSQL(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

func TestServiceExplicitAnswerAndReusableKey(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	db := serviceSQL(t, f.path)
	_, err := db.ExecContext(f.ctx, "UPDATE tasks SET status='waiting_input' WHERE id=?", taskOne)
	must(t, err)
	open := func() ports.Question {
		q, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskOne, Kind: "permission", Text: "Proceed?", Reason: "synthetic"}, nil)
		must(t, err)
		return q
	}
	question := open()
	p := f.cfg.Principals["fixture"]
	p.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}
	f.cfg.Principals["fixture"] = p
	f.cfg.Principals["bot"] = auth.Principal{Name: "bot", Token: "fixture-bot-token", Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}, Repos: p.Repos, Authority: p.Authority}
	call := func(id ports.RequestID, answer, key, token string) envelope.Result {
		r := request(f.ctx, "POST", "/api/v1/tasks/"+string(taskOne)+"/questions/"+string(id)+"/answer", fmt.Sprintf(`{"answer":%q}`, answer), key)
		r.Header.Set("Authorization", "Bearer "+token)
		return replyFrom(t, f.handler(), r)
	}
	requireReply(t, call(question.ID, "yes", "human-answer", "fixture-bot-token"), ports.ErrForbidden)
	args := map[string]any{"task_id": taskOne, "question_id": question.ID, "answer": "yes", "request_id": "human-answer"}
	first := serviceMCPCall(t, f, "answer", args)
	requireReply(t, first, "")
	if replay := call(question.ID, "yes", "human-answer", p.Token); !replay.OK || !bytes.Equal(first.Data, replay.Data) {
		t.Fatalf("authorized replay changed result: %+v", replay)
	}
	delete(p.Scopes, ports.ScopeHuman)
	requireReply(t, call(question.ID, "yes", "human-answer", p.Token), ports.ErrForbidden)
	p.Scopes[ports.ScopeHuman] = true

	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	runs, err := f.store.Runs(f.ctx, taskOne)
	must(t, err)
	if row.Summary.State != "waiting_input" || row.Acceptance != nil || len(runs) != 0 {
		t.Fatalf("answer accepted or resumed task: %+v, runs %d", row, len(runs))
	}
	inbox := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(taskOne)+"/inbox", "", ""))
	requireReply(t, inbox, "")
	decode[serviceSchema](t, inbox.Data).expects(t, "count", "0")
	events, err := f.store.Events(f.ctx, taskOne, nil, 50)
	must(t, err)
	n := 0
	for _, e := range events {
		if e.Kind == "question_answered" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("persisted %d answer events", n)
	}

	cancelled := open()
	_, err = db.ExecContext(f.ctx, "UPDATE questions SET state='cancelled' WHERE id=?", cancelled.ID)
	must(t, err)
	unchanged := serviceEvidenceWitness(t, f, taskOne)
	for _, tc := range []struct {
		id     ports.RequestID
		answer string
		want   ports.ErrorCode
	}{
		{question.ID, "no", ports.ErrDecisionConflict},
		{cancelled.ID, "yes", ports.ErrStaleRequest},
		{question.ID, " ", ports.ErrUsage},
	} {
		for range 2 {
			requireReply(t, serviceCLI(t, f, "answer", string(tc.id), "--answer", tc.answer, "--request-id", "retry"), tc.want)
			requireReply(t, call(tc.id, tc.answer, "retry", p.Token), tc.want)
		}
	}
	unchanged(t)
	requireReply(t, serviceCLI(t, f, "answer", string(question.ID), "--answer", "yes", "--request-id", "retry"), "")
	requireReply(t, call(question.ID, "yes", "retry", p.Token), "")
}

func serviceEvidenceWitness(t *testing.T, f *localFixture, id ports.TaskID) func(*testing.T) {
	t.Helper()
	db := serviceSQL(t, sqlite.RequestPath(f.path))
	type journalRow struct {
		principal, key, operation, digest, state string
		task, result                             sql.NullString
	}
	read := func(t *testing.T) ([]journalRow, []ports.Event) {
		t.Helper()
		rows, err := db.QueryContext(f.ctx, "SELECT principal,key_hash,operation,args_hash,state,task_id,result_json FROM requests ORDER BY principal,key_hash")
		must(t, err)
		defer rows.Close()
		var journal []journalRow
		for rows.Next() {
			var row journalRow
			must(t, rows.Scan(&row.principal, &row.key, &row.operation, &row.digest, &row.state, &row.task, &row.result))
			journal = append(journal, row)
		}
		must(t, rows.Err())
		events, err := f.store.Events(f.ctx, id, nil, 200)
		must(t, err)
		return journal, events
	}
	before, events := read(t)
	return func(t *testing.T) {
		t.Helper()
		after, current := read(t)
		if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(events, current) {
			t.Fatal("rejected arguments changed the request journal or events")
		}
	}
}

func TestServiceResumeAndStopReusableKey(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	f.app.Worktrees = &serviceVerifyingWorktrees{fixtureWorktrees: fixtureWorktrees{root: f.root}}
	launches := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, _ ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	reply := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, raw), "fixture"))
	requireReply(t, reply, "")
	submitted := decode[ports.SubmissionReceipt](t, reply.Data)
	id := string(submitted.Task.ID)
	db := serviceSQL(t, f.path)
	change := func(phase string) {
		_, err := db.ExecContext(f.ctx, "UPDATE runs SET phase=? WHERE id=?", phase, *submitted.RunID)
		must(t, err)
	}
	call := func(op, id string) envelope.Result {
		return replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks/"+id+"/"+op, "", "control"))
	}
	check := func(op, id string, want ports.ErrorCode) {
		t.Helper()
		unchanged := serviceEvidenceWitness(t, f, submitted.Task.ID)
		for range 2 {
			requireReply(t, serviceCLI(t, f, op, id, "--request-id", "control"), want)
			requireReply(t, call(op, id), want)
		}
		unchanged(t)
	}
	change("settled")
	check("resume", id, ports.ErrNotResumable)
	change("launching")
	check("resume", id, ports.ErrBusy)
	check("stop", string(taskTwo), ports.ErrNotFound)
	requireReply(t, call("stop", id), "")
	requireReply(t, serviceCLI(t, f, "resume", id, "--request-id", "control"), "")
	if launches != 2 {
		t.Fatalf("launches = %d, want only the original submit and valid resume", launches)
	}
}

type serviceLoseStopReceipt struct {
	ports.RequestJournal
	lost int
}

func (j *serviceLoseStopReceipt) FinishRequest(ctx context.Context, i ports.RequestIntent, doc ports.JSONDocument) (ports.RequestRecord, error) {
	if i.Operation == ports.OpStop && i.Caller.Origin == ports.OriginREST {
		j.lost++
		return ports.RequestRecord{}, errors.New("synthetic response loss after STOP")
	}
	return j.RequestJournal.FinishRequest(ctx, i, doc)
}

type serviceStopCounter struct {
	ports.LocalRunTx
	calls int
}

func (s *serviceStopCounter) RequestStop(ctx context.Context, r ports.StopRequest) (ports.ControlReceipt, error) {
	s.calls++
	return s.LocalRunTx.RequestStop(ctx, r)
}

func TestServiceSharedStopLostReceipt(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	f.seed(t, taskTwo, "", f.repo)
	const hiddenID ports.TaskID = "task-00000000000000000000000000000003"
	f.seed(t, hiddenID, "", ports.Repository{Root: filepath.Join(f.root, "hidden"), Key: "hidden"})
	counter := &serviceStopCounter{LocalRunTx: f.store}
	f.app.Stopper.Runs = counter
	j := &serviceLoseStopReceipt{RequestJournal: f.journal}
	f.app.Journal = j
	argv := []string{"stop", string(taskOne), "--request-id", "same-key"}
	first := serviceCLI(t, f, argv...)
	requireReply(t, first, "")
	lost := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks/"+string(taskOne)+"/stop", "", "same-key"))
	requireReply(t, lost, ports.ErrRequestUnresolved)
	if lost.Error.TaskID == nil || *lost.Error.TaskID != taskOne || j.lost != 1 {
		t.Fatalf("missing authorized task identity or fault: %+v", lost)
	}
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	if !row.Stop || counter.calls != 2 {
		t.Fatalf("STOP effects = %d, stopped = %t", counter.calls, row.Stop)
	}
	var stopEvents int
	must(t, serviceSQL(t, f.path).QueryRowContext(f.ctx, "SELECT COUNT(*) FROM events WHERE task_id=? AND kind='stop_requested'", taskOne).Scan(&stopEvents))
	if stopEvents != 1 {
		t.Fatalf("redundant durable STOP emitted %d stop_requested events", stopEvents)
	}
	db := serviceSQL(t, sqlite.RequestPath(f.path))
	for actor, want := range map[string]string{"@local": "complete", "fixture": "unresolved"} {
		var state string
		must(t, db.QueryRowContext(f.ctx, "SELECT state FROM requests WHERE principal=? AND operation='stop'", actor).Scan(&state))
		if state != want {
			t.Fatalf("%s state = %s, want %s", actor, state, want)
		}
	}
	serviceJournalReroute(t, f)
	if replay := serviceCLI(t, f, argv...); !replay.OK || !bytes.Equal(replay.Data, first.Data) {
		t.Fatalf("CLI receipt changed: %+v", replay)
	}
	stop := func(id ports.TaskID) envelope.Result {
		return serviceMCPCall(t, f, "stop", map[string]any{"task_id": id, "request_id": "same-key"})
	}
	replay := stop(taskOne)
	requireReply(t, replay, ports.ErrRequestUnresolved)
	if !reflect.DeepEqual(replay.Error, lost.Error) {
		t.Fatal("lost STOP response changed on replay")
	}
	requireReply(t, stop(taskTwo), ports.ErrRequestConflict)
	requireReply(t, stop(hiddenID), ports.ErrNotFound)
	if counter.calls != 2 {
		t.Fatalf("STOP replay repeated effects %d times", counter.calls)
	}
}

type serviceSnapshot struct {
	ports.Products
	product ports.Product
}

func (p *serviceSnapshot) Snapshot(context.Context, ports.Worktree) (ports.Product, error) {
	return p.product, nil
}

func TestServiceAcceptRequiresBoundProductAndKeepsKey(t *testing.T) {
	f := newLocal(t)
	row := f.seed(t, taskOne, runOne, f.repo)
	f.app.Locks = platform.Locks{}
	const id ports.ProductID = "product-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const drift ports.ProductID = "product-cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	snapshot := &serviceSnapshot{product: ports.Product{ID: id, Base: row.Spec.Base}}
	f.app.Products = snapshot
	path := "/api/v1/tasks/" + string(taskOne) + "/accept"
	accept := func(body, key string) envelope.Result {
		return replyFrom(t, f.handler(), request(f.ctx, "POST", path, body, key))
	}
	local := func(args ...string) envelope.Result {
		return serviceCLI(t, f, append([]string{"accept", string(taskOne), "--request-id", "decision"}, args...)...)
	}
	expectRejected := func(want ports.ErrorCode) {
		t.Helper()
		unchanged := serviceEvidenceWitness(t, f, taskOne)
		for range 2 {
			requireReply(t, local(), want)
			requireReply(t, accept("", "decision"), want)
		}
		unchanged(t)
	}
	expectRejected(ports.ErrChecksRequired)
	db := serviceSQL(t, f.path)
	product, err := json.Marshal(map[string]any{"product_id": id, "run_id": runOne, "base": row.Spec.Base})
	must(t, err)
	_, err = db.ExecContext(f.ctx, "UPDATE tasks SET status='completed',product_json=? WHERE id=?", string(product), taskOne)
	must(t, err)
	snapshot.product.ID = drift
	expectRejected(ports.ErrProductChanged)
	snapshot.product.ID = id
	first := accept("", "decision")
	requireReply(t, first, "")
	replay := accept("", "decision")
	requireReply(t, replay, "")
	if !bytes.Equal(first.Data, replay.Data) {
		t.Fatalf("standalone acceptance replay changed receipt: %s vs %s", first.Data, replay.Data)
	}
	requireReply(t, local(), "")
	row, err = f.store.Task(f.ctx, taskOne)
	must(t, err)
	if row.Acceptance == nil || row.Product == nil || row.Product.ID != id {
		t.Fatal("acceptance lost its bound product")
	}
	unchanged := serviceEvidenceWitness(t, f, taskOne)
	// The local CLI requires a readable file. A legacy standalone REST
	// request without a product or occurrence binding still ignores inline notes.
	requireReply(t, local("--evidence", filepath.Join(f.root, "missing")), ports.ErrUsage)
	evidence := filepath.Join(f.root, "evidence.txt")
	must(t, os.WriteFile(evidence, []byte("synthetic local attachment"), 0600))
	requireReply(t, local("--evidence", evidence), ports.ErrRequestConflict)
	unchanged(t)
	reply := accept(`{"evidence":"synthetic note"}`, "ignored-note")
	requireReply(t, reply, "")
	result := decode[ports.ControlReceipt](t, reply.Data)
	decode[serviceSchema](t, result.Detail).expects(t, "attachment_sha256", "null")
	requireReply(t, accept(`{"evidence":"different note"}`, "ignored-note"), "")
}

func TestServiceRepositoryReadsUseConfiguredStore(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	queries := f.queries
	withoutStore := *queries
	withoutStore.Store = nil
	f.gw.Backend.Queries = &withoutStore
	h := f.handler()
	reply := replyFrom(t, h, request(f.ctx, "GET", "/api/v1/repositories", "", ""))
	requireReply(t, reply, "")
	decode[serviceSchema](t, reply.Data).expects(t, "repositories", `[{"alias":"demo"}]`)
	f.gw.Backend.Queries = queries
	for range 2 {
		reply := replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks", "", ""))
		requireReply(t, reply, "")
		rows := decode[serviceSchema](t, reply.Data).values(t, "tasks")
		if len(rows) != 1 {
			t.Fatal("list lost the retained fixture store")
		}
		rows[0].expects(t, "task_id", fmt.Sprintf("%q", taskOne))
		if f.queries.Store != f.store {
			t.Fatal("list replaced the configured store")
		}
	}
	t.Setenv("ATO_HOME", filepath.Join(f.root, "fresh-ato"))
	layout := host.LayoutFromEnv()
	services, err := host.Bootstrap(f.ctx)
	requireCode(t, err, ports.ErrLocalSchemaMismatch)
	if services != nil {
		t.Fatal("bootstrap unexpectedly opened the missing store")
	}
	if _, err = os.Stat(layout.TasksDB); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bootstrap created unexpected DB: %v", err)
	}
}

func TestServiceMCPSubmissionNeutralOrigin(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	f.app.Origin = host.SubmissionOrigin
	f.app.Worktrees = &fixtureWorktrees{root: f.root}
	t.Setenv("COPIED_SECRET", "Bearer synthetic-bearer")
	t.Setenv("ATO_SERVER_MISC", "synthetic-private")
	t.Setenv("ATO_SUBMISSION_KIND", "codex")
	t.Setenv("CODEX_THREAD_ID", session)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "synthetic-ambient")
	t.Setenv("ATO_ACTOR_FILE", "/synthetic/actor")
	count := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		count++
		row, err := f.store.Task(f.ctx, p.Task.ID)
		must(t, err)
		if row.Origin.Kind != "mcp" || row.Origin.SessionID != nil {
			t.Fatalf("MCP submission bound to a native session: %+v", row.Origin)
		}
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	requireReply(t, serviceMCPCall(t, f, "submit", map[string]any{"repo": "demo", "spec": raw, "request_id": "mcp-origin"}), "")
	if count != 1 {
		t.Fatalf("MCP submission launched %d times", count)
	}
}
