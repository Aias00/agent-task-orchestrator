package integrationtests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestInsightsChannelsAuthorizedUsageAndTimeline(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	task := f.seed(t, taskOne, runOne, f.repo)
	active := f.claim(t, taskOne, runOne)
	active.Attempt = 1
	model := "fixture-model"
	inputRate, outputRate := float64(2), float64(5)
	f.gw.Backend.Pricing = ports.InsightPricing{Version: "fixture-2026-11", Rates: []ports.InsightRate{
		{Provider: ports.ProviderCodex, Model: model, Currency: "USD", Input: &inputRate, Output: &outputRate},
	}}
	event := func(kind, detail string) {
		t.Helper()
		must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: active, Event: &ports.Event{Kind: kind, Detail: json.RawMessage(detail)}}))
	}
	inputs, err := f.store.FreezeInputs(f.ctx, active)
	must(t, err)
	digest := contract.SHA256([]byte("fixture"))
	dispatch, err := f.store.OpenDispatch(f.ctx, ports.DispatchIntent{
		Run: active, Worker: ports.AgentSelection{Kind: ports.ProviderCodex, Model: &model},
		SpecSHA: task.Spec.Digest, CriteriaSHA: digest, PromptSHA: digest, ContractViewSHA: digest, Inputs: inputs,
	})
	must(t, err)
	saveUsage := func(label string, input, output int64) {
		t.Helper()
		must(t, f.store.SaveUsage(f.ctx, active, []ports.UsageSample{{
			Run: active, Provider: ports.ProviderCodex, Source: "codex_exec", Input: &input, Output: &output,
			Detail: json.RawMessage(`{"scope":"last","mode":"cumulative","event":"` + label + `"}`),
		}}))
	}
	saveUsage("first", 10, 2)
	saveUsage("last", 15, 7)
	event("worker_failure_evidence", `{"code":"PROVIDER_FAILURE","private":"/private/worker/file","token":"fixture-secret"}`)
	must(t, f.store.ResolveDispatch(f.ctx, dispatch, ports.EffectApplied, nil))
	task, err = f.store.Task(f.ctx, taskOne)
	must(t, err)
	failure := ports.ErrInternal
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: active, ExpectedRevision: task.Revision, State: "blocked", Reason: &failure})
	must(t, err)
	fixtureSQL(t, f.localFixture, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'resume','settled',2000000000)", runTwo, taskOne)

	create := func(name string) ports.Issue {
		t.Helper()
		result := f.call(t, "POST", "/api/v1/issues", name, map[string]any{"project_id": f.project.ID, "title": name, "objective": "Read authorized history"})
		requireReply(t, result, "")
		return decode[ports.Issue](t, result.Data)
	}
	issue := create("primary-issue")
	reference := create("reference-issue")
	for _, i := range []ports.Issue{issue, reference} {
		_, err := f.projects.LinkIssueTask(f.ctx, auth.LocalCaller(), ports.LinkIssueTask{
			IssueMutation: ports.IssueMutation{Issue: i.ID, Key: ports.RequestKey("link-" + string(i.ID)), Expected: 1},
			Root:          taskOne, Primary: i.ID == issue.ID, Purpose: "fixture",
		})
		must(t, err)
	}
	projectPath := "/api/v1/projects/" + string(f.project.ID) + "/insights"
	issuePath := "/api/v1/issues/" + string(issue.ID)
	type runInsight struct {
		ports.RunUsage
		Agent       string         `json:"agent"`
		AgentConfig *ports.TeamRef `json:"agent_config"`
		Estimate    *struct {
			Amount  float64 `json:"amount"`
			Version string  `json:"price_version"`
		} `json:"estimate"`
	}
	type report struct {
		Runs    []runInsight   `json:"runs"`
		Queue   map[string]int `json:"visible_task_states"`
		Summary struct {
			Runs    int   `json:"runs"`
			Unknown int   `json:"unknown_usage_runs"`
			Input   int64 `json:"observed_input_tokens"`
		} `json:"summary"`
	}
	all := f.call(t, "GET", projectPath, "", nil)
	requireReply(t, all, "")
	got := decode[report](t, all.Data)
	if len(got.Runs) != 2 || got.Summary.Runs != 2 || got.Summary.Unknown != 1 || got.Summary.Input != 15 || len(got.Queue) != 1 {
		t.Fatalf("run deduplication or missing usage: %s", all.Data)
	}
	measured, historical := got.Runs[0], got.Runs[1]
	if measured.Run != runOne || measured.Agent != "codex/fixture-model" || measured.Provider != ports.ProviderCodex || measured.Model != model ||
		measured.Estimate == nil ||
		measured.Estimate.Version != "fixture-2026-11" || measured.Estimate.Amount != 0.000065 || measured.Incidents != 1 ||
		historical.Run != runTwo || historical.Input != nil || historical.Estimate != nil ||
		strings.Contains(string(all.Data), "fixture-secret") || strings.Contains(string(all.Data), "/private/worker/file") {
		t.Fatalf("usage, estimated cost or protected evidence: %s", all.Data)
	}
	filtered := f.call(t, "GET", projectPath+"?agent=codex%2Ffixture-model&run_id="+string(runOne), "", nil)
	requireReply(t, filtered, "")
	if report := decode[report](t, filtered.Data); len(report.Runs) != 1 || report.Runs[0].Run != runOne {
		t.Fatalf("filter returned %s", filtered.Data)
	}
	requireReply(t, f.call(t, "GET", projectPath, "", nil, f.other.Token), ports.ErrNotFound)
	requireReply(t, f.call(t, "GET", issuePath+"/insights", "", nil, f.other.Token), ports.ErrNotFound)

	timeline := issuePath + "/tasks/" + string(taskOne) + "?operation=evidence&section=execution_timeline&limit=1"
	var cursor int64
	kinds := map[string]bool{}
	for range 8 {
		next := f.call(t, "GET", timeline+"&cursor="+strconv.FormatInt(cursor, 10), "", nil)
		requireReply(t, next, "")
		page := decode[ports.ExecutionTimelinePage](t, next.Data)
		if len(page.Events) != 1 || page.Next == nil || *page.Next <= cursor ||
			page.Events[0].Run == nil || *page.Events[0].Run != runOne ||
			strings.Contains(string(next.Data), "fixture-secret") || strings.Contains(string(next.Data), "/private/worker/file") {
			t.Fatalf("timeline leaked details or lost history: %s", next.Data)
		}
		cursor = *page.Next
		kinds[page.Events[0].Kind] = true
		if !page.More {
			break
		}
	}
	if !kinds["worker_dispatch_open"] || !kinds["worker_failure_evidence"] {
		t.Fatalf("missing execution events: %v", kinds)
	}
	after := f.call(t, "GET", timeline+"&cursor="+strconv.FormatInt(cursor, 10), "", nil)
	requireReply(t, after, "")
	if empty := decode[ports.ExecutionTimelinePage](t, after.Data); len(empty.Events) != 0 || empty.Next == nil || *empty.Next != cursor {
		t.Fatalf("empty reconnect advanced its cursor: %s", after.Data)
	}

	const site = "https://fixture.invalid"
	login := httptest.NewRequest("POST", site+"/workbench", strings.NewReader(url.Values{
		"action": {"login"}, "credential": {f.cfg.Principals["fixture"].Token},
	}.Encode()))
	login.Header.Set("Origin", site)
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, login)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 1 {
		t.Fatalf("browser login: %d %s", w.Code, w.Body)
	}
	cookie := w.Result().Cookies()[0]
	browser := httptest.NewRequest("GET", site+"/workbench"+projectPath, nil)
	browser.AddCookie(cookie)
	w = httptest.NewRecorder()
	f.handler.ServeHTTP(w, browser)
	web := decode[envelope.Result](t, w.Body.Bytes())
	requireReply(t, web, "")
	if string(web.Data) != string(all.Data) {
		t.Fatalf("browser and REST results differ: %s vs. %s", web.Data, all.Data)
	}
	dispatchID, err := contract.NewID("dispatch")
	must(t, err)
	key := ports.RequestKey(dispatchID)
	agent := ports.TeamRef{Name: "fixture-worker", Revision: 3}
	local := auth.LocalCaller()
	must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		intent := ports.ProjectDispatchIntent{
			Receipt: ports.DispatchReceipt{ID: ports.DispatchID(dispatchID), Issue: issue.ID, Root: taskOne, State: ports.DispatchAccepted},
			Agents:  []ports.BoundTeamAgent{{Agent: agent, Role: ports.ProcessWorker}},
			Caller:  local,
			Request: ports.SubmitRequest{Key: &key},
		}
		if err := tx.InsertDispatch(intent); err != nil {
			return err
		}
		if err := tx.UpdateDispatch(intent, 0); err != nil {
			return err
		}
		link, err := tx.PrimaryLink(f.projects.Repository.Control(), taskOne)
		if err != nil {
			return err
		}
		link.RequestKey = key
		return tx.PutLink(link)
	}))
	for _, filter := range []string{"fixture-worker%2F3", "codex%2Ffixture-model"} {
		result := f.call(t, "GET", issuePath+"/insights?agent="+filter+"&run_id="+string(runOne), "", nil)
		requireReply(t, result, "")
		runs := decode[report](t, result.Data).Runs
		if len(runs) != 1 || runs[0].Agent != "fixture-worker/3" || runs[0].AgentConfig == nil || *runs[0].AgentConfig != agent ||
			runs[0].Provider != ports.ProviderCodex || runs[0].Model != model {
			t.Fatalf("run attribution or compatibility filter changed: %s", result.Data)
		}
	}
	_, err = f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "revoke-insights", ports.ProjectMembership{
		Project: f.project.ID, Principal: "fixture", Role: ports.ProjectAdmin, Active: false,
	})
	must(t, err)
	requireReply(t, f.call(t, "GET", timeline, "", nil), ports.ErrNotFound)
	w = httptest.NewRecorder()
	f.handler.ServeHTTP(w, browser)
	requireReply(t, decode[envelope.Result](t, w.Body.Bytes()), ports.ErrNotFound)
}
