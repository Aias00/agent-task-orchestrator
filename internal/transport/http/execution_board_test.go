package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const boardOrigin = "http://127.0.0.1:8787"
const boardMount = "/local/workbench/board"
const boardAPI = "/local/workbench/api/v1/"

func boardConfig(authority ports.Authority) auth.Config {
	return auth.Config{
		AllowedHosts: map[string]bool{"127.0.0.1:8787": true}, AllowedOrigins: map[string]bool{boardOrigin: true},
		MaxBodyBytes: 1 << 20, ExecutionBoardEnabled: true,
		Principals: map[ports.PrincipalID]auth.Principal{
			"alice": {Name: "alice", Authority: authority, Token: "fixture-execution-board-alice-secret",
				Personal: true, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true},
				TaskWorkspaces: true},
			"reader": {Name: "reader", Authority: authority, Token: "fixture-execution-board-reader-secret",
				Personal: true, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true},
				WorkspaceOwners: map[ports.PrincipalID]bool{"alice": true}},
		},
	}
}

func boardRequest(h http.Handler, method, target, body string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, boardOrigin+target, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	return res
}

func boardLogin(t *testing.T, h http.Handler, target, credential string) *http.Cookie {
	t.Helper()
	form := url.Values{"action": {"login"}, "credential": {credential}}
	res := boardRequest(h, http.MethodPost, target, form.Encode(), nil, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded", "Origin": boardOrigin,
	})
	cookies := res.Result().Cookies()
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != target || len(cookies) != 1 ||
		!cookies[0].HttpOnly || cookies[0].Path != "/local" {
		t.Fatalf("board login %d %v %s", res.Code, res.Header(), res.Body)
	}
	return cookies[0]
}

func boardPage(t *testing.T, res *httptest.ResponseRecorder) ports.ExecutionBoardPage {
	t.Helper()
	var reply ports.Envelope[ports.ExecutionBoardPage]
	if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil || res.Code != http.StatusOK || !reply.OK || reply.Data == nil {
		t.Fatalf("board response %d %s", res.Code, res.Body)
	}
	return *reply.Data
}

func boardAssets(t *testing.T) *rest.ExecutionBoardAssets {
	t.Helper()
	files := fstest.MapFS{
		".vite/manifest.json": {Data: []byte(`{
			"index.html":{"file":"assets/index-1234AbCd.js","isEntry":true,"imports":["_vendor.js"],"dynamicImports":["src/detail.ts"]},
			"style.css":{"file":"assets/index-1234AbCd.css","src":"style.css"},
			"_vendor.js":{"file":"assets/vendor-1234AbCd.js","assets":["assets/font-1234AbCd.woff2"]},
			"src/detail.ts":{"file":"assets/detail-1234AbCd.js","isDynamicEntry":true}
		}`)},
		"assets/index-1234AbCd.js":   {Data: []byte("import './detail-1234AbCd.js'")},
		"assets/index-1234AbCd.css":  {Data: []byte("body { color: navy }")},
		"assets/vendor-1234AbCd.js":  {Data: []byte("export {}")},
		"assets/detail-1234AbCd.js":  {Data: []byte("export {}")},
		"assets/font-1234AbCd.woff2": {Data: []byte("fixture")},
		"assets/unlisted.js":         {Data: []byte("unlisted")},
	}
	assets, err := rest.LoadExecutionBoardAssets(files)
	if err != nil {
		t.Fatal(err)
	}
	delete(files, "assets/vendor-1234AbCd.js")
	if _, err := rest.LoadExecutionBoardAssets(files); err == nil {
		t.Fatal("manifest with a missing dependency loaded")
	}
	files["assets/vendor-1234AbCd.js"] = &fstest.MapFile{Data: []byte("export {}")}
	return assets
}

func TestExecutionBoardHTTPStandalone(t *testing.T) {
	testExecutionBoardLocal(t, false)
}

func TestBoardQuestionActionsLocal(t *testing.T) {
	testExecutionBoardLocal(t, true)
}

