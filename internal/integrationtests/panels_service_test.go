package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func reviewMCP(t *testing.T, f *localFixture, h http.Handler, token, tool string, args map[string]any) envelope.Result {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	must(t, err)
	req := request(f.ctx, "POST", "/mcp", string(payload), "")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	result := decode[struct {
		Result struct{ Content []struct{ Text string } }
		Error  json.RawMessage
	}](t, w.Body.Bytes())
	if w.Code != 200 || len(result.Result.Content) != 1 {
		t.Fatalf("MCP %s response: %d %s", tool, w.Code, w.Body.String())
	}
	return decode[envelope.Result](t, []byte(result.Result.Content[0].Text))
}

func TestReviewServicePanelSubmissionReplayAndTimeoutMetadata(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	spec := decode[map[string]any](t, raw)
	spec["reviewer"] = map[string]any{"members": []map[string]any{
		{"id": "first", "agent": map[string]string{"kind": "codex"}}, {"id": "second", "agent": map[string]string{"kind": "codex"}, "timeout_seconds": 30},
	}}
	wt := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = wt
	launches := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	h := f.handler()
	args := map[string]any{"repo": "demo", "spec": spec}
	body, err := json.Marshal(args)
	must(t, err)
	rest := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", string(body), "panel-replay"))
	requireReply(t, rest, "")
	args["request_id"] = "panel-replay"
	replay := reviewMCP(t, f, h, "fixture-token", "ato_submit", args)
	requireReply(t, replay, "")
	if !reflect.DeepEqual(decode[map[string]any](t, rest.Data), decode[map[string]any](t, replay.Data)) || launches != 1 {
		t.Fatalf("replay changed the receipt or relaunched: %d %s %s", launches, rest.Data, replay.Data)
	}
	view := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/validate", string(body), ""))
	requireReply(t, view, "")
	preview := decode[struct {
		Reviewer struct{ Members []map[string]any }
	}](t, view.Data)
	if len(preview.Reviewer.Members) != 2 || preview.Reviewer.Members[0]["timeout_source"] != nil || preview.Reviewer.Members[1]["timeout_source"] != "spec" {
		t.Fatalf("provenance lost: %s", view.Data)
	}
	args["request_id"] = "new-panel-intent"
	requireReply(t, reviewMCP(t, f, h, "fixture-token", "ato_submit", args), "")
	if launches != 2 || wt.creates != 2 {
		t.Fatal("new intent did not launch exactly once")
	}
}

func TestReviewHistoryTransportScopeAndBounds(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.cfg.Principals["outside"] = auth.Principal{Name: "outside", Token: "outside-token", Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"other": true}, Authority: ports.LocalAuthority}
	if catalog.LocalOperations[ports.OpReviews].Scope != ports.ScopeRead {
		t.Fatal("review history must require read scope")
	}
	h := f.handler()
	route := "/api/v1/tasks/" + string(taskOne) + "/reviews"
	schemaResponse := httptest.NewRecorder()
	h.ServeHTTP(schemaResponse, request(f.ctx, "GET", "/api/v1/openapi.json", "", ""))
	schema := decode[struct{ Paths map[string]any }](t, decode[envelope.Result](t, schemaResponse.Body.Bytes()).Data)
	if schema.Paths["/api/v1/tasks/{task_id}/reviews"] == nil {
		t.Fatal("review history route absent from discovery")
	}
	for _, transport := range []string{"rest", "mcp"} {
		t.Run(transport, func(t *testing.T) {
			call := func(token string, args map[string]any) envelope.Result {
				if transport == "mcp" {
					args["task_id"] = taskOne
					return reviewMCP(t, f, h, token, "ato_reviews", args)
				}
				q := url.Values{}
				for k, v := range args {
					q.Set(k, fmt.Sprint(v))
				}
				req := request(f.ctx, "GET", route+"?"+q.Encode(), "", "")
				req.Header.Set("Authorization", "Bearer "+token)
				return replyFrom(t, h, req)
			}
			allowed := call("fixture-token", map[string]any{})
			requireReply(t, allowed, "")
			items := decode[struct{ Items []json.RawMessage }](t, allowed.Data).Items
			if items == nil || len(items) != 0 {
				t.Fatalf("unexpected reviews: %s", allowed.Data)
			}
			requireReply(t, call("outside-token", map[string]any{}), ports.ErrNotFound)
			requireReply(t, call("fixture-token", map[string]any{"limit": 20, "cursor": json.Number("9223372036854775807")}), "")
			for _, args := range []map[string]any{{"limit": 0}, {"limit": 21}, {"limit": true}, {"limit": json.Number("1.0")}, {"cursor": -1}, {"cursor": json.Number("9223372036854775808")}, {"section": "session"}, {"member_id": "../escape"}, {"section": "members"}} {
				if got := call("fixture-token", args); got.OK {
					t.Errorf("accepted invalid arguments %v: %s", args, got.Data)
				}
			}
		})
	}
}