func testExecutionBoardLocal(t *testing.T, questionActions bool) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	ctx := t.Context()
	if _, err := host.Maintenance(ctx, host.LayoutFromEnv(), "initialize", "local"); err != nil {
		t.Fatal(err)
	}
	local, err := host.Bootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := local.Close(); err != nil {
			t.Error(err)
		}
	})
	cfg := boardConfig(ports.LocalAuthority)
	repo := ports.Repository{Alias: "fixture", Root: filepath.Join(root, "repo"), Key: "fixture-repo"}
	cfg.Repositories = map[ports.RepoAlias]ports.Repository{repo.Alias: repo}
	actor := cfg.Principals["alice"]
	actor.Repos = map[ports.RepoAlias]bool{repo.Alias: true}
	cfg.Principals["alice"] = actor
	if err := local.ConfigureLocal(cfg); err != nil {
		t.Fatal(err)
	}
	create := func(n int, owner ports.PrincipalID, title string) ports.TaskID {
		t.Helper()
		id := ports.TaskID(fmt.Sprintf("task-%032x", n))
		doc, err := json.Marshal(map[string]any{"worker_contract": map[string]any{"objective": title, "acceptance": []any{}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := local.Local.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
			Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask,
				Repository: contract.WorkspaceRepository(local.App.WorkspaceDir, owner, id)}},
			Spec: ports.FrozenSpec{Document: doc, Base: ports.GitOID(strings.Repeat("a", 40)), Digest: contract.SHA256(doc)},
		}}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := create(1, "alice", "First synthetic task")
	second := create(2, "alice", "Second synthetic task")
	hidden := create(3, "other", "Hidden synthetic task")
	store := auth.NewConfigStore(cfg)
	handler := (&rest.Service{ConfigSource: store.Current, Gateway: local.Gateway, BasePath: "/local",
		Ops: catalog.ServerOperations(ports.LocalAuthority, false), ExecutionBoardAssets: boardAssets(t)}).NewHandler()

	get := func(target string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
		return boardRequest(handler, http.MethodGet, target, "", cookie, headers)
	}
	deep := boardMount + "/tasks/" + string(first) + "?run=fixture"
	loginPage := get(deep, nil, map[string]string{"Accept": "text/html"})
	if loginPage.Code != http.StatusUnauthorized || !strings.Contains(loginPage.Body.String(), `name="credential"`) {
		t.Fatalf("missing standalone sign-in %d %s", loginPage.Code, loginPage.Body)
	}
	alice := boardLogin(t, handler, deep, cfg.Principals["alice"].Token)
	reader := boardLogin(t, handler, boardMount, cfg.Principals["reader"].Token)
	surface := func(id ports.TaskID) string {
		return boardAPI + "tasks/" + string(id) + "/surface?details=true&cursor=0"
	}
	if res := get(surface(first), reader, nil); res.Code != http.StatusOK ||
		!strings.Contains(res.Body.String(), `"input_receipts":[]`) ||
		strings.Contains(res.Body.String(), `"stored_inputs"`) || strings.Contains(res.Body.String(), `"owner"`) {
		t.Fatalf("read-only board input receipt surface %d %s", res.Code, res.Body)
	}
	if res := get(surface(first), nil, nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous board input receipt surface %d %s", res.Code, res.Body)
	}
	if res := get(surface(hidden), reader, nil); res.Code != http.StatusForbidden && res.Code != http.StatusNotFound {
		t.Fatalf("restricted board input receipt surface %d %s", res.Code, res.Body)
	}
	page := get(deep, alice, map[string]string{"Sec-Fetch-Mode": "navigate"})
	for _, want := range []string{
		`content="/local/workbench/board/"`, `content="/local/workbench/api/v1/"`, `name="ato-board-actions" content="false"`,
		`src="/local/workbench/board/assets/index-1234AbCd.js"`,
		`rel="modulepreload" href="/local/workbench/board/assets/vendor-1234AbCd.js"`,
		`rel="stylesheet" href="/local/workbench/board/assets/index-1234AbCd.css"`,
	} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("shell missing %s: %s", want, page.Body)
		}
	}
	if page.Code != 200 || page.Header().Get("Cache-Control") != "no-store" ||
		page.Header().Get("Referrer-Policy") != "same-origin" ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "base-uri 'none'; frame-ancestors 'none'") ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'") ||
		strings.Contains(page.Body.String(), "detail-1234AbCd.js") {
		t.Fatalf("invalid board shell %d %v %s", page.Code, page.Header(), page.Body)
	}
	for _, file := range []string{"index-1234AbCd.css", "detail-1234AbCd.js", "font-1234AbCd.woff2"} {
		res := get(boardMount+"/assets/"+file, alice, nil)
		if res.Code != 200 || !strings.Contains(res.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("asset %s = %d %v", file, res.Code, res.Header())
		}
	}
	for _, target := range []string{boardMount + "/assets/missing.js", boardMount + "/assets/unlisted.js",
		boardMount + "/.vite/manifest.json", boardMount + "/api/v1/execution-board", boardAPI + "missing", "/workbench/board"} {
		if res := get(target, alice, map[string]string{"Accept": "text/html"}); res.Code != 404 {
			t.Errorf("%s returned %d", target, res.Code)
		}
	}
	if res := get(deep, alice, map[string]string{"Accept": "application/json"}); res.Code != 404 {
		t.Fatalf("non-navigation returned SPA HTML %d", res.Code)
	}

	target := boardAPI + "execution-board?limit=1"
	firstResponse := get(target, alice, nil)
	firstPage := boardPage(t, firstResponse)
	etag := firstResponse.Header().Get("ETag")
	if len(firstPage.Groups) != 1 || firstPage.Groups[0].Root.TaskID != first || firstPage.Groups[0].ProjectID != nil ||
		firstPage.NextCursor == nil || firstPage.Sequence <= 0 || etag == "" ||
		firstResponse.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("first root page %+v %v", firstPage, firstResponse.Header())
	}
	card := firstPage.Groups[0].Root
	want := []ports.ExecutionInsightsBucket{{DisplayPhase: card.DisplayPhase, Responsible: card.Responsible, Count: 2}}
	if firstPage.Insights == nil || !slices.Equal(firstPage.Insights.Matching, want) ||
		!slices.Equal(firstPage.Insights.Standalone, want) || len(firstPage.Insights.Inbox) != 0 {
		t.Fatalf("board HTTP returned incorrect authorized insights: %+v", firstPage.Insights)
	}
	next := boardPage(t, get(target+"&cursor="+url.QueryEscape(*firstPage.NextCursor), alice, nil))
	if len(next.Groups) != 1 || next.Groups[0].Root.TaskID != second || next.NextCursor != nil || next.Sequence <= firstPage.Sequence {
		t.Fatalf("next root page %+v", next)
	}
	sorted := boardPage(t, get(target+"&sort=created_desc", alice, nil))
	if len(sorted.Groups) != 1 || sorted.Groups[0].Root.TaskID != second || sorted.Groups[0].Root.CreatedAt == nil ||
		sorted.Groups[0].Root.UpdatedAt == nil || sorted.NextCursor == nil {
		t.Fatalf("sorted authorized HTTP page %+v", sorted)
	}
	continuation := boardPage(t, get(target+"&sort=created_desc&cursor="+url.QueryEscape(*sorted.NextCursor), alice, nil))
	if len(continuation.Groups) != 1 || continuation.Groups[0].Root.TaskID != first || continuation.NextCursor != nil {
		t.Fatalf("sorted continuation %+v", continuation)
	}
	for _, invalid := range []struct {
		query string
		code  int
	}{{"&sort=created_asc&cursor=" + url.QueryEscape(*sorted.NextCursor), 409}, {"&sort=recent", 400}, {"&sort=created_asc&sort=updated_desc", 400}} {
		if res := get(target+invalid.query, alice, nil); res.Code != invalid.code {
			t.Fatalf("sort query %s returned %d: %s", invalid.query, res.Code, res.Body)
		}
	}
	if res := get(target+"&assigned_to_me=false&search=%20", alice, map[string]string{"If-None-Match": `"other", W/` + etag}); res.Code != 304 ||
		res.Body.Len() != 0 || res.Header().Get("ETag") != etag {
		t.Fatalf("normalized conditional response %d %v %s", res.Code, res.Header(), res.Body)
	}
	for _, test := range []struct {
		target string
		cookie *http.Cookie
		status int
	}{
		{target, nil, 401}, {target, reader, 200}, {target + "&display_phase=typo", alice, 400},
		{target + "&limit=1", alice, 400}, {target + "&member_cursor=invalid", alice, 400},
		{boardAPI + "tasks/" + string(hidden), alice, 404},
		{boardAPI + "tasks/" + string(first), alice, 200},
		{boardAPI + "tasks/" + string(first) + "/inbox", alice, 200},
	} {
		res := get(test.target, test.cookie, map[string]string{"If-None-Match": etag})
		if res.Code != test.status || res.Code == 200 && res.Header().Get("ETag") == etag {
			t.Errorf("%s returned %d %s", test.target, res.Code, res.Body)
		}
	}
	t.Run("historical detail link", func(t *testing.T) {
		const old ports.TaskID = "task-11111111111111111111111111111111"
		original := local.Gateway.Backend.ResolveTaskLink
		defer func() { local.Gateway.Backend.ResolveTaskLink = original }()
		local.Gateway.Backend.ResolveTaskLink = func(_ context.Context, source string, id ports.TaskID) (ports.TaskID, bool, error) {
			if source != "retired-node" {
				return "", false, nil
			}
			if id == old {
				return first, true, nil
			}
			return "", true, nil
		}
		link := func(id ports.TaskID) string {
			return boardAPI + "board/task-link?" + url.Values{"source": {"retired-node"}, "root_task_id": {string(id)}, "task_id": {string(id)}}.Encode()
		}
		res := get(link(old), alice, nil)
		var canonical ports.Envelope[map[string]string]
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &canonical) != nil || canonical.Data == nil ||
			(*canonical.Data)["task_id"] != string(first) || (*canonical.Data)["root_task_id"] != string(first) {
			t.Fatalf("historical task was not resolved through the board API: %d %s", res.Code, res.Body)
		}
		if res := get(link(hidden), alice, nil); res.Code != 404 {
			t.Fatalf("unknown alias returned %d", res.Code)
		}
		local.Gateway.Backend.ResolveTaskLink = func(context.Context, string, ports.TaskID) (ports.TaskID, bool, error) {
			return hidden, true, nil
		}
		if res := get(link(old), alice, nil); res.Code != 404 || strings.Contains(res.Body.String(), string(hidden)) {
			t.Fatalf("alias resolution exposed an inaccessible workspace: %d %s", res.Code, res.Body)
		}
	})
	var overview, cliErrors bytes.Buffer
	if code := cli.Run(ctx, cli.Options{Host: local, Gateway: local.Gateway, Out: &overview, Err: &cliErrors},
		[]string{"status", string(first), "--overview"}); code != 0 ||
		!strings.Contains(overview.String(), "["+string(firstPage.Groups[0].Root.DisplayPhase)+"]") {
		t.Fatalf("CLI overview %d %s %s", code, &overview, &cliErrors)
	}
	if !questionActions {
		return
	}
	question, err := local.Local.OpenQuestion(ctx, ports.Question{TaskID: first, Kind: "question", Text: "Synthetic question body"}, nil)
	if err != nil || question.Occurrence == nil {
		t.Fatalf("open synthetic question: %+v, %v", question, err)
	}
	fresh := get(target, alice, map[string]string{"If-None-Match": etag})
	freshPage := boardPage(t, fresh)
	if freshPage.AssignedCount != 1 || freshPage.Groups[0].Root.DisplayPhase != ports.PhaseNeedsInput ||
		strings.Contains(fresh.Body.String(), "Synthetic question body") || fresh.Header().Get("ETag") == etag {
		t.Fatalf("question projection %+v %v", freshPage, fresh.Header())
	}
	if assigned := boardPage(t, get(boardAPI+"execution-board?assigned_to_me=true", alice, nil)); len(assigned.Groups) != 1 ||
		assigned.Groups[0].Root.TaskID != first || assigned.Groups[0].Root.Questions[0].OccurrenceID != question.Occurrence.ID {
		t.Fatalf("assigned questions %+v", assigned)
	}
	items := get(boardAPI+"action-items", alice, nil)
	if items.Code != 200 || !strings.Contains(items.Body.String(), question.Occurrence.ID) {
		t.Fatalf("action items %d %s", items.Code, items.Body)
	}

	write := func(target, body, origin, key string, cookie *http.Cookie) *httptest.ResponseRecorder {
		headers := map[string]string{"Origin": origin, "Content-Type": "application/json"}
		if key != "" {
			headers["Idempotency-Key"] = key
		}
		return boardRequest(handler, http.MethodPost, target, body, cookie, headers)
	}
	taskPath := boardAPI + "tasks/" + string(first)
	answer := taskPath + "/questions/" + string(question.ID) + "/answer"
	decision := taskPath + "/decisions/" + question.Occurrence.ID
	answerBody := fmt.Sprintf(`{"answer":"yes","occurrence_id":%q}`, question.Occurrence.ID)
	if inbox := get(taskPath+"/inbox", alice, nil); inbox.Code != 200 || !strings.Contains(inbox.Body.String(), "Synthetic question body") {
		t.Fatalf("targeted inbox %d %s", inbox.Code, inbox.Body)
	}
	if receipt := get(decision, alice, nil); receipt.Code != 404 {
		t.Fatalf("unrecorded decision %d %s", receipt.Code, receipt.Body)
	}
	if res := write(answer, `{"answer":"yes"}`, boardOrigin, "fixture-answer", alice); res.Code != 403 {
		t.Fatalf("write flag off %d %s", res.Code, res.Body)
	}
	cfg.ExecutionBoardActions = true
	store.Swap(cfg)
	t.Run("session binding", func(t *testing.T) {
		const header = "ATO-Board-Session"
		caps := boardAPI + "board/capabilities"
		binding := get(caps, alice, nil).Header().Get(header)
		if binding == "" || strings.Contains(binding, "alice") || strings.Contains(binding, alice.Value) ||
			!strings.Contains(page.Body.String(), `name="ato-board-session" content="`+binding+`"`) {
			t.Fatal("missing opaque page session binding")
		}
		headers := map[string]string{header: binding}
		another := boardLogin(t, handler, boardMount, cfg.Principals["alice"].Token)
		if get(caps, another, headers).Code != 401 || get(caps, another, nil).Header().Get(header) == binding {
			t.Fatal("a new login reused an old page binding")
		}
		if get(taskPath, alice, headers).Code != 200 {
			t.Fatal("matching session rejected")
		}
		for _, path := range []string{caps, taskPath, decision, boardAPI + "execution-board"} {
			if got := get(path, reader, headers); got.Code != 401 {
				t.Errorf("changed session read %s: %d", path, got.Code)
			}
		}
		if got := get(taskPath+"/activity/stream?board_session="+binding, reader, nil); got.Code != 401 {
			t.Errorf("changed session stream: %d", got.Code)
		}
		headers["Origin"], headers["Content-Type"], headers["Idempotency-Key"] = boardOrigin, "application/json", "old-session-answer"
		if got := boardRequest(handler, http.MethodPost, answer, answerBody, reader, headers); got.Code != 401 || get(decision, alice, nil).Code != 404 {
			t.Fatal("a different session could replay the old answer")
		}
		// Matching capabilities and the same visible occurrence do not
		// make the previous operator's prepared transaction transferable.
		original := cfg.Principals["reader"]
		peer := original
		peer.Scopes = actor.Scopes
		cfg.Principals[peer.Name] = peer
		store.Swap(cfg)
		defer func() {
			cfg.Principals[peer.Name] = original
			store.Swap(cfg)
		}()
		next := boardLogin(t, handler, boardMount, peer.Token)
		if get(caps, next, nil).Body.String() != get(caps, alice, nil).Body.String() ||
			!strings.Contains(get(taskPath+"/inbox", next, nil).Body.String(), question.Occurrence.ID) {
			t.Fatal("the second operator must see the same question and capabilities")
		}
		if get(decision, next, headers).Code != 401 ||
			boardRequest(handler, http.MethodPost, answer, answerBody, next, headers).Code != 401 ||
			get(decision, alice, nil).Code != 404 {
			t.Fatal("matching capabilities allowed an old transaction to cross logins")
		}
	})
	for cookie, expected := range map[*http.Cookie]bool{alice: true, reader: false} {
		response := get(boardAPI+"board/capabilities", cookie, nil)
		var caps ports.Envelope[struct {
			Control bool `json:"can_control"`
			Submit  bool `json:"can_submit"`
		}]
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &caps) != nil || caps.Data == nil || caps.Data.Control != expected || caps.Data.Submit != expected {
			t.Fatalf("incorrect session capabilities: %s", response.Body)
		}
	}
	for _, test := range []struct {
		path, body, origin, key string
		cookie                  *http.Cookie
		status                  int
	}{
		{boardAPI + "board/tasks", `{"repo":"fixture","spec":{}}`, boardOrigin, "blocked-create", reader, 403},
		{boardAPI + "board/tasks", `{"spec":{}}`, boardOrigin, "missing-board-repo", alice, 400},
		{taskPath + "/stop", `{}`, boardOrigin, "blocked-stop", reader, 403},
		{answer, `{"answer":"yes"}`, boardOrigin, "fixture-answer", alice, 400},
		{taskPath + "/inputs", `{"text":"fixture"}`, boardOrigin, "", alice, 400},
		{taskPath + "/inputs", `{"text":"fixture"}`, "https://wrong.example", "fixture-input", alice, 403},
		{taskPath + "/inputs", `{"text":"fixture"}`, boardOrigin, "fixture-input", reader, 403},
		{taskPath + "/inputs", `{"text":"fixture"}`, boardOrigin, "fixture-input", alice, 200},
		{taskPath + "/accept", `{}`, boardOrigin, "fixture-manual", alice, 404},
		{answer, answerBody, boardOrigin, "", alice, 400},
		{answer, answerBody, "https://wrong.example", "fixture-answer", alice, 403},
		{answer, fmt.Sprintf(`{"answer":"yes","occurrence_id":%q}`, "occurrence-"+strings.Repeat("a", 64)), boardOrigin, "fixture-stale", alice, 409},
		{answer, answerBody, boardOrigin, "fixture-answer", alice, 200},
	} {
		res := write(test.path, test.body, test.origin, test.key, test.cookie)
		if res.Code != test.status {
			t.Errorf("write %s = %d: %s", test.path, res.Code, res.Body)
		}
	}
	readDecision := func(res *httptest.ResponseRecorder) ports.DecisionReceipt {
		t.Helper()
		var reply ports.Envelope[ports.DecisionReceipt]
		if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil || res.Code != 200 || reply.Data == nil ||
			reply.Data.State != "recorded" || reply.Data.Occurrence.ID != question.Occurrence.ID ||
			reply.Data.Occurrence.TaskID != first || reply.Data.Actor != "alice" {
			t.Fatalf("decision receipt %d %s", res.Code, res.Body)
		}
		return *reply.Data
	}
	recorded := readDecision(get(decision, alice, nil))
	for _, key := range []string{"fixture-answer", "fixture-answer-replay"} {
		res := write(answer, answerBody, boardOrigin, key, alice)
		var reply ports.Envelope[ports.ControlReceipt]
		var detail struct {
			Decision ports.DecisionReceipt `json:"decision"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil || res.Code != 200 || reply.Data == nil ||
			json.Unmarshal(reply.Data.Detail, &detail) != nil || detail.Decision.ID != recorded.ID ||
			detail.Decision.RecordedAt != recorded.RecordedAt {
			t.Fatalf("answer replay %d %s", res.Code, res.Body)
		}
	}
	for key, code := range map[string]ports.ErrorCode{"fixture-answer": ports.ErrRequestConflict, "fixture-different-answer": ports.ErrDecisionConflict} {
		res := write(answer, strings.Replace(answerBody, "yes", "no", 1), boardOrigin, key, alice)
		if res.Code != 409 || !strings.Contains(res.Body.String(), string(code)) {
			t.Fatalf("different answer %d %s", res.Code, res.Body)
		}
	}
	if assigned := boardPage(t, get(boardAPI+"execution-board?assigned_to_me=true", alice, nil)); assigned.AssignedCount != 0 ||
		len(assigned.Groups) != 0 {
		t.Fatalf("recorded question is still assigned %+v", assigned)
	}
	if res := write(taskPath+"/resume", `{}`, boardOrigin, "fixture-resume", reader); res.Code != 403 {
		t.Fatalf("resume without control %d %s", res.Code, res.Body)
	}
	if res := write(taskPath+"/resume", `{}`, boardOrigin, "fixture-resume", alice); res.Code != 409 ||
		!strings.Contains(res.Body.String(), string(ports.ErrNotResumable)) {
		t.Fatalf("resume without a worktree %d %s", res.Code, res.Body)
	}
	t.Run("resume_selected_member", func(t *testing.T) {
		parentDoc := fmt.Appendf(nil, `{"base_commit":%q,"repo_alias":%q,"repo_root":%q,"repo_key":%q,
			"max_parallel":1,"order":["step"],"parent":{"worker_contract":{"objective":"Synthetic parent","acceptance":[]}},
			"nodes":[{"id":"step","depends_on":[],"spec":{"worker_contract":{"objective":"Synthetic member","acceptance":[]}}}]}`,
			strings.Repeat("a", 40), repo.Alias, repo.Root, repo.Key)
		parentDoc = parentfixture.Frozen(t, parentDoc)
		parent, err := local.Parents.CreateParent(ctx, ports.ParentAdmission{
			Definition: ports.ParentDefinition{Document: parentDoc},
			Request: ports.RequestIntent{Caller: ports.Caller{Principal: "alice", Authority: ports.LocalAuthority},
				Operation: ports.OpSubmit, Key: "fixture-parent", Digest: contract.SHA256(parentDoc)},
		})
		if err != nil {
			t.Fatal(err)
		}
		var state record.Object
		if err := json.Unmarshal(parent.Document, &state); err != nil {
			t.Fatal(err)
		}
		nodes := record.Get[map[string]record.Object](state, "nodes")
		if err := nodes["step"].Set("state", "blocked"); err != nil {
			t.Fatal(err)
		}
		if err := state.Set("nodes", nodes); err != nil {
			t.Fatal(err)
		}
		after := parent
		after.Document, err = json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if err := local.Parents.SaveTransition(ctx, ports.ParentTransition{Before: parent, After: after}); err != nil {
			t.Fatal(err)
		}
		member := parent.Children[0].Task.ID
		path := boardAPI + "tasks/" + string(parent.Task.ID)
		body := fmt.Sprintf(`{"child_task_id":%q}`, member)
		for range 2 {
			res := write(path+"/resume", body, boardOrigin, "fixture-member-resume", alice)
			var reply ports.Envelope[ports.ControlReceipt]
			if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil || res.Code != 202 || reply.Data == nil ||
				reply.Data.State != ports.EffectApplied || reply.Data.Task.ID != member {
				t.Fatalf("resume member %d %s", res.Code, res.Body)
			}
		}
		got, err := local.Parents.Parent(ctx, parent.Task.ID)
		if err != nil || got.Children[0].State != "pending" || got.Status != "queued" {
			t.Fatalf("resume did not update the selected member %+v %v", got, err)
		}
	})

	preReload := get(target, alice, nil)
	store.Swap(cfg)
	postReload := get(target, alice, map[string]string{"If-None-Match": preReload.Header().Get("ETag")})
	if postReload.Code != 200 || postReload.Header().Get("ETag") == preReload.Header().Get("ETag") {
		t.Fatalf("same payload under new policy generation %d %v", postReload.Code, postReload.Header())
	}
	principal := cfg.Principals["alice"]
	nextQuestion, err := local.Local.OpenQuestion(ctx, ports.Question{TaskID: first, Kind: "clarification", Text: "Revoked synthetic question"}, nil)
	if err != nil || nextQuestion.Occurrence == nil {
		t.Fatalf("open question for revocation: %+v %v", nextQuestion, err)
	}
	authorized := get(target, alice, nil)
	if boardPage(t, authorized).AssignedCount != 1 {
		t.Fatalf("missing question before revocation %s", authorized.Body)
	}
	principal.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
	cfg.Principals["alice"] = principal
	store.Swap(cfg)
	revoked := get(target, alice, map[string]string{"If-None-Match": authorized.Header().Get("ETag")})
	if revoked.Code != 200 || boardPage(t, revoked).AssignedCount != 0 || strings.Contains(revoked.Body.String(), nextQuestion.Occurrence.ID) {
		t.Fatalf("human grant was not removed from board %d %s", revoked.Code, revoked.Body)
	}
	for _, endpoint := range []string{taskPath + "/inbox", decision} {
		if res := get(endpoint, alice, nil); res.Code != 403 {
			t.Fatalf("revoked read %s %d %s", endpoint, res.Code, res.Body)
		}
	}
	if res := write(answer, answerBody, boardOrigin, "fixture-answer", alice); res.Code != 403 {
		t.Fatalf("revoked replay %d %s", res.Code, res.Body)
	}
	principal.Scopes = map[ports.Scope]bool{ports.ScopeControl: true}
	cfg.Principals["alice"] = principal
	store.Swap(cfg)
	if res := get(target, alice, map[string]string{"If-None-Match": "*"}); res.Code != 403 || res.Header().Get("ETag") != "" {
		t.Fatalf("revoked scope condition returned %d %v", res.Code, res.Header())
	}
	cfg.ExecutionBoardEnabled = false
	store.Swap(cfg)
	for _, target := range []string{target, boardMount} {
		if res := get(target, alice, nil); res.Code != 404 {
			t.Fatalf("disabled %s returned %d", target, res.Code)
		}
	}
}

type boardClusterAuthority struct {
	*postgres.Store
	view     ports.ClusterBoardAuthorityView
	nodes    []ports.NodeObservation
	calls    int
	readHook func()
}

func (a *boardClusterAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return a.nodes, nil
}

func (a *boardClusterAuthority) ClusterBoardAuthority(_ context.Context, _ ports.ClusterBoardReadScope) (ports.ClusterBoardAuthorityView, error) {
	a.calls++
	if a.readHook != nil {
		a.readHook()
	}
	return a.view, nil
}

// Calls through this RPC fixture or legacy per-task authority paths fail the test.
type boardClusterRPC struct{ ports.NodeRPC }

func TestExecutionBoardHTTPCluster(t *testing.T) {
	cfg := boardConfig(ports.ClusterAuthority)
	node := ports.NodeBinding{Cluster: "fixture", Node: "visible", Instance: "synthetic-node"}
	root := ports.TaskID("task-00000000000000000000000000000001")
	hidden := ports.TaskID("task-00000000000000000000000000000002")
	project := ports.ProjectID("project-00000000000000000000000000000001")
	authority := &boardClusterAuthority{view: ports.ClusterBoardAuthorityView{
		Now: time.Now(), Sequence: 3,
		Tasks: []ports.ClusterTask{
			{Task: ports.TaskBinding{ID: root}, Placement: ports.Placement{Node: node, Repo: "allowed"}, Status: "completed"},
			{Task: ports.TaskBinding{ID: hidden}, Placement: ports.Placement{Node: node, Repo: "restricted"}, Status: "completed"},
		},
		Projects: map[ports.TaskID]ports.ProjectID{root: project},
	}}
	now := time.Now().UTC()
	authority.nodes = []ports.NodeObservation{{
		Binding: node, Current: true, Ready: true, Heartbeat: &now,
		Repositories: []ports.RepoAlias{"allowed", "restricted"},
		RepositoryStates: []ports.RepositoryState{
			{Alias: "allowed", ObservedAt: now}, {Alias: "restricted", ObservedAt: now},
		},
		Capabilities: ports.DoctorReport{WorkerDiagnostics: []ports.WorkerDiagnostic{
			{Provider: ports.ProviderCodex, Protocol: "batch", Selection: "selected"},
		}},
	}}
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{
		"alice": {Scopes: cfg.Principals["alice"].Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {"allowed": true}}},
	}
	service, _, err := cluster.NewController(authority, authority, authority, boardClusterRPC{}, grants, "fixture", time.Minute, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := auth.NewConfigStore(cfg)
	handler := (&rest.Service{ConfigSource: cfgStore.Current, Gateway: host.NewClusterGateway(service, cfg.InsightPricing, nil),
		Cluster: true, BasePath: "/local", Ops: catalog.ServerOperations(ports.ClusterAuthority, false),
		ExecutionBoardAssets: boardAssets(t)}).NewHandler()
	cookie := boardLogin(t, handler, boardMount, cfg.Principals["alice"].Token)
	nodes := boardRequest(handler, http.MethodGet, boardAPI+"nodes", "", cookie, nil)
	if body := nodes.Body.String(); nodes.Code != http.StatusOK ||
		!strings.Contains(body, `"worker_diagnostics"`) || !strings.Contains(body, `"alias":"allowed"`) ||
		strings.Contains(body, "restricted") || strings.Contains(body, `"capabilities"`) || strings.Contains(body, `"repository_states"`) {
		t.Fatalf("authorized board node inventory %d %s", nodes.Code, body)
	}
	if res := boardRequest(handler, http.MethodGet, boardAPI+"nodes", "", nil, nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous board node inventory %d %s", res.Code, res.Body)
	}
	target := boardAPI + "execution-board?project_id=" + string(project)
	res := boardRequest(handler, http.MethodGet, target, "", cookie, nil)
	page := boardPage(t, res)
	if len(page.Groups) != 1 || page.Groups[0].Root.TaskID != root || page.Groups[0].Root.DisplayPhase != ports.PhasePassed ||
		page.Groups[0].ProjectID == nil || *page.Groups[0].ProjectID != project || authority.calls != 1 {
		t.Fatalf("cluster board page %+v, reads %d", page, authority.calls)
	}
	poll := boardRequest(handler, http.MethodGet, target, "", cookie, map[string]string{"If-None-Match": res.Header().Get("ETag")})
	if poll.Code != 304 || authority.calls != 2 {
		t.Fatalf("cluster poll %d, reads %d", poll.Code, authority.calls)
	}
	legacy := boardRequest(handler, http.MethodGet, boardAPI+"tasks", "", cookie, nil)
	if legacy.Code != 404 {
		t.Fatalf("board unexpectedly enabled the legacy cluster workbench: %d %s", legacy.Code, legacy.Body)
	}
	authority.readHook = func() { cfgStore.Swap(cfg) }
	raced := boardRequest(handler, http.MethodGet, target, "", cookie, map[string]string{"If-None-Match": res.Header().Get("ETag")})
	if raced.Code != 409 || raced.Header().Get("ETag") != "" || authority.calls != 3 {
		t.Fatalf("policy changed during cluster poll: %d %v", raced.Code, raced.Header())
	}
}