func TestReviewServiceLegacyFindingsAndGroupTaskFence(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.seed(t, taskTwo, runTwo, f.repo)
	fixtureSQL(t, f, `INSERT INTO review_groups(id,task_id,run_id,round,product_id,product_fingerprint,config_sha256,policy,created_at)
        VALUES(1,?,?,1,'p','f','c','all',1)`, taskTwo, runTwo)
	const verdict = `{"verdict":"request_changes","summary":"fixture","findings":[{"id":"F1","severity":"blocker","file":"app.py","title":"Fix condition","evidence":"Wrong branch"}]}`
	fixtureSQL(t, f, `INSERT INTO reviews(id,task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,session_id,created_at)
        VALUES(1,?,?,1,'codex','request_changes',?,'p','c','never-public',1)`, taskOne, runOne, verdict)
	h := f.handler()
	path := "/api/v1/tasks/" + string(taskOne) + "/reviews"
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", path+"?group_id=1", "", "")), ports.ErrNotFound)
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", path+"?group_id=1&task_id="+string(taskTwo), "", "")), ports.ErrUsage)
	other := "/api/v1/tasks/" + string(taskTwo) + "/reviews"
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", other+"?review_id=1&section=findings", "", "")), ports.ErrNotFound)
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", path+"?group_id=1&review_id=1&section=findings", "", "")), ports.ErrUsage)
	history := replyFrom(t, h, request(f.ctx, "GET", path+"?section=legacy", "", ""))
	requireReply(t, history, "")
	page := decode[struct {
		Total int
		Items []map[string]any
	}](t, history.Data)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0]["review_id"] != float64(1) {
		t.Fatalf("missing legacy review: %s", history.Data)
	}
	findings := replyFrom(t, h, request(f.ctx, "GET", path+"?review_id=1&section=findings", "", ""))
	requireReply(t, findings, "")
	page = decode[struct {
		Total int
		Items []map[string]any
	}](t, findings.Data)
	if len(page.Items) != 1 || page.Items[0]["evidence"] != "Wrong branch" || strings.Contains(string(history.Data)+string(findings.Data), "never-public") {
		t.Fatalf("invalid legacy view: %s %s", history.Data, findings.Data)
	}
}

func TestPanelsReviewDiscoveryAndSpecAdmission(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	wt := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = wt
	f.app.Launcher = launchFunc{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
		t.Fatal("validate or invalid submit launched a provider")
		return ports.LaunchReceipt{}, nil
	}}
	h := f.handler()

	type shape struct {
		Type       any
		Properties map[string]json.RawMessage
		Required   []string
	}
	openAPI := replyFrom(t, h, request(f.ctx, "GET", "/api/v1/openapi.json", "", ""))
	requireReply(t, openAPI, "")
	rest := decode[struct {
		Paths map[string]map[string]struct {
			RequestBody struct {
				Content map[string]struct{ Schema shape }
			}
			Parameters []struct {
				Name, In string
				Schema   json.RawMessage
			}
		}
	}](t, openAPI.Data)
	w := httptest.NewRecorder()
	req := request(f.ctx, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "")
	req.Header.Set("Accept", "application/json, text/event-stream")
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("MCP discovery returned %d: %s", w.Code, w.Body.Bytes())
	}
	mcp := decode[struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema shape
			}
		}
	}](t, w.Body.Bytes())
	mcpSchema := map[string]shape{}
	for _, tool := range mcp.Result.Tools {
		mcpSchema[tool.Name] = tool.InputSchema
	}
	checkSections := func(raw json.RawMessage) {
		t.Helper()
		enum := decode[struct{ Enum []string }](t, raw).Enum
		if !slices.Contains(enum, "responses") || !slices.Contains(enum, "revised_findings") {
			t.Fatalf("cross-review sections absent: %v", enum)
		}
	}
	checkSections(mcpSchema["ato_reviews"].Properties["section"])
	var reviewSection json.RawMessage
	for _, param := range rest.Paths["/api/v1/tasks/{task_id}/reviews"]["get"].Parameters {
		if param.Name == "section" && param.In == "query" {
			reviewSection = param.Schema
		}
	}
	checkSections(reviewSection)

	for _, op := range []struct{ tool, path string }{
		{"ato_validate", "/api/v1/validate"}, {"ato_submit", "/api/v1/tasks"},
	} {
		for _, schema := range []shape{mcpSchema[op.tool], rest.Paths[op.path]["post"].RequestBody.Content["application/json"].Schema} {
			spec := decode[shape](t, schema.Properties["spec"])
			reviewer := decode[struct{ OneOf []json.RawMessage }](t, spec.Properties["reviewer"]).OneOf
			if len(reviewer) != 2 {
				t.Fatalf("expected single and panel reviewer shapes, got %d", len(reviewer))
			}
			panel := decode[shape](t, reviewer[1])
			members := decode[struct {
				MinItems, MaxItems int
				Items              struct {
					shape
					AdditionalProperties *bool
				}
			}](t, panel.Properties["members"])
			if members.MinItems != 2 || members.MaxItems != 8 || members.Items.AdditionalProperties == nil ||
				*members.Items.AdditionalProperties || len(members.Items.Required) != 2 ||
				!slices.Contains(members.Items.Required, "id") || !slices.Contains(members.Items.Required, "agent") ||
				members.Items.Properties["max_review_rounds"] != nil {
				t.Fatalf("invalid nested member schema: %+v", members)
			}
			policy := decode[struct{ Enum []string }](t, panel.Properties["policy"])
			if !slices.Equal(policy.Enum, []string{"all"}) || decode[shape](t, panel.Properties["cross_review"]).Type != "boolean" {
				t.Fatal("missing panel policy or cross-review flag")
			}
			rules := decode[struct {
				AllOf []struct {
					If struct {
						Properties map[string]struct{ Const bool }
					}
					Then struct {
						Properties map[string]struct {
							MinItems, MaxItems int
							AllOf              []struct{ Contains shape }
						}
					}
				}
			}](t, reviewer[1]).AllOf
			if len(rules) != 1 || !rules[0].If.Properties["cross_review"].Const {
				t.Fatal("missing conditional cross-review schema")
			}
			cross := rules[0].Then.Properties["members"]
			var kinds []string
			for _, rule := range cross.AllOf {
				agent := decode[shape](t, rule.Contains.Properties["agent"])
				kinds = append(kinds, decode[struct{ Const string }](t, agent.Properties["kind"]).Const)
			}
			slices.Sort(kinds)
			if cross.MinItems != 2 || cross.MaxItems != 2 || !slices.Equal(kinds, []string{"agy", "codex"}) {
				t.Fatalf("invalid cross-review constraints: %+v kinds %v", cross, kinds)
			}
		}
	}
	spec := decode[map[string]any](t, raw)
	cross := regressionGroup(true)
	spec["reviewer"] = cross
	args := map[string]any{"repo": "demo", "spec": spec}
	members := cross["members"].([]map[string]any)
	members[0]["timeout_seconds"] = 30
	for _, call := range []func() envelope.Result{
		func() envelope.Result { return reviewMCP(t, f, h, "fixture-token", "ato_validate", args) },
		func() envelope.Result {
			body, err := json.Marshal(args)
			must(t, err)
			return replyFrom(t, h, request(f.ctx, "POST", "/api/v1/validate", string(body), ""))
		},
	} {
		view := call()
		requireReply(t, view, "")
		reviewer := decode[struct {
			Reviewer struct {
				CrossReview bool `json:"cross_review"`
				Members     []map[string]any
			}
		}](t, view.Data).Reviewer
		if !reviewer.CrossReview || len(reviewer.Members) != 2 || reviewer.Members[1]["timeout_seconds"] != nil {
			t.Fatalf("optional metadata or cross-review missing: %s", view.Data)
		}
		members[1]["agent"] = map[string]any{"kind": "agy"}
		requireReply(t, call(), ports.ErrInvalidSpec)
		members[1]["agent"] = map[string]any{"kind": "codex"}
	}
	for _, index := range []int{0, 1} {
		for _, value := range []any{nil, true, -1, "30", json.Number("30.0")} {
			cfg := regressionGroup(false)
			cfg["members"].([]map[string]any)[index]["timeout_seconds"] = value
			spec["reviewer"] = cfg
			requireReply(t, reviewMCP(t, f, h, "fixture-token", "ato_validate", args), ports.ErrInvalidSpec)
			submit := map[string]any{"repo": "demo", "spec": spec, "request_id": "invalid-panel"}
			requireReply(t, reviewMCP(t, f, h, "fixture-token", "ato_submit", submit), ports.ErrInvalidSpec)
		}
	}
	if wt.creates != 0 {
		t.Fatalf("validation or invalid admission created %d worktrees", wt.creates)
	}
}
